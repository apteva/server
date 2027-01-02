package main

import (
	"os"
	"strings"
	"testing"

	spec "github.com/apteva/app-sdk/agentsystem"
)

func legacyWork(t *testing.T) *handoffTest {
	t.Helper()
	h := newHandoffTest(t)
	data, err := os.ReadFile("testdata/system_work_legacy.sql")
	if err != nil {
		t.Fatal(err)
	}
	h.exec("DROP TRIGGER system_message_file_unused; DROP TABLE system_work_files; DROP TABLE system_work_origins; DROP TABLE system_work_events; DROP TABLE system_work_items; DROP TABLE system_approvals; DROP TABLE system_interactions;")
	h.exec(strings.ReplaceAll(string(data), "PROJECT_ID", h.pid))
	return h
}

func TestMigrateLegacyWork(t *testing.T) {
	h := legacyWork(t)
	count := func(query string, want int) {
		t.Helper()
		var n int
		if err := h.s.store.db.QueryRow("SELECT count(*) FROM " + query).Scan(&n); err != nil || n != want {
			t.Fatalf("%s: got %d, want %d: %v", query, n, want, err)
		}
	}
	// A failure after copying work must leave the original rows and indexes intact.
	h.exec("UPDATE system_interactions SET envelope=json_remove(envelope,'$.approval.tool') WHERE seq=10")
	if err := h.s.store.migrateProjectSystems(); err == nil {
		t.Fatal("migrated an incomplete approval")
	}
	count("pragma_table_info('system_interactions') WHERE name='work_id'", 0)
	count("system_interactions", 16)
	count("sqlite_master WHERE name='system_work'", 1)
	h.exec("UPDATE system_interactions SET envelope=json_set(envelope,'$.approval.tool','remove') WHERE seq=10")
	for range 2 {
		if err := h.s.store.migrateProjectSystems(); err != nil {
			t.Fatal(err)
		}
		count("system_work_items", 4)
		count("system_work_events", 7)
		count("system_approvals", 4)
		count("system_interactions", 15)
		count("system_interactions WHERE json_extract(state,'$.work') OR json_extract(state,'$.used')", 0)
		count("pragma_foreign_key_check", 0)
	}
	const done = "WZHUBXASV4OLDN4VQ2PWUWNFI2"
	w := h.work(done)
	if w.Status != spec.WorkDone || w.Result != "Found" || w.Data["count"] != float64(3) || len(w.Progress) != 1 || w.Progress[0].Done != 1 || w.Progress[0].Total != 2 || len(w.Events) != 3 || w.Events[2].Action != workFinished {
		t.Fatal(w)
	}
	for _, id := range []string{done, "7YAKBWNXLVHA2VJ7I2EAGOTLNF"} {
		x, err := h.s.store.interaction(h.pid, id)
		if err != nil || x.WorkID != done || x.Status != "delivered" {
			t.Fatal(x, err)
		}
	}
	if w = h.work("3JPOBTO3MCZFMEQE2DG6GI7EL2"); w.Status != spec.WorkWaiting || w.Waiting != "Review" || w.Until != "2032-01-01T00:00:00Z" {
		t.Fatal(w)
	}
	if w = h.work("57DXNUSUUU7EUZGY27WZCA6WY5"); w.Status != spec.WorkCancelled || w.Result != "Duplicate" {
		t.Fatal(w)
	}
	if w = h.work("APH3V7OL5DFDGJSTOFL6ZNPPS4"); w.Status != spec.WorkWorking || w.Title != "Check receipts" || w.Due != "2032-02-01T00:00:00Z" {
		t.Fatal(w)
	}
	count("system_interactions WHERE source_key LIKE 'accept-%'", 0)
	for i, status := range []string{"approved", "approved", "rejected", "waiting"} {
		var key string
		err := h.s.store.db.QueryRow("SELECT source_key FROM system_interactions WHERE seq=?", 10+2*i).Scan(&key)
		if err != nil {
			t.Fatal(err)
		}
		a, err := h.s.store.lastApproval(h.pid, strings.TrimPrefix(key, "approval-")[:64])
		if err != nil || a == nil || a.Status != status || a.Arguments["number"] != float64(i+1) || a.RememberedCalls != 0 || a.LastRememberedAt != "" || (a.UsedAt != "") != (i == 0) || (a.DecidedAt != "") != (i != 3) {
			t.Fatal(a, err)
		}
		for attempt := 0; attempt < 2; attempt++ {
			ok, err := h.s.store.useApproval(a.ID, "", strings.TrimPrefix(key, "approval-")[:64])
			if err != nil || ok != (i == 1 && attempt == 0) {
				t.Fatal(i, attempt, ok, err)
			}
		}
	}
}
