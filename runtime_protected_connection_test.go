package main

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
)

func protectConnection(t *testing.T, s *Server, id int64, management, export string) {
	t.Helper()
	if _, err := s.store.db.Exec(
		`UPDATE connections SET credential_management = ?, credential_export_policy = ? WHERE id = ?`,
		management, export, id); err != nil {
		t.Fatal(err)
	}
}

// A credential the platform holds for a locked-down instance must never be
// handed to an agent, whatever its catalog entry calls its provider. Until
// now the only thing keeping it out was the entry saying provider_key
// "managed"; an entry that names a real provider, so people can also use it
// with their own key, would have leaked the platform's key.
func TestProtectedConnectionNeverReachesAnAgent(t *testing.T) {
	for name, mark := range map[string][2]string{
		"platform-managed and never exported": {"platform", "never"},
		"platform-managed":                    {"platform", "bound_app"},
		"never exported":                      {"user", "never"},
	} {
		t.Run(name, func(t *testing.T) {
			s := runtimeTestServer(t)
			registerRuntimeApp(s, "anthropic-api", "anthropic", map[string]string{
				"ANTHROPIC_API_KEY": "{{credentials.api_key}}",
			})
			conn := addConnection(t, s, "anthropic-api", "Platform key", "", map[string]string{"api_key": "sk-platform-secret"})
			protectConnection(t, s, conn.ID, mark[0], mark[1])

			env, err := s.runtimeEnvFromConnections(1, nil)
			if err != nil {
				t.Fatal(err)
			}
			for key, value := range env {
				if value == "sk-platform-secret" {
					t.Fatalf("the protected key reached the agent environment as %s", key)
				}
			}
			pool, codex, claimed, _ := s.runtimePoolFromConnections(1, nil)
			if len(pool) != 0 || len(codex) != 0 || claimed["anthropic"] {
				t.Fatalf("the protected connection became a provider: pool=%v claimed=%v", pool, claimed)
			}
			if _, found := s.resolveRuntimeTokenConnection(1, conn.ID); found {
				t.Fatal("the protected connection answers runtime token requests")
			}

			// It is still listed, so an admin can select it in the access policy.
			req := httptest.NewRequest(http.MethodGet, "/runtime/connections", nil)
			req.Header.Set("X-User-ID", "1")
			rec := httptest.NewRecorder()
			s.handleListRuntimeConnections(rec, req)
			if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"id":`+strconv.FormatInt(conn.ID, 10)) {
				t.Fatalf("the protected connection is no longer listed: %d %s", rec.Code, rec.Body.String())
			}
		})
	}
}

// An ordinary connection next to a protected one keeps working, and takes
// the provider's place.
func TestOwnKeyWorksBesideAProtectedConnection(t *testing.T) {
	s := runtimeTestServer(t)
	registerRuntimeApp(s, "anthropic-api", "anthropic", map[string]string{
		"ANTHROPIC_API_KEY": "{{credentials.api_key}}",
	})
	platform := addConnection(t, s, "anthropic-api", "Platform key", "", map[string]string{"api_key": "sk-platform-secret"})
	protectConnection(t, s, platform.ID, "platform", "never")
	addConnection(t, s, "anthropic-api", "My key", "", map[string]string{"api_key": "sk-my-own"})

	env, err := s.runtimeEnvFromConnections(1, nil)
	if err != nil {
		t.Fatal(err)
	}
	if env["ANTHROPIC_API_KEY"] != "sk-my-own" {
		t.Fatalf("ANTHROPIC_API_KEY = %q, want the person's own key", env["ANTHROPIC_API_KEY"])
	}
	pool, _, claimed, _ := s.runtimePoolFromConnections(1, nil)
	if len(pool) != 1 || !claimed["anthropic"] {
		t.Fatalf("pool=%v claimed=%v", pool, claimed)
	}
}
