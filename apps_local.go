package main

// Local-spawn supervisor for the Apteva Apps system.
//
// When apteva-server runs in single-host mode (no orchestrator
// configured, or APTEVA_APP_LOCAL=1), this file owns the lifecycle of
// installed apps as native subprocesses:
//
//	install → download manifest.runtime.binaries[<os>-<arch>] → cache →
//	          pick free port → spawn → poll /health → mark running →
//	          register sidecar URL in InstalledAppsRegistry
//
//	uninstall → SIGTERM the pid → wait → reap
//
//	restart server → re-spawn every install whose status='running' but
//	                 whose pid is dead (process didn't survive the restart)
//
// No Docker. The model matches WordPress's "drop a plugin file in,
// activate it" feel except the unit is a Go binary, not a PHP file,
// and lives in its own process.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	sdk "github.com/apteva/app-sdk"
)

// terminateProc kills a captured proc handle without touching any
// supervisor map. Used by both Stop() and
// RetireOld() (after deleting from pending). Group-signal — see Stop()
// for the rationale on -pgid vs single-pid.
func terminateProc(p *localProc, grace time.Duration) error {
	if p == nil {
		return nil
	}
	select {
	case <-p.done:
		return nil
	default:
	}
	if p.cmd == nil || p.cmd.Process == nil || p.done == nil {
		return errors.New("cannot confirm process exit: missing process or reap handle")
	}
	pid := p.cmd.Process.Pid
	p.terminating.Store(true)
	termErr := signalLocalProcHandle(p, syscall.SIGTERM)
	select {
	case <-p.done:
		return nil
	case <-time.After(grace):
		killErr := signalLocalProcHandle(p, syscall.SIGKILL)
		select {
		case <-p.done:
			return nil
		case <-time.After(2 * time.Second):
			return errors.Join(fmt.Errorf("pid=%d did not report exit after SIGKILL", pid), termErr, killErr)
		}
	}
}

func signalLocalProc(pid int, sig syscall.Signal) error {
	pgid, err := syscall.Getpgid(pid)
	if err == nil && pgid > 0 {
		if err := syscall.Kill(-pgid, sig); err == nil {
			return nil
		}
	}
	if p, err := os.FindProcess(pid); err == nil {
		return p.Signal(sig)
	} else {
		return err
	}
}

// LocalSupervisor tracks running app subprocesses keyed by install id.
// One instance per Server, created in startup before LoadInstalledApps.
//
// Three concurrency primitives govern the install pipeline:
//
//   - buildMu — per-(app,version) lock. Held across clone + build +
//     spawn so two installs of the SAME app+version (e.g. one project
//     install + one global install of the same app) serialize cleanly
//     instead of racing on shared cache-dir paths (src/, bin, the
//     two gocache/gomodcache dirs).
//   - installSem — global concurrency cap. Buffered channel sized by
//     APTEVA_INSTALL_CONCURRENCY (default 2 on a typical laptop).
//     Acquired AFTER the per-app lock so the FIFO queue is fair
//     across apps. Different apps still serialize through this layer
//     — that's the point: each `go build` peaks ~1.0–1.5 GB RSS, so
//     uncapped fan-out OOMs the host.
//   - inflight — per-install_id "already running" guard. Stops a
//     second goroutine for the same install row from racing with the
//     first (retry-on-error, dep recursion, accidental double-call).
type LocalSupervisor struct {
	cacheDir string
	// Configured at construction, before installs can run. Persistence must
	// succeed before an exclusive cutover makes the old route unavailable.
	beforeExclusiveStop func(installID int64) error
	afterExclusiveSpawn func(installID int64, pid int) error
	onProcessExit       func(installID int64, pid, port int, err error)
	// onProcessCrash reports an exit nobody asked for: the process was the
	// install's current, ready one, and no stop or shutdown was under way.
	onProcessCrash func(installID int64)

	mu    sync.Mutex
	procs map[int64]*localProc
	// stopping is set by StopAll during process shutdown. It prevents a
	// concurrent install/update goroutine from spawning a fresh sidecar
	// after StopAll has already drained the maps.
	stopping bool

	buildMuG sync.Mutex
	buildMu  map[string]*sync.Mutex

	inflightG sync.Mutex
	handoff   bool
	inflight  map[int64]chan struct{} // closed when the install is released

	installSem chan struct{}

	// pending — old proc handles captured during a blue-green spawn,
	// awaiting RetireOld() from the caller after it has updated the
	// DB + refreshed the in-memory registry. Old keeps serving until
	// retire fires; this is what gives us zero-downtime upgrades.
	pendingMu sync.Mutex
	pending   map[int64]*localProc

	// fixedPorts coordinates exclusive raw host listeners across every local
	// installation. installFixedPorts is the committed set for the currently
	// active manifest; fixedPorts may additionally contain ports provisionally
	// held by an in-flight or boot-resumed upgrade.
	portMu            sync.Mutex
	fixedPorts        map[fixedPortKey]fixedPortReservation
	installFixedPorts map[int64]map[fixedPortKey]struct{}
}

type localProc struct {
	cmd       *exec.Cmd
	port      int
	logfile   io.Closer
	done      chan struct{}
	ready     bool // guarded by LocalSupervisor.mu
	stoppedAt time.Time
	// terminating is set before the supervisor signals the process, so its
	// reaper can tell a requested stop from a crash.
	terminating atomic.Bool
	spec        activationSpec
	identity    *runtimeProcessIdentity // non-child processes owned by the stable host
}

const appSidecarLogMaxBytes int64 = 16 << 20

// NewLocalSupervisor returns a supervisor whose binary cache lives at
// cacheDir (typically ~/.apteva/apps). Concurrency cap reads from
// APTEVA_INSTALL_CONCURRENCY (default 2).
func NewLocalSupervisor(cacheDir string) *LocalSupervisor {
	_ = os.MkdirAll(cacheDir, 0755)
	n := envInstallConcurrency()
	return &LocalSupervisor{
		cacheDir:          cacheDir,
		procs:             map[int64]*localProc{},
		buildMu:           map[string]*sync.Mutex{},
		inflight:          map[int64]chan struct{}{},
		installSem:        make(chan struct{}, n),
		pending:           map[int64]*localProc{},
		fixedPorts:        map[fixedPortKey]fixedPortReservation{},
		installFixedPorts: map[int64]map[fixedPortKey]struct{}{},
	}
}

