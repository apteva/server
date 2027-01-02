package main

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	spec "github.com/apteva/app-sdk/agentsystem"
)

// frozenMemory is read once per batch, so a baseline and a candidate remember
// exactly the same things. The live journal is only ever read.
type frozenMemory struct {
	mode   string
	agents map[string][]memoryLine
}
type memoryLine struct {
	raw   json.RawMessage
	skill bool
}

const maxFrozenMemory = 64 << 20

func simulationMemoryMode(mode string) (string, error) {
	switch mode {
	case "", spec.MemoryNone:
		return spec.MemoryNone, nil
	case spec.MemoryCopy:
		return mode, nil
	}
	return "", invalidRoute("memory must be none or copy")
}

// freezeMemory keeps operator-assigned skills in every mode. App skills are
// loaded from the current catalog instead, for the apps each version binds.
func (s *Server) freezeMemory(pid, mode string) (*frozenMemory, error) {
	mode, err := simulationMemoryMode(mode)
	if err != nil {
		return nil, err
	}
	out := &frozenMemory{mode: mode, agents: map[string][]memoryLine{}}
	if s.agents == nil {
		return out, nil
	}
	st, err := s.store.routingState(pid)
	if err != nil {
		return nil, err
	}
	total := 0
	for alias, row := range st.Rows {
		lines, err := activeMemory(filepath.Join(s.agents.instanceDir(row.ID), "memory.jsonl"))
		if err != nil {
			return nil, fmt.Errorf("read memory of %s: %w", alias, err)
		}
		for _, line := range lines {
			if !line.skill && mode != spec.MemoryCopy {
				continue
			}
			if total += len(line.raw); total > maxFrozenMemory {
				return nil, invalidRoute("the agents' memory is too large to copy. Test without memory")
			}
			out.agents[alias] = append(out.agents[alias], line)
		}
	}
	return out, nil
}

// activeMemory skips replaced and deleted records and all app-owned skills.
func activeMemory(path string) ([]memoryLine, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	type entry struct {
		journalRecord
		raw json.RawMessage
	}
	var all []entry
	gone := map[string]bool{}
	scanner := bufio.NewScanner(bytes.NewReader(data))
	scanner.Buffer(make([]byte, 64<<10), 32<<20)
	for scanner.Scan() {
		var rec journalRecord
		// Core also skips a torn last line written during this read.
		if json.Unmarshal(scanner.Bytes(), &rec) != nil || rec.ID == "" {
			continue
		}
		if rec.Tombstone {
			gone[rec.IDTarget] = true
			continue
		}
		if rec.Supersedes != "" {
			gone[rec.Supersedes] = true
		}
		all = append(all, entry{rec, bytes.Clone(scanner.Bytes())})
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	var out []memoryLine
	for _, rec := range all {
		if gone[rec.ID] {
			continue
		}
		skill := slices.Contains(rec.Tags, SkillTag)
		if skill && extractTag(rec.Tags, SkillSourceTagPrefix) == "app" {
			continue
		}
		out = append(out, memoryLine{rec.raw, skill})
	}
	return out, nil
}

// seedMemory writes the temporary agent's journal before its Core starts.
func (r *simulationRun) seedMemory(agentID int64, alias string) error {
	if r.memory == nil {
		return nil
	}
	info := r.report.Memory
	var file bytes.Buffer
	for _, line := range r.memory.agents[alias] {
		file.Write(line.raw)
		file.WriteByte('\n')
		if line.skill {
			info.Skills++
		} else {
			info.Records++
		}
	}
	skills, err := r.appSkills(alias)
	if err != nil {
		return err
	}
	for _, sk := range skills {
		p := skillPushPayload(sk)
		line, err := json.Marshal(journalRecord{ID: p.ID, TS: time.Now().UTC(), Content: p.Content, Tags: p.Tags, Weight: p.Weight, Reason: p.Reason})
		if err != nil {
			return err
		}
		file.Write(append(line, '\n'))
		info.Skills++
	}
	info.Digest = r.memory.digest()
	if file.Len() == 0 {
		return nil
	}
	dir := r.s.agents.instanceDir(agentID)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "memory.jsonl"), file.Bytes(), 0600)
}
func (m *frozenMemory) digest() string {
	h := sha256.New()
	keys := make([]string, 0, len(m.agents))
	for alias := range m.agents {
		keys = append(keys, alias)
	}
	slices.Sort(keys)
	for _, alias := range keys {
		fmt.Fprintf(h, "%s\n", alias)
		for _, line := range m.agents[alias] {
			h.Write(line.raw)
		}
	}
	return fmt.Sprintf("%x", h.Sum(nil))[:16]
}
func (r *simulationRun) appSkills(alias string) ([]Skill, error) {
	bound := map[int64]bool{}
	for _, b := range systemAgentBindings(r.st.Doc, alias, r.st.Doc.Agents[alias]) {
		if b.Type != "app" {
			continue
		}
		if id, err := r.s.resolveSystemBinding(r.uid, r.pid, b); err == nil {
			bound[id] = true
		}
	}
	if len(bound) == 0 {
		return nil, nil
	}
	catalog, err := r.s.listProjectSkills(r.pid)
	if err != nil {
		return nil, fmt.Errorf("list app skills: %w", err)
	}
	return slices.DeleteFunc(catalog, func(sk Skill) bool {
		return sk.Source != "app" || sk.InstallID == nil || !bound[*sk.InstallID]
	}), nil
}

// simulatedMemorySettings keeps the agent's level but never starts the
// background learner: a test must not spend on, or change, what it remembers.
func (s *Server) simulatedMemorySettings(level string) *coreMemorySettings {
	if level = strings.TrimSpace(level); level == "" || s.agents == nil || !s.agents.memoryLevelCores.supports(CoreVersion) {
		return nil
	}
	off := false
	return &coreMemorySettings{Level: level, Write: &coreMemoryWrite{Learner: &off}}
}
