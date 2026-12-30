package main

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"net/http"
	"strings"

	sdk "github.com/apteva/app-sdk"
	spec "github.com/apteva/app-sdk/agentsystem"
)

// Files are part of the authenticated write. There are no reusable staging
// tokens or unowned blobs left behind after a failed submission.
func operatorUploads(pid string, uploads []spec.Upload) ([]attachment, error) {
	if len(uploads) > spec.MaxFiles {
		return nil, invalidRoute("too many attachments")
	}
	var files []attachment
	seen := map[string]bool{}
	total := 0
	for _, u := range uploads {
		total += len(u.Data)
		if int64(total) > sdk.MaxFileReferenceBytes {
			return nil, routeError{413, "attachments exceed 25 MiB"}
		}
		if strings.TrimSpace(u.Filename) == "" || u.Data == nil {
			return nil, invalidRoute("each attachment needs a name and content")
		}
		media := u.MIMEType
		if media == "" {
			media = http.DetectContentType(u.Data)
		}
		f := newAttachment(pid, "", u.Filename, media, u.Data)
		if !seen[f.id] {
			files = append(files, f)
			seen[f.id] = true
		}
	}
	return files, nil
}

type workOrigin struct{ operation, digest, source string }

// The unique operation is committed with the item and, when assigned, the
// delivery. Concurrent callers read the winner after their transaction ends.
func (s *Server) beginWork(ctx context.Context, pid string, actor interactionActor, in spec.WorkUpdate) (spec.WorkItem, error) {
	var none spec.WorkItem
	if len(in.Key) > 200 || in.ID != "" || in.Key != "" && strings.TrimSpace(in.Key) == "" {
		return none, invalidRoute("invalid work key or id")
	}
	var agent int64
	if actor.agent != nil {
		agent = actor.agent.ID
	}
	if in.Action == "create" && (agent != 0 || actor.user <= 0) || in.Action == "accept" && (agent == 0 || len(in.Uploads) > 0) {
		return none, invalidRoute("people create work and agents accept commitments")
	}
	files, err := operatorUploads(pid, in.Uploads)
	if err != nil {
		return none, err
	}
	actor.files = files
	in.Uploads = nil
	digest := systemDigest([]any{in, fileRefs(files)})
	key := in.Key
	if key == "" {
		key = rand.Text()
	}
	o := &workOrigin{operation: systemDigest([]any{pid, actor.runID(), actor.user, agent, actor.thread, key}), digest: digest, source: in.SourceID}
	actor.origin = o
	var source interactionRow
	if in.SourceID != "" {
		if len(files) > 0 || in.Parent != "" || in.Agent != "" {
			return none, invalidRoute("tracking uses the original message and recipient")
		}
		source, err = s.store.interaction(pid, in.SourceID)
		if err != nil || source.SimulationID != actor.runID() || source.Action != "receive" || source.From != spec.User || source.WorkID != "" ||
			(agent == 0 && source.UserID != actor.user) || (agent != 0 && (source.RecipientID != agent || source.recipientThread != actor.thread)) {
			return none, deniedRoute()
		}
	}
	prior := func() (spec.WorkItem, error) {
		var id, fp string
		err := s.store.dbQueryRowContext(ctx, `SELECT work_id,digest FROM system_work_origins WHERE operation=?`, o.operation).Scan(&id, &fp)
		if err == nil && fp != o.digest {
			return none, conflictRoute()
		}
		if errors.Is(err, sql.ErrNoRows) && o.source != "" {
			err = s.store.dbQueryRowContext(ctx, "SELECT work_id FROM system_work_origins WHERE source_id=?", o.source).Scan(&id)
		}
		if err != nil {
			return none, err
		}
		return s.workItem(ctx, pid, actor, id)
	}
	if v, e := prior(); !errors.Is(e, sql.ErrNoRows) {
		return v, e
	}
	var v spec.WorkItem
	switch {
	case o.source != "":
		v, err = s.trackInput(ctx, pid, actor, in, source)
	case in.Action == "accept":
		v, err = s.acceptWork(ctx, pid, actor, in)
	default:
		v, err = s.createWork(ctx, pid, actor, in)
	}
	if err != nil {
		if saved, e := prior(); !errors.Is(e, sql.ErrNoRows) {
			return saved, e
		}
	}
	return v, err
}

// Track a commitment on its existing trace. Do not redeliver the prompt or
// turn a pending question into a delegation.
func (s *Server) trackInput(ctx context.Context, pid string, actor interactionActor, in spec.WorkUpdate, x interactionRow) (spec.WorkItem, error) {
	if strings.HasPrefix(x.To, helperPrefix) {
		return spec.WorkItem{}, deniedRoute()
	}
	title := in.Title
	if title == "" {
		title = titleOf(x.Message)
	}
	status, by := spec.WorkOpen, spec.User
	if actor.agent != nil {
		status, by = spec.WorkWorking, x.To
	}
	w := workRow{WorkItem: spec.WorkItem{ID: rand.Text(), Title: title, Instructions: x.Message, TraceID: x.TraceID, Conversation: x.Conversation, Owner: x.To, OwnerID: x.RecipientID, Requester: spec.User, Status: status, Due: in.Due, Files: x.Files},
		project: pid, run: actor.runID(), user: x.UserID, workerThread: x.recipientThread, origin: actor.origin}
	for _, f := range x.Files {
		w.attachments = append(w.attachments, attachment{File: f, id: strings.TrimPrefix(f.Ref, sdk.FileReferencePrefix)})
	}
	if err := s.store.addWork(&w, workEvent{action: workCreated, who: by, user: actor.user, at: actor.now()}); err != nil {
		return spec.WorkItem{}, err
	}
	s.notifyWork(w)
	return s.workItem(ctx, pid, actor, w.ID)
}

// Project work onto a page of chat in one read, without changing the saved
// message or deriving completion from its delivery state.
func (s *Store) linkWork(ctx context.Context, pid string, items []spec.Interaction) error {
	if len(items) == 0 {
		return nil
	}
	ids := make([]string, 0, len(items)*2)
	for _, x := range items {
		ids = append(ids, x.ID)
		if x.WorkID != "" {
			ids = append(ids, x.WorkID)
		}
	}
	rows, err := s.dbQueryContext(ctx, `WITH keys AS (SELECT value FROM json_each(?))
 SELECT w.id,w.status,coalesce(o.source_id,'') FROM system_work_items w LEFT JOIN system_work_origins o ON o.work_id=w.id
 WHERE w.project_id=? AND w.run_id='' AND (w.id IN keys OR w.id IN (SELECT work_id FROM system_work_origins WHERE source_id IN keys))`, systemJSON(ids), pid)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id, status, source string
		if err := rows.Scan(&id, &status, &source); err != nil {
			return err
		}
		for i := range items {
			x := &items[i]
			if source == x.ID {
				x.TrackedWorkID = id
			}
			if x.WorkID == id || x.TrackedWorkID == id {
				x.WorkStatus = status
			}
		}
	}
	return rows.Err()
}