// envInstallConcurrency returns APTEVA_INSTALL_CONCURRENCY parsed as
// an int, clamped to [1, 16]. Default 2 — a Mac laptop comfortably
// handles two concurrent `go build`s; Pi/low-RAM users can drop it
// to 1 if a single build is already pegging memory.
func envInstallConcurrency() int {
	const dflt = 2
	v := os.Getenv("APTEVA_INSTALL_CONCURRENCY")
	if v == "" {
		return dflt
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 1 {
		log.Printf("[APPS-LOCAL] APTEVA_INSTALL_CONCURRENCY=%q invalid; using default %d", v, dflt)
		return dflt
	}
	if n > 16 {
		n = 16
	}
	return n
}

// lockApp returns a release function for the per-(app,version) mutex.
// Held across the install pipeline (clone → build → spawn). Two
// installs of the same app+version serialize; different apps don't
// share keys so they don't block each other here.
func (sup *LocalSupervisor) lockApp(name, version string) func() {
	key := name + "@" + version
	sup.buildMuG.Lock()
	m, ok := sup.buildMu[key]
	if !ok {
		m = &sync.Mutex{}
		sup.buildMu[key] = m
	}
	sup.buildMuG.Unlock()
	m.Lock()
	return m.Unlock
}

// acquireInstall reserves the install_id slot. Returns false if the
// id is already in flight — caller should bail without touching the
// row, since the in-flight goroutine will finish and update the
// install state.
func (sup *LocalSupervisor) acquireInstall(id int64) bool {
	sup.inflightG.Lock()
	defer sup.inflightG.Unlock()
	if sup.handoff {
		return false
	}
	if _, busy := sup.inflight[id]; busy {
		return false
	}
	sup.inflight[id] = make(chan struct{})
	return true
}

func (sup *LocalSupervisor) releaseInstall(id int64) {
	sup.inflightG.Lock()
	if done, ok := sup.inflight[id]; ok {
		close(done)
		delete(sup.inflight, id)
	}
	sup.inflightG.Unlock()
}

// installBusy reports why acquireInstall would refuse right now: busy when
// another operation holds the install, handoff when the server is handing
// over to its replacement and starts nothing new. During a handoff the work
// is not lost: an upgrade already saved on the install is resumed by the
// next start.
func (sup *LocalSupervisor) installBusy(id int64) (busy, handoff bool) {
	sup.inflightG.Lock()
	defer sup.inflightG.Unlock()
	_, busy = sup.inflight[id]
	return busy, sup.handoff
}

// installIdle returns a channel that is closed when the operation holding
// the install releases it. It is already closed when nothing holds it.
func (sup *LocalSupervisor) installIdle(id int64) <-chan struct{} {
	sup.inflightG.Lock()
	defer sup.inflightG.Unlock()
	if done, ok := sup.inflight[id]; ok {
		return done
	}
	idle := make(chan struct{})
	close(idle)
	return idle
}

// acquireBuildSlot blocks until a global build slot is available,
// returning a release function. Used to cap concurrent go-build
// processes (memory governor).
func (sup *LocalSupervisor) acquireBuildSlot() func() {
	sup.installSem <- struct{}{}
	return func() { <-sup.installSem }
}

// localPlatform returns the manifest binaries[] key for this host:
// "<goos>-<goarch>" e.g. "linux-amd64", "darwin-arm64". Matches the
// schema apps publish in their manifest.
func hasLocalArtifact(m *sdk.Manifest) bool {
	_, ok := m.Runtime.Artifacts[localPlatform()]
	return ok
}

// Downloads do not consume compiler slots or wait behind source builds.
func (sup *LocalSupervisor) acquireRuntimeBuildSlot(m *sdk.Manifest) func() {
	if hasLocalArtifact(m) {
		return func() {}
	}
	return sup.acquireBuildSlot()
}

func runtimeQueuedMessage(m *sdk.Manifest) string {
	if hasLocalArtifact(m) {
		return "Preparing prebuilt app…"
	}
	return "Queued — waiting for a build slot"
}

func localPlatform() string { return runtime.GOOS + "-" + runtime.GOARCH }

// Install resolves the binary URL from the manifest, downloads + caches
// it, picks a free port, spawns the child with the platform's env, and
// polls /health until the sidecar is ready or a 30s deadline elapses.
//
// Returns the spawned port + bin path so the caller can persist them
// in app_installs. On any failure, leaves no orphan child.
func (sup *LocalSupervisor) Install(installID int64, m *sdk.Manifest, env map[string]string) (port int, binPath string, err error) {
	if err := validateAppRuntimeCompatibility(m, Version); err != nil {
		return 0, "", err
	}
	if _, ok := m.Runtime.Artifacts[localPlatform()]; ok {
		binPath, err = sup.fetchAppArtifact(m, nil)
		if err != nil {
			return 0, "", err
		}
		port, err = sup.startBuiltSource(installID, m, binPath, env, func(string) {})
		return port, binPath, err
	}
	bin, ok := m.Runtime.Binaries[localPlatform()]
	if !ok {
		return 0, "", fmt.Errorf("manifest has no binary for %s — author needs to publish a release for this platform", localPlatform())
	}
	binPath, err = sup.fetchBinary(m.Name, m.Version, bin)
	if err != nil {
		return 0, "", err
	}
	port, err = freePort()
	if err != nil {
		return 0, "", err
	}
	spec, err := newActivationSpec(installID, m, binPath, port, env)
	if err != nil {
		return 0, "", err
	}
	if err := sup.activate(spec, 30*time.Second); err != nil {
		return 0, "", err
	}
	return port, binPath, nil
}

// Restart re-spawns an install that's already in the DB — used at boot
// to re-attach to apps the supervisor no longer holds in memory (server
// restart, child died across restart).
func (sup *LocalSupervisor) Restart(installID int64, m *sdk.Manifest, port int, binPath string, env map[string]string) error {
	if digest := filepath.Base(filepath.Dir(binPath)); validArtifactDigest(digest) && filepath.Base(filepath.Dir(filepath.Dir(binPath))) == "artifacts" {
		if selected, ok := m.Runtime.Artifacts[localPlatform()]; !ok || !strings.EqualFold(selected.SHA256, digest) {
			return errors.New("cached artifact does not match installed manifest")
		}
		if err := verifyAppArtifact(filepath.Dir(binPath), digest, m); err != nil {
			return err
		}
	}
	if binPath == "" || port == 0 {
		return fmt.Errorf("no cached bin/port — re-install needed")
	}
	if _, err := os.Stat(binPath); err != nil {
		return fmt.Errorf("cached binary missing at %s: %w", binPath, err)
	}
	// Callers may pass a persisted environment carrying resource paths from
	// an older server. The exact executable decides where its UI and
	// migrations are, for source packages and artifacts alike.
	if env == nil {
		env = map[string]string{}
	}
	if err := applyPackagedResourceEnv(installID, m, binPath, env); err != nil {
		return err
	}
	spec, err := newActivationSpec(installID, m, binPath, port, env)
	if err != nil {
		return err
	}
	return sup.activate(spec, 30*time.Second)
}

func (sup *LocalSupervisor) isStopping() bool {
	sup.mu.Lock()
	defer sup.mu.Unlock()
	return sup.stopping
}

// Stop sends SIGTERM, waits up to 5s, then SIGKILL.
func (sup *LocalSupervisor) Stop(installID int64) error {
	p := sup.currentProc(installID)
	if err := terminateProc(p, 5*time.Second); err != nil {
		return err
	}
	sup.mu.Lock()
	if sup.procs[installID] == p {
		delete(sup.procs, installID)
	}
	sup.mu.Unlock()
	return nil
}

// RetireOld terminates the previous-version sidecar that spawn()
// captured during a blue-green upgrade. Caller invokes this AFTER
// updating the DB + refreshing the in-memory registry, so by the
// time old dies no traffic is going to it. Safe no-op when there's
// no pending retire (every fresh-install path).
func (sup *LocalSupervisor) RetireOld(installID int64, grace time.Duration) {
	sup.pendingMu.Lock()
	p := sup.pending[installID]
	sup.pendingMu.Unlock()
	if p != nil {
		log.Printf("[APPS-LOCAL] retiring old sidecar install=%d pid=%d (blue-green handoff complete)",
			installID, p.cmd.Process.Pid)
	}
	drainOldFunctions(p)
	if err := terminateProc(p, grace); err != nil {
		log.Printf("[APPS-LOCAL] retire install=%d: %v", installID, err)
		return
	}
	sup.pendingMu.Lock()
	if sup.pending[installID] == p {
		delete(sup.pending, installID)
	}
	sup.pendingMu.Unlock()
}

// rollbackToOld is the failure-path counterpart to a successful
// blue-green spawn: when waitHealthy on the new sidecar fails, the
// caller has already Stop()'d the new (it was in procs[installID]).
// We then move the captured old back into procs so it remains the
// supervisor's tracked process for this install — old is still
// alive (we never killed it) and the DB still points at its port,
// so traffic keeps flowing as if the upgrade had never been attempted.
func (sup *LocalSupervisor) rollbackToOld(installID int64) *localProc {
	sup.pendingMu.Lock()
	p := sup.pending[installID]
	delete(sup.pending, installID)
	sup.pendingMu.Unlock()
	if p == nil {
		return nil
	}
	sup.mu.Lock()
	sup.procs[installID] = p
	sup.mu.Unlock()
	log.Printf("[APPS-LOCAL] rolled back to previous sidecar install=%d pid=%d (new failed health)",
		installID, p.cmd.Process.Pid)
	return p
}

// PID returns the OS pid of the running child for this install, or 0.
func (sup *LocalSupervisor) PID(installID int64) int {
	sup.mu.Lock()
	defer sup.mu.Unlock()
	p := sup.procs[installID]
	if p == nil || p.cmd == nil || p.cmd.Process == nil {
		return 0
	}
	return p.cmd.Process.Pid
}

// --- internals -------------------------------------------------------------

func (sup *LocalSupervisor) fetchBinary(name, version, url string) (string, error) {
	dir := filepath.Join(sup.cacheDir, name, version)
	bin := filepath.Join(dir, "bin")
	if _, err := os.Stat(bin); err == nil {
		// Already cached. Trust the cache — version-pinned URLs are
		// expected to be immutable; user can clear ~/.apteva/apps to
		// force re-download.
		return bin, nil
	}
	if err := os.MkdirAll(dir, 0755); err != nil {
		return "", err
	}
	log.Printf("[APPS-LOCAL] fetching %s@%s from %s", name, version, url)
	// file:// URLs are honoured for local-only testing — useful before
	// a release exists. http(s):// is the production path.
	var src io.ReadCloser
	if filepath.IsAbs(url) || (len(url) > 7 && url[:7] == "file://") {
		path := url
		if len(url) > 7 && url[:7] == "file://" {
			path = url[7:]
		}
		f, err := os.Open(path)
		if err != nil {
			return "", fmt.Errorf("open file %q: %w", path, err)
		}
		src = f
	} else {
		client := &http.Client{Timeout: 5 * time.Minute}
		resp, err := client.Get(url)
		if err != nil {
			return "", fmt.Errorf("fetch %s: %w", url, err)
		}
		if resp.StatusCode != 200 {
			resp.Body.Close()
			return "", fmt.Errorf("fetch %s: http %d", url, resp.StatusCode)
		}
		src = resp.Body
	}
	defer src.Close()
	tmp := bin + ".part"
	out, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0755)
	if err != nil {
		return "", err
	}
	if _, err := io.Copy(out, src); err != nil {
		out.Close()
		os.Remove(tmp)
		return "", fmt.Errorf("download body: %w", err)
	}
	out.Close()
	if err := os.Rename(tmp, bin); err != nil {
		return "", err
	}
	if err := os.Chmod(bin, 0755); err != nil {
		return "", err
	}
	return bin, nil
}

