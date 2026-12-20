package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/mail"
	"strconv"
	"strings"
	"time"

	"github.com/apteva/server/internal/admission"
)

const delegatedProviderMarker = "_apteva_delegated_provider"

type delegatedProviderCredentials struct {
	GrantID              string
	ControllerExecuteURL string
	ControllerGatewayURL string
	ControllerToken      string
	ControllerInstallID  string
	ParentConnectionID   int64
	Resource             string
	AllowedTools         []string
	AllowedDomains       []string
	AllowedFrom          []string
	Metadata             map[string]string
	Constraints          delegatedProviderConstraints
}

type delegatedProviderConstraints struct {
	FixedInput    map[string]any      `json:"fixed_input,omitempty"`
	AllowedValues map[string][]string `json:"allowed_values,omitempty"`
	DeniedFields  []string            `json:"denied_fields,omitempty"`
}

func parseDelegatedProviderCredentials(plain string) (*delegatedProviderCredentials, bool, error) {
	var raw map[string]string
	if err := json.Unmarshal([]byte(plain), &raw); err != nil {
		return nil, false, err
	}
	if strings.TrimSpace(raw[delegatedProviderMarker]) == "" {
		return nil, false, nil
	}
	parentID, err := strconv.ParseInt(strings.TrimSpace(raw["parent_connection_id"]), 10, 64)
	if err != nil || parentID <= 0 {
		return nil, true, errors.New("delegated provider credentials missing parent_connection_id")
	}
	g := &delegatedProviderCredentials{
		GrantID:              strings.TrimSpace(raw["grant_id"]),
		ControllerExecuteURL: strings.TrimSpace(raw["controller_execute_url"]),
		ControllerGatewayURL: strings.TrimRight(strings.TrimSpace(raw["controller_gateway_url"]), "/"),
		ControllerToken:      strings.TrimSpace(raw["controller_token"]),
		ControllerInstallID:  strings.TrimSpace(raw["controller_install_id"]),
		ParentConnectionID:   parentID,
		Resource:             strings.TrimSpace(raw["resource"]),
		AllowedTools:         parseGrantList(raw["allowed_tools"]),
		AllowedDomains:       normaliseDomainList(parseGrantList(raw["allowed_domains"])),
		AllowedFrom:          parseGrantList(firstNonEmptyDelegated(raw["allowed_from"], raw["allowed_from_addresses"])),
		Metadata:             raw,
	}
	if constraints := strings.TrimSpace(raw["constraints"]); constraints != "" {
		if err := json.Unmarshal([]byte(constraints), &g.Constraints); err != nil {
			return nil, true, errors.New("delegated provider credentials contain invalid constraints")
		}
	}
	if g.Resource == "" {
		g.Resource = "provider.connection"
	}
	if g.GrantID == "" {
		g.GrantID = fmt.Sprintf("provider:%d", g.ParentConnectionID)
	}
	if g.ControllerToken == "" || (g.ControllerExecuteURL == "" && (g.ControllerGatewayURL == "" || g.ControllerInstallID == "")) {
		return nil, true, errors.New("delegated provider credentials missing controller endpoint")
	}
	return g, true, nil
}

func isDelegatedProviderCredentialsMap(creds map[string]string) bool {
	return strings.TrimSpace(creds[delegatedProviderMarker]) != ""
}

