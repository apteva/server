package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	sdk "github.com/apteva/app-sdk"
)

func inFlightFixture(t *testing.T, name string) (*Server, int64) {
	t.Helper()
	s := newTestServer(t)
	s.installedApps = NewInstalledAppsRegistry()
	s.localApps = NewLocalSupervisor(t.TempDir())
	id := seedRunningInstall(t, s, name, "", sdk.Manifest{Name: name, Version: "1.0.0", Runtime: sdk.Runtime{Kind: "source"}}, nil)
	return s, id
}

func upgradeRow(t *testing.T, s *Server, id int64) (status, version, pending, message, errMessage, perms string) {
	t.Helper()
	if err := s.store.db.QueryRow(
		`SELECT status, version, COALESCE(pending_manifest_json,''), COALESCE(status_message,''), COALESCE(error_message,''), COALESCE(permissions_json,'')
		 FROM app_installs WHERE id=?`, id,
	).Scan(&status, &version, &pending, &message, &errMessage, &perms); err != nil {
		t.Fatal(err)
	}
	return
}

// An upgrade sent while another operation still has the install is refused
// before anything about the new version is saved.
func TestUpgradeIsRefusedWhileTheInstallIsBusy(t *testing.T) {
	s, id := inFlightFixture(t, "busy-upgrade")
	if _, err := s.store.db.Exec(`UPDATE users SET role='admin' WHERE id=1`); err != nil {
		t.Fatal(err)
	}
	var catalogBefore string
	s.store.db.QueryRow(`SELECT manifest_json FROM apps WHERE name='busy-upgrade'`).Scan(&catalogBefore)
	if !s.localApps.acquireInstall(id) {
		t.Fatal("could not claim the install")
	}
	defer s.localApps.releaseInstall(id)

	req := httptest.NewRequest(http.MethodPost, "/apps/installs/"+itoa(id)+"/upgrade", strings.NewReader(`{"approve_new_permissions":true}`))
	req.Header.Set("X-User-ID", "1")
	rec := httptest.NewRecorder()
	s.handleUpgradeApp(rec, req)

	if rec.Code != http.StatusConflict {
		t.Fatalf("got %d, want 409: %s", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("Retry-After") == "" || !strings.Contains(rec.Body.String(), "in progress") {
		t.Fatalf("the refusal should say to retry: %q %s", rec.Header().Get("Retry-After"), rec.Body.String())
	}
	status, version, pending, message, _, _ := upgradeRow(t, s, id)
	if status != "running" || version != "1.0.0" || pending != "" || message != "" {
		t.Fatalf("a refused upgrade changed the install: status=%s version=%s pending=%q message=%q", status, version, pending, message)
	}
	var catalogAfter string
	s.store.db.QueryRow(`SELECT manifest_json FROM apps WHERE name='busy-upgrade'`).Scan(&catalogAfter)
	if catalogAfter != catalogBefore {
		t.Fatal("a refused upgrade changed the catalog entry")
	}
}

func TestInstallIdleClosesOnRelease(t *testing.T) {
	sup := NewLocalSupervisor(t.TempDir())
	select {
	case <-sup.installIdle(7):
	default:
		t.Fatal("an install nobody holds is not idle")
	}
	if !sup.acquireInstall(7) {
		t.Fatal("could not claim the install")
	}
	if busy, handoff := sup.installBusy(7); !busy || handoff {
		t.Fatalf("busy=%v handoff=%v", busy, handoff)
	}
	idle := sup.installIdle(7)
	select {
	case <-idle:
		t.Fatal("a held install reports idle")
	default:
	}
	sup.releaseInstall(7)
	sup.releaseInstall(7) // a second release is harmless
	select {
	case <-idle:
	case <-time.After(time.Second):
		t.Fatal("release did not wake the waiter")
	}
	if busy, _ := sup.installBusy(7); busy {
		t.Fatal("still busy after release")
	}
}

// The binary install path answers like the source path, so a caller cannot
// take a dropped duplicate for a finished install.
func TestInstallLocallyReportsAnInstallInFlight(t *testing.T) {
	s, id := inFlightFixture(t, "local-in-flight")
	if !s.localApps.acquireInstall(id) {
		t.Fatal("could not claim the install")
	}
	defer s.localApps.releaseInstall(id)
	m := &sdk.Manifest{Name: "local-in-flight", Version: "2.0.0"}
	if err := s.installLocally(id, m, "", nil); !errors.Is(err, errInstallInFlight) {
		t.Fatalf("got %v, want errInstallInFlight", err)
	}
}

// The upgrade that finds the install taken waits for it and then builds. It
// used to quit, leaving its version saved on the install with nothing
// building it.
func TestUpgradeWaitsForABusyInstallAndThenBuilds(t *testing.T) {
	s, id := inFlightFixture(t, "wait-upgrade")
	// No source to build from: the build fails at once, which is enough to
	// show that the build ran.
	next := &sdk.Manifest{Name: "wait-upgrade", Version: "2.0.0", Runtime: sdk.Runtime{Kind: "source"}}
	if !s.localApps.acquireInstall(id) {
		t.Fatal("could not claim the install")
	}
	done := make(chan error, 1)
	go func() { done <- s.buildSourceUpgrade(id, next, "", nil, appComponentDeclarations{}) }()
	select {
	case err := <-done:
		t.Fatalf("the upgrade did not wait for the busy install: %v", err)
	case <-time.After(150 * time.Millisecond):
	}
	// The operation that had the install finishes and clears the row, as a
	// finished upgrade does.
	if _, err := s.store.db.Exec(`UPDATE app_installs SET pending_manifest_json='', status_message='' WHERE id=?`, id); err != nil {
		t.Fatal(err)
	}
	s.localApps.releaseInstall(id)
	select {
	case err := <-done:
		if err == nil || errors.Is(err, errInstallInFlight) || errors.Is(err, errUpgradeNothingToDo) {
			t.Fatalf("want the build's own failure, got %v", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the upgrade never ran after the install came free")
	}
	if busy, _ := s.localApps.installBusy(id); busy {
		t.Fatal("the upgrade left the install claimed")
	}
	if _, _, pending, _, _, _ := upgradeRow(t, s, id); pending != "" {
		t.Fatalf("a failed build left the upgrade saved: %s", pending)
	}
}

// When the operation that had the install was the same upgrade, there is
// nothing left to build.
func TestUpgradeWaitingBehindTheSameVersionDoesNotRebuild(t *testing.T) {
	s, id := inFlightFixture(t, "same-upgrade")
	next := &sdk.Manifest{Name: "same-upgrade", Version: "2.0.0", Runtime: sdk.Runtime{Kind: "source"}}
	if !s.localApps.acquireInstall(id) {
		t.Fatal("could not claim the install")
	}
	done := make(chan error, 1)
	go func() { done <- s.buildSourceUpgrade(id, next, "", nil, appComponentDeclarations{}) }()
	time.Sleep(100 * time.Millisecond)
	if _, err := s.store.db.Exec(`UPDATE app_installs SET version='2.0.0', pending_manifest_json='' WHERE id=?`, id); err != nil {
		t.Fatal(err)
	}
	s.localApps.releaseInstall(id)
	select {
	case err := <-done:
		if !errors.Is(err, errUpgradeNothingToDo) {
			t.Fatalf("got %v, want errUpgradeNothingToDo", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the upgrade never returned")
	}
	if status, version, _, _, errMessage, _ := upgradeRow(t, s, id); status != "running" || version != "2.0.0" || errMessage != "" {
		t.Fatalf("the install was disturbed: status=%s version=%s error=%q", status, version, errMessage)
	}
}

// During a handoff the saved upgrade is left for the next start.
func TestUpgradeDuringHandoffKeepsTheSavedUpgrade(t *testing.T) {
	s, id := inFlightFixture(t, "handoff-upgrade")
	next := &sdk.Manifest{Name: "handoff-upgrade", Version: "2.0.0", Runtime: sdk.Runtime{Kind: "source"}}
	if err := s.stageAppUpgrade(id, next); err != nil {
		t.Fatal(err)
	}
	s.localApps.inflightG.Lock()
	s.localApps.handoff = true
	s.localApps.inflightG.Unlock()
	if err := s.buildSourceUpgrade(id, next, "", nil, appComponentDeclarations{}); !errors.Is(err, errUpgradeNothingToDo) {
		t.Fatalf("got %v, want errUpgradeNothingToDo", err)
	}
	if _, _, pending, _, _, _ := upgradeRow(t, s, id); !strings.Contains(pending, `"2.0.0"`) {
		t.Fatalf("the upgrade saved for the next start was removed: %q", pending)
	}
}

// An install that never comes free: the upgrade gives up and takes its saved
// state with it, so the install does not show an upgrade nothing is building.
func TestUpgradeThatNeverGetsTheInstallIsRemoved(t *testing.T) {
	s, id := inFlightFixture(t, "stuck-upgrade")
	old := upgradeInFlightWait
	upgradeInFlightWait = 10 * time.Millisecond
	defer func() { upgradeInFlightWait = old }()

	next := &sdk.Manifest{Name: "stuck-upgrade", Version: "2.0.0", Runtime: sdk.Runtime{Kind: "source"},
		Requires: sdk.Requires{Permissions: []sdk.Permission{sdk.PermIngressWrite}}}
	if err := s.stageAppUpgrade(id, next); err != nil {
		t.Fatal(err)
	}
	if _, err := s.store.db.Exec(`UPDATE app_installs SET permissions_json=? WHERE id=?`, `["`+string(sdk.PermIngressWrite)+`"]`, id); err != nil {
		t.Fatal(err)
	}
	if !s.localApps.acquireInstall(id) {
		t.Fatal("could not claim the install")
	}
	defer s.localApps.releaseInstall(id)

	if err := s.buildSourceUpgrade(id, next, "", nil, appComponentDeclarations{}); !errors.Is(err, errInstallInFlight) {
		t.Fatalf("got %v, want errInstallInFlight", err)
	}
	if _, _, pending, _, _, _ := upgradeRow(t, s, id); pending == "" {
		t.Fatal("the build helper removed the saved upgrade itself; that is the caller's step")
	}
	s.abandonStagedUpgrade(id, next, `[]`)
	_, version, pending, message, errMessage, perms := upgradeRow(t, s, id)
	if pending != "" || message != "" {
		t.Fatalf("the install still shows the upgrade: pending=%q message=%q", pending, message)
	}
	if version != "1.0.0" || !strings.Contains(errMessage, "2.0.0") {
		t.Fatalf("version=%s error=%q", version, errMessage)
	}
	if perms != `[]` {
		t.Fatalf("permissions approved for the version that never ran were kept: %s", perms)
	}
}

// Cleaning up one upgrade must not remove a different one saved since.
func TestAbandonLeavesAnotherUpgradeAlone(t *testing.T) {
	s, id := inFlightFixture(t, "other-upgrade")
	mine := &sdk.Manifest{Name: "other-upgrade", Version: "2.0.0", Runtime: sdk.Runtime{Kind: "source"}}
	theirs := &sdk.Manifest{Name: "other-upgrade", Version: "3.0.0", Runtime: sdk.Runtime{Kind: "source"}}
	if err := s.stageAppUpgrade(id, theirs); err != nil {
		t.Fatal(err)
	}
	s.abandonStagedUpgrade(id, mine, `[]`)
	_, _, pending, _, errMessage, _ := upgradeRow(t, s, id)
	var saved sdk.Manifest
	_ = json.Unmarshal([]byte(pending), &saved)
	if saved.Version != "3.0.0" || errMessage != "" {
		t.Fatalf("another upgrade was removed: pending=%q error=%q", pending, errMessage)
	}
}