func (sup *LocalSupervisor) spawn(spec activationSpec) error {
	installID, appName, bin, port, env := spec.installID, spec.appName, spec.binPath, spec.httpPort, spec.env
	// Blue-green: if there's a live process already tracked for this
	// install_id (always true on the upgrade path — BuildFromSource
	// re-enters spawn with a fresh bin), DON'T stop it here. We
	// capture it into `pending` AFTER cmd.Start() succeeds (below),
	// so a Start failure doesn't pollute pending and we don't lose
	// OLD on a doomed exec.
	dir := filepath.Dir(bin)
	dataDir := filepath.Join(dir, "data")
	_ = os.MkdirAll(dataDir, 0755)
	uiDir := filepath.Join(dir, "ui") // empty unless the app populated it; SDK no-ops if missing
	_ = os.MkdirAll(uiDir, 0755)
	// Per-install persistent DB dir, kept OUTSIDE the version dir so
	// an upgrade rebuild lands in a fresh <version>/ folder without
	// nuking the app's data. Layout:
	//   <appsRoot>/<name>/data/<install-id>/app.db
	// Resolve from the app root, independent of the runtime package layout.
	persistentRoot := filepath.Join(sup.cacheDir, appName, "data", strconv.FormatInt(installID, 10))
	_ = os.MkdirAll(persistentRoot, 0755)
	dbPath := filepath.Join(persistentRoot, "app.db")
	logPath := filepath.Join(dir, "stderr.log")
	logf, err := newRotatingLogFile(logPath, appSidecarLogMaxBytes)
	if err != nil {
		return err
	}
	cmd := exec.CommandContext(context.Background(), bin)
	if pidFile := env["APTEVA_RUNTIME_PID_FILE"]; pidFile != "" {
		cmd = exec.CommandContext(context.Background(), "/bin/sh", "-c", `umask 077; printf '%s\n' "$$" > "$1" || exit 125; exec "$2"`, "apteva-managed-runtime", pidFile, bin)
	}

	cmd.Dir = dataDir
	iso, isoErr := appIsolationFor(appName, installID)
	if isoErr == nil {
		isoErr = prepareAppIsolationLayout(iso, sup.cacheDir, bin, persistentRoot, logPath, env["APTEVA_RUNTIME_PID_FILE"])
	}
	if isoErr != nil {
		logf.Close()
		return isoErr
	}
	if iso.Enabled {
		// The shared <version>/data dir would mix installs of the same app
		// version under different users; each install works in its own dir.
		cmd.Dir = persistentRoot
	}
	overrides := make(map[string]string, len(env)+3)
	overrides["APTEVA_APP_PORT"] = fmt.Sprintf("%d", port)
	overrides["DB_PATH"] = dbPath
	// Writable per-install dir for any persistent file the app needs
	// outside its DB (blobs, cloned repos, generated artifacts, …) —
	// same dir AppDB lives in. The SDK surfaces this via ctx.DataDir()
	// so apps stop hardcoding paths like "/data/foo" that only exist
	// inside container deployments.
	for k, v := range env {
		overrides[k] = v
	}
	overrides["APTEVA_DATA_DIR"] = persistentRoot
	if iso.Enabled {
		if _, set := env["HOME"]; !set {
			// The server's HOME is not writable by the app user; tools that
			// keep caches or profiles under $HOME (Go, Chrome) land here.
			overrides["HOME"] = persistentRoot
		}
		log.Printf("[APPS] %s install=%d runs as uid=%d gid=%d", appName, installID, iso.UID, iso.GID)
	}
	inherited := childBaseEnv(os.Environ(), childEnvApp, appName)
	if withheld := withheldChildEnvNames(os.Environ(), inherited); len(withheld) > 0 {
		log.Printf("[APPS] %s: not forwarding %d server environment variable(s) (allow with APTEVA_CHILD_ENV_ALLOW): %s", appName, len(withheld), strings.Join(withheld, ","))
	}
	cmd.Env = childEnvWithOverrides(inherited, overrides)
	if os.Getenv("APTEVA_HOST_SOCKET") != "" {
		logf.Close()
		return sup.spawnHosted(spec, cmd, logPath, iso)
	}
	// One writer drains stdout and stderr; a failing log sink is reported
	// once and never closes the child's pipes.
	output := &sidecarLogWriter{sink: logf, report: func(err error) {
		log.Printf("[APPS-LOCAL] log write failed install=%d path=%s: %v", installID, logPath, err)
	}}
	cmd.Stdout, cmd.Stderr = output, output
	// Setpgid puts the child into a new process group with itself as
	// the leader. Two reasons:
	//   1. Lets us kill the entire subtree (sidecar + any chromedp
	//      Chrome / external helpers it spawns) with one signal —
	//      `syscall.Kill(-pgid, SIGTERM)` — at shutdown time.
	//   2. Detaches the child's pgid from apteva-server's, so a
	//      Ctrl+C in the parent's terminal doesn't get delivered to
	//      every sidecar before our own shutdown handler runs (we
	//      want to stop apps cleanly, not have them die mid-flush).
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	iso.apply(cmd)
	releaseResources, resourceErr := configureLocalProcessResources(cmd, overrides)
	if resourceErr != nil {
		logf.Close()
		return resourceErr
	}
	if err := cmd.Start(); err != nil {
		releaseResources()
		logf.Close()
		return fmt.Errorf("spawn %s: %w", appName, err)
	}
	log.Printf("[APPS-LOCAL] spawned %s install=%d pid=%d port=%d", appName, installID, cmd.Process.Pid, port)
	// Atomic swap: install NEW into procs, capture the prior occupant
	// (if any, alive) for blue-green retirement. Doing this under one
	// lock means a concurrent Stop / lookup never sees an empty slot
	// during the upgrade. Anything we displace is the caller's OLD —
	// the caller will fire RetireOld(installID) after the DB +
	// in-memory registry have been swung over to NEW, or
	// rollbackToOld(installID) if NEW fails health.
	done := make(chan struct{})
	proc := &localProc{cmd: cmd, port: port, logfile: logf, done: done, spec: spec.clone()}
	reap := func() {
		defer close(done)
		err := cmd.Wait()
		releaseResources()
		log.Printf("[APPS-LOCAL] child exited install=%d pid=%d err=%v", installID, cmd.Process.Pid, err)
		sup.mu.Lock()
		crashed := false
		if p, ok := sup.procs[installID]; ok && p.cmd == cmd {
			p.stoppedAt = time.Now()
			delete(sup.procs, installID)
			// Nothing replaced it and nobody stopped it.
			crashed = p.ready && !p.terminating.Load()
		}
		stopping := sup.stopping
		sup.mu.Unlock()
		// The old process can still own the published route while the
		// replacement occupies procs and is warming up.
		if !stopping && sup.onProcessExit != nil {
			sup.onProcessExit(installID, cmd.Process.Pid, port, err)
		}
		if crashed && !stopping && sup.onProcessCrash != nil {
			sup.onProcessCrash(installID)
		}
		_ = logf.Close()
	}
	sup.mu.Lock()
	if sup.stopping {
		sup.mu.Unlock()
		go reap()
		terminateProc(proc, 100*time.Millisecond)
		return fmt.Errorf("local supervisor is stopping")
	}
	prev := sup.procs[installID]
	sup.procs[installID] = proc
	sup.mu.Unlock()
	if prev != nil && prev.cmd != nil && prev.cmd.Process != nil &&
		processAlive(prev.cmd.Process.Pid) {
		sup.pendingMu.Lock()
		// If there's already a pending retire (an earlier upgrade
		// whose RetireOld never fired — e.g. installFromSource
		// crashed mid-flight), terminate it now. We can't carry
		// two pending olds; the older-old has been superseded by
		// the just-displaced prev anyway.
		if older := sup.pending[installID]; older != nil {
			delete(sup.pending, installID)
			go terminateProc(older, 5*time.Second)
		}
		sup.pending[installID] = prev
		sup.pendingMu.Unlock()
		log.Printf("[APPS-LOCAL] blue-green: parked previous pid=%d for install=%d (will retire after handoff)",
			prev.cmd.Process.Pid, installID)
	}
	// Reaper goroutine — log when the child exits unexpectedly.
	go reap()
	return nil
}

// envWithout returns env with any KEY=… entries for the given keys
// stripped. Used to scrub inherited APTEVA-server env vars (DB_PATH,
// APTEVA_DATA_DIR, …) so the spawned sidecar doesn't accidentally
// open the platform's sqlite file or write into the platform's data
// dir.
func envWithout(env []string, keys ...string) []string {
	out := env[:0]
outer:
	for _, e := range env {
		for _, k := range keys {
			if strings.HasPrefix(e, k+"=") {
				continue outer
			}
		}
		out = append(out, e)
	}
	return out
}

// childEnvWithOverrides applies subprocess env overrides exactly once.
// This matters for Environment sidecars because inherited HTTP_PROXY /
// HTTPS_PROXY / NO_PROXY values can change which proxy Go uses if they
// appear before the EnvironmentEdge values in cmd.Env.
func childEnvWithOverrides(base []string, overrides map[string]string) []string {
	keys := make([]string, 0, len(overrides))
	for k := range overrides {
		keys = append(keys, k)
	}
	scrubKeys := append([]string(nil), keys...)
	scrubKeys = append(scrubKeys,
		"APTEVA_HOST_PROXY_SECRET", "APTEVA_HOST_SLOT_SOCKET", "APTEVA_HOST_SOCKET", "APTEVA_HOST_BACKEND_ADDR",
		"APTEVA_DELEGATED_DNS_FLEET_URL",
		"APTEVA_DELEGATED_DNS_TOKEN",
		"APTEVA_DELEGATED_DNS_TENANT_ID",
		"APTEVA_DELEGATED_DNS_PROJECT_ID",
	)
	if _, ok := overrides["HTTP_PROXY"]; ok {
		scrubKeys = append(scrubKeys, "http_proxy")
	}
	if _, ok := overrides["HTTPS_PROXY"]; ok {
		scrubKeys = append(scrubKeys, "https_proxy")
	}
	if _, ok := overrides["NO_PROXY"]; ok {
		scrubKeys = append(scrubKeys, "no_proxy")
	}
	envv := envWithout(withoutHostedEnvironment(base), scrubKeys...)
	sort.Strings(keys)
	for _, k := range keys {
		envv = append(envv, k+"="+overrides[k])
	}
	return envv
}

func (sup *LocalSupervisor) waitHealthy(installID int64, port int, healthPath string, deadline time.Duration) error {
	url := fmt.Sprintf("http://127.0.0.1:%d%s", port, healthPath)
	ctx, cancel := context.WithTimeout(context.Background(), deadline)
	defer cancel()
	client := &http.Client{Timeout: 2 * time.Second}
	lastProgress := "not listening"
	candidate := sup.currentProc(installID)
	if candidate != nil && candidate.port != port {
		candidate = nil
	}
	for ctx.Err() == nil {
		if candidate != nil {
			select {
			case <-candidate.done:
				return fmt.Errorf("app exited before readiness (last state: %s)", lastProgress)
			default:
			}
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return err
		}
		resp, err := client.Do(req)
		if err == nil {
			var progress struct {
				Status    string `json:"status"`
				Phase     string `json:"phase"`
				Completed int64  `json:"completed"`
				Total     int64  `json:"total"`
			}
			if resp.StatusCode == http.StatusOK {
				resp.Body.Close()
				return nil
			}
			_ = json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&progress)
			resp.Body.Close()
			if resp.StatusCode == http.StatusServiceUnavailable && progress.Status == "failed" {
				if progress.Phase != "" {
					return fmt.Errorf("app initialization failed before readiness (phase %q)", progress.Phase)
				}
				return fmt.Errorf("app initialization failed before readiness")
			}
			if resp.StatusCode == http.StatusServiceUnavailable && progress.Status == "initializing" {
				message := fmt.Sprintf("initializing phase=%q completed=%d total=%d", progress.Phase, progress.Completed, progress.Total)
				if message != lastProgress {
					log.Printf("[APPS-LOCAL] install=%d %s", installID, message)
					lastProgress = message
				}
			}
		}
		select {
		case <-ctx.Done():
		case <-time.After(250 * time.Millisecond):
		}
	}
	return fmt.Errorf("health check %s never returned 200 within %s (last state: %s)", url, deadline, lastProgress)
}

func freePort() (int, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port, nil
}

// --- DB-side adapter the install handler + boot loader use ------------------