func (s *Server) executeDelegatedProviderTool(installID, connID int64, conn *Connection, grant *delegatedProviderCredentials, toolName string, input map[string]any) (*ExecuteResult, error) {
	return s.executeDelegatedProviderToolContext(context.Background(), installID, connID, conn, grant, toolName, input)
}
func (s *Server) executeDelegatedProviderToolContext(ctx context.Context, installID, connID int64, conn *Connection, grant *delegatedProviderCredentials, toolName string, input map[string]any) (out *ExecuteResult, outErr error) {
	if grant == nil {
		return nil, errors.New("delegated provider grant required")
	}
	// The controller receives the same reserved execution options. Construct
	// the usage event once so both local tables get the same safe error.
	ctx = integrationUsageContext(ctx, input)
	record := func(result *ExecuteResult, err error, denied bool) {
		ev := integrationUsageFromResult(ctx, conn, installID, "", toolName, input, result, err)
		ev.GrantID, ev.GrantResource = grant.GrantID, grant.Resource
		ev.ConnectionID, ev.ParentConnectionID = connID, grant.ParentConnectionID
		ev.ChildInstallID, ev.ChildConnectionID = installID, connID
		ev.Direction = "child"
		if denied {
			ev.Status = "denied"
		}
		s.recordDelegatedProviderUsage(ev)
	}
	if err := grant.validate(conn.AppSlug, toolName, input); err != nil {
		record(nil, err, true)
		return nil, err
	}

	permit, admitErr := s.admitIntegration(ctx, connID, toolName)
	if admitErr != nil {
		return nil, admitErr
	}
	started := time.Now()
	overloaded := false
	defer func() {
		permit.Finish(admission.Result{Duration: time.Since(started), CPUSeconds: 0, Canceled: ctx.Err() != nil, Failed: outErr != nil || out == nil || !out.Success, Overloaded: overloaded || out != nil && (out.Status == 429 || out.Status == 503)})
	}()
	// A server-side privacy decision also applies across the HTTP hop. Don't
	// mutate the caller's options or let a false option override the context.
	if isPrivateUsage(ctx) {
		options, _ := input["_apteva"].(map[string]any)
		if options["private_usage"] != true {
			input = cloneAnyMap(input)
			options = cloneAnyMap(options)
			options["private_usage"] = true
			input["_apteva"] = options
		}
	}
	payload, _ := json.Marshal(map[string]any{"tool": toolName, "input": input})
	url := delegatedProviderExecuteURL(grant)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+grant.ControllerToken)
	if grant.ControllerInstallID != "" {
		req.Header.Set("X-Apteva-App-Install-ID", grant.ControllerInstallID)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Apteva-Delegated-Grant-ID", grant.GrantID)
	req.Header.Set("X-Apteva-Delegated-Connection-ID", strconv.FormatInt(connID, 10))
	req.Header.Set("X-Apteva-Delegated-Parent-Connection-ID", strconv.FormatInt(grant.ParentConnectionID, 10))
	req.Header.Set("X-Apteva-Delegated-Child-Install-ID", strconv.FormatInt(installID, 10))
	req.Header.Set("X-Apteva-Delegated-Resource", grant.Resource)
	req.Header.Set("X-Apteva-Delegated-App-Slug", conn.AppSlug)
	req.Header.Set("X-Apteva-Delegated-Project-ID", conn.ProjectID)
	if caller := s.callerAppName(installID); caller != "" {
		req.Header.Set("X-Apteva-Delegated-Caller-App", caller)
	}

	client := &http.Client{Timeout: 60 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		record(nil, err, false)
		return nil, err
	}
	defer resp.Body.Close()
	overloaded = resp.StatusCode == 429 || resp.StatusCode == 503
	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, 50<<20))
	if readErr != nil {
		return nil, readErr
	}
	if resp.StatusCode >= 300 {
		err := fmt.Errorf("delegated provider controller returned %d: %s", resp.StatusCode, truncate(string(raw), 500))
		record(&ExecuteResult{Status: resp.StatusCode}, err, false)
		return nil, err
	}

	var result struct {
		Success bool              `json:"success"`
		Status  int               `json:"status"`
		Data    json.RawMessage   `json:"data"`
		Headers map[string]string `json:"headers,omitempty"`
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		return nil, fmt.Errorf("decode delegated provider response: %w", err)
	}
	out = &ExecuteResult{Success: result.Success, Status: result.Status, Data: result.Data, Headers: result.Headers}
	record(out, nil, false)
	return out, nil
}

func delegatedProviderExecuteURL(grant *delegatedProviderCredentials) string {
	if grant != nil && grant.ControllerExecuteURL != "" {
		return grant.ControllerExecuteURL
	}
	if grant == nil {
		return ""
	}
	return fmt.Sprintf("%s/api/apps/callback/integrations/%d/execute", grant.ControllerGatewayURL, grant.ParentConnectionID)
}

