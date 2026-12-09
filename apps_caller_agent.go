package main

import (
	"net/http"
	"strconv"
	"strings"
)

const callerAgentHeader = "X-Apteva-Caller-Agent"

// requireSignedCallerAgent guards the network entry to the app proxy. An agent
// identity is accepted there only from the server-signed app URL handed to
// that agent's Core; the header alone proves nothing, because every holder of
// an app credential can send it.
//
// A request that names an agent without a valid signature is refused, not
// forwarded without the header: apps treat a call with no agent as an
// operator call, so dropping the header would widen the caller's access.
// Requests the server builds itself call handleAppProxy directly and do not
// pass through here.
func (s *Server) requireSignedCallerAgent(w http.ResponseWriter, r *http.Request) bool {
	if strings.TrimSpace(r.Header.Get(callerAgentHeader)) == "" {
		r.Header.Del(callerAgentHeader)
		return true
	}
	if r.URL.Query().Get("file_auth") != "" {
		if agentID, err := s.fileReferenceAgent(r); err == nil {
			r.Header.Set(callerAgentHeader, strconv.FormatInt(agentID, 10))
			return true
		}
	}
	http.Error(w, "caller agent identity requires a server-signed app URL", http.StatusForbidden)
	return false
}
