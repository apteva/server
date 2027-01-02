package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"mime"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	sdk "github.com/apteva/app-sdk"
	spec "github.com/apteva/app-sdk/agentsystem"
)

// A file that goes with a message is a copy that belongs to the ledger. Access
// follows from the message alone: its sender and its recipient can read it, and
// so can people with access to the project. The copy lives as long as a message
// that carries it. Files that a chat or an app keeps are never touched.

const systemFileSchema = `
CREATE TABLE IF NOT EXISTS system_files(
 id TEXT PRIMARY KEY,
 project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
 filename TEXT NOT NULL,mime_type TEXT NOT NULL,size INTEGER NOT NULL,sha256 TEXT NOT NULL,
 data BLOB NOT NULL);
CREATE INDEX IF NOT EXISTS system_files_project ON system_files(project_id);
CREATE TABLE IF NOT EXISTS system_interaction_files(
 interaction_id TEXT NOT NULL REFERENCES system_interactions(id) ON DELETE CASCADE,
 file_id TEXT NOT NULL REFERENCES system_files(id) ON DELETE CASCADE,
 PRIMARY KEY(interaction_id,file_id)) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS system_file_messages ON system_interaction_files(file_id);

`

const (
	maxSystemCall  = 256 << 10
	maxFilesCall   = 36 << 20 // 25 MiB of files in base64.
	maxReadText    = 30000
	maxReadImage   = 5 << 20
	filesPath      = "system/files/"
	systemReadTool = "system_read_file"
)

// attachment is a file on its way into the ledger. Data is nil when the
// project already has it.
type attachment struct {
	spec.File
	id, sha string
	data    []byte
}

func fileRefs(list []attachment) []string {
	var out []string
	for _, f := range list {
		out = append(out, f.Ref)
	}
	return out
}

func fileHandles(list []attachment) []spec.File {
	var out []spec.File
	for _, f := range list {
		out = append(out, f.File)
	}
	return out
}

// newAttachment gives the same content of a project the same ID, so a retried
// call stays the same call.
func newAttachment(pid, run, name, media string, data []byte) attachment {
	name = strings.Map(func(r rune) rune {
		if r < ' ' || r == '/' || r == '\\' {
			return '_'
		}
		return r
	}, strings.TrimSpace(name))
	for len(name) > 255 {
		_, n := utf8.DecodeRuneInString(name)
		name = name[n:]
	}
	if parsed, _, err := mime.ParseMediaType(media); err == nil {
		media = parsed
	} else if media = mimeOfName(name); media == "" {
		media = "application/octet-stream"
	}
	if name == "" {
		name = "file"
		if ext, _ := mime.ExtensionsByType(media); len(ext) > 0 {
			name += ext[0]
		}
	}
	if data == nil {
		data = []byte{}
	}
	sum := sha256.Sum256(data)
	sha := hex.EncodeToString(sum[:])
	// 48 digits, as every other file reference.
	id := systemDigest([]string{"file", pid, run, name, media, sha})[:48]
	return attachment{File: spec.File{File: true, Ref: sdk.FileReferencePrefix + id, Filename: name, MIMEType: media, Size: int64(len(data))}, id: id, sha: sha, data: data}
}

func mimeOfName(name string) string {
	media, _, _ := mime.ParseMediaType(mime.TypeByExtension(strings.ToLower(filepath.Ext(name))))
	return media
}

func fileRouteError(err error) error {
	var p *sdk.FileReferenceError
	if errors.As(err, &p) {
		return routeError{p.StatusCode, p.Message}
	}
	return err
}

