package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strings"
)

// writeJSONList answers a list a client re-reads often.
//
// ?omit=a,b drops those top-level fields from every row, so a caller that
// only needs names and states does not download the rest (an agent's
// directive, an app's long description). Unknown names are ignored.
//
// The response carries a validator. A client that sends it back gets 304 Not
// Modified with no body while the list is unchanged; browsers do this on
// their own for a plain fetch.
func writeJSONList(w http.ResponseWriter, r *http.Request, rows any) {
	body, err := json.Marshal(rows)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	if omit := omittedListFields(r); len(omit) > 0 {
		if slim, ok := omitListFields(body, omit); ok {
			body = slim
		}
	}
	sum := sha256.Sum256(body)
	etag := `W/"` + hex.EncodeToString(sum[:12]) + `"`
	h := w.Header()
	h.Set("Content-Type", "application/json")
	h.Set("ETag", etag)
	// The list is the caller's own: never shared, always revalidated.
	h.Set("Cache-Control", "private, no-cache")
	addVary(h, "Cookie")
	addVary(h, "Authorization")
	if etagMatches(r.Header.Get("If-None-Match"), etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	_, _ = w.Write(append(body, '\n'))
}

func omittedListFields(r *http.Request) map[string]bool {
	raw := strings.TrimSpace(r.URL.Query().Get("omit"))
	if raw == "" {
		return nil
	}
	out := map[string]bool{}
	for _, name := range strings.Split(raw, ",") {
		if name = strings.TrimSpace(name); name != "" {
			out[name] = true
		}
	}
	return out
}

// omitListFields removes fields from each object of a JSON array, keeping
// every other byte of each value as it was. It reports false when the body is
// not an array of objects.
func omitListFields(body []byte, omit map[string]bool) ([]byte, bool) {
	var rows []map[string]json.RawMessage
	dec := json.NewDecoder(bytes.NewReader(body))
	if err := dec.Decode(&rows); err != nil {
		return nil, false
	}
	for _, row := range rows {
		for name := range omit {
			delete(row, name)
		}
	}
	if rows == nil {
		rows = []map[string]json.RawMessage{}
	}
	out, err := json.Marshal(rows)
	if err != nil {
		return nil, false
	}
	return out, true
}
