package main

import (
	"errors"
	"strings"
	"testing"

	sdk "github.com/apteva/app-sdk"
)

// Stored settings that cannot be read are an error, never "no settings":
// restarting on an empty config silently breaks the app.
func TestDecryptInstallConfigReportsUnreadableSettings(t *testing.T) {
	s := newTestServer(t)
	if cfg, err := s.decryptInstallConfig(""); err != nil || cfg != nil {
		t.Fatalf("empty: cfg=%v err=%v", cfg, err)
	}
	enc, err := Encrypt(s.secret, `{"API_KEY":"k"}`)
	if err != nil {
		t.Fatal(err)
	}
	if cfg, err := s.decryptInstallConfig(enc); err != nil || cfg["API_KEY"] != "k" {
		t.Fatalf("valid: cfg=%v err=%v", cfg, err)
	}
	if _, err := s.decryptInstallConfig("not-a-ciphertext"); err == nil {
		t.Fatal("unreadable settings were accepted as no settings")
	}
}

func TestRespawnStopsOnUnreadableSettings(t *testing.T) {
	s := newTestServer(t)
	s.installedApps = NewInstalledAppsRegistry()
	s.localApps = NewLocalSupervisor(t.TempDir())
	id := seedRunningInstall(t, s, "unreadable-settings", "", sdk.Manifest{Name: "unreadable-settings", Version: "1"}, nil)
	if _, err := s.store.db.Exec(`UPDATE app_installs SET config_encrypted='garbage', local_bin_path='/bin/true', local_port=1 WHERE id=?`, id); err != nil {
		t.Fatal(err)
	}
	err := s.RespawnLocalInstall(id)
	if err == nil || !strings.Contains(err.Error(), "settings cannot be decrypted") {
		t.Fatalf("want the restart to stop on unreadable settings, got %v", err)
	}
}

// Permissions approved for a version that never took effect are taken back.
func TestFailedUpgradeRestoresPreviousPermissions(t *testing.T) {
	s := newTestServer(t)
	s.installedApps = NewInstalledAppsRegistry()
	id := seedRunningInstall(t, s, "perm-restore", "", sdk.Manifest{Name: "perm-restore", Version: "1.0.0"}, nil)
	set := func(version, perms string) {
		t.Helper()
		if _, err := s.store.db.Exec(`UPDATE app_installs SET version=?, permissions_json=? WHERE id=?`, version, perms, id); err != nil {
			t.Fatal(err)
		}
	}
	get := func() string {
		t.Helper()
		var perms string
		if err := s.store.db.QueryRow(`SELECT permissions_json FROM app_installs WHERE id=?`, id).Scan(&perms); err != nil {
			t.Fatal(err)
		}
		return perms
	}
	// The build of 2.0.0 failed; the install still serves 1.0.0.
	set("1.0.0", `["platform.apps.call","platform.files.write"]`)
	s.restorePermissionsAfterFailedUpgrade(id, "2.0.0", `["platform.apps.call"]`)
	if got := get(); got != `["platform.apps.call"]` {
		t.Fatalf("permissions after a failed upgrade = %s", got)
	}
	// The install did reach 2.0.0: its grants stay.
	set("2.0.0", `["platform.apps.call","platform.files.write"]`)
	s.restorePermissionsAfterFailedUpgrade(id, "2.0.0", `["platform.apps.call"]`)
	if got := get(); got != `["platform.apps.call","platform.files.write"]` {
		t.Fatalf("permissions of the version that took effect were removed: %s", got)
	}
}

// A second build request for an install that is already building gets a
// distinct answer, so its caller does not apply its own follow-up steps.
func TestInstallFromSourceReportsABuildInFlight(t *testing.T) {
	s := newTestServer(t)
	s.installedApps = NewInstalledAppsRegistry()
	s.localApps = NewLocalSupervisor(t.TempDir())
	id := seedRunningInstall(t, s, "in-flight", "", sdk.Manifest{Name: "in-flight", Version: "1"}, nil)
	if !s.localApps.acquireInstall(id) {
		t.Fatal("could not claim the install")
	}
	defer s.localApps.releaseInstall(id)
	m := &sdk.Manifest{Name: "in-flight", Version: "2", Runtime: sdk.Runtime{Kind: "source"}}
	if err := s.installFromSource(id, m, "", nil); !errors.Is(err, errInstallInFlight) {
		t.Fatalf("got %v, want errInstallInFlight", err)
	}
}