// openFiles resolves what an agent passed as files. Each one is a handle that
// the calling thread can read, or bytes that Core held and filled in.
func (s *Server) openFiles(ctx context.Context, pid string, actor interactionActor, value any) ([]attachment, error) {
	if actor.agent == nil {
		return nil, invalidRoute("only agents can attach files")
	}
	caller := fileCaller{agentID: actor.agent.ID, threadID: actor.thread}
	if caller.threadID == "" {
		caller.threadID = "main"
	}
	var out []attachment
	var total int64
	add := func(f attachment) error {
		if slices.ContainsFunc(out, func(x attachment) bool { return x.id == f.id }) {
			return nil
		}
		if total += f.Size; total > sdk.MaxFileReferenceBytes {
			return routeError{413, "the files of one message can have 25 MiB in total"}
		}
		if out = append(out, f); len(out) > spec.MaxFiles {
			return invalidRoute(fmt.Sprintf("a message takes at most %d files", spec.MaxFiles))
		}
		return nil
	}
	var visit func(any, int) error
	visit = func(v any, depth int) error {
		if text, ok := v.(string); ok {
			text = strings.TrimSpace(text)
			var inner any
			if (strings.HasPrefix(text, "[") || strings.HasPrefix(text, "{")) && json.Unmarshal([]byte(text), &inner) == nil {
				v = inner
			} else {
				v = text
			}
		}
		if list, ok := v.([]any); ok && depth < 3 {
			for _, item := range list {
				if err := visit(item, depth+1); err != nil {
					return err
				}
			}
			return nil
		}
		if raw, ok := v.(map[string]any); ok && raw["_binary"] == true {
			f, err := binaryAttachment(pid, actor.runID(), raw)
			if err != nil {
				return err
			}
			return add(f)
		}
		ref := referenceValue(v)
		if ref == "" {
			return invalidRoute("pass files as handles, such as blobref://…")
		}
		f, err := s.loadFileReference(ref)
		if err != nil {
			return fileRouteError(err)
		}
		if f.system {
			if err = s.authorizeFileRead(f, caller); err != nil {
				return fileRouteError(err)
			}
			return add(attachment{File: systemFile(f), id: f.id, sha: f.SHA256})
		}
		if total+f.Size > sdk.MaxFileReferenceBytes {
			return routeError{413, "the files of one message can have 25 MiB in total"}
		}
		raw, err := s.readReferencedFile(ctx, f, caller)
		if err != nil {
			return fileRouteError(err)
		}
		x, err := binaryAttachment(pid, actor.runID(), raw)
		if err != nil {
			return err
		}
		return add(x)
	}
	if err := visit(value, 0); err != nil {
		return nil, err
	}
	return out, nil
}

func systemFile(f *storedFileReference) spec.File {
	return spec.File{File: true, Ref: f.Ref, Filename: f.Filename, MIMEType: f.MIMEType, Size: f.Size}
}

func binaryAttachment(pid, run string, v map[string]any) (attachment, error) {
	encoded, ok := v["base64"].(string)
	data, err := base64.StdEncoding.DecodeString(encoded)
	if !ok || err != nil {
		return attachment{}, invalidRoute("a file has no valid content")
	}
	name, _ := v["filename"].(string)
	media, _ := v["mimeType"].(string)
	return newAttachment(pid, run, name, media, data), nil
}

func saveAttachment(tx *sql.Tx, pid string, f attachment) error {
	if f.data == nil {
		return nil
	}
	_, err := tx.Exec(`INSERT INTO system_files(id,project_id,filename,mime_type,size,sha256,data) VALUES(?,?,?,?,?,?,?) ON CONFLICT DO NOTHING`, f.id, pid, f.Filename, f.MIMEType, f.Size, f.sha, f.data)
	return err
}

// saveFiles stores the files of a new message in the transaction that creates
// the message, so neither can exist without the other.
func saveFiles(tx *sql.Tx, pid string, x *interactionRow) error {
	for _, f := range x.files {
		if err := saveAttachment(tx, pid, f); err != nil {
			return err
		}
		res, err := tx.Exec(`INSERT INTO system_interaction_files(interaction_id,file_id) SELECT ?,id FROM system_files WHERE id=? AND project_id=?`, x.ID, f.id, pid)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n != 1 {
			return routeError{410, "the file " + f.Filename + " is no longer available"}
		}
	}
	return nil
}

