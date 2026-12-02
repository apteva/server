package main

import (
	"fmt"
	"log"
	"strings"
	"sync"
	"time"
)

// A local app process that dies on its own is started again, a few times,
// with a growing pause. Before this, the install stayed in "error" until
// someone changed its settings or restarted the server.
//
// Only an exit nobody asked for counts: the supervisor reports it when the
// process was the install's current, ready one and no stop, upgrade or
// server shutdown was under way. Managed runtimes have their own recovery
// (apps_runtime_monitor.go).

// crashRestartDelays is the pause before each attempt. After the last one
// fails the install is left in error, with the reason saying so.
var crashRestartDelays = []time.Duration{
	2 * time.Second, 10 * time.Second, 30 * time.Second, 2 * time.Minute, 5 * time.Minute,
}

// A process that ran this long before crashing starts from the first delay
// again: it is a new problem, not the same start-up failure repeating.
var crashRestartQuiet = 10 * time.Minute

const localSidecarExitedPrefix = "Local sidecar exited"

type crashRestartState struct {
	attempts  int
	lastStart time.Time // when the last automatic restart succeeded
	pending   bool
}

type crashRestarter struct {
	mu       sync.Mutex
	installs map[int64]*crashRestartState
}

// next claims the next attempt for an install and returns its number
// (1-based) and delay. ok is false when an attempt is already waiting or
// the attempts are used up.
func (c *crashRestarter) next(installID int64, now time.Time) (attempt int, delay time.Duration, ok bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.installs == nil {
		c.installs = make(map[int64]*crashRestartState)
	}
	st := c.installs[installID]
	if st == nil {
		st = &crashRestartState{}
		c.installs[installID] = st
	}
	if st.pending {
		return 0, 0, false
	}
	if !st.lastStart.IsZero() && now.Sub(st.lastStart) >= crashRestartQuiet {
		st.attempts = 0
	}
	if st.attempts >= len(crashRestartDelays) {
		return st.attempts, 0, false
	}
	delay = crashRestartDelays[st.attempts]
	st.attempts++
	st.pending = true
	return st.attempts, delay, true
}

func (c *crashRestarter) finish(installID int64, started bool, now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if st := c.installs[installID]; st != nil {
		st.pending = false
		if started {
			st.lastStart = now
		}
	}
}

// forget drops an install's history, so a restart someone asked for gives
// it a fresh set of attempts.
func (c *crashRestarter) forget(installID int64) {
	c.mu.Lock()
	delete(c.installs, installID)
	c.mu.Unlock()
}

// localProcessCrashed is the supervisor's report of an exit nobody asked for.
func (s *Server) localProcessCrashed(installID int64) {
	attempt, delay, ok := s.crashRestarts.next(installID, time.Now())
	if !ok {
		if attempt >= len(crashRestartDelays) {
			s.noteCrashRestartGaveUp(installID)
		}
		return
	}
	log.Printf("[APPS-LOCAL] install=%d exited unexpectedly; restart attempt %d of %d in %s", installID, attempt, len(crashRestartDelays), delay)
	go func() {
		time.Sleep(delay)
		started, err := s.restartCrashedLocalInstall(installID)
		s.crashRestarts.finish(installID, started, time.Now())
		if err != nil {
			log.Printf("[APPS-LOCAL] install=%d automatic restart attempt %d failed: %v", installID, attempt, err)
			// A start that fails never reaches the reaper's report, so ask
			// for the next attempt here.
			if s.crashedLocalInstallWaiting(installID) {
				s.localProcessCrashed(installID)
			}
		}
	}()
}

// crashedLocalInstallWaiting reports whether the install is still down for
// a start-up or crash reason: not stopped, disabled, removed, upgraded or
// already started again by someone else.
func (s *Server) crashedLocalInstallWaiting(installID int64) bool {
	if s.localApps == nil || s.localApps.isStopping() {
		return false
	}
	var status string
	var managed int
	var pending string
	err := s.store.dbQueryRow(
		`SELECT status, runtime_managed, COALESCE(pending_manifest_json,'') FROM app_installs WHERE id=?`, installID,
	).Scan(&status, &managed, &pending)
	return err == nil && status == "error" && managed == 0 && pending == ""
}

func (s *Server) restartCrashedLocalInstall(installID int64) (started bool, err error) {
	if !s.crashedLocalInstallWaiting(installID) {
		return false, nil
	}
	if err := s.RespawnLocalInstall(installID, appRestartAudit{Reason: "crash_recovery"}); err != nil {
		return false, err
	}
	log.Printf("[APPS-LOCAL] install=%d restarted after an unexpected exit", installID)
	return true, nil
}

func (s *Server) noteCrashRestartGaveUp(installID int64) {
	note := fmt.Sprintf(" (automatic restart gave up after %d attempts)", len(crashRestartDelays))
	var current string
	if err := s.store.dbQueryRow(`SELECT COALESCE(error_message,'') FROM app_installs WHERE id=? AND status='error'`, installID).Scan(&current); err != nil {
		return
	}
	if strings.Contains(current, note) {
		return
	}
	_, _ = s.store.dbExec(`UPDATE app_installs SET error_message=? WHERE id=? AND status='error'`, current+note, installID)
	log.Printf("[APPS-LOCAL] install=%d keeps crashing; automatic restart gave up after %d attempts", installID, len(crashRestartDelays))
}
