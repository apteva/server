package main

// What a private installation needs to run a hosted product, each as an
// explicit exception a platform administrator sets per installation:
//
//   - API keys that may call it. An outside operator (a billing worker, a
//     hosted product's control plane) holds an API key, not an app install.
//   - Ordinary installations it may call. A hosted backend uses shared apps:
//     billing, storage, domains. The call is one-way; the target gets no
//     access back.
//   - A platform administrator's dashboard session, so someone can open its
//     panel and configure it.
//
// Nothing here makes it findable: it is still absent from app lists, name
// lookups, agents and the Helper, and every caller must name it by id.

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
)

// privateAccess is a private installation's three allow lists.
type privateAccess struct {
	Private    bool
	Callers    []int64 // installs that may call it
	CallerKeys []int64 // API keys that may call it
	Targets    []int64 // ordinary installs it may call, set by hand
}

func (s *Server) privateInstallAccess(id int64) (privateAccess, error) {
	var a privateAccess
	var callers, keys, targets string
	err := s.store.dbQueryRow(`SELECT private,COALESCE(private_callers_json,'[]'),COALESCE(private_caller_keys_json,'[]'),COALESCE(private_targets_json,'[]')
		FROM app_installs WHERE id=?`, id).Scan(&a.Private, &callers, &keys, &targets)
	if err != nil {
		return a, err
	}
	if !a.Private {
		return a, nil
	}
	// An unreadable list is refused, never read as empty-and-therefore-open
	// or as full.
	for _, list := range []struct {
		raw  string
		into *[]int64
	}{{callers, &a.Callers}, {keys, &a.CallerKeys}, {targets, &a.Targets}} {
		if json.Unmarshal([]byte(list.raw), list.into) != nil {
			return a, errors.New("private installation access lists unreadable")
		}
	}
	return a, nil
}

// requestCredential says what authenticated a request, as authMiddleware
// recorded it: "api_key" with the key's id for an ordinary API key,
// "session" for a dashboard session, "" for anything else (an app token, a
// delegated user key, an agent's core key, or a request that was never
// authenticated).
func requestCredential(r *http.Request) (kind string, keyID int64) {
	ra := requestAuditFrom(r)
	if ra == nil {
		return "", 0
	}
	ra.mu.Lock()
	principal, credential := ra.principalType, ra.credentialID
	ra.mu.Unlock()
	if principal != "user" {
		return "", 0
	}
	if rest, ok := strings.CutPrefix(credential, "api_key:"); ok {
		if id, err := strconv.ParseInt(rest, 10, 64); err == nil && id > 0 {
			return "api_key", id
		}
		return "", 0
	}
	if strings.HasPrefix(credential, "session:") {
		return "session", 0
	}
	return "", 0
}

// privateInstallAdmits reports whether a request that is neither the
// installation's own credential nor for a public route may pass the app
// proxy: a listed API key, or a platform administrator's dashboard session.
func (s *Server) privateInstallAdmits(r *http.Request, installID int64) bool {
	if requestFromAgentGateway(r) {
		return false
	}
	switch kind, keyID := requestCredential(r); kind {
	case "api_key":
		// A read-only key cannot call tools; it is never a caller.
		if isReadOnlyAPIKey(r) {
			return false
		}
		access, err := s.privateInstallAccess(installID)
		if err != nil || !access.Private {
			return false
		}
		for _, id := range access.CallerKeys {
			if id == keyID {
				return true
			}
		}
	case "session":
		return s.isAdmin(getUserID(r))
	}
	return false
}

// privateTargetAllowed reports whether a private installation may call an
// ordinary one: an administrator listed it, or bound it to one of the
// installation's app roles. Bindings of a private installation are changed
// only by a platform administrator, so a binding is consent too.
func (s *Server) privateTargetAllowed(callerID, targetID int64) bool {
	access, err := s.privateInstallAccess(callerID)
	if err != nil || !access.Private {
		return false
	}
	for _, id := range access.Targets {
		if id == targetID {
			return true
		}
	}
	caller, err := s.appMetadata(callerID)
	if err != nil {
		return false
	}
	target, err := s.appMetadata(targetID)
	if err != nil {
		return false
	}
	return appBindingAllowsInstallation(caller, target.name, targetID)
}

// privateInstallAdminOnly guards the install-level routes
// (/api/apps/installs/<id>/…): for a private installation they need a
// platform administrator. It writes the refusal and returns false.
func (s *Server) privateInstallAdminOnly(w http.ResponseWriter, r *http.Request, installID int64) bool {
	if !s.isPrivateInstall(installID) {
		return true
	}
	_, ok := s.requirePlatformAdmin(w, r)
	return ok
}

type privateInstallKey struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
	// Prefix is the start of the key as Settings shows it: enough to tell
	// keys apart, useless as a credential.
	Prefix string `json:"prefix,omitempty"`
	// State is "active", or why the key no longer works: "revoked",
	// "expired", "removed".
	State string `json:"state"`
}

type privateInstallTarget struct {
	InstallID int64  `json:"install_id"`
	App       string `json:"app"`
	Name      string `json:"installation_name"`
	ProjectID string `json:"project_id"`
	// Source is "manual" for an entry an administrator listed and "binding"
	// for an installation bound to one of this installation's app roles.
	Source string `json:"source"`
}

// validatePrivateCallerKeys checks that each id names a usable ordinary
// read-write API key.
func (s *Server) validatePrivateCallerKeys(requested []int64) ([]int64, error) {
	keys := []int64{}
	seen := map[int64]bool{}
	for _, id := range requested {
		if id <= 0 {
			return nil, fmt.Errorf("invalid API key %d", id)
		}
		if seen[id] {
			continue
		}
		seen[id] = true
		var kind, access string
		var usable bool
		err := s.store.dbQueryRow(`SELECT COALESCE(kind,'private'),COALESCE(access,'read_write'),
			revoked_at IS NULL AND (expires_at IS NULL OR datetime(expires_at) > CURRENT_TIMESTAMP)
			FROM api_keys WHERE id=?`, id).Scan(&kind, &access, &usable)
		if err != nil {
			return nil, fmt.Errorf("API key %d not found", id)
		}
		if kind != "private" {
			return nil, fmt.Errorf("API key %d is a delegated key and cannot call a private installation", id)
		}
		if access != APIKeyReadWrite {
			return nil, fmt.Errorf("API key %d is read-only and cannot call a private installation", id)
		}
		if !usable {
			return nil, fmt.Errorf("API key %d is revoked or expired", id)
		}
		keys = append(keys, id)
	}
	return keys, nil
}

// validatePrivateTargets checks that each id names an ordinary installation
// the private one could reach: in its project, or global.
func (s *Server) validatePrivateTargets(id int64, projectID string, requested []int64) ([]int64, error) {
	targets := []int64{}
	seen := map[int64]bool{}
	for _, target := range requested {
		if target <= 0 || target == id {
			return nil, fmt.Errorf("invalid target installation %d", target)
		}
		if seen[target] {
			continue
		}
		seen[target] = true
		var private bool
		var targetProject string
		if s.store.dbQueryRow(`SELECT private,COALESCE(project_id,'') FROM app_installs WHERE id=? AND owner_install_id=0`, target).Scan(&private, &targetProject) != nil {
			return nil, fmt.Errorf("target installation %d not found", target)
		}
		if private {
			return nil, fmt.Errorf("target installation %d is private; add this installation to its callers instead", target)
		}
		if targetProject != "" && targetProject != projectID {
			return nil, fmt.Errorf("target installation %d is in another project", target)
		}
		targets = append(targets, target)
	}
	return targets, nil
}
