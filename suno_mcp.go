package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"
)

const sunoEndpoint = "https://api.suno.com/mcp"

// Only the connection-backed sidecar route may synthesize these definitions.
// No user-supplied transport, URL, credentials, or arbitrary RPC methods.
func sunoMusicTool(name string) bool {
	switch name {
	case "generate_music", "generate_song", "generate_songs", "create_music", "create_song", "create_songs", "make_music", "make_song", "generate", "generate_clips",
		"get_song", "get_songs", "get_clip", "get_clips", "get_song_status", "get_generation", "get_generation_status", "get_task", "get_task_status", "check_status", "get_status", "get_music", "get_job", "get_job_status":
		return true
	}
	return false
}

func sunoCallbackTool(app *AppTemplate, name string) *AppToolDef {
	if app == nil || app.Slug != "suno" || app.Kind != "remote_mcp" || app.MCP == nil || app.MCP.URL != sunoEndpoint {
		return nil
	}
	if name != "music_list_tools" && !sunoMusicTool(name) {
		return nil
	}
	return &AppToolDef{Name: name, Method: "POST", Path: "/mcp"}
}

func executeSunoMusic(ctx context.Context, app *AppTemplate, tool *AppToolDef, cred map[string]string, input map[string]any) (*ExecuteResult, error) {
	if sunoCallbackTool(app, tool.Name) == nil {
		return nil, errors.New("unsupported Suno action")
	}
	_, auth, err := resolveRemoteMcpAuthHeader(app, normalizeCredentials(cred))
	if err != nil {
		return nil, errors.New("connect Suno with OAuth")
	}
	return sunoMusicRPC(ctx, remoteMCPHTTPClient(ctx, 90*time.Second), auth, tool.Name, input)
}

// Keep signed media and provider responses out of transport logs. Never retry
// a tools/call after an ambiguous failure, since generation consumes credits.
func sunoMusicRPC(ctx context.Context, client *http.Client, auth, tool string, args map[string]any) (*ExecuteResult, error) {
	session, version := "", "2025-03-26"
	rpc := func(id int, method string, params any) (json.RawMessage, error) {
		call := map[string]any{"jsonrpc": "2.0", "method": method, "params": params}
		if id != 0 {
			call["id"] = id
		}
		b, err := json.Marshal(call)
		if err != nil {
			return nil, err
		}
		req, err := http.NewRequestWithContext(ctx, "POST", sunoEndpoint, bytes.NewReader(b))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", auth)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		if session != "" {
			req.Header.Set("Mcp-Session-Id", session)
		}
		if method != "initialize" {
			req.Header.Set("MCP-Protocol-Version", version)
		}
		resp, err := client.Do(req)
		if err != nil {
			return nil, errors.New("Suno MCP transport failed")
		}
		defer resp.Body.Close()
		if resp.StatusCode/100 != 2 {
			return nil, fmt.Errorf("Suno MCP HTTP %d", resp.StatusCode)
		}
		if id == 0 {
			return nil, nil
		}
		if sid := resp.Header.Get("Mcp-Session-Id"); sid != "" {
			session = sid
		}
		body, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
		if err != nil {
			return nil, err
		}
		raw, err := decodeMCPResponseBody(resp.Header.Get("Content-Type"), body)
		var reply struct {
			ID     int
			Result json.RawMessage
			Error  *json.RawMessage
		}
		if err != nil || json.Unmarshal(raw, &reply) != nil || reply.ID != id || reply.Error != nil || len(reply.Result) == 0 {
			return nil, errors.New("invalid Suno MCP response")
		}
		return reply.Result, nil
	}
	init, err := rpc(1, "initialize", map[string]any{"protocolVersion": version, "capabilities": map[string]any{}, "clientInfo": map[string]string{"name": "apteva", "version": "1"}})
	if err != nil {
		return nil, err
	}
	var hello struct{ ProtocolVersion string }
	if json.Unmarshal(init, &hello) != nil || hello.ProtocolVersion == "" {
		return nil, errors.New("Suno MCP initialization failed")
	}
	version = hello.ProtocolVersion
	if _, err = rpc(0, "notifications/initialized", map[string]any{}); err != nil {
		return nil, err
	}
	listed, err := rpc(2, "tools/list", map[string]any{})
	if err != nil {
		return nil, err
	}
	var list struct{ Tools []mcpToolDef }
	if json.Unmarshal(listed, &list) != nil {
		return nil, errors.New("invalid Suno tool descriptors")
	}
	available := []mcpToolDef{}
	for _, d := range list.Tools {
		if !sunoMusicTool(d.Name) {
			continue
		}
		available = append(available, d)
		if tool == d.Name {
			raw, err := rpc(3, "tools/call", map[string]any{"name": tool, "arguments": args})
			if err != nil {
				return nil, err
			}
			var reply struct{ IsError bool }
			if json.Unmarshal(raw, &reply) != nil || reply.IsError {
				return nil, errors.New("Suno rejected music request")
			}
			return &ExecuteResult{Success: true, Status: 200, Data: raw}, nil
		}
	}
	if tool == "music_list_tools" {
		return &ExecuteResult{Success: true, Status: 200, Data: map[string]any{"tools": available}}, nil
	}
	return nil, errors.New("Suno action unavailable on this connection")
}
