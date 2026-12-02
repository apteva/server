package main

import (
	"strings"
	"testing"
	"time"

	sdk "github.com/apteva/app-sdk"
)

func crashRestartFixture(t *testing.T) (*Server, *LocalSupervisor, int64, string) {
	t.Helper()
	bin := buildLocalSidecarFixture(t)
	s := newTestServer(t)
	s.installedApps = NewInstalledAppsRegistry()
	sup := NewLocalSupervisor(t.TempDir())
	s.localApps = sup
	sup.onProcessExit = s.localProcessExited
	sup.onProcessCrash = s.localProcessCrashed
	t.Cleanup(func() { sup.StopAll(time.Second) })

	const name = "crash-restart-fixture"
	manifest := sdk.Manifest{Name: name, Version: "1", Runtime: sdk.Runtime{HealthCheck: "/health"}}
	id := seedRunningInstall(t, s, name, "", manifest, nil)
	spec := localSidecarSpec(t, id, name, bin, 0, nil)
	if err := sup.activate(spec, 5*time.Second); err != nil {
		t.Fatal(err)
	}
	if err := sup.persistReadyProcess(id, spec.httpPort, func(pid int) error {
		return s.updateLocalInstallRuntime(id, pid, int64(spec.httpPort))
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.store.db.Exec("UPDATE app_installs SET local_bin_path=? WHERE id=?", bin, id); err != nil {
		t.Fatal(err)
	}
	s.LoadInstalledApps()
	return s, sup, id, bin
}

func withFastCrashRestarts(t *testing.T, delays ...time.Duration) {
	t.Helper()
	previous := crashRestartDelays
	crashRestartDelays = delays
	t.Cleanup(func() { crashRestartDelays = previous })
}

func waitForInstall(t *testing.T, s *Server, id int64, what string, ok func(status string, pid int, message string) bool) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	var status, message string
	var pid int
	for time.Now().Before(deadline) {
		if err := s.store.db.QueryRow("SELECT status, local_pid, COALESCE(error_message,'') FROM app_installs WHERE id=?", id).Scan(&status, &pid, &message); err != nil {
			t.Fatal(err)
		}
		if ok(status, pid, message) {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("%s: install stayed at status=%q pid=%d message=%q", what, status, pid, message)
}

// A sidecar that dies on its own comes back without anyone touching it.
func TestCrashedLocalSidecarIsRestarted(t *testing.T) {
	withFastCrashRestarts(t, 50*time.Millisecond, 50*time.Millisecond)
	s, sup, id, _ := crashRestartFixture(t)
	crashed := sup.currentProc(id)
	oldPID := crashed.cmd.Process.Pid

	stopSidecarFixture(t, crashed) // SIGKILL from outside: nobody asked

	waitForInstall(t, s, id, "restart after crash", func(status string, pid int, _ string) bool {
		return status == "running" && pid != 0 && pid != oldPID
	})
	if got := sup.PID(id); got == 0 || got == oldPID {
		t.Fatalf("supervisor tracks pid %d after the restart (old %d)", got, oldPID)
	}
	// The runtime row is written before the registry reloads, so give the
	// route the same window the restart itself had.
	deadline := time.Now().Add(5 * time.Second)
	for {
		if app := s.installedApps.Get(id); app != nil && app.SidecarURL != "" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the restarted sidecar is not routable")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// Stopping a sidecar on purpose is not a crash.
func TestRequestedStopIsNotRestarted(t *testing.T) {
	withFastCrashRestarts(t, 20*time.Millisecond)
	s, sup, id, _ := crashRestartFixture(t)
	if err := sup.Stop(id); err != nil {
		t.Fatal(err)
	}
	time.Sleep(500 * time.Millisecond)
	if pid := sup.PID(id); pid != 0 {
		t.Fatalf("a stopped sidecar was started again (pid %d)", pid)
	}
	s.crashRestarts.mu.Lock()
	tracked := len(s.crashRestarts.installs)
	s.crashRestarts.mu.Unlock()
	if tracked != 0 {
		t.Fatal("a requested stop was counted as a crash")
	}
}

// An install that cannot start again is tried a fixed number of times, then
// left in error with the reason saying so.
func TestCrashRestartGivesUpAfterItsAttempts(t *testing.T) {
	withFastCrashRestarts(t, 20*time.Millisecond, 20*time.Millisecond)
	s, sup, id, _ := crashRestartFixture(t)
	// The binary is gone: every restart fails.
	if _, err := s.store.db.Exec("UPDATE app_installs SET local_bin_path=? WHERE id=?", "/nonexistent/sidecar", id); err != nil {
		t.Fatal(err)
	}
	stopSidecarFixture(t, sup.currentProc(id))

	waitForInstall(t, s, id, "give up", func(status string, _ int, message string) bool {
		return status == "error" && strings.Contains(message, "automatic restart gave up after 2 attempts")
	})
	if pid := sup.PID(id); pid != 0 {
		t.Fatalf("a process is running after giving up (pid %d)", pid)
	}
}

func TestCrashRestartAttemptsResetAfterAQuietPeriod(t *testing.T) {
	withFastCrashRestarts(t, time.Second, 2*time.Second)
	var c crashRestarter
	start := time.Now()
	if attempt, delay, ok := c.next(7, start); !ok || attempt != 1 || delay != time.Second {
		t.Fatalf("first: attempt=%d delay=%s ok=%v", attempt, delay, ok)
	}
	if _, _, ok := c.next(7, start); ok {
		t.Fatal("a second attempt was handed out while the first is waiting")
	}
	c.finish(7, true, start)
	if attempt, delay, ok := c.next(7, start.Add(time.Minute)); !ok || attempt != 2 || delay != 2*time.Second {
		t.Fatalf("second crash soon after: attempt=%d delay=%s ok=%v", attempt, delay, ok)
	}
	c.finish(7, true, start.Add(time.Minute))
	if _, _, ok := c.next(7, start.Add(2*time.Minute)); ok {
		t.Fatal("attempts were handed out past the limit")
	}
	if attempt, _, ok := c.next(7, start.Add(time.Minute+crashRestartQuiet)); !ok || attempt != 1 {
		t.Fatalf("after a quiet period: attempt=%d ok=%v, want a fresh first attempt", attempt, ok)
	}
}
