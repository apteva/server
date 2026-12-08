package main

import (
	"encoding/json"
	"errors"
	"log"
	"time"

	sdk "github.com/apteva/app-sdk"
)

// An upgrade request checks that the install is free before it saves
// anything (handleUpgradeApp). Two requests can still pass that check
// together, and other operations take the install too (a crash restart, a
// dependency install). The request that loses must not be dropped: its
// version is already saved on the install and the caller was told 202.
// It waits for the install and then builds.

// upgradeInFlightWait is how long one wait for a busy install may last.
var upgradeInFlightWait = 10 * time.Minute

// upgradeInFlightAttempts is how many times the build is tried before the
// upgrade is given up and its saved state removed.
const upgradeInFlightAttempts = 3

// errUpgradeNothingToDo is buildSourceUpgrade's answer when the request has
// no build left to run and nothing to clean up: the install already runs the
// requested version, or the server is handing off and the next start builds
// what is saved.
var errUpgradeNothingToDo = errors.New("upgrade needs no build from this request")

// buildSourceUpgrade builds and activates a staged source upgrade. It returns
// nil when this call activated the version, errUpgradeNothingToDo when there
// is nothing more to do, errInstallInFlight when the install never came free,
// and the build's own error otherwise.
func (s *Server) buildSourceUpgrade(installID int64, live *sdk.Manifest, projectID string, cfg map[string]string, components appComponentDeclarations) error {
	for attempt := 1; ; attempt++ {
		// The build slot is held only while building, never while waiting
		// for another operation that may itself need a slot.
		release := s.localApps.acquireRuntimeBuildSlot(live)
		err := s.installFromSource(installID, live, projectID, cfg)
		release()
		if !errors.Is(err, errInstallInFlight) {
			return err
		}
		if _, handoff := s.localApps.installBusy(installID); handoff {
			return errUpgradeNothingToDo
		}
		if attempt >= upgradeInFlightAttempts {
			return err
		}
		log.Printf("[APPS] upgrade install=%d to %s waits for the operation in progress", installID, live.Version)
		wait := time.NewTimer(upgradeInFlightWait)
		select {
		case <-s.localApps.installIdle(installID):
		case <-wait.C:
		}
		wait.Stop()

		var version, pending string
		if err := s.store.dbQueryRow(
			`SELECT version, COALESCE(pending_manifest_json,'') FROM app_installs WHERE id=?`, installID,
		).Scan(&version, &pending); err != nil {
			// Uninstalled meanwhile.
			return errUpgradeNothingToDo
		}
		if version == live.Version && pending == "" {
			// The other operation was the same upgrade.
			return errUpgradeNothingToDo
		}
		// The other operation cleared what this request saved when it
		// finished. Save it again so the install shows the upgrade while
		// it builds, and a restart would resume it.
		s.updateAppCatalogMetadataByName(live.Name, live)
		if err := s.stageAppUpgrade(installID, live, components); err != nil {
			log.Printf("[APPS] upgrade install=%d to %s could not be saved again: %v", installID, live.Version, err)
			return errInstallInFlight
		}
		s.store.dbExec(`UPDATE app_installs SET status_message=? WHERE id=?`, runtimeQueuedMessage(live), installID)
	}
}

// abandonStagedUpgrade removes an upgrade that was saved on the install but
// will not be built, so the install stops showing as upgrading. It only
// touches the row while it still holds this upgrade.
func (s *Server) abandonStagedUpgrade(installID int64, live *sdk.Manifest, previousPermissionsJSON string) {
	pending, err := json.Marshal(live)
	if err != nil {
		return
	}
	status := "error"
	if s.localApps != nil && s.localApps.currentProc(installID) != nil && s.localApps.verifyCurrentProc(installID, 5*time.Second) {
		status = "running"
	}
	message := "upgrade to " + live.Version + " did not start: another operation on this app was still running. Send the upgrade again."
	res, err := s.store.dbExec(
		`UPDATE app_installs SET status=?, status_message='', error_message=?, pending_manifest_json=''
		 WHERE id=? AND pending_manifest_json=?`,
		status, message, installID, string(pending))
	if err != nil {
		log.Printf("[APPS] abandon upgrade install=%d: %v", installID, err)
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return
	}
	log.Printf("[APPS] upgrade install=%d to %s abandoned: install stayed busy", installID, live.Version)
	s.restorePermissionsAfterFailedUpgrade(installID, live.Version, previousPermissionsJSON)
}