// installLocally runs the full local-mode install pipeline + persists
// the result into app_installs. Returns nil on success; on failure the
// row is left in 'error' status with the message stored.
//
// Concurrency: gated by three primitives (LocalSupervisor.lockApp,
// acquireInstall, acquireBuildSlot — see the type's docstring).
// inflight + per-app lock are taken UNCONDITIONALLY. The build slot
// is taken only on the heavy-pipeline path (download binary +
// spawn); static apps and dependency-resolution recursion don't pay
// its cost.
func (s *Server) installLocally(installID int64, m *sdk.Manifest, projectID string, decryptedConfig map[string]string) error {
	if s.runtimeManaged(installID) {
		return s.managedRuntimeUpgrade(installID, m)
	}
	// Another call is already installing this install_id and will write
	// the final state. Say so, as installFromSource does: a caller that got
	// nil here would go on as if its own manifest had been installed.
	if !s.localApps.acquireInstall(installID) {
		log.Printf("[APPS-LOCAL] install %d already in flight — skipping duplicate goroutine", installID)
		return errInstallInFlight
	}
	defer s.localApps.releaseInstall(installID)
	oldMCPSurface := s.snapshotAppMCPSurface(installID)

	// Per-(app,version) lock: serialise two installs of the same
	// app+version (e.g. one global + one project install) so they
	// don't race on the shared cache-dir paths (src/, bin, gocache).
	// Different apps have different keys → no contention here.
	releaseAppLock := s.localApps.lockApp(m.Name, m.Version)
	defer releaseAppLock()

	// Static apps: no sidecar, no port, no spawn. Persist the asset
	// directory under sidecar_url_override using a `static://<abs>`
	// scheme so LoadInstalledApps can recognise the install at boot
	// and mount it on the HTTP mux. Reuses the existing column to
	// avoid a schema migration; the URL never gets dialled, only
	// parsed. See apps_static.go for the serving side.
	//
	// Resolution rules for static_dir (in priority order):
	//   1. Absolute path on disk → used as-is (built-in apps shipped
	//      inside the apteva-server image with the bundle pre-baked).
	//   2. Relative path + runtime.source set → clone the source repo
	//      into the apps cache, resolve static_dir relative to the
	//      clone. Same flow kind:source uses, minus the `go build`.
	//      Lets remote-installable static apps ship dist/ in their
	//      git repo and have apteva-server pick it up at install time.
	//   3. Relative path + no source → error (not enough info to find
	//      the bundle).
	if m.Runtime.Kind == "static" {
		dir, err := s.resolveStaticInstallDir(m)
		if err != nil {
			s.store.dbExec(`UPDATE app_installs SET status='error', error_message=?, pending_manifest_json='' WHERE id=?`, err.Error(), installID)
			return err
		}
		manifestJSON, _ := json.Marshal(m)
		if _, err := s.store.dbExec(
			`UPDATE app_installs SET
				status='running',
				mcp_activation_revision=mcp_activation_revision+1,
				version=?,
				manifest_json=?,
				pending_manifest_json='',
				local_pid=0,
				local_bin_path='',
				local_port=0,
				sidecar_url_override=?,
				status_message='',
				error_message=''
			 WHERE id=?`,
			m.Version, string(manifestJSON), "static://"+dir, installID); err != nil {
			return fmt.Errorf("persist static app activation: %w", err)
		}
		s.LoadInstalledApps()
		s.reconcileAllAppDepBindings()
		s.RemountStaticApps()
		// Keep the app-to-agent attachment contract consistent across all
		// runtime kinds. Most static apps are UI-only, so this is normally a
		// no-op; if a server-backed static app declares MCP tools, refresh its
		// bridge exactly as the source and binary activation paths do.
		if err := s.registerAppMCPAfterActivation(installID, oldMCPSurface); err != nil {
			log.Printf("[APPS] register MCP for static install=%d: %v", installID, err)
		}
		if !filepath.IsAbs(strings.TrimSpace(m.Runtime.StaticDir)) {
			if removed := s.pruneUnreferencedAppVersions(m.Name, m.Version); len(removed) > 0 {
				log.Printf("[APPS-LOCAL] reclaimed %d stale static version dir(s) for %s: %v", len(removed), m.Name, removed)
			}
		}
		return nil
	}

	cfgJSON, _ := json.Marshal(decryptedConfig)
	appToken, err := s.appInstallToken(installID)
	if err != nil {
		return fmt.Errorf("create app credential: %w", err)
	}
	env := map[string]string{
		"APTEVA_GATEWAY_URL": s.localGatewayURL(),
		"APTEVA_PUBLIC_URL":  s.publicBaseURL(),
		"APTEVA_APP_TOKEN":   appToken,
		"APTEVA_INSTALL_ID":  strconv.FormatInt(installID, 10),
		"APTEVA_PROJECT_ID":  projectID,
		"APTEVA_APP_CONFIG":  string(cfgJSON),
	}

	// Note: the global build-slot semaphore is acquired by the
	// outermost goroutine in handleInstallApp / handleUpgradeApp, NOT
	// here. Dep-resolution recursion (apps_dependencies.go calls into
	// installFromSource/installLocally synchronously while the parent
	// already holds a slot) would deadlock if we tried to re-acquire.
	// Outermost-only acquisition keeps the cap honest without nesting.

	port, binPath, err := s.localApps.Install(installID, m, env)
	if err != nil {
		s.localApps.DiscardPendingFixedPorts(installID)
		// Build/download failures happen before activation and fixed-port
		// activation failures may have restarted OLD. Only preserve the
		// running state after the previous HTTP and fixed TCP listeners have
		// actually passed readiness; a pid alone is not a rollback check.
		if s.localApps.previousVersionStillReady(installID, err) {
			s.markInstallRunningOnPreviousVersion(installID, err)
		} else {
			s.store.dbExec(
				`UPDATE app_installs SET status='error', error_message=?, pending_manifest_json='' WHERE id=?`,
				err.Error(), installID)
		}
		return err
	}
	if _, prebuilt := m.Runtime.Artifacts[localPlatform()]; prebuilt {
		if err := s.syncAgentPluginSkillsForInstall(installID, m, projectID, artifactAppRoot(m, binPath)); err != nil {
			log.Printf("[APP-ARTIFACT] skills install=%d: %v", installID, err)
		}
	}
	url := localSidecarURL(int64(port))
	manifestJSON, _ := json.Marshal(m)
	if err := s.localApps.persistReadyProcess(installID, port, func(pid int) error {
		_, err := s.store.dbExec(
			`UPDATE app_installs SET
			status='running',
			mcp_activation_revision=mcp_activation_revision+1,
			version=?,
			manifest_json=?,
			pending_manifest_json='',
			local_pid=?,
			local_bin_path=?,
			local_port=?,
			sidecar_url_override=?,
			status_message='',
			error_message=''
		 WHERE id=?`,
			m.Version, string(manifestJSON), pid, binPath, port, url, installID)
		return err
	}); err != nil {
		return fmt.Errorf("persist app activation: %w", err)
	}
	s.LoadInstalledApps()
	s.reconcileAllAppDepBindings()
	reconcileAgents, err := s.refreshAppMCPBridgeAfterActivation(installID, oldMCPSurface)
	if err != nil {
		log.Printf("[APPS] register MCP install=%d: %v", installID, err)
	}
	// Blue-green handoff complete: DB + registry + mcp_servers all
	// point at NEW. Terminate whatever spawn parked. No-op on fresh
	// installs. Agents reach the app through the name-keyed proxy, so
	// retire OLD before refreshing them, which can take a while.
	s.localApps.RetireOld(installID, 5*time.Second)
	if err := reconcileAgents(); err != nil {
		log.Printf("[APPS] refresh bound agents install=%d: %v", installID, err)
	}
	if removed := s.pruneUnreferencedAppVersions(m.Name, m.Version); len(removed) > 0 {
		log.Printf("[APPS-LOCAL] reclaimed %d stale binary version dir(s) for %s: %v", len(removed), m.Name, removed)
	}
	return nil
}

func (s *Server) markInstallRunningOnPreviousVersion(installID int64, cause error) {
	errMsg := ""
	if cause != nil {
		errMsg = cause.Error()
	}
	// A fixed-port rollback may have restarted the old binary. Treat that as
	// a new activation too, but leave a still-running old sidecar unchanged.
	var activationErr *activationError
	restarted := errors.As(cause, &activationErr) && activationErr.rollbackRestarted
	persist := func(pid int) error {
		_, err := s.store.dbExec(
			`UPDATE app_installs
		    SET status='running',
		        mcp_activation_revision=mcp_activation_revision + CASE WHEN ? OR (? > 0 AND local_pid != ?) THEN 1 ELSE 0 END,
		        local_pid=CASE WHEN ? > 0 THEN ? ELSE local_pid END,
		        sidecar_url_override=CASE WHEN ? > 0 AND local_port > 0
		            THEN 'http://127.0.0.1:' || local_port ELSE sidecar_url_override END,
		        status_message='upgrade failed; previous version still running',
		        error_message=?,
		        pending_manifest_json=''
		  WHERE id=? AND (? > 0 OR local_bin_path='' OR status='running')`,
			restarted, pid, pid, pid, pid, pid, errMsg, installID, pid)
		return err
	}
	var err error
	if s.localApps != nil {
		if proc := s.localApps.currentProc(installID); proc != nil && proc.cmd != nil {
			err = s.localApps.persistReadyProcess(installID, 0, persist)
		} else {
			err = persist(0)
		}
	} else {
		err = persist(0)
	}
	if err != nil {
		log.Printf("[APPS] persist app rollback install=%d: %v", installID, err)
		return
	}
	s.LoadInstalledApps()
	if err := s.registerAppMCPAfterActivation(installID, appMCPSurfaceSnapshot{}); err != nil {
		log.Printf("[APPS] register MCP after upgrade rollback install=%d: %v", installID, err)
	}
}

// resolveStaticInstallDir derives the absolute on-disk path for a
// static app's asset directory at install time. Lookup rules, in
// priority order:
//
//  1. Absolute static_dir → built-in apps the Dockerfile pre-baked.
//     Stat and return.
//  2. runtime.bundle set → prebuilt tarball delivery. Download,
//     verify sha256, extract under <cacheDir>/<name>/<version>/dist.
//     Browser code is platform-agnostic, so one tarball works on
//     every install host (no <os>-<arch> matrix). This is the
//     preferred path: install hosts don't need a JS toolchain.
//  3. runtime.source set → clone-on-install (no build). Useful for
//     authoring / dev loops where the repo already commits dist/.
//     Will *not* run `bun run build` for you — if dist/ isn't in
//     the cloned tree, install fails with the same error the bundle
//     path would have caught.
//  4. None of the above → error.
//
// Side effects: cache layout under <cacheDir>/<name>/<version>/ —
// "src" for clones, "dist" for bundles. Repeat installs of the same
// version short-circuit (cache hit).
func (s *Server) resolveStaticInstallDir(m *sdk.Manifest) (string, error) {
	d := strings.TrimSpace(m.Runtime.StaticDir)
	if d == "" {
		return "", fmt.Errorf("kind=static requires runtime.static_dir")
	}
	// Rule 1 — absolute path. Built-in apps the Dockerfile pre-baked
	// land here; we just stat it and return.
	if filepath.IsAbs(d) {
		if _, err := os.Stat(d); err != nil {
			return "", fmt.Errorf("static_dir does not exist or is unreadable: %s (%v)", d, err)
		}
		return d, nil
	}
	// Rule 2 — bundle declared. Download the prebuilt tarball, verify
	// its sha256, extract under the apps cache. Preferred path.
	if m.Runtime.Bundle != nil && m.Runtime.Bundle.URL != "" {
		extractDir := filepath.Join(s.localApps.cacheDir, m.Name, m.Version, "dist")
		if err := fetchAndExtractBundle(m.Runtime.Bundle.URL, m.Runtime.Bundle.SHA256, extractDir); err != nil {
			return "", fmt.Errorf("install bundle %s@%s: %w", m.Name, m.Version, err)
		}
		// static_dir is the path *inside* the extracted tree. Common
		// values: "." (tarball was packed with `tar -C dist .`) or
		// "dist" (tarball preserved the dist/ prefix).
		full := filepath.Join(extractDir, d)
		if _, err := os.Stat(full); err != nil {
			return "", fmt.Errorf("static_dir %q not found inside extracted bundle at %s (%v)", d, extractDir, err)
		}
		return full, nil
	}
	// Rule 3 — relative + source set. Clone the repo (cache hit on
	// repeat installs of the same version), then join. No build step
	// — the cloned tree is expected to already contain static_dir.
	if m.Runtime.Source != nil && m.Runtime.Source.Repo != "" {
		dir := filepath.Join(s.localApps.cacheDir, m.Name, m.Version, "src")
		if err := cloneOrUpdate(dir, m.Runtime.Source.Repo, m.Runtime.Source.Ref, d); err != nil {
			return "", fmt.Errorf("clone %s@%s: %w", m.Runtime.Source.Repo, m.Runtime.Source.Ref, err)
		}
		if err := stripGitMetadata(dir); err != nil {
			log.Printf("[APPS-STATIC] strip git metadata %s: %v", dir, err)
		}
		full := filepath.Join(dir, d)
		if _, err := os.Stat(full); err != nil {
			return "", fmt.Errorf("static_dir %q not found inside cloned repo at %s (%v) — repo doesn't ship a prebuilt bundle; switch the manifest to runtime.bundle (prebuilt tarball) or commit %s/ to the source tree", d, dir, err, d)
		}
		return full, nil
	}
	// Rule 4 — no way to find the bundle.
	return "", fmt.Errorf(
		"kind=static with relative static_dir %q requires runtime.bundle (prebuilt tarball) or runtime.source.repo so the bundle can be fetched",
		d,
	)
}

