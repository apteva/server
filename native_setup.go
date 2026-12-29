package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"
)

// The native Helper can suggest a first agent. Only the operator can create
// it, through the ordinary agent endpoint after reviewing the draft.
type setupAdvice struct {
	Name         string `json:"name"`
	Instructions string `json:"instructions"`
	Answer       string `json:"answer"`
}

func parseSetupAdvice(text string) (setupAdvice, error) {
	text = strings.TrimSpace(text)
	text = strings.TrimSuffix(strings.TrimPrefix(strings.TrimPrefix(text, "```json"), "```"), "```")
	var v setupAdvice
	if err := json.Unmarshal([]byte(text), &v); err != nil || strings.TrimSpace(v.Name) == "" || len(v.Name) > 100 || strings.TrimSpace(v.Instructions) == "" || len(v.Instructions) > 8000 || len(v.Answer) > 4000 {
		return setupAdvice{}, errors.New("invalid agent draft")
	}
	return v, nil
}

func (s *Server) handleNativeSetupHelper(w http.ResponseWriter, r *http.Request, pid string) {
	if r.Method != "POST" {
		http.Error(w, "POST required", 405)
		return
	}
	uid, _, ok := s.requireProjectAccess(w, r, pid, ProjectEditor)
	if !ok {
		return
	}
	if s.internalCallerAgent(r) != 0 {
		http.Error(w, "operator required", 403)
		return
	}
	var in struct {
		Goal  string       `json:"goal"`
		Draft *setupAdvice `json:"draft,omitempty"`
	}
	if !decodeSystemBody(w, r, &in, 32<<10) {
		return
	}
	if strings.TrimSpace(in.Goal) == "" || len(in.Goal) > 4000 {
		http.Error(w, "Describe your goal in up to 4000 bytes.", 400)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
	defer cancel()
	var draft setupAdvice
	err := s.requestSetupAdvice(ctx, uid, pid, `You are Apteva Helper. Design one project agent for the user's goal or revise their previous draft. It has native chat, work, reminders and communication with authorized teammates. It has no apps or external connections. Never claim to have performed actions. Return only JSON with three strings "answer" (brief explanation), "name" (short agent name), "instructions" (practical agent instructions including when to ask the owner). Use the user's language.`, systemJSON(in), func(text string) error {
		var err error
		draft, err = parseSetupAdvice(text)
		return err
	})
	if err != nil {
		http.Error(w, "Helper could not prepare a draft. Check your model provider or start manually.", 502)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, draft)
}