func (g *delegatedProviderCredentials) validate(appSlug, tool string, input map[string]any) error {
	if len(g.AllowedTools) > 0 && !listContainsFold(g.AllowedTools, tool) {
		return fmt.Errorf("tool %q is not allowed by grant %s", tool, g.GrantID)
	}
	for _, field := range g.Constraints.DeniedFields {
		if _, present := input[field]; present {
			return fmt.Errorf("field %q is denied by grant %s", field, g.GrantID)
		}
	}
	for field, want := range g.Constraints.FixedInput {
		got, present := input[field]
		if !present {
			input[field] = want
			continue
		}
		if fmt.Sprint(got) != fmt.Sprint(want) {
			return fmt.Errorf("field %q must equal the controller-defined value", field)
		}
	}
	for field, allowed := range g.Constraints.AllowedValues {
		got, present := input[field]
		if present && !listContainsFold(allowed, fmt.Sprint(got)) {
			return fmt.Errorf("field %q is outside the grant allow-list", field)
		}
	}
	if appSlug == "aws-ses" {
		return g.validateSES(input)
	}
	return nil
}

func (g *delegatedProviderCredentials) validateSES(input map[string]any) error {
	if len(g.AllowedDomains) > 0 {
		for _, identity := range collectIdentityValues(input) {
			if !identityCoveredByDomains(identity, g.AllowedDomains) {
				return fmt.Errorf("identity %q is outside delegated domains", identity)
			}
		}
	}
	froms := collectFromValues(input)
	if len(g.AllowedFrom) > 0 {
		for _, from := range froms {
			if !fromCoveredByPatterns(from, g.AllowedFrom) {
				return fmt.Errorf("from address %q is outside delegated grant", from)
			}
		}
	} else if len(g.AllowedDomains) > 0 {
		for _, from := range froms {
			if !identityCoveredByDomains(from, g.AllowedDomains) {
				return fmt.Errorf("from address %q is outside delegated domains", from)
			}
		}
	}
	return nil
}

func collectIdentityValues(input map[string]any) []string {
	var out []string
	for _, key := range []string{"EmailIdentity", "Identity", "MailFromDomain"} {
		if v := delegatedStringValue(input[key]); v != "" {
			out = append(out, v)
		}
	}
	return out
}

func collectFromValues(input map[string]any) []string {
	var out []string
	for _, key := range []string{"FromEmailAddress", "From", "Source", "from"} {
		if v := delegatedStringValue(input[key]); v != "" {
			out = append(out, v)
		}
	}
	return out
}

func identityCoveredByDomains(value string, domains []string) bool {
	domain := strings.ToLower(strings.TrimSpace(extractEmailDomain(value)))
	if domain == "" {
		domain = strings.ToLower(strings.TrimSpace(strings.TrimSuffix(value, ".")))
	}
	for _, allowed := range domains {
		if domain == allowed || strings.HasSuffix(domain, "."+allowed) {
			return true
		}
	}
	return false
}

func fromCoveredByPatterns(value string, patterns []string) bool {
	addr := strings.ToLower(strings.TrimSpace(extractEmailAddress(value)))
	for _, pattern := range patterns {
		p := strings.ToLower(strings.TrimSpace(pattern))
		switch {
		case p == "":
			continue
		case p == "*":
			return true
		case strings.HasPrefix(p, "*@"):
			if strings.HasSuffix(addr, p[1:]) {
				return true
			}
		case strings.HasPrefix(p, "@"):
			if strings.HasSuffix(addr, p) {
				return true
			}
		case addr == p:
			return true
		}
	}
	return false
}

func extractEmailAddress(value string) string {
	value = strings.TrimSpace(value)
	if parsed, err := mail.ParseAddress(value); err == nil && parsed.Address != "" {
		return parsed.Address
	}
	if i := strings.LastIndex(value, "<"); i >= 0 && strings.HasSuffix(value, ">") {
		return strings.TrimSpace(strings.TrimSuffix(value[i+1:], ">"))
	}
	return value
}

func extractEmailDomain(value string) string {
	addr := extractEmailAddress(value)
	if i := strings.LastIndex(addr, "@"); i >= 0 && i < len(addr)-1 {
		return strings.TrimSuffix(addr[i+1:], ".")
	}
	return strings.TrimSuffix(addr, ".")
}