// localGatewayURL is what the spawned sidecar uses to call back into
// apteva-server. Default is best-effort: "http://127.0.0.1:<our-port>".
func (s *Server) localGatewayURL() string {
	port := s.port
	if port == "" {
		port = "5280"
	}
	return "http://127.0.0.1:" + port
}

type localResumeRow struct {
	id, pid, port                                                       int64
	binPath, appName, projectID, cfgEnc, installedVersion, manifestJSON string
	bindingsJSON                                                        string
	dependencyIDs                                                       []int64
}

// rebuildLocalFixedPortReservations reconstructs the supervisor's exclusive
// host-port ownership before boot resume fans out into parallel dependency
// waves. The database manifest remains the durable source of truth; no second
// reservation table is needed.
func (s *Server) rebuildLocalFixedPortReservations() {
	if s.localApps == nil {
		return
	}
	s.localApps.ResetFixedPortReservations()
	rows, err := s.store.dbQuery(
		`SELECT i.id, i.status, i.local_pid, COALESCE(i.local_bin_path,''), a.name,
				COALESCE(NULLIF(i.manifest_json, ''), a.manifest_json),
				COALESCE(i.pending_manifest_json, '')
		   FROM app_installs i JOIN apps a ON a.id = i.app_id
		  WHERE i.status IN ('running','pending')
		  ORDER BY CASE i.status WHEN 'running' THEN 0 ELSE 1 END, i.id`)
	if err != nil {
		log.Printf("[APPS-PORTS] rebuild reservations: %v", err)
		return
	}
	defer rows.Close()
	preferLocal := os.Getenv("APTEVA_APPS_REMOTE") == ""

	type databaseRecord struct {
		id          int64
		pid         int64
		status      string
		binPath     string
		appName     string
		currentJSON string
		pendingJSON string
	}
	readRecords, err := collectSQLRows(rows, func(scanner rowScanner) (databaseRecord, error) {
		var record databaseRecord
		if err := scanner.Scan(&record.id, &record.status, &record.pid, &record.binPath, &record.appName, &record.currentJSON, &record.pendingJSON); err != nil {
			return record, err
		}
		return record, nil
	})
	if err != nil {
		return
	}
	for _, record := range readRecords {
		id := record.id
		pid := record.pid
		status := record.status
		binPath := record.binPath
		appName := record.appName
		currentJSON := record.currentJSON
		pendingJSON := record.pendingJSON

		var current sdk.Manifest
		if err := json.Unmarshal([]byte(currentJSON), &current); err != nil {
			log.Printf("[APPS-PORTS] install=%d current manifest: %v", id, err)
			continue
		}
		// Remote/orchestrated and static running apps have no locally managed
		// binary. Their host ports belong to the worker runtime, not this
		// supervisor's machine.
		if status == "running" && binPath == "" {
			continue
		}

		// Running rows and pending upgrades with an existing binary have a
		// committed OLD runtime whose ports must remain owned during resume.
		hasPreviousRuntime := binPath != "" && (status == "running" || (status == "pending" && pendingJSON != ""))
		if hasPreviousRuntime {
			ports, err := fixedRuntimePorts(&current)
			if err == nil {
				err = s.localApps.RestoreCommittedFixedPorts(id, appName, ports)
			}
			if err != nil {
				msg := fmt.Sprintf("fixed-port reservation conflict: %v", err)
				log.Printf("[APPS-PORTS] install=%d %s", id, msg)
				s.localApps.ReleaseFixedPorts(id)
				if pid > 0 && processAlive(int(pid)) {
					killOrphan(int(pid))
				}
				_, _ = s.store.dbExec(`UPDATE app_installs SET status='error', error_message=? WHERE id=?`, msg, id)
				continue
			}
		}

		if status != "pending" {
			continue
		}
		if !hasPreviousRuntime && !preferLocal {
			continue
		}
		target := current
		if pendingJSON != "" {
			if err := json.Unmarshal([]byte(pendingJSON), &target); err != nil {
				log.Printf("[APPS-PORTS] install=%d pending manifest: %v", id, err)
				continue
			}
		}
		if !isRecoverableLocalPending(&target) {
			continue
		}
		ports, err := fixedRuntimePorts(&target)
		if err == nil {
			err = s.localApps.RestorePendingFixedPorts(id, appName, ports)
		}
		if err == nil {
			continue
		}

		msg := fmt.Sprintf("fixed-port reservation conflict: %v", err)
		log.Printf("[APPS-PORTS] install=%d %s", id, msg)
		if hasPreviousRuntime {
			// Keep OLD eligible for the normal running-resume path. Its
			// committed reservations remain intact; only the conflicting
			// target upgrade is abandoned.
			_, _ = s.store.dbExec(
				`UPDATE app_installs SET status='running', status_message='upgrade failed; previous version retained', error_message=?, pending_manifest_json='' WHERE id=?`,
				msg, id,
			)
		} else {
			s.localApps.ReleaseFixedPorts(id)
			if pid > 0 && processAlive(int(pid)) {
				killOrphan(int(pid))
			}
			_, _ = s.store.dbExec(`UPDATE app_installs SET status='error', error_message=? WHERE id=?`, msg, id)
		}
	}

}

// ResumeLocalInstalls re-spawns every local install whose status is running,
// and retries installs the stable host refused to start (localResumeRows).
// Boot order follows exact app-install bindings: dependencies become healthy
// before dependents start their OnMount callbacks. Independent installs still
// resume in parallel, preserving the fast common path.
func (s *Server) ResumeLocalInstalls() {
	defer s.resumeLiveBindingUpdates()
	s.rebuildLocalFixedPortReservations()
	// We pull `i.version` (what was actually installed) separately from
	// the install's manifest snapshot — they
	// diverge as soon as marketplace polling sees a newer published
	// version. The cached binary + source live under the INSTALLED
	// version's directory, so respawn paths must derive from
	// installedVersion, not from m.Version. Otherwise APTEVA_UI_DIR
	// points at a not-yet-cached version and every dashboard request
	// for /api/apps/<name>/ui/<Panel>.mjs returns 404.
	todo := s.localResumeRows()
	if len(todo) == 0 {
		return
	}

	// Resume each dependency wave in parallel. Each install within a wave is
	// independent (different port, binary, and cache directory). Once the
	// wave is healthy, refresh the registry before starting its dependents so
	// their OnMount app-to-app calls resolve the exact bound install.
	//
	// Concurrency cap protects hosts with hundreds of installs from
	// flooding the process table all at once. Reuses
	// APTEVA_INSTALL_CONCURRENCY but raised to a less stingy default
	// (8) since resume doesn't run `go build` (no 1+ GB RSS spikes
	// per worker — that's why install is capped at 2).
	waves := localResumeWaves(todo)
	for waveIndex, wave := range waves {
		parallel := envResumeConcurrency()
		if parallel > len(wave) {
			parallel = len(wave)
		}
		sem := make(chan struct{}, parallel)
		var wg sync.WaitGroup
		for _, r := range wave {
			r := r
			wg.Add(1)
			sem <- struct{}{}
			go func() {
				defer wg.Done()
				defer func() { <-sem }()
				s.resumeOneLocalInstall(r.id, r.pid, r.port, r.binPath, r.appName, r.projectID, r.cfgEnc, r.installedVersion, r.manifestJSON)
			}()
		}
		wg.Wait()
		if waveIndex+1 < len(waves) {
			s.LoadInstalledApps()
		}
	}
}

// hostSpawnRefusedPrefix starts the error recorded when the stable host
// refused to start an install's process (spawnHosted).
const hostSpawnRefusedPrefix = "stable host spawn:"

// localResumeRows lists the local installs a booting server starts: every
// running one, plus those marked error only because the stable host refused
// to start them. That refusal says nothing about the app (for example a
// server too old for the host's control token ran for a while), so a fresh
// boot retries it once. A hosted handoff only adopts live processes and
// leaves failed installs alone.
func (s *Server) localResumeRows() []localResumeRow {
	statuses := `i.status='running'`
	if os.Getenv("APTEVA_HOST_EXISTING_SCHEMA") != "1" {
		statuses = `(i.status='running' OR (i.status='error' AND i.error_message LIKE '` + hostSpawnRefusedPrefix + `%'))`
	}
	rows, err := s.store.dbQuery(
		`SELECT i.id, i.local_pid, i.local_bin_path, i.local_port, a.name,
				COALESCE(i.project_id,''), i.config_encrypted, i.version,
				COALESCE(NULLIF(i.manifest_json, ''), a.manifest_json),
				COALESCE(i.integration_bindings, '{}')
		 FROM app_installs i JOIN apps a ON a.id = i.app_id
		 WHERE ` + statuses + ` AND i.local_bin_path != '' AND i.runtime_managed=0`)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var todo []localResumeRow
	for rows.Next() {
		var r localResumeRow
		if err := rows.Scan(&r.id, &r.pid, &r.binPath, &r.port, &r.appName,
			&r.projectID, &r.cfgEnc, &r.installedVersion, &r.manifestJSON, &r.bindingsJSON); err == nil {
			r.dependencyIDs = localResumeDependencyIDs(r.manifestJSON, r.bindingsJSON)
			todo = append(todo, r)
		}
	}
	return todo
}

