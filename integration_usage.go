package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net"
	"strings"
)

type integrationUsageEvent struct {
	ProjectID          string
	CallerInstallID    int64
	CallerAppName      string
	ConnectionID       int64
	ParentConnectionID int64
	AppSlug            string
	Tool               string
	GrantID            string
	GrantResource      string
	ChildInstallID     int64
	ChildConnectionID  int64
	Direction          string
	Quantity           int
	Unit               string
	Status             string
	Error              string
	ProviderRequestID  string
	Metadata           map[string]any
}

func (s *Server) recordIntegrationUsage(ev integrationUsageEvent) {
	if s == nil || s.store == nil || s.store.db == nil {
		return
	}
	recordIntegrationUsageDB(s.store.boundedDatabase(nil), ev)
}

func recordIntegrationUsageDB(db interface {
	Exec(string, ...any) (sql.Result, error)
}, ev integrationUsageEvent) {
	if db == nil {
		return
	}
	if ev.Quantity <= 0 {
		ev.Quantity = 1
	}
	if strings.TrimSpace(ev.Unit) == "" {
		ev.Unit = "request"
	}
	if strings.TrimSpace(ev.Direction) == "" {
		ev.Direction = "local"
	}
	if strings.TrimSpace(ev.GrantResource) == "" && strings.TrimSpace(ev.GrantID) != "" {
		ev.GrantResource = "provider.connection"
	}
	if ev.ParentConnectionID == 0 {
		ev.ParentConnectionID = ev.ConnectionID
	}
	meta := "{}"
	if len(ev.Metadata) > 0 {
		if raw, err := json.Marshal(ev.Metadata); err == nil {
			meta = truncate(string(raw), 4000)
		}
	}
	_, _ = db.Exec(`
		INSERT INTO integration_usage_events
			(project_id, caller_install_id, caller_app_name, connection_id, parent_connection_id,
			 app_slug, tool, grant_id, grant_resource, child_install_id, child_connection_id,
			 direction, quantity, unit, status, error, provider_request_id, metadata_json)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, strings.TrimSpace(ev.ProjectID), ev.CallerInstallID, strings.TrimSpace(ev.CallerAppName),
		ev.ConnectionID, ev.ParentConnectionID, strings.TrimSpace(ev.AppSlug), strings.TrimSpace(ev.Tool),
		strings.TrimSpace(ev.GrantID), strings.TrimSpace(ev.GrantResource), ev.ChildInstallID,
		ev.ChildConnectionID, strings.TrimSpace(ev.Direction), ev.Quantity, strings.TrimSpace(ev.Unit),
		strings.TrimSpace(ev.Status), truncate(ev.Error, 1000), strings.TrimSpace(ev.ProviderRequestID), meta)
}

func (s *Server) callerAppName(installID int64) string {
	if installID <= 0 || s == nil || s.store == nil || s.store.db == nil {
		return ""
	}
	var name string
	_ = s.store.dbQueryRow(`
		SELECT COALESCE(a.name, '')
		FROM app_installs i JOIN apps a ON a.id = i.app_id
		WHERE i.id = ?
	`, installID).Scan(&name)
	return name
}

func (s *Server) projectForConnection(connID int64) string {
	if connID <= 0 || s == nil || s.store == nil || s.store.db == nil {
		return ""
	}
	var projectID string
	_ = s.store.dbQueryRow(`SELECT COALESCE(project_id, '') FROM connections WHERE id = ?`, connID).Scan(&projectID)
	return projectID
}

func integrationUsageFromResult(ctx context.Context, conn *Connection, installID int64, callerApp, tool string, input map[string]any, result *ExecuteResult, err error) integrationUsageEvent {
	qty, unit, metadata := integrationUsageMetric(conn, tool, input, result)
	ev := integrationUsageEvent{
		CallerInstallID: installID,
		CallerAppName:   callerApp,
		Tool:            tool,
		Quantity:        qty,
		Unit:            unit,
		Status:          "success",
		Direction:       "local",
		Metadata:        metadata,
	}
	if conn != nil {
		ev.ProjectID = conn.ProjectID
		ev.ConnectionID = conn.ID
		ev.ParentConnectionID = conn.ID
		ev.AppSlug = conn.AppSlug
	}
	if err != nil || result != nil && (!result.Success || result.Status >= 400) {
		ev.Status = "error"
		if isPrivateUsage(ctx) {
			ev.Error = privateUsageError(result, err)
			if result != nil && result.Status > 0 {
				if ev.Metadata == nil {
					ev.Metadata = make(map[string]any)
				}
				ev.Metadata["http_status"] = result.Status
			}
		} else if err != nil {
			ev.Error = err.Error()
		} else if raw, ok := result.Data.(json.RawMessage); ok {
			ev.Error = truncate(string(raw), 500)
		} else {
			ev.Error = truncate(fmt.Sprint(result.Data), 500)
		}
	}
	return ev
}

func integrationUsageMetric(conn *Connection, tool string, input map[string]any, result *ExecuteResult) (int, string, map[string]any) {
	appSlug := ""
	if conn != nil {
		appSlug = conn.AppSlug
	}
	if strings.EqualFold(appSlug, "aws-ses") {
		if strings.EqualFold(tool, "send_email") || strings.EqualFold(tool, "send_bulk_email") {
			return usageQuantity(tool, input), "recipient", nil
		}
		return 1, "request", nil
	}
	if strings.EqualFold(appSlug, "deepgram") {
		if seconds := deepgramDurationSeconds(result); seconds > 0 {
			return seconds, "second", map[string]any{"duration_seconds": seconds}
		}
	}
	return 1, "request", nil
}

func deepgramDurationSeconds(result *ExecuteResult) int {
	if result == nil || result.Data == nil {
		return 0
	}
	var data any = result.Data
	switch v := result.Data.(type) {
	case json.RawMessage:
		_ = json.Unmarshal(v, &data)
	case []byte:
		_ = json.Unmarshal(v, &data)
	}
	m, ok := data.(map[string]any)
	if !ok {
		return 0
	}
	for _, path := range [][]string{
		{"metadata", "duration"},
		{"metadata", "duration_seconds"},
		{"duration"},
		{"duration_seconds"},
	} {
		if v, ok := nestedMapValue(m, path...); ok {
			if seconds := numericSeconds(v); seconds > 0 {
				return seconds
			}
		}
	}
	return 0
}

func nestedMapValue(m map[string]any, path ...string) (any, bool) {
	var cur any = m
	for _, key := range path {
		next, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		cur, ok = next[key]
		if !ok {
			return nil, false
		}
	}
	return cur, true
}

func numericSeconds(v any) int {
	switch x := v.(type) {
	case float64:
		return int(math.Ceil(x))
	case float32:
		return int(math.Ceil(float64(x)))
	case int:
		return x
	case int64:
		return int(x)
	case json.Number:
		f, _ := x.Float64()
		return int(math.Ceil(f))
	default:
		return 0
	}
}

// A caller can mark one connection call as private. The call runs the same
// way and the caller still gets the provider's full answer; the server then
// keeps an error code in its usage record and log instead of the provider's
// error text, which can quote the request.
type privateUsageKey struct{}

func withPrivateUsage(ctx context.Context) context.Context {
	return context.WithValue(ctx, privateUsageKey{}, true)
}

func isPrivateUsage(ctx context.Context) bool {
	private, _ := ctx.Value(privateUsageKey{}).(bool)
	return private
}

// Read the reserved option before resolving credentials or preparing files.
// These steps can fail before the executor validates and strips _apteva.
func integrationUsageContext(ctx context.Context, input map[string]any) context.Context {
	options, _ := input["_apteva"].(map[string]any)
	if private, _ := options["private_usage"].(bool); private && !isPrivateUsage(ctx) {
		return withPrivateUsage(ctx)
	}
	return ctx
}

// For diagnostics only. Never return the replacement to the caller.
func integrationLogError(ctx context.Context, err error) error {
	if err != nil && isPrivateUsage(ctx) {
		return errors.New(usageErrorCode(0, err))
	}
	return err
}

// usageErrorCode names a failed call from its HTTP status and error type
// only. It never reads the error message.
func usageErrorCode(httpStatus int, err error) string {
	if err != nil {
		var netErr net.Error
		switch {
		case errors.Is(err, context.Canceled):
			return "cancelled"
		case errors.Is(err, context.DeadlineExceeded):
			return "timeout"
		case errors.As(err, &netErr):
			if netErr.Timeout() {
				return "timeout"
			}
			return "unavailable"
		}
	}
	switch {
	case httpStatus == 401 || httpStatus == 403:
		return "auth_failed"
	case httpStatus == 429:
		return "rate_limited"
	case httpStatus == 408 || httpStatus == 504:
		return "timeout"
	case httpStatus == 502 || httpStatus == 503:
		return "unavailable"
	case httpStatus >= 400 && httpStatus < 500:
		return "invalid_request"
	case httpStatus >= 500:
		return "provider_error"
	}
	return "unknown"
}

// privateUsageError is the error a private call's usage record and log keep.
func privateUsageError(result *ExecuteResult, err error) string {
	status := 0
	if result != nil {
		status = result.Status
	}
	return usageErrorCode(status, err)
}
