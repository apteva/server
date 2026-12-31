package main

import (
	"strings"

	spec "github.com/apteva/app-sdk/agentsystem"
)

// One opaque Core thread per assignment. A retry of the same handoff must
// address the same thread, but reopening or reassigning gets a fresh context.
const workPrefix = "system-work-"

func workThread(key string) string    { return workPrefix + systemDigest(key)[:32] }
func isWorkThread(thread string) bool { return strings.HasPrefix(thread, workPrefix) }

const workDirective = `[WORK ITEM]
This thread handles one assignment. Use its instructions, files and subsequent answers only.
Report meaningful milestones with system_work_update (progress), using counts only when known.
If missing information blocks the work, use system_request to @owner with the assignment as parent. End the turn and wait for the answer. Never finish the assignment just to ask a question.
When a tool requires approval, end the turn. Do not retry until approved. A decision or answer continues this assignment. On rejection, respect the decision and explain any limitation in the result.
For a timed follow-up use system_work_update (wait with until). For a pending question or approval the platform tracks the wait automatically.
Return the final result once using system_reply with the original assignment as parent. Never start a separate chat. Sleep with pace when idle.
[END WORK ITEM]`

// A trusted caller thread identifies a live assignment, even during initial
// delivery when Core may already be calling a tool before its receipt arrives.
func (s *Store) assignedWork(pid string, agent int64, thread string) (workRow, error) {
	w, err := scanWork(s.dbQueryRow("SELECT "+workColumns+" FROM system_work_items WHERE project_id=? AND worker_id=? AND worker_thread=? AND run_id='' AND "+workOpenStatus, pid, agent, thread))
	if err != nil {
		return workRow{}, deniedRoute()
	}
	return w, nil
}

func (s *Store) validateWorkCaller(agent int64, thread string) error {
	if !isWorkThread(thread) {
		return nil
	}
	var ok bool
	if err := s.dbQueryRow("SELECT EXISTS(SELECT 1 FROM system_work_items WHERE worker_id=? AND worker_thread=? AND run_id='' AND "+workOpenStatus+")", agent, thread).Scan(&ok); err != nil || !ok {
		return deniedRoute()
	}
	return nil
}

// A work thread cannot accept or update an unrelated assignment.
func (w workRow) allowsUpdate(in spec.WorkUpdate) bool {
	return in.ID == w.ID && in.Action != "accept" && in.Action != "create"
}
