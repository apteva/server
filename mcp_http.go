package main

import (
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"

	sdk "github.com/apteva/app-sdk"
)

// handleMCPEndpoint serves Streamable HTTP MCP transport for integration connections.
// Endpoint: POST/GET /mcp/:id
//
// :id is an mcp_servers.id (the row holds both the allowed_tools filter and
// connection_id pointer). Truly missing rows retain a legacy connection-id
// fallback for already-persisted agent configs. Lookup errors and existing
// non-connection rows never fall through: reinterpreting the same integer as
// a connection id can expose an unrelated integration.
//
// /mcp/connection/:id is the explicit, unambiguous internal legacy route.
//
// POST: JSON-RPC request → JSON-RPC response (or SSE stream for streaming)
// GET: SSE stream for server-initiated messages (notifications)
//
// Per MCP spec 2025-03-26: single endpoint, POST for requests, optional SSE.
func (s *Server) handleMCPEndpoint(w http.ResponseWriter, r *http.Request) {
	// MCP endpoints carry stored integration credentials and are only for
	// cores on this host. IDs are identifiers, never credentials.
	if !requestFromLoopback(r) || !s.authorizedInternalMCPRequest(r) {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}

	// Parse either the canonical MCP-row route or the explicit internal
	// connection route. Both remain loopback-only.
	idStr := strings.TrimPrefix(r.URL.Path, "/mcp/")
	explicitConnection := strings.HasPrefix(idStr, "connection/")
	if explicitConnection {
		idStr = strings.TrimPrefix(idStr, "connection/")
	}
	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil {
		http.Error(w, "invalid id", http.StatusBadRequest)
		return
	}

	// Resolve to a connection + allowed_tools by trying mcp_servers.id
	// first, then falling back to connection_id (legacy URL format).
	var connectionID int64
	var allowedTools []string
	var mcpRowName string

	if explicitConnection {
		connectionID = id
		srv, lookupErr := s.store.FindCanonicalMCPServerByConnection(connectionID)
		if lookupErr != nil {
			log.Printf("[MCP-ROUTE] resolve connection=%d: %v", connectionID, lookupErr)
			http.Error(w, "failed to resolve MCP connection", http.StatusInternalServerError)
			return
		}
		if srv != nil {
			allowedTools = srv.AllowedTools
			mcpRowName = srv.Name
		}
	} else {
		srv, lookupErr := s.store.GetMCPServerByIDUnscoped(id)
		if lookupErr != nil {
			log.Printf("[MCP-ROUTE] resolve mcp_server=%d: %v", id, lookupErr)
			http.Error(w, "failed to resolve MCP server", http.StatusInternalServerError)
			return
		}
		if srv != nil {
			if srv.ConnectionID <= 0 || srv.Source != "local" {
				http.Error(w, "MCP server is not a local integration route", http.StatusNotFound)
				return
			}
			connectionID = srv.ConnectionID
			allowedTools = srv.AllowedTools
			mcpRowName = srv.Name
		} else {
			// Legacy: id is a connection_id. Use the canonical mcp_servers
			// row over that connection for the allowed_tools filter. This branch
			// is entered only for sql.ErrNoRows, never for a failed row lookup.
			connectionID = id
			legacy, legacyErr := s.store.FindCanonicalMCPServerByConnection(connectionID)
			if legacyErr != nil {
				log.Printf("[MCP-ROUTE] resolve legacy connection=%d: %v", connectionID, legacyErr)
				http.Error(w, "failed to resolve MCP connection", http.StatusInternalServerError)
				return
			}
			if legacy != nil {
				allowedTools = legacy.AllowedTools
				mcpRowName = legacy.Name
			}
		}
	}

	// Load connection (no user auth check — MCP clients don't have session cookies).
	// We also fetch user_id so master-credential lookups stay scoped to
	// the owning user when this connection is a child of a suite master.
	var appSlug, encCreds string
	var connUserID int64
	var connProjectID string
	err = s.store.dbQueryRowContext(r.Context(),
		"SELECT app_slug, encrypted_credentials, user_id, COALESCE(project_id, '') FROM connections WHERE id = ?", connectionID,
	).Scan(&appSlug, &encCreds, &connUserID, &connProjectID)
	if err != nil {
		http.Error(w, "connection not found", http.StatusNotFound)
		return
	}

	// Decrypt credentials
	plain, err := Decrypt(s.secret, encCreds)
	if err != nil {
		http.Error(w, "decryption failed", http.StatusInternalServerError)
		return
	}
	var credentials map[string]string
	json.Unmarshal([]byte(plain), &credentials)

	// Load app from catalog
	app := s.catalog.Get(appSlug)
	if app == nil {
		http.Error(w, "app not found", http.StatusNotFound)
		return
	}

	switch r.Method {
	case http.MethodPost:
		conn := &Connection{ID: connectionID, UserID: connUserID, AppSlug: appSlug, ProjectID: connProjectID}
		s.handleMCPPost(w, r, app, conn, credentials, connUserID, allowedTools, mcpRowName)
	case http.MethodGet:
		// GET = SSE stream for server notifications (not needed for simple request-response)
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Connection", "keep-alive")
		flusher, ok := w.(http.Flusher)
		if ok {
			flusher.Flush()
		}
		// Keep connection open until client disconnects
		<-r.Context().Done()
	default:
		http.Error(w, "POST or GET only", http.StatusMethodNotAllowed)
	}
}

