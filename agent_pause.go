package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"time"
)

// Pause is a lasting, explicit state. The server stores whether an agent
// should be paused and keeps the running Core in that state.
//
// Core's own pause is a toggle held in memory: a restart forgets it, and any
// event that reaches a paused agent wakes it. The server therefore records
// the wanted state and re-applies it: at once when asked, and from a keeper
// loop for an agent that restarted or was woken by an event. An event that
// arrives while paused is still delivered and stays in the agent's inbox; the
// agent may start on it before the keeper pauses it again.

const agentPauseKeeperInterval = 5 * time.Second

func (s *Store) setAgentPaused(agentID int64, paused bool) error {
	value := 0
	if paused {
		value = 1
	}
	_, err := s.dbExec(`INSERT INTO agent_meta(agent_id, paused) VALUES(?,?)
		ON CONFLICT(agent_id) DO UPDATE SET paused=excluded.paused`, agentID, value)
	return err
}

func (s *Store) agentPaused(agentID int64) bool {
	var paused int
	_ = s.dbQueryRow(`SELECT paused FROM agent_meta WHERE agent_id=?`, agentID).Scan(&paused)
	return paused == 1
}

func (s *Store) pausedAgentIDs() ([]int64, error) {
	rows, err := s.dbQuery(`SELECT m.agent_id FROM agent_meta m JOIN agents a ON a.id=m.agent_id WHERE m.paused=1`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func (s *Server) coreRequest(ctx context.Context, agentID int64, method, path string) (*http.Response, error) {
	port := s.agents.GetPort(agentID)
	if port == 0 {
		return nil, fmt.Errorf("agent not running")
	}
	req, err := http.NewRequestWithContext(ctx, method, fmt.Sprintf("http://127.0.0.1:%d%s", port, path), nil)
	if err != nil {
		return nil, err
	}
	if key := s.agents.GetCoreAPIKey(agentID); key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	return (&http.Client{Timeout: 5 * time.Second}).Do(req)
}

// corePaused reads whether a running agent's Core is paused.
func (s *Server) corePaused(ctx context.Context, agentID int64) (bool, error) {
	resp, err := s.coreRequest(ctx, agentID, http.MethodGet, "/status")
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return false, fmt.Errorf("core status %d", resp.StatusCode)
	}
	var body struct {
		Paused bool `json:"paused"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&body); err != nil {
		return false, err
	}
	return body.Paused, nil
}

// applyAgentPause brings a running agent's Core to the wanted state. Core
// only toggles, so it is asked only when its state differs. A stopped agent
// needs nothing now: the keeper applies the state after it starts.
func (s *Server) applyAgentPause(ctx context.Context, agentID int64, want bool) error {
	if s.agents == nil || s.agents.GetPort(agentID) == 0 {
		return nil
	}
	for attempt := 0; attempt < 2; attempt++ {
		paused, err := s.corePaused(ctx, agentID)
		if err != nil {
			return err
		}
		if paused == want {
			return nil
		}
		resp, err := s.coreRequest(ctx, agentID, http.MethodPost, "/pause")
		if err != nil {
			return err
		}
		io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return fmt.Errorf("core pause %d", resp.StatusCode)
		}
	}
	paused, err := s.corePaused(ctx, agentID)
	if err != nil {
		return err
	}
	if paused != want {
		return fmt.Errorf("agent did not reach the requested pause state")
	}
	return nil
}

// setAgentPause records the wanted state and applies it.
func (s *Server) setAgentPause(ctx context.Context, agentID int64, want bool) error {
	if err := s.store.setAgentPaused(agentID, want); err != nil {
		return err
	}
	return s.applyAgentPause(ctx, agentID, want)
}

// handleAgentPause serves POST /agents/:id/pause and /agents/:id/resume.
//
// /resume always resumes. /pause pauses when the body says {"paused":true},
// resumes on {"paused":false}, and with no body flips the stored state, which
// is what the dashboard's pause button has always sent.
func (s *Server) handleAgentPause(w http.ResponseWriter, r *http.Request, agentID int64, resume bool) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	agent, err := s.store.GetAgentByIDContext(r.Context(), agentID)
	if err != nil {
		http.Error(w, "instance not found", http.StatusNotFound)
		return
	}
	want := !s.store.agentPaused(agent.ID)
	if resume {
		want = false
	} else {
		var body struct {
			Paused *bool `json:"paused"`
		}
		data, _ := io.ReadAll(io.LimitReader(r.Body, 1<<16))
		if len(strings.TrimSpace(string(data))) > 0 {
			if err := json.Unmarshal(data, &body); err != nil {
				http.Error(w, "invalid JSON", http.StatusBadRequest)
				return
			}
		}
		if body.Paused != nil {
			want = *body.Paused
		}
	}
	if err := s.setAgentPause(r.Context(), agent.ID, want); err != nil {
		// The state is stored; the keeper keeps trying to apply it.
		log.Printf("[PAUSE] agent=%d paused=%v not applied yet: %v", agent.ID, want, err)
	}
	running := s.agents != nil && s.agents.GetPort(agent.ID) != 0
	status := "stopped"
	if running {
		status = "running"
	}
	writeJSON(w, map[string]any{"id": agent.ID, "name": agent.Name, "status": status, "paused": want})
}

// keepAgentsPaused re-applies the pause to every agent that should be paused
// and is running un-paused: one that restarted, or that an event woke.
func (s *Server) keepAgentsPaused(ctx context.Context) {
	ids, err := s.store.pausedAgentIDs()
	if err != nil {
		return
	}
	for _, id := range ids {
		if err := s.applyAgentPause(ctx, id, true); err != nil && ctx.Err() == nil {
			log.Printf("[PAUSE] keep agent=%d paused: %v", id, err)
		}
	}
}

func (s *Server) startAgentPauseKeeper() {
	ticker := time.NewTicker(agentPauseKeeperInterval)
	defer ticker.Stop()
	for range ticker.C {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		s.keepAgentsPaused(ctx)
		cancel()
	}
}
