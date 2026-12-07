package main

import (
	"fmt"
	"regexp"
	"strings"
)

// integrationHostnameLabel is one DNS label: letters, digits and inner
// hyphens, at most 63 characters. A value that passes cannot add a dot,
// port, userinfo or path, so it can only name a host under the catalog's
// fixed parent domain.
var integrationHostnameLabel = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9-]{0,61}[A-Za-z0-9])?$`)

// applyIntegrationHostnameParam puts a tool input into the host of its base
// URL. The catalog names the input with hostname_param and writes it as
// "{name}" in the host of an https base_url, e.g. RunPod's
// "https://{endpointId}.api.runpod.ai". The input must be a single DNS
// label; it is removed from the returned input so it is not also sent in
// the request body or query. The caller's input map is left untouched,
// because a retried call reuses it.
func applyIntegrationHostnameParam(baseURL, param string, input map[string]any) (string, map[string]any, error) {
	placeholder := "{" + param + "}"
	rest, ok := strings.CutPrefix(baseURL, "https://")
	if !ok {
		return "", nil, fmt.Errorf("integration catalog: hostname_param %q needs an https base_url", param)
	}
	authority := rest
	if i := strings.IndexAny(authority, "/?#"); i >= 0 {
		authority = authority[:i]
	}
	if strings.Count(authority, placeholder) != 1 || strings.Count(baseURL, placeholder) != 1 ||
		strings.Contains(authority, "{{") || strings.Contains(authority, "@") {
		return "", nil, fmt.Errorf("integration catalog: base_url must name {%s} once, in its host", param)
	}
	value, ok := input[param].(string)
	if !ok || !integrationHostnameLabel.MatchString(value) {
		return "", nil, fmt.Errorf("%s must be a DNS label (letters, digits and hyphens, at most 63 characters)", param)
	}
	out := make(map[string]any, len(input))
	for k, v := range input {
		if k != param {
			out[k] = v
		}
	}
	return strings.Replace(baseURL, placeholder, value, 1), out, nil
}