func (s *Server) handleMCPPost(w http.ResponseWriter, r *http.Request, app *AppTemplate, conn *Connection, credentials map[string]string, connUserID int64, allowedTools []string, mcpRowName string) {
	connectionID := int64(0)
	if conn != nil {
		connectionID = conn.ID
	}
	// Fast membership lookup for the tool filter. nil map = no filter.
	// Stored names may arrive in any of three forms depending on which
	// UI wrote them:
	//   - bare ("create_template")
	//   - app-slug-prefixed ("omnikit-messaging_create_template") — used by
	//     older pickers that always prefixed with app slug
	//   - mcp-row-name-prefixed ("socialcast-messaging_create_template") —
	//     used by handleMCPServerTools since the MCP row slug can now
	//     diverge from the app slug
	// Expand each stored entry into every recognised form and drop each
	// form into the set. This lets allowedSet[bareName] succeed in the
	// tools/list loop regardless of how the user's allowed_tools were
	// written.
	var allowedSet map[string]bool
	if len(allowedTools) > 0 {
		allowedSet = make(map[string]bool, len(allowedTools)*4)
		stripPrefixes := []string{app.Slug + "_"}
		canonicalName := s.store.CanonicalMCPNameForConnection(connectionID)
		if canonicalName != "" && canonicalName != app.Slug && canonicalName != mcpRowName {
			stripPrefixes = append(stripPrefixes, canonicalName+"_")
		}
		if mcpRowName != "" && mcpRowName != app.Slug {
			stripPrefixes = append(stripPrefixes, mcpRowName+"_")
		}
		for _, name := range allowedTools {
			bare := name
			for _, p := range stripPrefixes {
				bare = strings.TrimPrefix(bare, p)
			}
			allowedSet[bare] = true
			allowedSet[app.Slug+"_"+bare] = true
			if mcpRowName != "" {
				allowedSet[mcpRowName+"_"+bare] = true
			}
			// Also keep the original stored form for good measure.
			allowedSet[name] = true
		}
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 1024*1024))
	if err != nil {
		http.Error(w, "read error", http.StatusBadRequest)
		return
	}

	var req struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      any             `json:"id"`
		Method  string          `json:"method"`
		Params  json.RawMessage `json:"params,omitempty"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		http.Error(w, "invalid JSON-RPC", http.StatusBadRequest)
		return
	}

	// Notifications (no ID) — acknowledge with 202
	if req.ID == nil {
		w.WriteHeader(http.StatusAccepted)
		return
	}

	var result any
	var rpcErr *jsonRPCError

	switch req.Method {
	case "initialize":
		result = map[string]any{
			"protocolVersion": "2025-03-26",
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]string{"name": app.Slug + "-mcp", "version": "1.0.0"},
		}
		// Set session ID header per spec
		sessionID := generateID()
		w.Header().Set("Mcp-Session-Id", sessionID)

	case "tools/list":
		tools := []map[string]any{}
		// Intersect the connection catalog with the calling agent's policy.
		// Never turn an unreadable policy into an unfiltered discovery response.
		var visible func(string) bool
		if conn != nil && r.URL.Query().Get("file_auth") != "" {
			visible, err = s.connectionVisibility(r, app, conn)
			if err != nil {
				rpcErr = &jsonRPCError{Code: -32603, Message: "connection permissions unavailable"}
				break
			}
		}
		for _, t := range app.Tools {
			if visible != nil && !visible(t.Name) {
				continue
			}
			// Apply allowed_tools filter. When the MCP server row has a
			// populated allowed_tools list, any tool not in the set is
			// hidden from the client entirely — it can't see it, can't
			// call it. Accepting both bare and slug-prefixed forms in
			// allowedSet above lets callers that stored prefixed names
			// (mcp_registry list output) and bare ones (native schema)
			// both work.
			if allowedSet != nil && !allowedSet[t.Name] {
				continue
			}
			schema := integrationMCPInputSchema(&t)
			tools = append(tools, map[string]any{
				"name":        t.Name,
				"description": fmt.Sprintf("[%s] %s", app.Name, t.Description),
				"inputSchema": schema,
			})
		}
		result = map[string]any{"tools": tools}

	case "tools/call":
		var params struct {
			Name      string         `json:"name"`
			Arguments map[string]any `json:"arguments"`
		}
		json.Unmarshal(req.Params, &params)

		// Enforce the allowed_tools filter at call time too — don't rely on
		// the client having hidden the tool in its UI. Reject with a clear
		// JSON-RPC error so the caller sees why.
		if allowedSet != nil && !allowedSet[params.Name] {
			rpcErr = &jsonRPCError{
				Code:    -32601,
				Message: fmt.Sprintf("tool %q is not enabled on this connection (filtered by allowed_tools)", params.Name),
			}
			break
		}

		// Find tool by name
		var tool *AppToolDef
		for i, t := range app.Tools {
			if app.Slug+"_"+t.Name == params.Name || t.Name == params.Name {
				tool = &app.Tools[i]
				break
			}
		}
		if tool == nil {
			rpcErr = &jsonRPCError{Code: -32602, Message: fmt.Sprintf("unknown tool %q", params.Name)}
		} else if err := s.gateConnection(r, app, conn, tool.Name, params.Arguments); err != nil {
			result = map[string]any{"isError": true, "content": []map[string]any{{"type": "text", "text": err.Error()}}}
		} else {
			usageCtx := integrationUsageContext(r.Context(), params.Arguments)
			// Resolve master/child indirection + project binding
			// before dispatching. Passes user_id so master lookups are
			// tenant-scoped.
			ctx, err := s.resolveConnectionContext(connUserID, app, credentials, params.Arguments)
			if err != nil {
				s.recordIntegrationUsage(integrationUsageFromResult(usageCtx, conn, 0, "mcp-http", tool.Name, params.Arguments, nil, err))
				rpcErr = &jsonRPCError{Code: -32603, Message: fmt.Sprintf("resolve context: %v", err)}
				break
			}
			persistTargetID := connectionID
			if ctx.MasterConnID != 0 {
				persistTargetID = ctx.MasterConnID
			}
			// Environment routing: an in-environment agent tags its connection MCP URL
			// with ?environment_id or legacy ?environment_id; sidecars send
			// X-Apteva-Environment-Id. Either makes the executor mock
			// the call instead of hitting the real API. Empty in production.
			environmentID := r.URL.Query().Get("environment_id")
			if environmentID == "" {
				environmentID = r.URL.Query().Get("environment_id")
			}
			if environmentID == "" {
				environmentID = r.Header.Get("X-Apteva-Environment-Id")
			}
			if environmentID == "" {
				environmentID = r.Header.Get("X-Apteva-Environment-Id")
			}
			if containsFileReference(ctx.Input) {
				// Core supplies the thread from runtime context, never a model
				// argument. Older Core versions fail closed for shared blobs.
				caller, fileErr := s.fileReferenceCaller(r, r.Header.Get(sdk.HeaderFileReferenceThread))
				if fileErr == nil {
					_, project, _, scopeErr := s.blobScope(caller)
					if scopeErr != nil || (conn != nil && conn.ProjectID != "" && conn.ProjectID != project) {
						fileErr = fileProblem(403, "file_inaccessible", "connection project does not match trusted thread")
					}
				}
				if fileErr == nil {
					var releaseFiles func()
					ctx.Input, releaseFiles, fileErr = s.resolveFileArguments(r.Context(), ctx.Input, integrationFileSchema(tool), caller)
					defer releaseFiles()
				}
				if fileErr != nil {
					detail, _ := json.Marshal(fileProblemFromError(fileErr))
					result = map[string]any{"isError": true, "content": []map[string]any{{"type": "text", "text": string(detail)}}}
					break
				}
			}
			if environmentID == "" {
				err = s.prepareIntegrationExternalFetch(ctx.App, tool, ctx.Credentials, ctx.Input)
			}
			var execResult *ExecuteResult
			if err == nil {
				finishActivity := s.integrationActivity(r, conn, 0, tool.Name, environmentID)
				execResult, err = s.executeConnectionToolWithRefreshContext(usageCtx, persistTargetID, ctx.App, tool, ctx.Credentials, ctx.Input, environmentID)
				finishActivity(err == nil && execResult != nil && execResult.Success)
			}
			if err == nil && execResult != nil && execResult.Success {
				if caller, callerErr := s.blobCallerFromRequest(r); callerErr == nil {
					execResult.Data, err = s.storeToolBlobValue(r.Context(), execResult.Data, caller)
				}
			}
			s.recordIntegrationUsage(integrationUsageFromResult(usageCtx, conn, 0, "mcp-http", tool.Name, params.Arguments, execResult, err))
			if err != nil {
				result = map[string]any{
					"content": []map[string]any{{"type": "text", "text": fmt.Sprintf("error: %v", err)}},
					"isError": true,
				}
			} else {
				text, _ := json.Marshal(execResult.Data)
				result = map[string]any{
					"content": []map[string]any{{"type": "text", "text": string(text)}},
					"isError": !execResult.Success,
				}
			}
		}

	default:
		rpcErr = &jsonRPCError{Code: -32601, Message: "method not found"}
	}

	// Send JSON-RPC response
	w.Header().Set("Content-Type", "application/json")
	resp := map[string]any{"jsonrpc": "2.0", "id": req.ID}
	if rpcErr != nil {
		resp["error"] = rpcErr
	} else {
		resp["result"] = result
	}
	json.NewEncoder(w).Encode(resp)
}