func localResumeDependencyIDs(manifestJSON, bindingsJSON string) []int64 {
	var manifest sdk.Manifest
	if json.Unmarshal([]byte(manifestJSON), &manifest) != nil {
		return nil
	}
	var bindings map[string]any
	if json.Unmarshal([]byte(bindingsJSON), &bindings) != nil {
		return nil
	}
	seen := map[int64]bool{}
	add := func(key string) {
		ids, _ := appBindingIDs(bindings[key])
		for _, id := range ids {
			if id > 0 {
				seen[id] = true
			}
		}
	}
	for _, dep := range manifest.Requires.Apps {
		add(dep.Name)
	}
	for _, dep := range manifest.Requires.Integrations {
		if dep.Kind == "app" {
			add(dep.Role)
		}
	}
	out := make([]int64, 0, len(seen))
	for id := range seen {
		out = append(out, id)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

func localResumeWaves(rows []localResumeRow) [][]localResumeRow {
	pending := make(map[int64]localResumeRow, len(rows))
	for _, row := range rows {
		pending[row.id] = row
	}
	var waves [][]localResumeRow
	for len(pending) > 0 {
		var ready []localResumeRow
		for _, row := range pending {
			blocked := false
			for _, depID := range row.dependencyIDs {
				if _, exists := pending[depID]; exists && depID != row.id {
					blocked = true
					break
				}
			}
			if !blocked {
				ready = append(ready, row)
			}
		}
		if len(ready) == 0 {
			// A persisted dependency cycle must not deadlock server boot.
			// Start the cycle together; each app will surface any unavailable
			// dependency through its normal OnMount error handling.
			for _, row := range pending {
				ready = append(ready, row)
			}
		}
		sort.Slice(ready, func(i, j int) bool { return ready[i].id < ready[j].id })
		waves = append(waves, ready)
		for _, row := range ready {
			delete(pending, row.id)
		}
	}
	return waves
}

// PrepareCloneLocalRuntimes makes copied source installs portable without
// starting them. It is only used by explicit clone quarantine boot.
func (s *Server) PrepareCloneLocalRuntimes() error {
	rows, err := s.store.dbQuery(
		`SELECT i.id, a.name, COALESCE(i.project_id,''),
			i.version, COALESCE(NULLIF(i.manifest_json, ''), a.manifest_json)
		 FROM app_installs i JOIN apps a ON a.id = i.app_id
		 WHERE i.status='running' AND i.local_bin_path != '' AND i.runtime_managed=0`)
	if err != nil {
		return err
	}
	defer rows.Close()
	type runtimeRow struct {
		id                              int64
		appName, projectID, version, mj string
	}
	var installs []runtimeRow
	for rows.Next() {
		var r runtimeRow
		if err := rows.Scan(&r.id, &r.appName, &r.projectID, &r.version, &r.mj); err != nil {
			return err
		}
		installs = append(installs, r)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, r := range installs {
		path, found := cloneLocalBinPath(s.localApps.cacheDir, r.appName, r.version)
		var delivery sdk.Manifest
		if err := json.Unmarshal([]byte(r.mj), &delivery); err != nil {
			return err
		}
		if hasLocalArtifact(&delivery) {
			found = false
		}
		if !found {
			m, err := exactSourceRuntimeManifest(r.appName, r.version, r.mj)
			if err != nil {
				return fmt.Errorf("install %d (%s): parse manifest: %w", r.id, r.appName, err)
			}
			release := s.localApps.acquireRuntimeBuildSlot(m)
			path, err = s.localApps.BuildFromSourceBinary(m, func(msg string) {
				s.store.dbExec(`UPDATE app_installs SET status_message=? WHERE id=?`, "Quarantine: "+msg, r.id)
			})
			release()
			if err != nil {
				return fmt.Errorf("install %d (%s@%s): reconstruct runtime: %w", r.id, r.appName, r.version, err)
			}
		}
		if _, err := s.store.dbExec(
			`UPDATE app_installs SET local_bin_path=?, status_message='Quarantined — runtime ready' WHERE id=?`,
			path, r.id); err != nil {
			return fmt.Errorf("install %d (%s): persist runtime path: %w", r.id, r.appName, err)
		}
	}
	return nil
}

func cloneLocalBinPath(cacheDir, appName, version string) (string, bool) {
	if appName == "" || version == "" || filepath.Base(appName) != appName || filepath.Base(version) != version {
		return "", false
	}
	candidate := filepath.Join(cacheDir, appName, version, "bin")
	if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
		return candidate, true
	}
	return candidate, false
}

type pendingLocalInstall struct {
	id, localPID, localPort                         int64
	appName, projectID, configEnc, version, binPath string
	currentManifestJSON, targetManifestJSON         string
}

// ResumePendingLocalInstalls reclaims install/upgrade jobs that were left
// in status='pending' when the server process exited. The queue itself is
// in-memory, so a persisted "Queued — waiting for a build slot" row must
// be explicitly put back onto a fresh boot's semaphore.
func (s *Server) ResumePendingLocalInstalls() {
	if s.localApps == nil {
		return
	}
	rows, err := s.store.dbQuery(
		`SELECT i.id, i.local_pid, i.local_port, i.local_bin_path,
			COALESCE(i.project_id,''), COALESCE(i.config_encrypted,''),
			i.version, a.name,
			COALESCE(NULLIF(i.manifest_json, ''), a.manifest_json),
			COALESCE(NULLIF(i.pending_manifest_json, ''), NULLIF(i.manifest_json, ''), a.manifest_json)
		   FROM app_installs i JOIN apps a ON a.id = i.app_id
		  WHERE i.runtime_managed=0 AND (i.status='pending' OR (i.status='running' AND COALESCE(i.pending_manifest_json,'') != ''))`)
	if err != nil {
		log.Printf("[APPS-LOCAL] load pending installs: %v", err)
		return
	}
	var pending []pendingLocalInstall
	for rows.Next() {
		var r pendingLocalInstall
		if err := rows.Scan(&r.id, &r.localPID, &r.localPort, &r.binPath,
			&r.projectID, &r.configEnc, &r.version, &r.appName, &r.currentManifestJSON, &r.targetManifestJSON); err != nil {
			log.Printf("[APPS-LOCAL] scan pending install: %v", err)
			continue
		}
		pending = append(pending, r)
	}
	rows.Close()

	for _, r := range pending {
		var m sdk.Manifest
		if err := json.Unmarshal([]byte(r.targetManifestJSON), &m); err != nil {
			log.Printf("[APPS-LOCAL] pending install=%d app=%s has bad manifest: %v", r.id, r.appName, err)
			continue
		}
		if !isRecoverableLocalPending(&m) {
			continue
		}
		cfg := map[string]string(nil)
		if r.configEnc != "" {
			if plain, err := Decrypt(s.secret, r.configEnc); err == nil {
				_ = json.Unmarshal([]byte(plain), &cfg)
			}
		}
		if s.localApps.currentProc(r.id) == nil && r.localPID > 0 && r.localPort > 0 && r.binPath != "" {
			// Resume OLD with its committed manifest. The pending target may
			// declare different fixed ports and must not be used to reconstruct
			// the still-installed binary before its upgrade is activated.
			s.resumeOneLocalInstall(r.id, r.localPID, r.localPort, r.binPath, r.appName, r.projectID, r.configEnc, r.version, r.currentManifestJSON)
		}
		log.Printf("[APPS-LOCAL] resuming pending install=%d app=%s version=%s", r.id, m.Name, m.Version)
		s.store.dbExec(
			`UPDATE app_installs SET status_message=? WHERE id=?`,
			runtimeQueuedMessage(&m), r.id,
		)
		go func(r pendingLocalInstall, m sdk.Manifest, cfg map[string]string) {
			release := s.localApps.acquireRuntimeBuildSlot(&m)
			defer release()
			var err error
			source := m.Runtime.Kind == "source" || m.Runtime.Source != nil
			// An upgrade interrupted by the restart: the row still holds the
			// version that was serving.
			upgrade := source && r.version != "" && r.version != m.Version
			oldMCPSurface := s.snapshotAppMCPSurface(r.id)
			if source {
				err = s.installFromSource(r.id, &m, r.projectID, cfg)
			} else {
				err = s.installLocally(r.id, &m, r.projectID, cfg)
			}
			if errors.Is(err, errInstallInFlight) {
				// Another operation has the install and writes its state.
				return
			}
			if err != nil {
				log.Printf("[APPS-LOCAL] resumed pending install=%d app=%s failed: %v", r.id, m.Name, err)
				return
			}
			s.store.dbExec(`UPDATE app_installs SET version = ? WHERE id = ?`, m.Version, r.id)
			if upgrade {
				s.finishSourceUpgrade(r.id, &m, oldMCPSurface)
			}
		}(r, m, cfg)
	}
}

func isRecoverableLocalPending(m *sdk.Manifest) bool {
	if m == nil {
		return false
	}
	if m.Runtime.Kind == "source" || m.Runtime.Source != nil {
		return true
	}
	if _, ok := m.Runtime.Artifacts[localPlatform()]; ok {
		return true
	}
	_, ok := m.Runtime.Binaries[localPlatform()]
	return ok
}

// resumeOneLocalInstall is the per-install body of ResumeLocalInstalls,
// extracted so the parallel fanout can call it from a worker goroutine.
// Logging keeps the install id in every line so interleaved output
// stays attributable.
func (s *Server) resumeOneLocalInstall(id, pid, port int64, binPath, appName, projectID, cfgEnc, installedVersion, manifestJSON string) {
	var m sdk.Manifest
	if err := json.Unmarshal([]byte(manifestJSON), &m); err != nil {
		return
	}
	if os.Getenv("APTEVA_HOST_EXISTING_SCHEMA") == "1" {
		// An exclusive handoff must only adopt. Leave durable metadata and the
		// process untouched on failure so the previous controller can recover.
		if err := s.localApps.Adopt(id, int(pid), int(port), binPath, &m); err != nil {
			log.Printf("[HOST] app install=%d could not be adopted: %v", id, err)
		}
		return
	}
	if err := validateAppRuntimeCompatibility(&m, Version); err != nil {
		s.store.dbExec(`UPDATE app_installs SET status='error',error_message=? WHERE id=?`, err.Error(), id)
		return
	}
	recordedBin := binPath
	resolvedPath, found := portableLocalBinPath(binPath, s.localApps.cacheDir, appName, installedVersion)
	if !found {
		s.queueExactRuntimeReconstruction(id, appName, projectID, cfgEnc, installedVersion, manifestJSON)
		return
	}
	if resolvedPath != binPath {
		if _, err := s.store.dbExec(`UPDATE app_installs SET local_bin_path=? WHERE id=?`, resolvedPath, id); err != nil {
			log.Printf("[APPS-LOCAL] persist rebased path install=%d: %v", id, err)
			return
		}
		log.Printf("[APPS-LOCAL] rebased install=%d path %s -> %s", id, binPath, resolvedPath)
		binPath = resolvedPath
	}
	// If the recorded pid still runs this install's executable, or another
	// executable from this app's cache (an interrupted upgrade's candidate),
	// it's an orphan from a previous apteva-server. The orphan still holds its
	// port + log file and would race with our respawn for the cached
	// `bin`, so kill it cleanly before proceeding. SIGTERM first,
	// SIGKILL after a short grace.
	//
	// A live pid alone proves nothing: a restarted container starts a
	// fresh PID namespace and installs resume concurrently, so the
	// recorded pid can already belong to a sibling app this server just
	// spawned.
	if pid > 0 && processAlive(int(pid)) && os.Getenv("APTEVA_HOST_SOCKET") != "" {
		if err := s.localApps.Adopt(id, int(pid), int(port), binPath, &m); err != nil {
			log.Printf("[APPS-LOCAL] refusing to replace live hosted process install=%d: %v", id, err)
		}
		return
	}
	if pid > 0 && processAlive(int(pid)) && !localOrphanMatches(int(pid), localAppCacheDir(s.localApps.cacheDir, appName), recordedBin, binPath) {
		log.Printf("[APPS-LOCAL] recorded pid=%d for install=%d now belongs to another process — leaving it running", pid, id)
	} else if pid > 0 && processAlive(int(pid)) {
		log.Printf("[APPS-LOCAL] orphan install=%d pid=%d from previous server — killing before respawn", id, pid)
		if err := killOrphan(int(pid)); err != nil {
			s.store.dbExec(`UPDATE app_installs SET status='error',error_message=? WHERE id=?`, err.Error(), id)
			return
		}
	}
	var cfg map[string]string
	if cfgEnc != "" {
		if plain, err := Decrypt(s.secret, cfgEnc); err == nil {
			_ = json.Unmarshal([]byte(plain), &cfg)
		}
	}
	cfgJSON, _ := json.Marshal(cfg)
	appToken, err := s.appInstallToken(id)
	if err != nil {
		log.Printf("[APPS-LOCAL] resume install=%d credential unavailable: %v", id, err)
		return
	}
	env := map[string]string{
		"APTEVA_GATEWAY_URL": s.localGatewayURL(),
		"APTEVA_PUBLIC_URL":  s.publicBaseURL(),
		"APTEVA_APP_TOKEN":   appToken,
		"APTEVA_INSTALL_ID":  strconv.FormatInt(id, 10),
		"APTEVA_PROJECT_ID":  projectID,
		"APTEVA_APP_CONFIG":  string(cfgJSON),
	}
	// Re-derive APTEVA_UI_DIR + APTEVA_MIGRATIONS_DIR so the resumed
	// sidecar can serve /ui/*Panel.mjs and re-run pending migrations.
	// Packaged installs resolve them beside the exact cached binary;
	// legacy flat caches use the INSTALLED version's src directory (the
	// manifest version can run ahead of what is cached).
	if err := s.localApps.installResourceEnv(id, &m, binPath, installedVersion, env); err != nil {
		log.Printf("[APPS-LOCAL] resume failed install=%d: %v", id, err)
		s.store.dbExec(`UPDATE app_installs SET status='error', error_message=? WHERE id=?`, err.Error(), id)
		return
	}
	if err := s.markLocalSidecarStarting(id); err != nil {
		log.Printf("[APPS-LOCAL] resume install=%d: %v", id, err)
		return
	}
	log.Printf("[APPS-LOCAL] resuming install=%d (pid=%d was dead) ui=%s",
		id, pid, env["APTEVA_UI_DIR"])
	if err := s.localApps.Restart(id, &m, int(port), binPath, env); err != nil {
		log.Printf("[APPS-LOCAL] resume failed install=%d: %v", id, err)
		s.store.dbExec(`UPDATE app_installs SET status='error', error_message=? WHERE id=?`, err.Error(), id)
		return
	}
	if err := s.localApps.persistReadyProcess(id, int(port), func(pid int) error {
		return s.updateLocalInstallRuntime(id, pid, port)
	}); err != nil {
		log.Printf("[APPS-LOCAL] resume runtime install=%d: %v", id, err)
	}
}

func portableLocalBinPath(recorded, cacheDir, appName, version string) (string, bool) {
	if recorded != "" {
		if info, err := os.Stat(recorded); err == nil && !info.IsDir() {
			return recorded, true
		}
	}
	if appName == "" || version == "" || filepath.Base(appName) != appName || filepath.Base(version) != version {
		return "", false
	}
	// A relocated cache root keeps the recorded package: the same layout and
	// digest under the same app version, never a different package.
	if pkg, ok := packagedBinaryPath(recorded); ok {
		suffix := filepath.Join(appName, version, pkg.Layout, pkg.Digest, "bin")
		if !strings.HasSuffix(filepath.Clean(recorded), string(filepath.Separator)+suffix) {
			return "", false
		}
		candidate := filepath.Join(cacheDir, suffix)
		info, err := os.Stat(candidate)
		return candidate, err == nil && !info.IsDir()
	}
	expectedSuffix := filepath.Join(appName, version, "bin")
	cleanRecorded := filepath.Clean(recorded)
	if cleanRecorded == "." || (cleanRecorded != expectedSuffix && !strings.HasSuffix(cleanRecorded, string(filepath.Separator)+expectedSuffix)) {
		return "", false
	}
	candidate := filepath.Join(cacheDir, expectedSuffix)
	if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
		return candidate, true
	}
	return candidate, false
}

func (s *Server) queueExactRuntimeReconstruction(id int64, appName, projectID, cfgEnc, installedVersion, manifestJSON string) {
	m, err := exactSourceRuntimeManifest(appName, installedVersion, manifestJSON)
	if err != nil {
		log.Printf("[APPS-LOCAL] reconstruct install=%d bad manifest: %v", id, err)
		s.store.dbExec(`UPDATE app_installs SET status='error', error_message=? WHERE id=?`, err.Error(), id)
		return
	}
	var cfg map[string]string
	if cfgEnc != "" {
		if plain, err := Decrypt(s.secret, cfgEnc); err == nil {
			_ = json.Unmarshal([]byte(plain), &cfg)
		}
	}
	if busy, _ := s.localApps.installBusy(id); busy {
		// Marking the row pending now would leave it pending for good: the
		// build below would be dropped, and the operation that has the
		// install may already have written its final state.
		log.Printf("[APPS-LOCAL] reconstruct install=%d skipped: another operation is running", id)
		return
	}
	s.store.dbExec(`UPDATE app_installs SET status='pending', status_message='Queued — reconstructing exact installed version', error_message='' WHERE id=?`, id)
	go func() {
		release := s.localApps.acquireRuntimeBuildSlot(m)
		defer release()
		if err := s.installFromSource(id, m, projectID, cfg); err != nil && !errors.Is(err, errInstallInFlight) {
			log.Printf("[APPS-LOCAL] exact reconstruction install=%d app=%s version=%s failed: %v", id, appName, installedVersion, err)
		}
	}()
}

func exactSourceRuntimeManifest(appName, installedVersion, manifestJSON string) (*sdk.Manifest, error) {
	var m sdk.Manifest
	if err := json.Unmarshal([]byte(manifestJSON), &m); err != nil {
		return nil, err
	}
	if err := validateAppRuntimeCompatibility(&m, Version); err != nil {
		return nil, err
	}
	if a, ok := m.Runtime.Artifacts[localPlatform()]; ok && a.URL != "" && validArtifactDigest(a.SHA256) && appName != "" && installedVersion != "" {
		if m.Name != appName || m.Version != installedVersion {
			return nil, errors.New("artifact does not match installed version")
		}
		return &m, nil
	}
	if appName == "" || installedVersion == "" || (m.Runtime.Kind != "source" && m.Runtime.Source == nil) {
		return nil, errors.New("cached runtime is missing and cannot be reconstructed exactly")
	}
	if m.Runtime.Source == nil || strings.TrimSpace(m.Runtime.Source.Repo) == "" || strings.TrimSpace(m.Runtime.Source.Ref) == "" || m.Runtime.Source.Ref == "main" || m.Runtime.Source.Ref == "master" {
		return nil, errors.New("cached source runtime has no immutable source ref")
	}
	m.Name = appName
	m.Version = installedVersion
	return &m, nil
}

// envResumeConcurrency returns APTEVA_RESUME_CONCURRENCY parsed as
// an int, clamped to [1, 64]. Default 8. Resume is cheap per worker
// (no `go build`) so the cap is mostly defensive against pathological
// hosts with hundreds of installs spawning all at once.
func envResumeConcurrency() int {
	const dflt = 8
	v := os.Getenv("APTEVA_RESUME_CONCURRENCY")
	if v == "" {
		return dflt
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 1 {
		return dflt
	}
	if n > 64 {
		n = 64
	}
	return n
}

// RespawnLocalInstall stops the running sidecar (if any) for the
// given install_id and re-spawns it with fresh env (re-decrypted
// config, current bindings, current public_url). Used after the
// operator changes integration_bindings or config — the sidecar's
// OnMount picks up the new state on next boot but doesn't re-read
// it on its own, so we have to bounce the process.
//
// Returns nil on success, non-nil if the install isn't found, the
// cached binary is missing, or the new process fails its health
// check. Updates app_installs.local_pid + status on success/failure.
func (s *Server) RespawnLocalInstall(installID int64, audits ...appRestartAudit) (restartErr error) {
	audit := appRestartAudit{Reason: "runtime_restart"}
	if len(audits) > 0 {
		audit = audits[0]
	}
	oldPID, oldGeneration := s.restartProcessIdentity(installID)
	defer func() { s.logAppRestart(installID, audit, oldPID, oldGeneration, restartErr) }()

	if audit.Reason != "crash_recovery" {
		// A restart someone asked for starts the crash count afresh.
		s.crashRestarts.forget(installID)
	}
	if s.runtimeManaged(installID) {
		return s.managedRuntimeRestart(installID)
	}
	row := s.store.dbQueryRow(
		`SELECT i.local_pid, i.local_bin_path, i.local_port,
			COALESCE(i.project_id,''), i.config_encrypted, i.version,
			COALESCE(NULLIF(i.manifest_json, ''), a.manifest_json)
		 FROM app_installs i JOIN apps a ON a.id = i.app_id
		 WHERE i.id = ?`, installID,
	)
	var pid, port int64
	var binPath, projectID, cfgEnc, installedVersion, manifestJSON string
	if err := row.Scan(&pid, &binPath, &port, &projectID, &cfgEnc, &installedVersion, &manifestJSON); err != nil {
		return fmt.Errorf("install %d not found: %w", installID, err)
	}
	if binPath == "" {
		return fmt.Errorf("install %d has no cached binary — re-install needed", installID)
	}
	var m sdk.Manifest
	if err := json.Unmarshal([]byte(manifestJSON), &m); err != nil {
		return fmt.Errorf("install %d: parse manifest: %w", installID, err)
	}
	if err := validateAppRuntimeCompatibility(&m, Version); err != nil {
		return err
	}
	// Resolve resources before stopping anything: an incomplete package is
	// reported while the current process keeps serving.
	resources := map[string]string{}
	if err := s.localApps.installResourceEnv(installID, &m, binPath, installedVersion, resources); err != nil {
		return err
	}

	cfg, err := s.decryptInstallConfig(cfgEnc)
	if err != nil {
		// Restarting now would run the app with no settings at all.
		return fmt.Errorf("install %d: %w", installID, err)
	}
	cfgJSON, _ := json.Marshal(cfg)
	appToken, err := s.appInstallToken(installID)
	if err != nil {
		return fmt.Errorf("create app credential: %w", err)
	}
	env := map[string]string{
		"APTEVA_GATEWAY_URL": s.localGatewayURL(),
		"APTEVA_PUBLIC_URL":  s.publicBaseURL(),
		"APTEVA_APP_TOKEN":   appToken,
		"APTEVA_INSTALL_ID":  strconv.FormatInt(installID, 10),
		"APTEVA_PROJECT_ID":  projectID,
		"APTEVA_APP_CONFIG":  string(cfgJSON),
	}
	for k, v := range resources {
		env[k] = v
	}
	// Stop the currently-tracked process. Stop is a no-op when the
	// supervisor doesn't have a tracked pid, so we also kill the DB-
	// recorded pid as an orphan if the supervisor lost track of it
	// (server restart between spawn and respawn, etc).
	oldMCPSurface := s.snapshotAppMCPSurface(installID)
	if err := s.localApps.Stop(installID); err != nil {
		return fmt.Errorf("stop before respawn: %w", err)
	}
	if pid > 0 && processAlive(int(pid)) {
		if err := killOrphan(int(pid)); err != nil {
			return err
		}
	}

	// The reaper may have just marked the old process unavailable.
	// A starting child needs its callbacks before it can pass readiness.
	if err := s.markLocalSidecarStarting(installID); err != nil {
		return err
	}
	log.Printf("[APPS-LOCAL] respawning install=%d after bindings/config change", installID)
	if err := s.localApps.Restart(installID, &m, int(port), binPath, env); err != nil {
		s.store.dbExec(`UPDATE app_installs SET status='error', error_message=? WHERE id=?`, err.Error(), installID)
		return err
	}
	if err := s.localApps.persistReadyProcess(installID, int(port), func(pid int) error {
		return s.updateLocalInstallRuntime(installID, pid, port)
	}); err != nil {
		return err
	}
	s.LoadInstalledApps()
	if err := s.registerAppMCPAfterActivation(installID, oldMCPSurface); err != nil {
		return fmt.Errorf("refresh MCP after app respawn: %w", err)
	}
	return nil
}

func (s *Server) markLocalSidecarStarting(installID int64) error {
	if _, err := s.store.dbExec(`UPDATE app_installs SET status='pending', status_message='Starting local runtime' WHERE id=? AND status='error'`, installID); err != nil {
		return fmt.Errorf("record local sidecar startup: %w", err)
	}
	return nil
}

func localSidecarURL(port int64) string {
	if port <= 0 {
		return ""
	}
	return fmt.Sprintf("http://127.0.0.1:%d", port)
}

// localProcessExited invalidates only the committed route, regardless of
// whether the reaped process is the supervisor's current startup candidate.
func (s *Server) localProcessExited(installID int64, pid, port int, exitErr error) {
	route := localAppRoute{installID, pid, localSidecarURL(int64(port))}
	registry := s.installedApps
	registry.loadMu.Lock()
	defer registry.loadMu.Unlock()

	registry.removeLocalRoute(route, false)
	message := "Local sidecar exited"
	if exitErr != nil {
		message += ": " + exitErr.Error()
	}
	committedOwner, err := s.recordLocalProcessExit(route, port, message)
	if err != nil {
		if registry.failedExits == nil {
			registry.failedExits = make(map[localAppRoute]localExitRecord)
		}
		registry.failedExits[route] = localExitRecord{port: port, message: message}
		log.Printf("[APPS-LOCAL] record exit install=%d pid=%d: %v", installID, pid, err)
	} else if committedOwner {
		registry.removeLocalRoute(route, true)
	}
}

func (s *Server) recordLocalProcessExit(route localAppRoute, port int, message string) (bool, error) {
	result, err := s.store.dbExec(
		`UPDATE app_installs
		    SET status=CASE WHEN COALESCE(pending_manifest_json,'')='' THEN 'error' ELSE 'pending' END,
		        local_pid=0, sidecar_url_override='', status_message='', error_message=?
		  WHERE id=? AND runtime_managed=0 AND status='running'
		    AND local_pid=? AND local_port=? AND sidecar_url_override=?`,
		message, route.installID, route.pid, port, route.url)
	if err != nil {
		return false, err
	}
	changed, err := result.RowsAffected()
	return changed > 0, err
}

// persistReadyProcess serializes publishing a ready process with its reaper.
// The caller has already checked readiness. An exit during the database write
// is handled after the write, and an already-reaped process cannot be published.
func (sup *LocalSupervisor) persistReadyProcess(installID int64, port int, persist func(int) error) error {
	sup.mu.Lock()
	defer sup.mu.Unlock()
	p := sup.procs[installID]
	if sup.stopping || p == nil || !p.ready || (port != 0 && p.port != port) {
		return fmt.Errorf("local sidecar install=%d has no ready process to commit", installID)
	}
	return persist(p.cmd.Process.Pid)
}

func (s *Server) updateLocalInstallRuntime(installID int64, pid int, port int64) error {
	if _, err := s.store.dbExec(
		`UPDATE app_installs SET
			status='running',
			mcp_activation_revision=mcp_activation_revision+1,
			local_pid=?,
			local_port=?,
			sidecar_url_override=?,
			status_message='',
			error_message=''
		 WHERE id=?`,
		pid, port, localSidecarURL(port), installID,
	); err != nil {
		return fmt.Errorf("update runtime install=%d: %w", installID, err)
	}
	return nil
}

// processAlive — best-effort: kill -0 returns nil if the pid exists and
// we have permission to signal it. False positives possible across
// reboots if pid was recycled, but the health check at boot will catch
// that and respawn.
func processAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	p, err := os.FindProcess(pid)
	if err != nil {
		return false
	}
	return p.Signal(syscall.Signal(0)) == nil
}

// killOrphan terminates a sidecar pid this server didn't spawn.
// Tries to kill the entire process group (sidecars are spawned with
// Setpgid, so any chromedp Chrome / sub-helpers go too); falls back
// to a single-pid kill if the group call fails. SIGTERM with a
// short grace, then SIGKILL.
func killOrphan(pid int) error {
	pgid, err := syscall.Getpgid(pid)
	if err != nil {
		pgid = 0
	}
	signal := func(target int, sig syscall.Signal) {
		if pgid > 0 && target == pid {
			_ = syscall.Kill(-pgid, sig)
		} else {
			_ = syscall.Kill(target, sig)
		}
	}
	signal(pid, syscall.SIGTERM)
	for i := 0; i < 20; i++ { // ~2s grace
		if !processAlive(pid) {
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	signal(pid, syscall.SIGKILL)
	for i := 0; i < 20; i++ {
		if !processAlive(pid) {
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	return fmt.Errorf("orphan pid=%d still exists after SIGKILL; refusing overlapping restart", pid)
}

// StopAll terminates every sidecar this supervisor is currently
// tracking. Called by apteva-server's shutdown handler so a clean
// exit doesn't leave orphans that the next boot will have to mop
// up. Concurrent — sidecars stop in parallel rather than serially.
func (sup *LocalSupervisor) StopAll(grace time.Duration) {
	sup.mu.Lock()
	sup.stopping = true
	procs := make([]*localProc, 0, len(sup.procs))
	for id, p := range sup.procs {
		procs = append(procs, p)
		delete(sup.procs, id)
	}
	sup.mu.Unlock()

	sup.pendingMu.Lock()
	for id, p := range sup.pending {
		procs = append(procs, p)
		delete(sup.pending, id)
	}
	sup.pendingMu.Unlock()

	if len(procs) == 0 {
		return
	}
	log.Printf("[APPS-LOCAL] StopAll: terminating %d sidecar(s)", len(procs))

	// Shutdown is deliberately phased across the whole set. The prior
	// implementation ran terminateProc in one goroutine per child while an
	// outer timer used the exact same grace duration. At the deadline the
	// outer timer could win the race and let main call os.Exit before those
	// goroutines actually delivered SIGKILL. That happened to work under
	// systemd's KillMode=control-group, but could still orphan children when
	// launched from a terminal or another supervisor.
	for _, p := range procs {
		if p != nil && p.cmd != nil && p.cmd.Process != nil {
			signalLocalProcHandle(p, syscall.SIGTERM)
		}
	}

	var wg sync.WaitGroup
	for _, p := range procs {
		wg.Add(1)
		go func(p *localProc) {
			defer wg.Done()
			if p == nil || p.done == nil {
				return
			}
			<-p.done
		}(p)
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	timer := time.NewTimer(grace)
	select {
	case <-done:
		if !timer.Stop() {
			<-timer.C
		}
		return
	case <-timer.C:
	}

	remaining := 0
	for _, p := range procs {
		if p == nil || p.cmd == nil || p.cmd.Process == nil || p.done == nil {
			continue
		}
		select {
		case <-p.done:
		default:
			remaining++
			signalLocalProcHandle(p, syscall.SIGKILL)
		}
	}
	if remaining == 0 {
		return
	}
	log.Printf("[APPS-LOCAL] StopAll: %s grace expired, force-killed %d sidecar process group(s)", grace, remaining)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		log.Printf("[APPS-LOCAL] StopAll: %d process group(s) did not report exit after SIGKILL", remaining)
	}
}