// authorizeSystemFile lets the agents of an exchange read its files. A thread
// that an app owns can belong to another person, so it must match exactly.
func (s *Server) authorizeSystemFile(f *storedFileReference, caller fileCaller) error {
	var install int64
	run, project := "", ""
	agent, err := s.store.GetAgentByID(caller.agentID)
	if err != nil {
		return err
	}
	if sim := s.simulationCaller(agent); sim != nil {
		run, project = sim.id, sim.pid
	} else if _, project, install, err = s.blobScope(caller); err != nil {
		return err
	}
	requireThread := install != 0 || agent.Kind == "platform_helper" || isTalkThread(caller.threadID) || isWorkThread(caller.threadID)
	var ok bool
	err = s.store.dbQueryRow(`SELECT EXISTS(SELECT 1 FROM system_interaction_files l JOIN system_interactions x ON x.id=l.interaction_id
 WHERE l.file_id=? AND x.project_id=? AND coalesce(json_extract(x.envelope,'$.simulation_id'),'')=?
 AND (x.recipient_id=? AND (NOT ? OR x.recipient_thread=?) OR x.sender_id=? AND (NOT ? OR x.sender_thread=?)))`,
		f.id, project, run, caller.agentID, requireThread, caller.threadID, caller.agentID, requireThread, caller.threadID).Scan(&ok)
	if err != nil {
		return err
	}
	if !ok || project != f.ProjectID {
		return fileProblem(403, "file_inaccessible", "this file did not go to or from this agent")
	}
	return nil
}

func (s *Store) systemFileData(ctx context.Context, id string) (data []byte, err error) {
	err = s.db.QueryRowContext(ctx, `SELECT data FROM system_files WHERE id=?`, id).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		err = fileProblem(410, "file_deleted", "file no longer available")
	}
	return
}

// readFile shows one file to an agent: text in parts, and pictures as they are.
func (s *Server) readFile(ctx context.Context, pid string, actor interactionActor, value any, offset int) ([]map[string]any, error) {
	list, err := s.openFiles(ctx, pid, actor, value)
	if err != nil {
		return nil, err
	}
	if len(list) != 1 {
		return nil, invalidRoute("pass one file")
	}
	f := list[0]
	if f.data == nil {
		if f.data, err = s.store.systemFileData(ctx, f.id); err != nil {
			return nil, fileRouteError(err)
		}
	}
	info := map[string]any{"filename": f.Filename, "mimeType": f.MIMEType, "size": f.Size}
	if inlineImage(f.MIMEType) {
		if len(f.data) > maxReadImage {
			return nil, invalidRoute("this picture is larger than 5 MiB. Pass it to a tool that can make it smaller.")
		}
		return []map[string]any{{"type": "text", "text": systemJSON(info)}, {"type": "image", "data": base64.StdEncoding.EncodeToString(f.data), "mimeType": f.MIMEType}}, nil
	}
	if !utf8.Valid(f.data) || bytes.IndexByte(f.data, 0) >= 0 || f.MIMEType == "application/pdf" {
		return nil, invalidRoute("this type cannot be read here. Pass the file to a tool that can.")
	}
	if offset < 0 || offset > len(f.data) {
		return nil, invalidRoute("the offset is outside the file")
	}
	for offset < len(f.data) && !utf8.RuneStart(f.data[offset]) {
		offset++
	}
	end := min(offset+maxReadText, len(f.data))
	for end < len(f.data) && !utf8.RuneStart(f.data[end]) {
		end--
	}
	info["text"] = string(f.data[offset:end])
	if end < len(f.data) {
		info["next_offset"] = end
	}
	return []map[string]any{{"type": "text", "text": systemJSON(info)}}, nil
}