func parseGrantList(raw string) []string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	var arr []string
	if strings.HasPrefix(raw, "[") && json.Unmarshal([]byte(raw), &arr) == nil {
		return compactStrings(arr)
	}
	return compactStrings(strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == '\n' || r == '\t'
	}))
}

func normaliseDomainList(values []string) []string {
	out := make([]string, 0, len(values))
	for _, v := range values {
		v = strings.ToLower(strings.TrimSpace(strings.TrimPrefix(strings.TrimSuffix(v, "."), "*.")))
		if v != "" {
			out = append(out, v)
		}
	}
	return out
}

func compactStrings(values []string) []string {
	out := make([]string, 0, len(values))
	for _, v := range values {
		if s := strings.TrimSpace(v); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func listContainsFold(values []string, needle string) bool {
	for _, v := range values {
		if strings.EqualFold(v, needle) {
			return true
		}
	}
	return false
}

func delegatedStringValue(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case fmt.Stringer:
		return x.String()
	default:
		return ""
	}
}

func firstNonEmptyDelegated(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func usageQuantity(tool string, input map[string]any) int {
	if strings.EqualFold(tool, "send_bulk_email") {
		if list, ok := input["BulkEmailEntries"].([]any); ok && len(list) > 0 {
			return len(list)
		}
	}
	if strings.EqualFold(tool, "send_email") {
		if dest, ok := input["Destination"].(map[string]any); ok {
			n := lenAnyList(dest["ToAddresses"]) + lenAnyList(dest["CcAddresses"]) + lenAnyList(dest["BccAddresses"])
			if n > 0 {
				return n
			}
		}
	}
	return 1
}

func lenAnyList(v any) int {
	switch list := v.(type) {
	case []any:
		return len(list)
	case []string:
		return len(list)
	default:
		return 0
	}
}

func (s *Server) recordDelegatedProviderUsage(ev integrationUsageEvent) {
	if s == nil || s.store == nil || s.store.db == nil {
		return
	}
	if ev.GrantResource == "" {
		ev.GrantResource = "provider.connection"
	}
	if ev.ProjectID == "" {
		ev.ProjectID = s.projectForConnection(ev.ConnectionID)
	}
	if ev.CallerAppName == "" && ev.ChildInstallID > 0 {
		ev.CallerAppName = s.callerAppName(ev.ChildInstallID)
	}
	_, _ = s.store.dbExec(`
		INSERT INTO delegated_provider_usage
			(grant_id, connection_id, parent_connection_id, child_install_id, app_slug, tool, resource, quantity, status, error, direction)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, ev.GrantID, ev.ChildConnectionID, ev.ParentConnectionID, ev.ChildInstallID, ev.AppSlug, ev.Tool, ev.GrantResource, ev.Quantity, ev.Status, truncate(ev.Error, 1000), ev.Direction)
	s.recordIntegrationUsage(ev)
}

func delegatedUsageFromHeaders(r *http.Request, ev integrationUsageEvent) (integrationUsageEvent, bool) {
	h := r.Header
	grantID := strings.TrimSpace(h.Get("X-Apteva-Delegated-Grant-ID"))
	if grantID == "" {
		return ev, false
	}
	parentID, _ := strconv.ParseInt(h.Get("X-Apteva-Delegated-Parent-Connection-ID"), 10, 64)
	if parentID > 0 {
		ev.ConnectionID, ev.ParentConnectionID = parentID, parentID
	}
	ev.ChildInstallID, _ = strconv.ParseInt(h.Get("X-Apteva-Delegated-Child-Install-ID"), 10, 64)
	ev.ChildConnectionID, _ = strconv.ParseInt(h.Get("X-Apteva-Delegated-Connection-ID"), 10, 64)
	ev.CallerInstallID = ev.ChildInstallID
	ev.ProjectID = h.Get("X-Apteva-Delegated-Project-ID")
	ev.CallerAppName = h.Get("X-Apteva-Delegated-Caller-App")
	if slug := h.Get("X-Apteva-Delegated-App-Slug"); slug != "" {
		ev.AppSlug = slug
	}
	ev.GrantID = grantID
	ev.GrantResource = h.Get("X-Apteva-Delegated-Resource")
	ev.Direction = "controller"
	return ev, true
}
