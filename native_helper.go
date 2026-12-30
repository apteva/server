package main

import (
	spec "github.com/apteva/app-sdk/agentsystem"
	"strconv"
	"strings"
)

// A personal Helper has a single Core identity. Its address is outside the
// portable agent namespace and is never exported in a project's definition.
const helperPrefix = "helper:"

func helperAddress(id int64) string { return helperPrefix + strconv.FormatInt(id, 10) }
func helperThread(pid, conversation string) string {
	return talkThread(systemDigest([]string{"helper", pid, conversation}))
}
func (s *Server) chatHelper(pid string, uid, id int64) (*Agent, error) {
	if uid <= 0 || id <= 0 || s.effectiveRoleOnProject(uid, pid).Rank() < ProjectEditor.Rank() {
		return nil, deniedRoute()
	}
	a, e := s.store.GetPlatformHelper(uid)
	if e != nil || a.ID != id || !platformHelperActivated(a) {
		return nil, deniedRoute()
	}
	a.ProjectID = pid
	return a, nil
}
func (st *systemState) addHelper(a *Agent) {
	if st.Doc.Agents == nil {
		st.Doc.Agents = map[string]spec.Agent{}
	}
	key := helperAddress(a.ID)
	st.Doc.Agents[key] = spec.Agent{Name: a.Name}
	st.Rows[key] = a
}

// Recovery reads the same trusted agent/thread pair recorded on delivery.
func (s *Server) restoreHelper(st *systemState, pid string, x interactionRow) {
	if x.SimulationID != "" {
		return
	}
	id, thread, addr := x.RecipientID, x.recipientThread, x.To
	if !strings.HasPrefix(addr, helperPrefix) {
		id, thread, addr = x.SenderID, x.senderThread, x.From
	}
	if addr != helperAddress(id) || thread != helperThread(pid, x.Conversation) {
		return
	}
	if a, e := s.chatHelper(pid, x.UserID, id); e == nil {
		st.addHelper(a)
	}
}
func helperChatTool(name string) bool {
	switch name {
	case "system_work_update", "system_reply", "system_request", "system_send", "system_read_file":
		return true
	}
	return false
}

const nativeHelperGuide = `
You are the operator's Apteva Helper in native Chat. This thread is private to the current project and conversation. Answer ordinary questions yourself. Never install an app for messaging. Reply to each receive using apteva-system_system_reply with its parent_id. When missing information, use apteva-system_system_request to @owner with the original parent_id and wait for the answer.
For a new agent use apteva-system_system_request to @owner with the original parent_id, key, a short message and data={"card":{"type":"proposal","title":"Review your agent","fields":[{"key":"name","label":"Agent name","type":"text","required":true,"value":"..."},{"key":"instructions","label":"Instructions","type":"textarea","required":true,"value":"..."}],"actions":[{"id":"create_agent","label":"Create and start agent"}]}}. For an explicit work item use title instead of name and create_work instead of create_agent. To revise a pending proposal set card.replaces to its ID. Wait for the owner's structured reply. A request receipt, dismissal, reopen or ordinary text never authorizes creation. Never respond to status notices. After confirmation call the specified MCP tool, then report its actual result. Never claim an agent is running when only a change proposal was saved.
`

// Helper messages are personal even in the project-wide activity views.
// Test the reserved address on the immutable envelope, including after the
// Helper is disabled. A missing viewer (app, export or agent) has no access.
const helperVisibility = ` AND ((coalesce(json_extract(envelope,'$.from'),'') NOT LIKE 'helper:%'
 AND coalesce(json_extract(envelope,'$.to'),'') NOT LIKE 'helper:%') OR json_extract(envelope,'$.user_id')=?)`

func helperViewer(ids []int64) int64 {
	if len(ids) == 1 {
		return ids[0]
	}
	return 0
}

// An app can supply a thread name. Only a native operator receive authorizes
// management tools for that thread, even if an app also binds a similar name.
func (s *Server) nativeHelperScope(agent *Agent, pid, thread string) error {
	if pid == "" || agent.Kind != "platform_helper" || !platformHelperActivated(agent) || s.effectiveRoleOnProject(agent.UserID, pid).Rank() < ProjectEditor.Rank() {
		return deniedRoute()
	}
	var conversation string
	err := s.store.dbQueryRow(`SELECT coalesce(json_extract(envelope,'$.conversation'),'') FROM system_interactions
 WHERE project_id=? AND action='receive' AND recipient_id=? AND recipient_thread=?
 AND json_extract(envelope,'$.user_id')=? AND json_extract(envelope,'$.to')=? ORDER BY seq DESC LIMIT 1`, pid, agent.ID, thread, agent.UserID, helperAddress(agent.ID)).Scan(&conversation)
	if err != nil || thread != helperThread(pid, conversation) {
		return deniedRoute()
	}
	return nil
}