// chatEventMessage projects a human Chat upload into the same tracked event.
// The ledger and its file handles remain authoritative. Read only the files
// linked to this message, in upload order, including on restart (x.files is
// empty on redelivery). No model choice enters the durable event hash.
func (s *Store) chatEventMessage(ctx context.Context, pid string, x *interactionRow, prompt string) (any, error) {
	if !x.state.ChatPreviews {
		return prompt, nil
	}
	// Leave room for base64 expansion, the prompt and the event envelope
	// under Core's 16 MiB request limit. Larger files stay available by ref.
	remaining := int64(10 << 20)
	var parts []map[string]any
	for _, f := range x.Files {
		if !inlineImage(f.MIMEType) || f.Size <= 0 || f.Size > maxReadImage || f.Size > remaining {
			continue
		}
		var data []byte
		err := s.db.QueryRowContext(ctx, `SELECT f.data FROM system_files f
            JOIN system_interaction_files l ON l.file_id=f.id
            WHERE l.interaction_id=? AND f.project_id=? AND f.id=? AND f.mime_type=? AND f.size=?`,
			x.ID, pid, strings.TrimPrefix(f.Ref, sdk.FileReferencePrefix), f.MIMEType, f.Size).Scan(&data)
		if err != nil {
			return nil, err
		}
		if int64(len(data)) != f.Size || http.DetectContentType(data) != f.MIMEType {
			continue
		}
		if parts == nil {
			parts = append(parts, map[string]any{"type": "text", "text": prompt + "\nUse the attached pictures directly when visible. File handles remain available for other tools."})
		}
		parts = append(parts, map[string]any{"type": "image_url", "optional_image": true,
			"image_url": map[string]string{"url": "data:" + f.MIMEType + ";base64," + base64.StdEncoding.EncodeToString(data)}})
		remaining -= f.Size
	}
	if parts == nil {
		return prompt, nil
	}
	return parts, nil
}

func inlineImage(media string) bool {
	return slices.Contains([]string{"image/png", "image/jpeg", "image/gif", "image/webp"}, media)
}

// handleSystemFile serves a file of a message to a person with access to the
// project. An agent chose its content, so a browser never runs it.
func (s *Server) handleSystemFile(w http.ResponseWriter, r *http.Request, pid, id string) {
	var name, media, sha string
	var data []byte
	err := s.store.db.QueryRowContext(r.Context(), `SELECT f.filename,f.mime_type,f.sha256,f.data FROM system_files f WHERE f.id=? AND f.project_id=?
 AND (EXISTS(SELECT 1 FROM system_interaction_files l JOIN system_interactions x ON x.id=l.interaction_id
  WHERE l.file_id=f.id AND json_extract(x.envelope,'$.simulation_id') IS NULL`+helperVisibility+`)
 OR EXISTS(SELECT 1 FROM system_work_files l JOIN system_work_items x ON x.id=l.work_id WHERE l.file_id=f.id AND x.run_id=''))`, id, pid, getUserID(r)).Scan(&name, &media, &sha, &data)
	if errors.Is(err, sql.ErrNoRows) {
		http.Error(w, "file no longer available", http.StatusNotFound)
		return
	}
	if err != nil {
		writeRouteError(w, err)
		return
	}
	disposition := "attachment"
	if r.URL.Query().Get("view") == "1" {
		switch {
		case inlineImage(media):
			disposition = "inline"
		case strings.HasPrefix(media, "text/") || media == "application/json":
			disposition, media = "inline", "text/plain; charset=utf-8"
		}
	}
	h := w.Header()
	h.Set("Content-Type", media)
	h.Set("Content-Disposition", mime.FormatMediaType(disposition, map[string]string{"filename": name}))
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; sandbox")
	h.Set("Cache-Control", "private, no-cache")
	h.Set("ETag", `"`+sha+`"`)
	http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(data))
}

// scenarioFiles makes the stand-in files of a test run.
func (r *simulationRun) scenarioFiles(list []spec.ScenarioFile) []attachment {
	var out []attachment
	for _, f := range list {
		out = append(out, newAttachment(r.pid, r.id, f.Name, "", []byte(f.Text)))
	}
	return out
}

// fillFiles lets a mock return a file as text instead of base64.
func fillFiles(v any) any {
	switch x := v.(type) {
	case map[string]any:
		text, ok := x["text"].(string)
		if x["_binary"] == true && ok && x["base64"] == nil {
			name, _ := x["filename"].(string)
			media, _ := x["mimeType"].(string)
			f := newAttachment("", "", name, media, []byte(text))
			return map[string]any{"_binary": true, "base64": base64.StdEncoding.EncodeToString(f.data), "filename": f.Filename, "mimeType": f.MIMEType, "size": f.Size}
		}
		out := make(map[string]any, len(x))
		for k, item := range x {
			out[k] = fillFiles(item)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, item := range x {
			out[i] = fillFiles(item)
		}
		return out
	}
	return v
}
