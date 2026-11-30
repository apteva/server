package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	sdk "github.com/apteva/app-sdk"
)

// Event history.
//
// A subscription delivers events from the moment it exists, and the platform
// keeps no log of earlier ones. For a topic whose producer can rebuild its
// past events from its own tables, a consumer reads them here:
//
//	GET /api/apps/callback/event-subscriptions/history
//	    ?project_id=&source_install_id=&topic=&since=&until=&cursor=&limit=
//
// The platform stores nothing. It authorizes the reader by the same rule as a
// subscription, checks that the producer's manifest offers history for that
// exact topic, and asks the producer on the SDK's reserved route.

const (
	eventHistoryTimeout     = 20 * time.Second
	eventHistoryMaxBody     = 8 << 20
	eventHistoryMaxCursor   = 1024
	eventHistoryMaxEventID  = 160
	eventHistoryNotOffered  = "event history is not available for this topic"
	eventHistoryUnreachable = "source app is not reachable"
)

func writeEventHistoryUnsupported(w http.ResponseWriter) {
	w.Header().Set(sdk.HeaderErrorCode, sdk.ErrorCodeEventHistoryUnsupported)
	http.Error(w, eventHistoryNotOffered, http.StatusNotImplemented)
}

func (s *Server) handleCallbackEventHistory(w http.ResponseWriter, r *http.Request, installID int64) {
	if !installHasPermission(s, installID, sdk.PermEventsHistory) {
		http.Error(w, "missing permission "+string(sdk.PermEventsHistory), http.StatusForbidden)
		return
	}
	q := r.URL.Query()
	project, ok := s.appCallProject(w, installID, q.Get("project_id"))
	if !ok {
		return
	}
	if project == "" {
		http.Error(w, "project_id required", http.StatusBadRequest)
		return
	}
	topic := strings.TrimSpace(q.Get("topic"))
	sourceID, _ := strconv.ParseInt(q.Get("source_install_id"), 10, 64)
	if !eventTargetTopic.MatchString(topic) || strings.HasSuffix(topic, "*") || sourceID <= 0 || sourceID == installID {
		http.Error(w, "history needs an exact topic and another installation as source_install_id", http.StatusBadRequest)
		return
	}
	request := sdk.EventHistoryRequest{Topic: topic, ProjectID: project, Cursor: q.Get("cursor"), Limit: sdk.EventHistoryMaxLimit}
	if len(request.Cursor) > eventHistoryMaxCursor {
		http.Error(w, "invalid cursor", http.StatusBadRequest)
		return
	}
	for name, into := range map[string]*time.Time{"since": &request.Since, "until": &request.Until} {
		raw := strings.TrimSpace(q.Get(name))
		if raw == "" {
			continue
		}
		parsed, err := time.Parse(time.RFC3339Nano, raw)
		if err != nil {
			http.Error(w, name+" must be an RFC 3339 time", http.StatusBadRequest)
			return
		}
		*into = parsed.UTC()
	}
	if raw := strings.TrimSpace(q.Get("limit")); raw != "" {
		limit, err := strconv.Atoi(raw)
		if err != nil || limit <= 0 {
			http.Error(w, "limit must be a positive integer", http.StatusBadRequest)
			return
		}
		if limit < request.Limit {
			request.Limit = limit
		}
	}

	// The reader may see exactly what it could subscribe to.
	if !s.eventSourceAllowed(installID, sourceID, project) {
		http.Error(w, "source install unavailable in this project", http.StatusForbidden)
		return
	}
	if err := s.privateAppCallError(installID, sourceID); err != nil {
		http.Error(w, err.Error(), http.StatusForbidden)
		return
	}
	var source *InstalledApp
	if s.installedApps != nil {
		source = s.installedApps.Get(sourceID)
	}
	if source == nil || source.SidecarURL == "" {
		http.Error(w, eventHistoryUnreachable, http.StatusBadGateway)
		return
	}
	if !source.Manifest.SupportsHistory(topic) {
		writeEventHistoryUnsupported(w)
		return
	}

	page, status, err := s.readEventHistory(r, installID, source, request)
	if status == http.StatusNotImplemented {
		writeEventHistoryUnsupported(w)
		return
	}
	if err != nil {
		log.Printf("[APP-EVENTS] history failed reader_install=%d source=%s source_install=%d project=%s topic=%s error=%s",
			installID, source.AppName, source.InstallID, project, topic, truncate(err.Error(), 300))
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	debugLogf("[APP-EVENTS] history reader_install=%d source_install=%d project=%s topic=%s events=%d more=%v",
		installID, source.InstallID, project, topic, len(page.Events), page.NextCursor != "")
	writeJSON(w, page)
}

// readEventHistory asks the producer for one page and checks what comes back.
// The returned status is the producer's when it refused; a 404 or 405 means
// the app was built with an SDK that has no history route.
func (s *Server) readEventHistory(r *http.Request, readerID int64, source *InstalledApp, request sdk.EventHistoryRequest) (sdk.EventHistoryPage, int, error) {
	var page sdk.EventHistoryPage
	body, _ := json.Marshal(request)
	ctx := withAutomaticAdmissionMetadata(r.Context(), automaticAdmissionMetadata{
		target:    fmt.Sprintf("app:%d", source.InstallID),
		operation: "event-history",
		caller:    fmt.Sprintf("app:%d", readerID),
		source:    fmt.Sprintf("app:%d", readerID),
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(source.SidecarURL, "/")+sdk.InternalEventHistoryPath, bytes.NewReader(body))
	if err != nil {
		return page, 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	if source.Token != "" {
		req.Header.Set("Authorization", "Bearer "+source.Token)
	}
	req.Header.Set(sdk.HeaderBoundCallerInstallID, strconv.FormatInt(readerID, 10))
	req.Header.Set(sdk.HeaderBoundCallerAppName, strings.TrimSpace(s.callerAppName(readerID)))
	req.Header.Set("X-Apteva-Project-ID", request.ProjectID)
	client := *s.appCallbackClient()
	client.Timeout = eventHistoryTimeout
	resp, err := client.Do(req)
	if err != nil {
		return page, 0, fmt.Errorf("%s: %w", eventHistoryUnreachable, err)
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusNotImplemented, resp.StatusCode == http.StatusNotFound, resp.StatusCode == http.StatusMethodNotAllowed:
		return page, http.StatusNotImplemented, nil
	case resp.StatusCode/100 != 2:
		detail, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		return page, resp.StatusCode, fmt.Errorf("source app refused the history read (HTTP %d): %s", resp.StatusCode, truncate(string(detail), 300))
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, eventHistoryMaxBody+1))
	if err != nil {
		return page, 0, fmt.Errorf("read history from source app: %w", err)
	}
	if len(raw) > eventHistoryMaxBody {
		return page, 0, fmt.Errorf("source app returned a history page larger than %d MiB", eventHistoryMaxBody>>20)
	}
	if err := json.Unmarshal(raw, &page); err != nil {
		return page, 0, fmt.Errorf("source app returned an invalid history page")
	}
	if len(page.Events) > request.Limit {
		return page, 0, fmt.Errorf("source app returned %d events for a limit of %d", len(page.Events), request.Limit)
	}
	if len(page.NextCursor) > eventHistoryMaxCursor {
		return page, 0, fmt.Errorf("source app returned an oversized cursor")
	}
	for _, event := range page.Events {
		if event.EventID == "" || len(event.EventID) > eventHistoryMaxEventID || strings.ContainsAny(event.EventID, "\r\n\x00") {
			return page, 0, fmt.Errorf("source app returned an event without a valid event_id")
		}
		if event.Topic != request.Topic {
			return page, 0, fmt.Errorf("source app returned an event of topic %q for %q", event.Topic, request.Topic)
		}
	}
	if page.Events == nil {
		page.Events = []sdk.HistoricalEvent{}
	}
	return page, 0, nil
}
