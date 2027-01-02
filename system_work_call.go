package main

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
)

// Fetch content only on explicit expansion, under the same authorization as
// the agent's telemetry. A trace can cover more than one assignment.
func (s *Server) handleWorkCall(w http.ResponseWriter, r *http.Request, pid, id, span string) {
	item, err := s.store.work(pid, id)
	if err != nil || item.run != "" || item.OwnerID == 0 || span == "" || len(span) > 128 {
		http.NotFound(w, r)
		return
	}
	agent, ok := s.requireAgentAccess(w, r, item.OwnerID, ProjectViewer)
	if !ok {
		return
	}
	if agent.ProjectID != pid {
		http.NotFound(w, r)
		return
	}
	call, err := s.store.workCall(r.Context(), item, span)
	if err != nil {
		writeRouteError(w, err)
		return
	}
	if len(call) == 0 {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, call)
}

func (s *Store) workCall(ctx context.Context, item workRow, span string) (map[string]any, error) {
	rows, err := s.dbQueryContext(ctx, `SELECT t.type,t.data FROM telemetry t
 WHERE t.agent_id=? AND t.type IN ('tool.call','tool.result') AND t.time>=?
 AND CASE WHEN json_valid(t.data) THEN json_extract(t.data,'$.tool_span_id')=? AND EXISTS(
 SELECT 1 FROM system_interactions i WHERE i.project_id=? AND i.work_id=? AND i.trace_id=?
 AND i.recipient_id=t.agent_id AND i.recipient_thread=t.thread_id AND i.execution_id<>''
 AND (i.execution_id=json_extract(t.data,'$.execution_id') OR i.execution_id IN
 (SELECT value FROM json_each(t.data,'$.execution_ids')))) ELSE 0 END
 ORDER BY t.time LIMIT 2`, item.OwnerID, strings.Split(item.CreatedAt, ".")[0], span, item.project, item.ID, item.TraceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]any{}
	for rows.Next() {
		var ev TelemetryEvent
		var raw string
		if err := rows.Scan(&ev.Type, &raw); err != nil {
			return nil, err
		}
		ev.Data = json.RawMessage(raw)
		var data map[string]any
		if err := json.Unmarshal(publicTelemetryEvent(ev).Data, &data); err != nil {
			return nil, err
		}
		if ev.Type == "tool.call" {
			out["arguments"] = data["args"]
		} else {
			out["result"] = data["result"]
			if data["result_truncated"] == true {
				out["truncated"] = true
			}
		}
	}
	return out, rows.Err()
}
