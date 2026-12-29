package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/apteva/server/apps/framework"
)

var errAgentAlreadyRunning = errors.New("agent already running")

type runningAgent struct {
	resourceIdentity    *runtimeProcessIdentity
	releaseResources    func()
	resourceReleaseOnce sync.Once
	cmd                 *exec.Cmd
	port                int
	pid                 int
	coreAPIKey          string         // API key injected into core for auth
	channels            *AgentChannels // channel infrastructure for this instance
	reattached          bool           // process was inherited from an older server process
	runtimeMu           sync.Mutex
	runtimeInfo         coreRuntimeInfo
	runtimeAt           time.Time
	waitOnce            sync.Once
	done                chan struct{}
	waitErr             error
	diagMu              sync.Mutex
	lastProc            string            // latest /proc snapshot captured while the child was alive
	providerEnv         map[string]string // fingerprint of the provider credentials this core started with; nil when adopted
	stderr              *coreStderr       // copies the core's stderr file into the server log
	credentialsAt       time.Time         // last comparison of providerEnv with the saved credentials (runtimeMu)
	credentialsStale    bool
}

const coreRuntimeInfoCacheTTL = 5 * time.Second

func (r *runningAgent) wait() error {
	if r == nil || r.cmd == nil || r.reattached {
		return nil
	}
	r.waitOnce.Do(func() {
		if r.done == nil {
			r.done = make(chan struct{})
		}
		r.waitErr = r.cmd.Wait()
		r.resourceReleaseOnce.Do(func() {
			if r.releaseResources != nil {
				r.releaseResources()
			}
		})
		close(r.done)
	})
	if r.done != nil {
		<-r.done
	}
	return r.waitErr
}

type coreRuntimeInfo struct {
	Version             string
	BuildTime           string
	UptimeSeconds       int
	ProviderUnavailable *coreProviderUnavailable
	// MemoryLevels is true when this Core reports memory levels in /status.
	MemoryLevels bool
}

func (r *runningAgent) process() *os.Process {
	if r == nil {
		return nil
	}
	if r.cmd != nil && r.cmd.Process != nil {
		return r.cmd.Process
	}
	return nil
}

func (r *runningAgent) processState() *os.ProcessState {
	if r == nil || r.cmd == nil {
		return nil
	}
	if r.done != nil {
		select {
		case <-r.done:
			return r.cmd.ProcessState
		default:
			return nil
		}
	}
	return nil
}

func (r *runningAgent) isRunning() bool {
	if r == nil || r.port <= 0 {
		return false
	}
	if r.reattached {
		return true
	}
	if r.cmd != nil && r.cmd.Process == nil {
		return r.processState() == nil
	}
	return r.process() != nil && r.processState() == nil
}

func (r *runningAgent) processID() int {
	if r == nil {
		return 0
	}
	if p := r.process(); p != nil {
		return p.Pid
	}
	return r.pid
}

func (r *runningAgent) setProcSnapshot(snapshot string) {
	if r == nil || snapshot == "" {
		return
	}
	r.diagMu.Lock()
	r.lastProc = snapshot
	r.diagMu.Unlock()
}

func (r *runningAgent) procSnapshot() string {
	if r == nil {
		return ""
	}
	r.diagMu.Lock()
	defer r.diagMu.Unlock()
	return r.lastProc
}

type AgentManager struct {
	systemProbeOnce      sync.Once
	systemProbe          coreSystemInfo
	ProjectParallel      func(string) (int, error)
	memoryLevelCores     memoryLevelCores // Core versions seen reporting memory levels
	LoadProcessResources func(int64) (runtimeResourceRecord, error)
	internalMCPSecret    string
	AuthorizeMCPConfig   func(*Agent, map[string]any) error
	mu                   sync.RWMutex
	processes            map[int64]*runningAgent    // instanceID → running process + port
	coreExits            map[int64]coreExit         // how each agent's last core started here ended
	startErrors          map[int64]*AgentStartError // each agent's last failed start, cleared by a successful one
	coreStatusClientOnce sync.Once
	coreStatusClient     *http.Client
	dataDir              string
	coreCmd              string // path to core binary
	serverCmd            string // optional apteva-server binary override for the stdio management gateway

	// PostChannelsInit is invoked right after an instance's
	// ChannelRegistry is created and the CLI bridge is registered,
	// but BEFORE the channels MCP server boots and the core binary
	// is spawned. The Apteva Apps framework uses this hook to
	// register per-instance channels (chat, helpdesk, …) so they're
	// visible in the channels MCP tool list the agent discovers.
	//
	// The hook receives the Agent directly — it MUST NOT call
	// back into any AgentManager accessor that takes im.mu
	// (GetPort, GetCoreAPIKey, GetChannels, …) because Start
	// already holds im.mu.Lock() and Go's sync.RWMutex is not
	// reentrant: the re-acquire would deadlock silently.
	//
	// Leave nil in tests or single-instance bring-up paths that
	// don't have an apps registry yet.
	PostChannelsInit func(inst *Agent, ic *AgentChannels)

	// ComponentCatalog returns the chat-attachment components the
	// channel MCP advertises to a specific instance. The channel MCP
	// server bakes this list into the `respond` tool's description
	// each turn so the agent learns what's renderable without a
	// separate discovery call. Closes over the platform-wide
	// InstalledAppsRegistry; left nil in tests.
	//
	// attachedMCPNames is the set of MCP server names the instance
	// has in its user-configured mcp_servers list at start time. We
	// filter the catalog by this set so an agent that only has the
	// media MCP attached can't accidentally attach storage cards (or
	// any other app's components) it has no tool access to.
	ComponentCatalog func(projectID string, attachedMCPNames []string) []componentEntry

	// ApprovalSent records an approval card that an agent sent, in the same
	// history as its other requests. Nil in tests without a Server.
	ApprovalSent func(agentID int64, thread string, req framework.ApprovalRequest, card int64)

	// CapabilityMemorySync keeps server-owned capability guidance in
	// agent memory when system MCPs are enabled. Start calls it before
	// spawning core with live=false, while Reattach calls it after the
	// live core is recorded with live=true.
	CapabilityMemorySync func(inst *Agent, includeChannels bool, live bool) error
}

func (im *AgentManager) coreStatusHTTPClient() *http.Client {
	im.coreStatusClientOnce.Do(func() {
		im.coreStatusClient = &http.Client{Timeout: 800 * time.Millisecond}
	})
	return im.coreStatusClient
}

func describeProcessState(ps *os.ProcessState) string {
	if ps == nil {
		return "processState=nil"
	}
	parts := []string{fmt.Sprintf("exitCode=%d", ps.ExitCode())}
	if ws, ok := ps.Sys().(syscall.WaitStatus); ok {
		parts = append(parts, fmt.Sprintf("waitStatus=%#x", int(ws)))
		if ws.Signaled() {
			parts = append(parts, fmt.Sprintf("signal=%s", ws.Signal()))
		}
		if ws.CoreDump() {
			parts = append(parts, "coreDump=true")
		}
		if ws.Exited() {
			parts = append(parts, fmt.Sprintf("status=%d", ws.ExitStatus()))
		}
		if ws.Stopped() {
			parts = append(parts, fmt.Sprintf("stopped=%s", ws.StopSignal()))
		}
	}
	return strings.Join(parts, " ")
}

func coreProcSnapshot(pid int) string {
	status, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
	if err != nil {
		return fmt.Sprintf("pid=%d proc_status_unavailable=%v", pid, err)
	}
	want := map[string]bool{
		"Name": true, "State": true, "PPid": true, "Threads": true,
		"VmSize": true, "VmRSS": true, "VmData": true, "VmStk": true,
	}
	parts := []string{fmt.Sprintf("pid=%d", pid)}
	for _, line := range strings.Split(string(status), "\n") {
		key, val, ok := strings.Cut(line, ":")
		if ok && want[key] {
			parts = append(parts, key+"="+strings.Join(strings.Fields(val), " "))
		}
	}
	if fds, err := os.ReadDir(fmt.Sprintf("/proc/%d/fd", pid)); err == nil {
		parts = append(parts, fmt.Sprintf("FDs=%d", len(fds)))
	}
	return strings.Join(parts, " ")
}

func monitorCoreProc(ri *runningAgent, pid int, stop <-chan struct{}) {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	sample := func() {
		ri.setProcSnapshot(coreProcSnapshot(pid))
	}
	sample()
	for {
		select {
		case <-stop:
			return
		case <-ticker.C:
			sample()
		}
	}
}

// extractMCPNames pulls the user-configured MCP server names off
// a parsed instance config, in the order they appear. Used at
// instance start to seed the channel MCP's component catalog
// filter. System MCPs are added later on the first Start but remain
// in config.json on subsequent restarts, so filter them explicitly:
// they do not ship UI components.
func extractMCPNames(config map[string]any) []string {
	raw, ok := config["mcp_servers"].([]any)
	if !ok {
		return nil
	}
	out := make([]string, 0, len(raw))
	for _, e := range raw {
		m, ok := e.(map[string]any)
		if !ok {
			continue
		}
		if name, _ := m["name"].(string); name != "" {
			if name == "apteva-server" || isServerOwnedOutputMCP(name) {
				continue
			}
			out = append(out, name)
		}
	}
	return out
}

const agentOutputMCPName = "agent-output"

// channelsMCPConfig is the conversation-only durable reply/publication
// surface. Main retains the server in its deferred catalog so authenticated
// API-created conversation threads can preload it by name, but its schemas are
// absent from main's active prompt. Runtime caller-context checks remain the
// authority boundary.
func channelsMCPConfig(url string) map[string]any {
	entry := map[string]any{
		"name":      "channels",
		"url":       url,
		"transport": "http",
		"tool_loading": map[string]any{
			"default": "deferred",
		},
		"no_spawn": true,
	}
	return entry
}

// managementGatewayLoadedTools are the Apteva Server tools an ordinary agent
// keeps loaded instead of deferred. Keep this to the two read-only lists.
var managementGatewayLoadedTools = []string{"apps_list", "agents_list"}

func managementGatewayConfig(inst *Agent, serverBin, serverPort string) map[string]any {
	loading := map[string]any{"default": "deferred"}
	if inst != nil && inst.Kind == "platform_helper" {
		// The Helper reaches project apps only through this pair, and a call
		// always follows a search. Deferred, each needed its own search_tools
		// round before the first app call; kept loaded, none is needed.
		pinned := map[string]any{"app_tool_search": "always", "app_tool_call": "always"}
		for _, name := range []string{"apps_list", "apps_marketplace", "apps_install"} {
			if platformToolAllowed(inst, name) {
				pinned[name] = "always"
			}
		}
		loading["tools"] = pinned
	} else if inst != nil {
		// "Is app X installed" and "which agent does Y" are the questions an
		// agent with these tools is asked first. Deferred, the agent must
		// already know to search for a list tool, and a search for the app's
		// own subject finds nothing. An agent limited to other tools keeps
		// its limit: nothing it may not call is loaded.
		pinned := map[string]any{}
		for _, name := range managementGatewayLoadedTools {
			if platformToolAllowed(inst, name) {
				pinned[name] = "always"
			}
		}
		if len(pinned) > 0 {
			loading["tools"] = pinned
		}
	}
	return map[string]any{
		"name":         platformMCPName,
		"url":          "http://127.0.0.1:" + serverPort + platformMCPPath,
		"transport":    "http",
		"tool_loading": loading,
	}
}

const (
	firstWait     = "main_pace"
	firstWaitTime = 24 * time.Hour
)

// restoreFirstWait hands Core how a new agent waits before it has decided that
// itself. Core owns the timing from then on, so a saved one always wins. The
// timer stays while messages come in. Without one, Core would wake the agent
// 30 minutes after its first message to ask for a decision.
func restoreFirstWait(config map[string]any, instConfig string, now time.Time) {
	if _, ok := config[firstWait]; ok || instConfig == "" {
		return
	}
	var saved map[string]any
	if json.Unmarshal([]byte(instConfig), &saved) == nil && saved[firstWait] != nil {
		config[firstWait] = map[string]any{"sleep": "24h", "next_wake_at": now.Add(firstWaitTime).UTC().Format(time.RFC3339)}
	}
}

// mergeServerOwnedMCPs is the single attachment path for fresh and adopted
// cores. Replacing system entries by name keeps one current gateway URL even
// when a saved config contains an older or duplicate entry.
func mergeServerOwnedMCPs(inst *Agent, config map[string]any, gateway, output, channels map[string]any) bool {
	includeGateway := platformMCPAttached(inst)
	includeChannels := true
	var instCfg map[string]any
	if inst.Config != "" {
		_ = json.Unmarshal([]byte(inst.Config), &instCfg)
	}
	if v, ok := instCfg["include_channels"].(bool); ok {
		includeChannels = v
	}

	var entries []any
	if includeGateway {
		entries = append(entries, gateway)
	}
	if includeChannels {
		entries = append(entries, output, channels)
	}
	if existing, ok := config["mcp_servers"].([]any); ok {
		for _, raw := range existing {
			entry, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			name, _ := entry["name"].(string)
			if name == "apteva-server" || isServerOwnedOutputMCP(name) {
				continue
			}
			entries = append(entries, entry)
		}
	}
	config["mcp_servers"] = entries
	return includeChannels
}

// agentOutputMCPConfig is main's central operator-output surface: one mutable
// status, full Inbox publication, and explicit external notifications. It is
// always loaded for main and never attached to user conversation threads.
func agentOutputMCPConfig(url string) map[string]any {
	return map[string]any{
		"name":      agentOutputMCPName,
		"url":       url,
		"transport": "http",
		"no_spawn":  true,
		"tool_loading": map[string]any{
			"default": "always",
		},
	}
}

func isServerOwnedOutputMCP(name string) bool {
	switch strings.TrimSpace(name) {
	case "channels", "apteva-channels", agentOutputMCPName, "apteva-agent-output":
		return true
	default:
		return false
	}
}

func waitForChannelMCPReady(server *channelMCPServer) {
	if server == nil {
		return
	}
	for i := 0; i < 50; i++ {
		conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", server.port), 50*time.Millisecond)
		if err == nil {
			_ = conn.Close()
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func NewAgentManager(dataDir, coreCmd string) *AgentManager {
	os.MkdirAll(dataDir, 0755)
	return &AgentManager{
		processes: make(map[int64]*runningAgent),
		dataDir:   dataDir,
		coreCmd:   coreCmd,
	}
}

func (im *AgentManager) gatewayCommand() string {
	if strings.TrimSpace(im.serverCmd) != "" {
		return im.serverCmd
	}
	serverBin, _ := os.Executable()
	return serverBin
}

// allocPort asks the OS for a free ephemeral port by binding to :0 and
// immediately closing the listener. The kernel returns a high-numbered
// port that's guaranteed free at the instant of the Listen call. We
// hand that port to the child process, which binds it itself a few ms
// later.
//
// This replaces the old counter+probe approach that made us vulnerable
// to orphaned cores from previous apteva-server runs hijacking the same
// port and poisoning the in-memory map. Port 0 allocation makes that
// class of failure structurally impossible: the OS simply never returns
// a port that's currently bound, so zombies can't collide.
//
// Cross-platform: binds-and-closes works identically on Linux, macOS,
// Windows, BSD — every OS's TCP stack exposes port 0 allocation.
//
// Residual race: between our Close() and the child's subsequent
// net.Listen (~10ms window), another process could in theory grab the
// same high-numbered port. In practice this never happens — ephemeral
// ranges are thousands of ports wide and kernels spread allocations
// across them. If it ever does, the child's Listen fails and our
// spawn-health-check catches it; the next Start call gets a different
// port.
func (im *AgentManager) allocPort() int {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		// Should be unreachable on any platform we target — the
		// kernel always has ephemeral ports to hand out. Fall back to
		// a high fixed port and let the caller's bind surface the
		// eventual error.
		log.Printf("[SPAWN] port 0 allocation failed: %v — falling back to 0 (let child pick)", err)
		return 0
	}
	port := l.Addr().(*net.TCPAddr).Port
	l.Close()
	return port
}

func (im *AgentManager) instanceDir(id int64) string {
	dir := filepath.Join(im.dataDir, fmt.Sprintf("instance_%d", id))
	os.MkdirAll(dir, 0700)
	return dir
}

// InstanceDir is the exported accessor for an instance's on-disk directory
// (config.json, history/, memory.jsonl). Used by environment snapshotting to
// capture/restore an agent's full state. Like instanceDir it ensures the
// directory exists.
func (im *AgentManager) InstanceDir(id int64) string { return im.instanceDir(id) }

// PreSeedConfig writes a starting config.json into an instance's
// directory. Start reads disk-first ("Disk config.json is the single
// source of truth"), so any field the caller wants the spawned core
// to see, including mcp_servers, has to land on disk before Start runs.
func (im *AgentManager) PreSeedConfig(instID int64, cfgJSON string) error {
	dir := im.instanceDir(instID)
	return os.WriteFile(filepath.Join(dir, "config.json"), []byte(cfgJSON), 0600)
}

// ProviderInfo holds provider metadata for config.json injection.
type ProviderInfo struct {
	// Resolve capabilities for a per-agent model outside the shared tier list.
	reasoningCatalog    func(context.Context) ([]ModelInfo, error)
	ServiceTier         string
	ServiceTiers        []string
	AvailableModels     map[string]bool
	ModelPolicy         *RuntimeModelPolicy
	ModelSelectionError bool
	Type                string
	ModelLarge          string
	ModelMedium         string
	ModelSmall          string
	RealtimeVoice       string
	Realtime            *RuntimeRealtimeCatalog
	Builtins            ProviderBuiltins
	BuiltinTools        []string
	ModelCapabilities   map[string]ProviderModelCapabilities
}

// Start launches a core process for the given instance.
// providerEnv contains decrypted provider env vars to inject.
// providerPool provides LLM provider configs for config.json (first = default).
// serverPort is this server's port so core can POST telemetry back.
// ChannelConfig holds decrypted channel config for auto-start.
type ChannelConfig struct {
	Type   string
	Config map[string]string // decrypted config (e.g. {"bot_token": "...", "bot_name": "..."})
}

func providerEnvKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	return keys
}

func coreProcessBaseEnv(dir string) []string {
	// A server process commonly carries deployment credentials and unrelated
	// integration secrets. Agent cores get only the OS/runtime values they need;
	// provider credentials are appended separately from the scoped resolver.
	keys := []string{
		"PATH", "TMPDIR", "TMP", "TEMP", "LANG", "LC_ALL", "TZ",
		"SSL_CERT_FILE", "SSL_CERT_DIR", "APTEVA_CORE_BIN", "APTEVA_SERVER_BIN",
		"APTEVA_TOOL_SEARCH", "APTEVA_EAGER_TOOL_LIMIT", "APTEVA_LLM_MAX_CONNS_PER_HOST",
		"APTEVA_LLM_RESPONSE_HEADER_TIMEOUT", "APTEVA_STREAM_IDLE_TIMEOUT",
		"APTEVA_OPENAI_PROMPT_CACHE", "APTEVA_OPENAI_PROMPT_CACHE_RETENTION",
		"APTEVA_MCP_CONNECT_ALLOWLIST", "APTEVA_DUMP_STREAM", "APTEVA_DUMP_STREAM_EVENTS",
		"APTEVA_ENV_CAPTURE", // process-test seam
	}
	env := []string{"HOME=" + dir, "APTEVA_DATA_DIR=" + dir}
	for _, key := range keys {
		if value, ok := os.LookupEnv(key); ok {
			env = append(env, key+"="+value)
		}
	}
	return env
}

func (im *AgentManager) Start(inst *Agent, providerEnv map[string]string, serverPort string, providerPool []ProviderInfo, instanceSecret string, channelConfigs ...ChannelConfig) error {
	log.Printf("[SPAWN] Start called for agent=%d name=%q project=%s", inst.ID, inst.Name, inst.ProjectID)
	im.mu.Lock()
	defer im.mu.Unlock()

	if ri, running := im.processes[inst.ID]; running && ri.isRunning() {
		log.Printf("[SPAWN] agent=%d already running pid=%d port=%d", inst.ID, ri.processID(), ri.port)
		return fmt.Errorf("%w: instance %d", errAgentAlreadyRunning, inst.ID)
	}

	var resources runtimeResourceRecord
	if im.LoadProcessResources != nil {
		var err error
		resources, err = im.LoadProcessResources(inst.ID)
		if err != nil {
			return fmt.Errorf("agent resource policy unavailable: %w", err)
		}
	}
	if err := validateAgentResources(resources.Policy); err != nil {
		return err
	}
	processResources := resolveProcessResources(resources.Policy.Process)
	if err := validateLocalProcessResources(processResources); err != nil {
		return err
	}
	port := im.allocPort()
	dir := im.instanceDir(inst.ID)

	// Get server binary path for MCP gateway.
	serverBin := im.gatewayCommand()

	// Build config.json — restore saved config from DB, then ensure directive/mode/gateway are current

	gateway := managementGatewayConfig(inst, serverBin, serverPort)

	// Disk config.json is the single source of truth.
	// Core owns it — threads, directives, MCP connections are all here.
	// Server only injects gateway + channels MCP entries (URLs change on each start).
	config := map[string]any{}
	if diskConfig, err := os.ReadFile(filepath.Join(dir, "config.json")); err == nil {
		json.Unmarshal(diskConfig, &config)
	}

	// Wizard hand-off: handleCreateInstance writes operator-selected
	// MCP servers (per-connection HTTP entries from the Setup step's
	// bound_connection_ids) into the DB row's inst.Config field — but
	// for a brand-new instance, disk config.json doesn't exist yet,
	// so those entries would be silently dropped at the disk-read
	// above. Merge them in (dedupe by name) so the wizard's choices
	// reach core. Once disk config.json exists and contains them,
	// subsequent starts pull them from disk and the dedupe makes
	// this a no-op.
	if inst.Config != "" {
		var instCfg map[string]any
		if json.Unmarshal([]byte(inst.Config), &instCfg) == nil {
			if staged, ok := instCfg["mcp_servers"].([]any); ok && len(staged) > 0 {
				existing, _ := config["mcp_servers"].([]any)
				seen := map[string]bool{}
				for _, s := range existing {
					if sm, ok := s.(map[string]any); ok {
						if name, _ := sm["name"].(string); name != "" {
							seen[name] = true
						}
					}
				}
				for _, s := range staged {
					if sm, ok := s.(map[string]any); ok {
						if name, _ := sm["name"].(string); name == "" || seen[name] {
							continue
						}
					}
					existing = append(existing, s)
				}
				config["mcp_servers"] = existing
			}
		}
	}

	restoreAutomaticToolLoading(inst.ID, config, inst.Config)
	restoreFirstWait(config, inst.Config, time.Now())

	// Core owns directive evolution; the server stores only the authored base
	// and compiles private controls at this Core boundary.
	if _, hasDirective := config["directive"]; !hasDirective {
		config["directive"] = inst.Directive
	}
	directive, _ := config["directive"].(string)
	config["directive"] = compileAgentDirective(directive, inst.Mode, inst.Proactivity)
	delete(config, "mode")
	delete(config, "proactivity")

	// Read default_provider from instance config. The disk metadata branch is
	// retained for old installations; current servers persist it in the agent
	// DB config so every restart resolves the same provider.
	defaultProvider := configuredAgentDefaultProvider(inst.Config)
	if instCfg, ok := config["_instance_config"].(string); defaultProvider == "" && ok {
		var ic map[string]any
		json.Unmarshal([]byte(instCfg), &ic)
		if diskDefault, _ := ic["default_provider"].(string); strings.TrimSpace(diskDefault) != "" {
			defaultProvider = providerKeyFromName(diskDefault)
		}
	}

	effort := configuredReasoning(inst.Config)
	config["reasoning"] = effort
	// Inject providers array into config (core reads "providers" field)
	if len(providerPool) > 0 {
		selected := effectiveProviderDefault(providerPool, configuredAgentDefaultProvider(inst.Config))
		if err := validateProviderModel(providerPool, selected, configuredAgentModelOverride(inst.Config, selected)); err != nil {
			return err
		}
		provArray := buildAgentCoreProviderConfigs(providerPool, realtimeConfigFromDisk(inst.Config, config), defaultProvider)
		for _, provider := range provArray {
			if builtins := runtimeBuiltins(provider); len(builtins) > 0 {
				name, _ := provider["name"].(string)
				if _, err := (&Server{agents: im}).validateProviderBuiltins(context.Background(), name, builtins); err != nil {
					return err
				}
			}
		}
		if selected == "" {
			for _, info := range providerPool {
				if info.ModelPolicy != nil {
					return fmt.Errorf("no compatible agent models configured; update model selections in Providers settings")
				}
			}
		}
		if len(provArray) > 0 {
			config["providers"] = provArray
			delete(config, "provider") // remove legacy single-provider field
		}
	}
	// Realtime is capability-gated but should work out of the box when a
	// realtime provider is present. Preserve an explicit disk false.
	enableRealtimeByDefault(config, providerPool)

	// Core no longer owns browser sessions. Strip any stale legacy
	// browser config so old instance files cannot register duplicate
	// computer tools beside the Computer app MCP tools.
	delete(config, "computer")

	// Create channels infrastructure for this instance
	ic := &AgentChannels{registry: NewChannelRegistry()}
	ic.cli = NewCLIBridge()
	ic.registry.Register(ic.cli)

	// Let the Apteva Apps framework register its per-instance
	// channels (chat, future helpdesk, …) before the channels MCP
	// boots — the MCP's tool schema is fixed at serve() time but the
	// registry is read per tool call, so ordering here is safety +
	// consistency, not correctness.
	if im.PostChannelsInit != nil {
		im.PostChannelsInit(inst, ic)
	}

	// Start the conversation-only Channels MCP and main-owned operator-output
	// MCP over the same per-agent registry.
	channelsMCP, err := newProfiledChannelMCPServer(ic.registry, channelMCPProfileConversation)
	if err == nil {
		channelsMCP.ic = ic
		im.recordApprovals(inst.ID, channelsMCP)
		// Close over the project AND this instance's attached MCP
		// servers so the channel MCP enumerates only the components
		// belonging to apps the agent actually has access to. Pre-fix
		// the catalog was project-wide — an agent with only the
		// `media` MCP attached would still see `storage`'s file-card
		// in its `respond` description and dutifully attach it,
		// confusing the user (and the storage app, which the agent
		// can't actually call).
		//
		// MCP names are extracted from the user-side mcp_servers
		// list as it stood when the agent was started (system MCPs
		// like `channels` and `apteva-server` aren't in this list
		// yet at this point in Start — they get appended below).
		// Frozen-at-start: changing the agent's MCP set requires a
		// restart for the catalog to refresh.
		if im.ComponentCatalog != nil {
			pid := inst.ProjectID
			attached := extractMCPNames(config)
			channelsMCP.componentCatalog = func() []componentEntry {
				return im.ComponentCatalog(pid, attached)
			}
			// One-time diagnostic: log the catalog the agent will
			// see in its respond tool description. Helps confirm the
			// pipeline is wired correctly without having to dig
			// through truncated MCP-HTTP logs.
			cat := im.ComponentCatalog(pid, attached)
			log.Printf("[CHAT-MCP] agent=%d project=%s attached_mcps=%v catalog=%d entries",
				inst.ID, pid, attached, len(cat))
			for _, c := range cat {
				log.Printf("[CHAT-MCP]   {app:%q, name:%q, slots:%v}", c.App, c.Name, c.Slots)
			}
		}
	}
	if err != nil {
		return fmt.Errorf("failed to start conversation channels MCP: %w", err)
	}
	outputMCP, err := newProfiledChannelMCPServer(ic.registry, channelMCPProfileAgentOutput)
	if err != nil {
		channelsMCP.close()
		return fmt.Errorf("failed to start agent output MCP: %w", err)
	}
	outputMCP.ic = ic
	ic.mcp = channelsMCP
	ic.outputMCP = outputMCP
	go channelsMCP.serve()
	go outputMCP.serve()

	waitForChannelMCPReady(channelsMCP)
	waitForChannelMCPReady(outputMCP)

	// Main keeps the conversation server only as a deferred scope that the
	// server can grant to API-created user conversations. Main's own active
	// output schemas come from the separate always-loaded operator surface.
	channelsEntry := channelsMCPConfig(channelsMCP.url())
	outputEntry := agentOutputMCPConfig(outputMCP.url())

	includeChannels := mergeServerOwnedMCPs(inst, config, gateway, outputEntry, channelsEntry)
	if im.AuthorizeMCPConfig != nil {
		if err := im.AuthorizeMCPConfig(inst, config); err != nil {
			ic.Stop()
			return err
		}
	}

	if im.CapabilityMemorySync != nil {
		if err := im.CapabilityMemorySync(inst, includeChannels, false); err != nil {
			log.Printf("[CAPABILITY-MEMORY] startup sync agent=%d include_channels=%v: %v", inst.ID, includeChannels, err)
		}
	}

	configData, _ := json.MarshalIndent(config, "", "  ")
	os.WriteFile(filepath.Join(dir, "config.json"), configData, 0600)

	// Generate a unique API key for this core instance. Persisted on
	// the agent row so a new server process can reattach to a
	// detached, still-running core after an update.
	coreAPIKey := inst.CoreAPIKey
	if coreAPIKey == "" {
		coreAPIKey = "core_" + generateToken(16)
	}

	cmd := exec.Command(im.coreCmd, "--headless")
	cmd.Dir = dir
	env := append(coreProcessBaseEnv(dir),
		"API_PORT="+itoa64(int64(port)),
		"NO_TUI=1",
		"NO_CONSOLE=1", // server has its own ConsoleLogger
		"SERVER_URL=http://127.0.0.1:"+serverPort,
		"TELEMETRY_URL=http://127.0.0.1:"+serverPort+"/api/telemetry",
		"TELEMETRY_LIVE_URL=http://127.0.0.1:"+serverPort+"/api/telemetry/live",
		// Phase 2: write both legacy + canonical env names so a future
		// apteva-core build can read AGENT_ID / AGENT_SECRET first and
		// fall back to INSTANCE_*. Once every running core has been
		// upgraded past that point, Phase 4 drops the legacy vars.
		"INSTANCE_ID="+itoa64(inst.ID),
		"AGENT_ID="+itoa64(inst.ID),
		"PROJECT_ID="+inst.ProjectID,
		"APTEVA_API_KEY="+coreAPIKey,
		"INSTANCE_SECRET="+instanceSecret,
		"AGENT_SECRET="+instanceSecret,
	)
	if im.ProjectParallel != nil && inst.ProjectID != "" {
		n, err := im.ProjectParallel(inst.ProjectID)
		if err != nil {
			return fmt.Errorf("load project turn limit: %w", err)
		}
		if n > 0 {
			if !slices.Contains(im.systemCapabilities().Features, "parallel") {
				return errors.New("this Core cannot enforce project parallelism")
			}
			dir := filepath.Join(im.dataDir, "turns", systemDigest(inst.ProjectID))
			if err := os.MkdirAll(dir, 0700); err != nil {
				return err
			}
			env = append(env, "APTEVA_TURN_DIR="+dir, "APTEVA_TURN_LIMIT="+strconv.Itoa(n))
		}
	}
	// The platform Helper discovers project-scoped app MCPs through the
	// authenticated apteva-server gateway and connects to them only when a
	// dashboard conversation authorizes project work. Those server-minted URLs
	// use this process's loopback origin, which Core otherwise rejects as an
	// unconfigured runtime MCP destination. Trust the broker origin for Helper
	// only; the app proxy still validates its per-install capability and project
	// context before forwarding a call.
	if inst.Kind == "platform_helper" {
		localServerOrigin := "http://127.0.0.1:" + serverPort
		connectAllowlist := strings.TrimSpace(os.Getenv("APTEVA_MCP_CONNECT_ALLOWLIST"))
		if connectAllowlist == "" {
			connectAllowlist = localServerOrigin
		} else {
			connectAllowlist = localServerOrigin + "," + connectAllowlist
		}
		env = childEnvWithOverrides(env, map[string]string{
			"APTEVA_MCP_CONNECT_ALLOWLIST": connectAllowlist,
		})
	}
	for k, v := range providerEnv {
		env = append(env, k+"="+v)
	}
	cmd.Env = env
	cmd.Stdout = os.Stdout
	stderrW, stderrR, err := createCoreStderr(coreStderrPath(im.dataDir, inst.ID))
	if err != nil {
		ic.Stop()
		return fmt.Errorf("create core stderr file: %w", err)
	}
	cmd.Stderr = stderrW
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	releaseResources, resourceErr := configureProcessResources(cmd, processResourceOwner{"agent", itoa64(inst.ID)}, processResources)
	if resourceErr != nil {
		stderrW.Close()
		stderrR.Close()
		ic.Stop()
		return resourceErr
	}
	log.Printf("[SPAWN] exec %s --headless dir=%s port=%d providerEnvKeys=%v", im.coreCmd, dir, port, providerEnvKeys(providerEnv))
	err = cmd.Start()
	stderrW.Close() // Core has its own copy
	if err != nil {
		stderrR.Close()
		releaseResources()
		log.Printf("[SPAWN] exec failed: %v", err)
		ic.Stop()
		return fmt.Errorf("failed to start core: %w", err)
	}
	log.Printf("[SPAWN] core started agent=%d pid=%d port=%d", inst.ID, cmd.Process.Pid, port)
	stderr := followCoreStderr(stderrR, nil)

	// Background health check — dial the port every 100ms for 5s so we can
	// see in logs exactly when (or if) core becomes reachable.
	go func(id int64, pid, p int) {
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", p), 100*time.Millisecond)
			if err == nil {
				conn.Close()
				log.Printf("[SPAWN] core agent=%d pid=%d port=%d is LISTENING", id, pid, p)
				return
			}
			time.Sleep(100 * time.Millisecond)
		}
		log.Printf("[SPAWN] core agent=%d pid=%d port=%d FAILED to listen within 5s (last check: connection refused)", id, pid, p)
	}(inst.ID, cmd.Process.Pid, port)

	ri := &runningAgent{cmd: cmd, port: port, pid: cmd.Process.Pid, coreAPIKey: coreAPIKey, channels: ic, done: make(chan struct{}), providerEnv: providerEnvFingerprint(providerEnv), stderr: stderr}
	ri.releaseResources = releaseResources
	if identity, e := readRuntimeProcessIdentity(cmd.Process.Pid); e == nil {
		ri.resourceIdentity = &identity
	}
	im.processes[inst.ID] = ri
	inst.Port = port
	inst.Pid = cmd.Process.Pid
	inst.CoreAPIKey = coreAPIKey
	inst.Status = "running"
	procDiagStop := make(chan struct{})
	go monitorCoreProc(ri, cmd.Process.Pid, procDiagStop)

	// Auto-start persisted channels (e.g. telegram)
	for _, cc := range channelConfigs {
		if cc.Type == "telegram" && cc.Config["bot_token"] != "" {
			corePort := port
			ck := coreAPIKey
			sendEvent := func(text, threadID string) {
				body, _ := json.Marshal(map[string]any{"message": text, "thread_id": threadID})
				req, _ := http.NewRequest("POST", fmt.Sprintf("http://127.0.0.1:%d/event", corePort), strings.NewReader(string(body)))
				req.Header.Set("Content-Type", "application/json")
				if ck != "" {
					req.Header.Set("Authorization", "Bearer "+ck)
				}
				if resp, err := (&http.Client{Transport: coreProxyClient.Transport, Timeout: 15 * time.Second}).Do(req); err == nil {
					io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
					resp.Body.Close()
				}
			}
			gw := NewTelegramGateway(cc.Config["bot_token"], ic.registry, sendEvent)
			if botName, err := gw.Start(); err == nil {
				ic.telegram = gw
				ic.registry.AddFactory(gw.ChannelFactory())
				log.Printf("[CHANNELS] auto-started telegram @%s for instance %d", botName, inst.ID)
			}
		}
	}

	// Wait for process exit in background — clean up channels on exit
	instID := inst.ID
	spawnedPid := cmd.Process.Pid
	spawnedPort := port
	startedAt := time.Now()
	go func() {
		waitErr := ri.wait()
		lived := time.Since(startedAt)
		close(procDiagStop)
		procSnapshot := ri.procSnapshot()
		stateDesc := describeProcessState(cmd.ProcessState)
		coreErr := ri.stderr.finish()
		log.Printf("[SPAWN] core EXITED agent=%d pid=%d port=%d lived=%s waitErr=%v %s lastProc={%s}",
			instID, spawnedPid, spawnedPort, lived, waitErr, stateDesc, procSnapshot)
		exitCode := -1
		if cmd.ProcessState != nil {
			exitCode = cmd.ProcessState.ExitCode()
		}
		im.mu.Lock()
		if im.processes[instID] == ri {
			delete(im.processes, instID)
		}
		im.recordCoreExitLocked(instID, coreExit{pid: spawnedPid, exitCode: exitCode, stderr: coreErr})
		im.mu.Unlock()
		if ri.channels != nil {
			ri.channels.Stop()
		}
		log.Printf("[SPAWN] cleaned up process map for agent=%d", instID)
	}()

	return nil
}

func providerIsDefault(providerType, configuredDefault string, index int) bool {
	providerType = strings.ToLower(strings.TrimSpace(providerType))
	configuredDefault = strings.ToLower(strings.TrimSpace(configuredDefault))
	if configuredDefault == "" {
		return index == 0
	}
	if providerType == configuredDefault {
		return true
	}
	baseProvider := strings.TrimSuffix(providerType, "-realtime")
	return baseProvider != providerType && baseProvider == configuredDefault
}

func isRealtimeProviderType(providerType string) bool {
	return strings.HasSuffix(providerKeyFromName(providerType), "-realtime")
}

func configuredAgentDefaultProvider(configJSON string) string {
	var config map[string]any
	if json.Unmarshal([]byte(configJSON), &config) != nil {
		return ""
	}
	value, _ := config["default_provider"].(string)
	return providerKeyFromName(value)
}

func configuredAgentModelOverride(configJSON, providerName string) string {
	var config map[string]any
	if json.Unmarshal([]byte(configJSON), &config) != nil {
		return ""
	}
	override, _ := config["model_override"].(map[string]any)
	provider, _ := override["provider"].(string)
	model, _ := override["model"].(string)
	if providerKeyFromName(provider) != providerKeyFromName(providerName) {
		return ""
	}
	return strings.TrimSpace(model)
}

// providerResolution explains how a provider default was chosen: whether an
// explicit pin was honored, and when it was not, why the pool could not
// satisfy it. Callers that only need the name use effectiveProviderDefault.
type providerResolution struct {
	Provider    string // provider that will actually run; "" when none is eligible
	Requested   string // normalized explicit pin; "" when the caller did not pin
	Substituted bool   // Requested was set but could not be honored
	Reason      string // why Requested lost, set only when Substituted
}

// effectiveProviderDefault resolves an explicit agent pin against the current
// text-provider pool. Missing or stale pins fall back deterministically to the
// first text provider supplied by GetProviderPool.
func effectiveProviderDefault(pool []ProviderInfo, configured string) string {
	return resolveProviderDefault(pool, configured).Provider
}

// resolveProviderDefault resolves an explicit agent pin and reports whether it
// survived. An unsatisfiable pin still falls back to the first eligible text
// provider — that resilience is deliberate, so a stale pin cannot strand an
// agent — but it is no longer indistinguishable from an unpinned request:
// Substituted records that it happened and Reason records why, and the
// substitution is logged rather than passing silently.
func resolveProviderDefault(pool []ProviderInfo, configured string) providerResolution {
	eligible, excluded := eligibleProviderPoolWithExclusions(pool)
	res := providerResolution{Requested: providerKeyFromName(configured)}
	if res.Requested != "" {
		for _, provider := range eligible {
			name := providerKeyFromName(provider.Type)
			if !isRealtimeProviderType(name) && name == res.Requested {
				res.Provider = name
				return res
			}
		}
		res.Substituted = true
		res.Reason = providerMissReason(res.Requested, pool, excluded)
	}
	for _, provider := range eligible {
		name := providerKeyFromName(provider.Type)
		if name != "" && !isRealtimeProviderType(name) {
			res.Provider = name
			if res.Substituted {
				log.Printf("[PROVIDER] requested provider %q unavailable (%s) — substituting %q; "+
					"this agent will NOT run the requested provider", res.Requested, res.Reason, name)
			}
			return res
		}
	}
	if res.Substituted {
		log.Printf("[PROVIDER] requested provider %q unavailable (%s) and no eligible text provider remains",
			res.Requested, res.Reason)
	}
	return res
}

// providerMissReason explains why a requested provider is absent from the
// eligible pool: filtered by model policy (naming the tier that failed),
// present but realtime-only, or never configured for this scope at all.
func providerMissReason(requested string, pool []ProviderInfo, excluded []providerExclusion) string {
	for _, ex := range excluded {
		if ex.Provider == requested {
			return "filtered by model policy: " + ex.Reason
		}
	}
	for _, info := range pool {
		if providerKeyFromName(info.Type) == requested {
			if isRealtimeProviderType(requested) {
				return "provider is realtime-only and cannot serve agent reasoning"
			}
			return "provider is in the pool but not eligible"
		}
	}
	return "provider is not configured for this user/project"
}

func buildCoreProviderConfigs(pool []ProviderInfo, configuredDefault string) []map[string]any {
	pool = eligibleProviderPool(pool)
	defaultProvider := effectiveProviderDefault(pool, configuredDefault)
	providers := make([]map[string]any, 0, len(pool))
	for i, provider := range pool {
		name := providerKeyFromName(provider.Type)
		if name == "" {
			continue
		}
		entry := map[string]any{
			"name": name,
			"models": map[string]string{
				"large":  provider.ModelLarge,
				"medium": provider.ModelMedium,
				"small":  provider.ModelSmall,
			},
			"default": providerIsDefault(name, defaultProvider, i),
		}
		if tier, err := validateServiceTier(name, provider.ServiceTiers, provider.ServiceTier); err == nil && tier != "" {
			entry["service_tier"] = tier
		}
		if provider.RealtimeVoice != "" {
			entry["realtime_voice"] = provider.RealtimeVoice
		}
		if len(provider.ModelCapabilities) > 0 {
			entry["model_capabilities"] = provider.ModelCapabilities
		}
		if len(provider.Builtins) > 0 {
			entry["builtins"] = provider.Builtins
		}
		if len(provider.BuiltinTools) > 0 {
			entry["builtin_tools"] = provider.BuiltinTools
		}
		withClaudeSubscriptionCapabilities(entry)
		providers = append(providers, entry)
	}
	return providers
}

func applyAgentModelOverride(providers []map[string]any, providerName, model string) {
	providerName = providerKeyFromName(providerName)
	model = strings.TrimSpace(model)
	if providerName == "" || model == "" {
		return
	}
	for _, provider := range providers {
		name, _ := provider["name"].(string)
		if providerKeyFromName(name) != providerName {
			continue
		}
		provider["models"] = map[string]string{
			"large":  model,
			"medium": model,
			"small":  model,
		}
		withClaudeSubscriptionCapabilities(provider)
		return
	}
}

func buildAgentCoreProviderConfigs(pool []ProviderInfo, configJSON string, fallbackDefault ...string) []map[string]any {
	configuredDefault := configuredAgentDefaultProvider(configJSON)
	if configuredDefault == "" && len(fallbackDefault) > 0 {
		configuredDefault = providerKeyFromName(fallbackDefault[0])
	}
	pool = eligibleProviderPool(pool)
	providers := buildCoreProviderConfigs(pool, configuredDefault)
	applyAgentServiceTiers(providers, pool, savedAgentServiceTiers(configJSON))
	applyAgentBuiltins(providers, savedAgentBuiltins(configJSON))
	var saved struct {
		Providers []map[string]any `json:"providers"`
	}
	if json.Unmarshal([]byte(configJSON), &saved) == nil {
		for _, provider := range providers {
			for _, override := range saved.Providers {
				if override["name"] == provider["name"] {
					for _, field := range []string{"image_generation", "realtime_voice", "realtime_models", "realtime_execution"} {
						if value, exists := override[field]; exists {
							provider[field] = value
						}
					}
				}
			}
		}
	}

	effectiveDefault := effectiveProviderDefault(pool, configuredDefault)
	model := configuredAgentModelOverride(configJSON, effectiveDefault)
	if err := validateProviderModel(pool, effectiveDefault, model); err != nil {
		log.Printf("[RUNTIME-MODELS] ignoring incompatible saved agent override: %v", err)
	} else {
		applyAgentModelOverride(providers, effectiveDefault, model)
		if configuredReasoning(configJSON) != "auto" {
			restoreReasoningCapabilities(providers, saved.Providers, effectiveDefault, model)
		}
	}
	realtimeProvider, realtimeModel := configuredAgentRealtimeSelection(configJSON)
	if realtimeProvider != "" || realtimeModel != "" {
		if provider, selectedModel, err := resolveRealtimeSelection(pool, realtimeProvider, realtimeModel); err != nil {
			log.Printf("[RUNTIME-MODELS] ignoring incompatible saved realtime choice: %v", err)
		} else {
			applyRealtimeSelection(providers, provider, selectedModel)
			var voiceConfig struct {
				Voice string `json:"realtime_voice"`
			}
			_ = json.Unmarshal([]byte(configJSON), &voiceConfig)
			// Explicit per-provider voice survives hydration; catalog defaults
			// only fill the absence of an operator choice.
			for _, name := range []string{provider, strings.TrimSuffix(provider, "-realtime")} {
				for _, entry := range saved.Providers {
					if entry["name"] == name {
						if voice, ok := entry["realtime_voice"].(string); ok && voice != "" {
							voiceConfig.Voice = voice
							break
						}
					}
				}
				if voiceConfig.Voice != "" {
					break
				}
			}
			if voiceConfig.Voice == "" {
				for _, info := range pool {
					if info.Type == provider {
						voiceConfig.Voice = realtimeDefaultVoice(info, selectedModel)
						break
					}
				}
			}
			if voiceConfig.Voice != "" {
				applyRealtimeVoice(providers, provider, voiceConfig.Voice)
			}
		}
	}
	return providers
}

func requestedTextProviderDefault(providers []map[string]any) (string, error) {
	selected := ""
	for _, provider := range providers {
		isDefault, _ := provider["default"].(bool)
		if !isDefault {
			continue
		}
		name, _ := provider["name"].(string)
		name = providerKeyFromName(name)
		if name == "" || isRealtimeProviderType(name) {
			continue
		}
		if selected != "" && selected != name {
			return "", fmt.Errorf("multiple default LLM providers requested")
		}
		selected = name
	}
	return selected, nil
}

// hydrateCoreProviderConfigs turns the dashboard's intentionally narrow
// {name, default} selection into the complete provider configuration expected
// by Core. Explicit per-agent overrides remain supported for API clients.
func hydrateCoreProviderConfigs(pool []ProviderInfo, configuredDefault string, requested []map[string]any) ([]map[string]any, string, error) {
	pool = eligibleProviderPool(pool)
	requestedDefault, err := requestedTextProviderDefault(requested)
	if err != nil {
		return nil, "", err
	}
	if requestedDefault == "" {
		requestedDefault = configuredDefault
	}
	effectiveDefault := effectiveProviderDefault(pool, requestedDefault)
	if effectiveDefault == "" {
		return nil, "", fmt.Errorf("no LLM provider configured")
	}
	if requestedDefault != "" && providerKeyFromName(requestedDefault) != effectiveDefault {
		return nil, "", fmt.Errorf("LLM provider %q is not configured for this project", requestedDefault)
	}

	providers := buildCoreProviderConfigs(pool, effectiveDefault)
	byName := make(map[string]map[string]any, len(requested))
	for _, provider := range requested {
		name, _ := provider["name"].(string)
		name = providerKeyFromName(name)
		if name != "" {
			byName[name] = provider
		}
	}
	for _, provider := range providers {
		name, _ := provider["name"].(string)
		override := byName[name]
		if value, sent := override["service_tier"]; sent && value != nil {
			checked := map[string]string{}
			if err := mergeAgentServiceTiers(checked, map[string]any{name: value}, pool); err != nil {
				return nil, "", err
			}
			applyAgentServiceTiers([]map[string]any{provider}, pool, checked)
		}
		for _, field := range []string{"models", "model_capabilities", "builtin_tools", "realtime_voice", "realtime_models", "realtime_execution", "image_generation", "builtins"} {
			if value, ok := override[field]; ok {
				provider[field] = value
			}
		}
		withClaudeSubscriptionCapabilities(provider)
	}
	if err := validateProviderModelMaps(pool, providers); err != nil {
		return nil, "", err
	}
	if err := validateRealtimeProviderModelMaps(pool, providers); err != nil {
		return nil, "", err
	}
	return providers, effectiveDefault, nil
}

func enableRealtimeByDefault(config map[string]any, providers []ProviderInfo) {
	if _, explicitlyConfigured := config["realtime_enabled"]; explicitlyConfigured {
		return
	}
	for _, provider := range providers {
		if strings.HasSuffix(strings.ToLower(strings.TrimSpace(provider.Type)), "-realtime") {
			config["realtime_enabled"] = true
			return
		}
	}
}

func coreHealthOK(port int, coreAPIKey string, timeout time.Duration) bool {
	if port <= 0 {
		return false
	}
	client := &http.Client{Timeout: timeout}
	req, _ := http.NewRequest(http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d/health", port), nil)
	if coreAPIKey != "" {
		req.Header.Set("Authorization", "Bearer "+coreAPIKey)
	}
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	return resp.StatusCode >= 200 && resp.StatusCode < 300
}

// stopSurvivor ends the core that a crashed server left behind, before a new
// one starts for the same agent. Two would work on the same files and messages.
// The recorded pid may belong to another program by now, so it must answer as
// this agent's core or run the core binary.
func (im *AgentManager) stopSurvivor(inst *Agent) {
	if !processAlive(inst.Pid) || !coreHealthOK(inst.Port, inst.CoreAPIKey, 2*time.Second) && !runtimeProcessMatches(inst.Pid, im.coreCmd) {
		return
	}
	p, err := os.FindProcess(inst.Pid)
	if err != nil {
		return
	}
	log.Printf("[RESUME] instance %d (%s): stopping the core pid=%d of the earlier server", inst.ID, inst.Name, inst.Pid)
	for _, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGKILL} {
		_ = p.Signal(sig)
		for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
			if !processAlive(inst.Pid) {
				return
			}
		}
	}
}

func (im *AgentManager) Reattach(inst *Agent, serverPort string, channelConfigs ...ChannelConfig) error {
	if inst == nil {
		return fmt.Errorf("agent is nil")
	}
	if inst.Port <= 0 || inst.Pid <= 0 || inst.CoreAPIKey == "" {
		return fmt.Errorf("missing persisted runtime metadata")
	}
	if !processAlive(inst.Pid) {
		return fmt.Errorf("pid %d is not alive", inst.Pid)
	}
	if !coreHealthOK(inst.Port, inst.CoreAPIKey, 500*time.Millisecond) {
		return fmt.Errorf("core health failed on port %d", inst.Port)
	}

	im.mu.Lock()
	if ri, running := im.processes[inst.ID]; running && ri.isRunning() {
		im.mu.Unlock()
		return fmt.Errorf("%w: instance %d", errAgentAlreadyRunning, inst.ID)
	}
	im.mu.Unlock()

	serverBin := im.gatewayCommand()
	// A surviving core owns its evolving directive and saved state. Read live
	// configuration and refresh only MCP URLs; never replay stale disk config.
	getReq, _ := http.NewRequest(http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d/config", inst.Port), nil)
	getReq.Header.Set("Authorization", "Bearer "+inst.CoreAPIKey)
	getResp, err := (&http.Client{Timeout: 3 * time.Second}).Do(getReq)
	if err != nil {
		return fmt.Errorf("read adopted core config: %w", err)
	}
	var config map[string]any
	decodeErr := json.NewDecoder(io.LimitReader(getResp.Body, 16<<20)).Decode(&config)
	getResp.Body.Close()
	if getResp.StatusCode != http.StatusOK || decodeErr != nil || config == nil {
		return fmt.Errorf("read adopted core config: HTTP %d, decode: %v", getResp.StatusCode, decodeErr)
	}

	ic := &AgentChannels{registry: NewChannelRegistry()}
	ic.cli = NewCLIBridge()
	ic.registry.Register(ic.cli)
	if im.PostChannelsInit != nil {
		im.PostChannelsInit(inst, ic)
	}

	channelsMCP, err := newProfiledChannelMCPServer(ic.registry, channelMCPProfileConversation)
	if err != nil {
		return fmt.Errorf("failed to start conversation channels MCP: %w", err)
	}
	outputMCP, err := newProfiledChannelMCPServer(ic.registry, channelMCPProfileAgentOutput)
	if err != nil {
		channelsMCP.close()
		return fmt.Errorf("failed to start agent output MCP: %w", err)
	}
	channelsMCP.ic = ic
	outputMCP.ic = ic
	im.recordApprovals(inst.ID, channelsMCP, outputMCP)
	ic.mcp = channelsMCP
	ic.outputMCP = outputMCP
	if im.ComponentCatalog != nil {
		pid := inst.ProjectID
		attached := extractMCPNames(config)
		channelsMCP.componentCatalog = func() []componentEntry {
			return im.ComponentCatalog(pid, attached)
		}
	}
	go channelsMCP.serve()
	go outputMCP.serve()
	waitForChannelMCPReady(channelsMCP)
	waitForChannelMCPReady(outputMCP)

	gateway := managementGatewayConfig(inst, serverBin, serverPort)
	channelsEntry := channelsMCPConfig(channelsMCP.url())
	outputEntry := agentOutputMCPConfig(outputMCP.url())

	includeChannels := mergeServerOwnedMCPs(inst, config, gateway, outputEntry, channelsEntry)
	if im.AuthorizeMCPConfig != nil {
		if err := im.AuthorizeMCPConfig(inst, config); err != nil {
			ic.Stop()
			return err
		}
	}
	configData, _ := json.Marshal(map[string]any{"mcp_servers": config["mcp_servers"]})

	req, _ := http.NewRequest(http.MethodPut, fmt.Sprintf("http://127.0.0.1:%d/config", inst.Port), bytes.NewReader(configData))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+inst.CoreAPIKey)
	resp, err := (&http.Client{Timeout: 3 * time.Second}).Do(req)
	if err != nil {
		ic.Stop()
		return fmt.Errorf("refresh live core config: %w", err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		ic.Stop()
		return fmt.Errorf("refresh live core config returned %d", resp.StatusCode)
	}

	proc, _ := os.FindProcess(inst.Pid)
	ri := &runningAgent{cmd: &exec.Cmd{Process: proc}, port: inst.Port, pid: inst.Pid, coreAPIKey: inst.CoreAPIKey, channels: ic, reattached: true}
	ri.stderr = followAdoptedCoreStderr(coreStderrPath(im.dataDir, inst.ID), inst.Pid)
	if identity, e := readRuntimeProcessIdentity(inst.Pid); e == nil {
		ri.resourceIdentity = &identity
	}
	ri.releaseResources = adoptProcessResources(inst.Pid, processResourceOwner{"agent", itoa64(inst.ID)})
	ri.watchResourceExit()
	im.mu.Lock()
	im.processes[inst.ID] = ri
	im.mu.Unlock()

	if im.CapabilityMemorySync != nil {
		if err := im.CapabilityMemorySync(inst, includeChannels, true); err != nil {
			log.Printf("[CAPABILITY-MEMORY] reattach sync agent=%d include_channels=%v: %v", inst.ID, includeChannels, err)
		}
	}

	for _, cc := range channelConfigs {
		if cc.Type == "telegram" && cc.Config["bot_token"] != "" {
			corePort := inst.Port
			ck := inst.CoreAPIKey
			sendEvent := func(text, threadID string) {
				body, _ := json.Marshal(map[string]any{"message": text, "thread_id": threadID})
				req, _ := http.NewRequest("POST", fmt.Sprintf("http://127.0.0.1:%d/event", corePort), strings.NewReader(string(body)))
				req.Header.Set("Content-Type", "application/json")
				if ck != "" {
					req.Header.Set("Authorization", "Bearer "+ck)
				}
				if resp, err := (&http.Client{Transport: coreProxyClient.Transport, Timeout: 15 * time.Second}).Do(req); err == nil {
					io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
					resp.Body.Close()
				}
			}
			gw := NewTelegramGateway(cc.Config["bot_token"], ic.registry, sendEvent)
			if botName, err := gw.Start(); err == nil {
				ic.telegram = gw
				ic.registry.AddFactory(gw.ChannelFactory())
				log.Printf("[CHANNELS] reattached telegram @%s for instance %d", botName, inst.ID)
			}
		}
	}

	log.Printf("[RESUME] agent=%d reattached existing core pid=%d port=%d", inst.ID, inst.Pid, inst.Port)
	return nil
}

// Stop kills a running core process and cleans up channels. Sends
// SIGTERM first and waits up to 2s for core to flush state before
// escalating to SIGKILL.
func (im *AgentManager) Stop(instanceID int64) {
	im.mu.Lock()
	ri, ok := im.processes[instanceID]
	if ok {
		delete(im.processes, instanceID)
	}
	im.mu.Unlock()
	if !ok {
		return
	}
	if ri.channels != nil {
		ri.channels.Stop()
	}
	proc := ri.process()
	if proc == nil {
		return
	}
	// Phase 1: polite SIGTERM.
	log.Printf("[SPAWN] Stop requested agent=%d pid=%d port=%d reattached=%v lastProc={%s}", instanceID, ri.processID(), ri.port, ri.reattached, ri.procSnapshot())
	_ = proc.Signal(syscall.SIGTERM)
	if ri.reattached {
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if !coreHealthOK(ri.port, ri.coreAPIKey, 100*time.Millisecond) {
				return
			}
			time.Sleep(100 * time.Millisecond)
		}
		log.Printf("[SPAWN] Stop escalating SIGKILL agent=%d pid=%d reattached=true", instanceID, ri.processID())
		_ = proc.Kill()
		return
	}
	done := ri.done
	if done == nil {
		done = make(chan struct{})
		ri.done = done
		go func() {
			err := ri.wait()
			log.Printf("[SPAWN] Stop wait agent=%d pid=%d err=%v %s", instanceID, ri.processID(), err, describeProcessState(ri.processState()))
		}()
	}
	select {
	case <-done:
		// clean exit
	case <-time.After(2 * time.Second):
		// Phase 2: escalate. Chrome may be stuck on a navigation or
		// an agent may be ignoring SIGTERM — don't wait forever.
		log.Printf("[SPAWN] Stop escalating SIGKILL agent=%d pid=%d lastProc={%s}", instanceID, ri.processID(), ri.procSnapshot())
		proc.Kill()
		<-done
	}
}

// GetChannels returns the AgentChannels for a running instance, or nil.
func (im *AgentManager) recordApprovals(agentID int64, servers ...*channelMCPServer) {
	if im.ApprovalSent == nil {
		return
	}
	for _, server := range servers {
		server.onApproval = func(thread string, req framework.ApprovalRequest, card int64) {
			im.ApprovalSent(agentID, thread, req, card)
		}
	}
}

func (im *AgentManager) GetChannels(instanceID int64) *AgentChannels {
	im.mu.RLock()
	defer im.mu.RUnlock()
	if ri, ok := im.processes[instanceID]; ok {
		return ri.channels
	}
	return nil
}

// StartTelegram starts the Telegram gateway for an instance.
func (im *AgentManager) StartTelegram(instanceID int64, token string) (string, error) {
	im.mu.RLock()
	ri, ok := im.processes[instanceID]
	im.mu.RUnlock()
	if !ok || ri.channels == nil {
		return "", fmt.Errorf("instance not running")
	}
	if ri.channels.telegram != nil {
		ri.channels.telegram.Stop()
	}
	// sendEvent function — POST to core's /event endpoint
	corePort := ri.port
	coreKey := ri.coreAPIKey
	sendEvent := func(text, threadID string) {
		body, _ := json.Marshal(map[string]any{"message": text, "thread_id": threadID})
		req, _ := http.NewRequest("POST", fmt.Sprintf("http://127.0.0.1:%d/event", corePort), strings.NewReader(string(body)))
		req.Header.Set("Content-Type", "application/json")
		if coreKey != "" {
			req.Header.Set("Authorization", "Bearer "+coreKey)
		}
		if resp, err := (&http.Client{Transport: coreProxyClient.Transport, Timeout: 15 * time.Second}).Do(req); err == nil {
			io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
			resp.Body.Close()
		}
	}
	gw := NewTelegramGateway(token, ri.channels.registry, sendEvent)
	botName, err := gw.Start()
	if err != nil {
		return "", err
	}
	ri.channels.telegram = gw
	ri.channels.registry.AddFactory(gw.ChannelFactory())
	return botName, nil
}

// loadChannelConfigs fetches persisted channel configs for auto-start.
func (s *Server) loadChannelConfigs(instanceID int64) []ChannelConfig {
	records, err := s.store.ListChannels(instanceID)
	if err != nil || len(records) == 0 {
		return nil
	}
	var configs []ChannelConfig
	for _, r := range records {
		enc, err := s.store.GetChannelConfig(r.ID)
		if err != nil || enc == "" {
			continue
		}
		plain, err := Decrypt(s.secret, enc)
		if err != nil {
			continue
		}
		var cfg map[string]string
		json.Unmarshal([]byte(plain), &cfg)
		if cfg != nil {
			configs = append(configs, ChannelConfig{Type: r.Type, Config: cfg})
		}
	}
	return configs
}

// StopAll gracefully terminates every tracked child process. Called
// from the SIGTERM/SIGINT signal handler in main so apteva-server's
// children don't orphan when we're asked to shut down.
//
// Two-phase shutdown:
//  1. SIGTERM every child, wait up to `graceful` for clean exits so
//     cores can flush session state to disk and tell their own MCP
//     children to pack up.
//  2. Anything still alive after the deadline gets SIGKILL.
//
// Cross-platform caveat: on Windows os.Process.Signal only accepts
// os.Kill, so SIGTERM silently maps to Kill there — graceful phase
// collapses to hard kill. Unix gets the full two-phase behaviour.
func (im *AgentManager) StopAll(graceful time.Duration) {
	im.mu.Lock()
	procs := make([]*runningAgent, 0, len(im.processes))
	for _, ri := range im.processes {
		if ri != nil && ri.process() != nil {
			procs = append(procs, ri)
		}
	}
	im.mu.Unlock()

	if len(procs) == 0 {
		return
	}
	log.Printf("[SHUTDOWN] stopping %d tracked core process(es) — graceful %s", len(procs), graceful)

	// Phase 1: polite SIGTERM.
	for _, ri := range procs {
		ri.process().Signal(syscall.SIGTERM)
	}

	// Phase 2: wait per-process for clean exit, then SIGKILL the
	// holdouts once the global deadline fires. Each Wait runs in its
	// own goroutine so slow-draining cores don't serialise the loop.
	deadline := time.After(graceful)
	type waitResult struct {
		pid  int
		name string
		err  error
	}
	results := make(chan waitResult, len(procs))
	for _, ri := range procs {
		go func(r *runningAgent) {
			if r.reattached {
				deadline := time.Now().Add(graceful)
				for time.Now().Before(deadline) {
					if !coreHealthOK(r.port, r.coreAPIKey, 100*time.Millisecond) {
						results <- waitResult{pid: r.processID(), err: nil}
						return
					}
					time.Sleep(100 * time.Millisecond)
				}
				if p := r.process(); p != nil {
					_ = p.Kill()
				}
				results <- waitResult{pid: r.processID(), err: fmt.Errorf("killed after graceful stop timeout")}
				return
			}
			err := r.wait()
			results <- waitResult{pid: r.processID(), err: err}
		}(ri)
	}

	remaining := len(procs)
	for remaining > 0 {
		select {
		case res := <-results:
			log.Printf("[SHUTDOWN] core pid=%d exited: %v", res.pid, res.err)
			remaining--
		case <-deadline:
			log.Printf("[SHUTDOWN] graceful deadline hit, SIGKILLing %d holdout core(s)", remaining)
			for _, ri := range procs {
				if ri.reattached || ri.processState() == nil {
					ri.process().Kill()
				}
			}
			// Drain the remaining Wait results so goroutines exit.
			for remaining > 0 {
				<-results
				remaining--
			}
		}
	}
	log.Printf("[SHUTDOWN] all children stopped")
}

// IsRunning checks if an instance process is alive.
func (im *AgentManager) IsRunning(instanceID int64) bool {
	im.mu.RLock()
	ri, ok := im.processes[instanceID]
	im.mu.RUnlock()
	return ok && ri.isRunning()
}

// GetCoreAPIKey returns the API key for a running instance.
func (im *AgentManager) GetCoreAPIKey(instanceID int64) string {
	im.mu.RLock()
	ri, ok := im.processes[instanceID]
	im.mu.RUnlock()
	if ok && ri.isRunning() {
		return ri.coreAPIKey
	}
	return ""
}

// AgentForCoreAPIKey returns the agent whose running core holds key. A core
// this server started uses its key as soon as it boots, before
// syncAgentRuntime records the key on the agent row.
func (im *AgentManager) AgentForCoreAPIKey(key string) (int64, bool) {
	if key == "" {
		return 0, false
	}
	im.mu.RLock()
	defer im.mu.RUnlock()
	for id, ri := range im.processes {
		if ri.coreAPIKey != "" && subtle.ConstantTimeCompare([]byte(ri.coreAPIKey), []byte(key)) == 1 && ri.isRunning() {
			return id, true
		}
	}
	return 0, false
}

// GetPort returns the port for a running instance, or 0 if not running.
func (im *AgentManager) GetPort(instanceID int64) int {
	im.mu.RLock()
	ri, ok := im.processes[instanceID]
	im.mu.RUnlock()
	if ok && ri.isRunning() {
		return ri.port
	}
	return 0
}

func (im *AgentManager) CoreRuntimeInfo(instanceID int64) (coreRuntimeInfo, bool) {
	return im.coreRuntimeInfoContext(context.Background(), instanceID)
}
func (im *AgentManager) coreRuntimeInfoContext(ctx context.Context, instanceID int64) (coreRuntimeInfo, bool) {
	im.mu.RLock()
	ri, ok := im.processes[instanceID]
	if !ok || !ri.isRunning() {
		im.mu.RUnlock()
		return coreRuntimeInfo{}, false
	}
	port := ri.port
	coreAPIKey := ri.coreAPIKey
	im.mu.RUnlock()
	ri.runtimeMu.Lock()
	if !ri.runtimeAt.IsZero() && time.Since(ri.runtimeAt) < coreRuntimeInfoCacheTTL {
		cached := ri.runtimeInfo
		ri.runtimeMu.Unlock()
		return cached, true
	}
	ri.runtimeMu.Unlock()

	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d/status", port), nil)
	if coreAPIKey != "" {
		req.Header.Set("Authorization", "Bearer "+coreAPIKey)
	}
	resp, err := im.coreStatusHTTPClient().Do(req)
	if err != nil {
		return coreRuntimeInfo{}, false
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return coreRuntimeInfo{}, false
	}
	var body struct {
		Version             string                   `json:"core_version"`
		BuildTime           string                   `json:"core_build_time"`
		UptimeSeconds       int                      `json:"uptime_seconds"`
		ProviderUnavailable *coreProviderUnavailable `json:"provider_unavailable"`
		Memory              json.RawMessage          `json:"memory"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return coreRuntimeInfo{}, false
	}
	memoryLevels := len(body.Memory) > 0 && string(body.Memory) != "null"
	im.memoryLevelCores.observe(body.Version, memoryLevels)
	info := coreRuntimeInfo{
		MemoryLevels:        memoryLevels,
		Version:             strings.TrimSpace(body.Version),
		BuildTime:           strings.TrimSpace(body.BuildTime),
		UptimeSeconds:       body.UptimeSeconds,
		ProviderUnavailable: body.ProviderUnavailable,
	}
	ri.runtimeMu.Lock()
	ri.runtimeInfo = info
	ri.runtimeAt = time.Now()
	ri.runtimeMu.Unlock()
	return info, true
}

func coreVersionOutdated(runtimeVersion, targetVersion string) bool {
	runtimeVersion = strings.TrimSpace(runtimeVersion)
	targetVersion = strings.TrimSpace(targetVersion)
	if runtimeVersion == "" || targetVersion == "" || runtimeVersion == "dev" || targetVersion == "dev" {
		return false
	}
	return runtimeVersion != targetVersion
}

func (s *Server) enrichAgentRuntime(inst *Agent) {
	if inst == nil {
		return
	}
	inst.TargetCoreVersion = CoreVersion
	inst.MemoryLevels = s.agentMemoryLevels(inst, false)
	if !s.agents.IsRunning(inst.ID) {
		inst.Status = "stopped"
		inst.LastStartError = s.agents.LastStartError(inst.ID)
		return
	}
	inst.Status = "running"
	if info, ok := s.agents.CachedCoreRuntimeInfo(inst.ID); ok {
		if info.Version != "" {
			inst.CoreVersion = info.Version
		}
		if info.BuildTime != "" {
			inst.CoreBuildTime = info.BuildTime
		}
		if inst.CoreStartedAt == "" {
			inst.CoreStartedAt = coreRuntimeStartedAt(info).Format(time.RFC3339Nano)
		}
		inst.ProviderUnavailable = info.ProviderUnavailable
	}
	inst.CoreUpdateAvailable = coreVersionOutdated(inst.CoreVersion, CoreVersion)
	s.markProviderRestart(inst, false)
}

// --- HTTP Handlers ---

// POST /instances
func (s *Server) handleCreateInstance(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	userID := getUserID(r)
	if s.store.GetPlatformRole(userID) != PlatformAdmin {
		agentAdmissionMu.Lock()
		defer agentAdmissionMu.Unlock()
	}

	var body struct {
		Capabilities []AgentCapability `json:"capabilities,omitempty"`
		Name         string            `json:"name"`
		Icon         string            `json:"icon"`
		IconColor    string            `json:"icon_color"`
		Directive    string            `json:"directive"`
		Proactivity  *int              `json:"proactivity"`
		Mode         string            `json:"mode"`   // "autonomous" | "cautious" | "learn"
		Config       string            `json:"config"` // optional JSON blob for MCP servers etc
		ProjectID    string            `json:"project_id"`
		// IdempotencyKey identifies one logical agent creation. Reusing it in
		// the same project returns the existing agent instead of creating a
		// duplicate. Unscoped agents are isolated by caller user id.
		IdempotencyKey string `json:"idempotency_key,omitempty"`
		Start          *bool  `json:"start,omitempty"` // default true; set false to create without starting
		// Auto-injected channels MCP. Defaults to true so agents can
		// reply through dashboard/chat channels. The Apteva server
		// gateway is no longer a public create option; only server-owned
		// helpers may opt into it by writing internal config directly.
		IncludeChannels *bool `json:"include_channels,omitempty"`
		// Unconscious — when true, core spawns the background
		// memory-consolidation thread (see core/thinker.go
		// unconsciousDirectiveV2). Toggled per-agent so a fast,
		// stateless agent can stay out of the memory-write cycle
		// while a personal-assistant-style agent enables it.
		Unconscious *bool `json:"unconscious,omitempty"`
		// MemoryLevel picks one of Core's memory levels; Memory is the full
		// block for callers that also set single switches or the scope.
		// Either replaces Unconscious: the level decides the learner.
		MemoryLevel string `json:"memory_level,omitempty"`
		Memory      any    `json:"memory,omitempty"`
		// BoundAppInstallIDs — installed apps the operator picked in the
		// wizard's Setup step. MCP-capable apps are added to the agent's
		// actual mcp_servers config; app_agent_bindings is synchronized
		// metadata used by environments, grants, and skill inheritance.
		// Omitted resolves creation defaults; a present [] explicitly opts out.
		BoundAppInstallIDs *[]int64 `json:"bound_app_install_ids,omitempty"`
		// BoundAppGrants — optional scoped access policies for the
		// bound apps above. Written before auto-start so the first
		// app MCP call sees the intended fail-closed policy.
		BoundAppGrants []struct {
			InstallID     int64      `json:"install_id"`
			DefaultEffect string     `json:"default_effect,omitempty"`
			Rules         []grantRow `json:"rules"`
		} `json:"bound_app_grants,omitempty"`
		// BoundConnectionIDs — same idea for integration connections
		// the operator wants attached as MCP servers. Each id is
		// resolved to its /mcp/<id> URL and appended to the agent's
		// config.json mcp_servers list so core attaches it at boot.
		BoundConnectionIDs []int64 `json:"bound_connection_ids,omitempty"`
		// TemplateID links the agent to a template version. Omitted
		// directive, mode and background memory come from that version.
		// The agent follows the template's latest version by default when
		// the template is the caller's own, and stays pinned for built-in
		// templates; template_version pins and follow_template overrides.
		TemplateID      string `json:"template_id,omitempty"`
		TemplateVersion *int   `json:"template_version,omitempty"`
		FollowTemplate  *bool  `json:"follow_template,omitempty"`
		// Labels — free-form key/value tags the server gives no meaning.
		Labels map[string]string `json:"labels,omitempty"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, "invalid JSON", http.StatusBadRequest)
		return
	}
	if body.Proactivity != nil && !validProactivity(*body.Proactivity) {
		http.Error(w, "proactivity must be an integer from 0 to 100", http.StatusBadRequest)
		return
	}
	modeGiven := body.Mode != ""
	if body.Name == "" {
		http.Error(w, "name required", http.StatusBadRequest)
		return
	}
	if body.Icon == "" {
		body.Icon = defaultAgentIcon
	}
	if body.IconColor == "" {
		body.IconColor = defaultAgentIconColor
	}
	if !validAgentAppearance(body.Icon, body.IconColor) {
		http.Error(w, "invalid agent icon or color", http.StatusBadRequest)
		return
	}
	// Multi-user: editor+ on the target project is required to create
	// an agent in it. Empty project_id is the legacy "no project"
	// path — kept for back-compat; no project access check applies
	// there since there's nothing to check against.
	if body.ProjectID != "" {
		if _, _, ok := s.requireProjectAccess(w, r, body.ProjectID, ProjectEditor); !ok {
			return
		}
	}
	if limit, exceeded, err := s.agentCapacity(userID, body.ProjectID, 1); err != nil {
		http.Error(w, "access policy unavailable", http.StatusServiceUnavailable)
		return
	} else if exceeded {
		if body.ProjectID == "" {
			writeJSONStatus(w, http.StatusForbidden, map[string]any{"error": "project_required", "resource": "agents"})
		} else {
			writeJSONStatus(w, http.StatusConflict, map[string]any{"error": "resource_limit", "resource": "agents", "limit": limit})
		}
		return
	}
	body.IdempotencyKey = strings.TrimSpace(body.IdempotencyKey)
	if len(body.IdempotencyKey) > 256 || strings.ContainsAny(body.IdempotencyKey, "\r\n\x00") {
		http.Error(w, "idempotency_key must be at most 256 bytes and contain no control separators", http.StatusBadRequest)
		return
	}
	// "empty" is the wizard's "Start from scratch" entry, not a definition.
	var templateSelection *agentTemplateSelection
	if templateID := strings.TrimSpace(body.TemplateID); templateID != "" && templateID != "empty" {
		selection, err := s.resolveAgentTemplateSelection(userID, templateID, body.TemplateVersion, body.FollowTemplate)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		templateSelection = selection
		if strings.TrimSpace(body.Directive) == "" {
			body.Directive = selection.Body.Directive
		}
		if body.Mode == "" {
			body.Mode = selection.Body.Mode
		}
		if body.Unconscious == nil {
			unconscious := selection.Body.Unconscious
			body.Unconscious = &unconscious
		}
		if body.MemoryLevel == "" && body.Memory == nil {
			body.MemoryLevel = selection.Body.MemoryLevel
		}
	}
	var memoryBlock *coreMemorySettings
	if body.Memory != nil && body.MemoryLevel != "" {
		http.Error(w, "send memory or memory_level, not both", http.StatusBadRequest)
		return
	}
	if body.Memory != nil {
		block, err := checkAgentMemory(body.Memory)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		memoryBlock = block
	} else if body.MemoryLevel != "" {
		if !validMemoryLevel(body.MemoryLevel) {
			http.Error(w, "memory_level must be one of "+strings.Join(memoryLevels, ", "), http.StatusBadRequest)
			return
		}
		memoryBlock = &coreMemorySettings{Level: body.MemoryLevel}
	} else {
		// No level named: the agent gets the default one, on a Core that has
		// levels. An older Core keeps the behaviour from before them.
		memoryBlock = s.newAgentMemory(body.Unconscious)
	}
	if body.Directive == "" {
		body.Directive = "Idle. Waiting for configuration via directive."
	}
	if body.Mode == "" {
		body.Mode = "autonomous"
	}
	if !validAgentMode(body.Mode) {
		http.Error(w, "mode must be autonomous, cautious, or learn", http.StatusBadRequest)
		return
	}
	body.Mode = s.agentModeAllowedFor(userID, body.Mode)
	if body.Config == "" {
		body.Config = "{}"
	}
	if err := validateAgentToolLoadingConfig(body.Config); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	labels, err := validAgentLabels(body.Labels)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	// The agent this request creates an agent for, when the server's own
	// gateway process says so. It becomes the new agent's origin and is held
	// to the limits on agents creating agents.
	origin := AgentOrigin{Via: agentOriginUser}
	var creator *Agent
	if id := s.internalCallerAgent(r); id > 0 {
		if creator, err = s.store.GetAgentByIDContext(r.Context(), id); err != nil {
			http.Error(w, "creating agent not found", http.StatusForbidden)
			return
		}
		origin = AgentOrigin{Via: agentOriginAgent, AgentID: creator.ID}
		if creator.Kind == "platform_helper" {
			origin.Via = agentOriginHelper
		}
		if err := s.requireVersionedCreation(creator, body.ProjectID); err != nil {
			writeRouteError(w, err)
			return
		}
		if err := s.agentSpawnCheck(creator); err != nil {
			http.Error(w, err.Error(), http.StatusForbidden)
			return
		}
		if err := s.agentGrantCheck(creator, nil, body.Mode); err != nil {
			if modeGiven {
				http.Error(w, err.Error(), http.StatusForbidden)
				return
			}
			// No mode was asked for: the new agent takes its creator's
			// instead of a default looser than the creator may give.
			body.Mode = creator.Mode
		}
	}

	// Omitted means "use the project's creation defaults". A present array,
	// including [], is an exact operator selection and therefore an opt-out.
	selectedAppInstallIDs := []int64{}
	if body.BoundAppInstallIDs == nil {
		defaults, err := s.defaultAppInstallIDsForProject(body.ProjectID)
		if err != nil {
			http.Error(w, "resolve default apps", http.StatusInternalServerError)
			return
		}
		// Defaults are not a request: an agent that may only give what it
		// has passes on the defaults it has and drops the rest.
		for _, id := range defaults {
			if s.agentGrantCheck(creator, []int64{id}, "") == nil {
				selectedAppInstallIDs = append(selectedAppInstallIDs, id)
			}
		}
	} else {
		if err := s.agentGrantCheck(creator, *body.BoundAppInstallIDs, ""); err != nil {
			http.Error(w, err.Error(), http.StatusForbidden)
			return
		}
		selectedAppInstallIDs = append(selectedAppInstallIDs, (*body.BoundAppInstallIDs)...)
	}
	if err := s.validateAllowedAppInstalls(userID, selectedAppInstallIDs); err != nil {
		http.Error(w, err.Error(), http.StatusForbidden)
		return
	}
	// Validate and resolve every attachment before creating the DB row. This
	// keeps defaults trustworthy: a selected app cannot silently disappear
	// while the new agent starts without it.
	attachmentProbe := &Agent{UserID: userID, ProjectID: body.ProjectID, Config: body.Config}
	validAppInstallIDs, appMCPConfigs, err := s.appMCPConfigsForInstallIDs(
		userID, attachmentProbe, selectedAppInstallIDs,
	)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	selectedAppInstallIDs = validAppInstallIDs
	// Picked connections become http MCP entries served by this server's
	// /mcp/<id> route, which proxies to the connection's tools.
	connectionMCPConfigs, err := s.connectionMCPConfigsForCreate(userID, attachmentProbe, body.BoundConnectionIDs)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	if len(body.Capabilities) > 0 {
		body.Config, err = s.configWithAgentCapabilities(attachmentProbe, body.Capabilities)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
	}

	includeChannels := body.IncludeChannels != nil && *body.IncludeChannels
	setup := &agentSetup{server: s, origin: origin, labels: labels, icon: body.Icon, color: body.IconColor, template: templateSelection, installs: selectedAppInstallIDs, memory: memoryBlock, unconscious: body.Unconscious}
	if templateSelection != nil {
		setup.templateMode = s.agentModeAllowedFor(userID, templateSelection.Body.Mode)
	}
	for _, policy := range body.BoundAppGrants {
		if !slices.Contains(selectedAppInstallIDs, policy.InstallID) {
			http.Error(w, "grants require an attached app", 400)
			return
		}
		if err := s.validateAgentGrants(policy.InstallID, policy.DefaultEffect, policy.Rules); err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		setup.grants = append(setup.grants, agentGrant{policy.InstallID, policy.DefaultEffect, policy.Rules, getUserName(r)})
	}
	if len(appMCPConfigs)+len(connectionMCPConfigs) > 0 {
		var cfg map[string]any
		if json.Unmarshal([]byte(body.Config), &cfg) != nil || cfg == nil {
			http.Error(w, "invalid agent config", 400)
			return
		}
		servers := mcpMaps(cfg["mcp_servers"])
		for _, entries := range [][]map[string]any{appMCPConfigs, connectionMCPConfigs} {
			servers = mutateMCPServers(servers, entries, "add")
		}
		cfg["mcp_servers"] = mcpMapsAsAny(servers)
		body.Config = systemJSON(cfg)
	}
	body.Config, err = s.initialAgentConfig(r.Context(), userID, body.ProjectID, body.Config, includeChannels, memoryBlock, body.Unconscious)
	if err != nil {
		http.Error(w, err.Error(), 400)
		return
	}
	inst, created, err := s.store.createAgent("user", userID, body.Name, body.Directive, body.Mode, body.Config, body.ProjectID, body.IdempotencyKey, setup, optionalProactivity(body.Proactivity))
	if err != nil {
		http.Error(w, "failed to create instance", 500)
		return
	}
	if !created {
		if err := s.store.populateAgentAppearance(inst); err != nil {
			http.Error(w, "failed to load agent appearance", http.StatusInternalServerError)
			return
		}
		writeJSON(w, map[string]any{
			"id": inst.ID, "name": inst.Name, "status": inst.Status,
			"project_id": inst.ProjectID, "icon": inst.Icon, "icon_color": inst.IconColor,
			"created": false, "idempotent_replay": true,
		})
		return
	}
	if len(selectedAppInstallIDs) > 0 {
		if _, err := s.reconcileAgentAppSkills(inst); err != nil {
			_ = s.store.DeleteAgent(userID, inst.ID)
			http.Error(w, "attach app skills", 500)
			return
		}
	}
	if err := s.syncChannelsCapabilityMemoryDisk(inst.ID, includeChannels); err != nil {
		log.Printf("[CAPABILITY-MEMORY] create sync agent=%d include_channels=%v: %v", inst.ID, includeChannels, err)
	}
	s.agentChangeActivity(inst, "created", s.agentActivityActor(r), "", map[int64]bool{})
	// Start unless explicitly disabled. P1 fix: refuse to start when
	// the user has no LLM provider configured for this project. The
	// agent row is still created (status=stopped) so the operator can
	// fix it up via Settings → Providers and hit Start afterwards
	// without going through the create form again. Without this gate,
	// the core child spawns with config["providers"]=[] and every
	// first-message attempt hangs with a cryptic "no provider" error
	// hidden in core logs.
	shouldStart := body.Start == nil || *body.Start
	if shouldStart {
		providerEnv, err := s.GetAllProviderEnvVars(userID, inst.ProjectID)
		if err != nil {
			writeJSON(w, map[string]any{
				"id":         inst.ID,
				"name":       inst.Name,
				"icon":       inst.Icon,
				"icon_color": inst.IconColor,
				"status":     "stopped",
				"warning":    "agent created but not started: " + err.Error(),
			})
			return
		}
		pool := s.GetProviderPool(userID, inst.ProjectID)
		if len(pool) == 0 {
			writeJSON(w, map[string]any{
				"id":         inst.ID,
				"name":       inst.Name,
				"icon":       inst.Icon,
				"icon_color": inst.IconColor,
				"status":     "stopped",
				"warning": "agent created but not started: no LLM provider configured. " +
					"Add one in Settings → Providers, then click Start.",
			})
			return
		}
		if _, err := s.startManagedAgent(inst, providerEnv, pool, s.loadChannelConfigs(inst.ID)...); err != nil {
			if !writeCoreStartExit(w, err) {
				http.Error(w, err.Error(), http.StatusInternalServerError)
			}
			return
		}
		s.restoreSlackForInstance(inst)
		s.restoreEmailForInstance(inst)
		s.notifyAgentSubscriptionStartup(inst)
	}

	s.store.UpdateAgent(inst)
	writeJSON(w, inst)
}

// GET /instances
func (s *Server) handleListInstances(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "GET only", http.StatusMethodNotAllowed)
		return
	}
	userID := getUserID(r)
	projectID := r.URL.Query().Get("project_id")

	// Multi-user listing:
	//   - With a project_id: anyone with viewer+ on that project sees
	//     every agent in it (regardless of which user_id created them).
	//   - Without a project_id: we union every project the caller has
	//     access to (membership + admin short-circuit) and return all
	//     agents across them. This is what the dashboard's "all
	//     projects" view needs.
	var instances []Agent
	var err error
	if projectID != "" {
		if _, _, ok := s.requireProjectAccess(w, r, projectID, ProjectViewer); !ok {
			return
		}
		instances, err = s.store.ListAgentsInProject(projectID)
	} else {
		instances, err = s.store.ListVisibleAgents(userID)
	}
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	if err := s.store.populateAgentAppearances(instances); err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	builtinPools := map[string][]ProviderInfo{}
	// Update running status
	for i := range instances {
		key := fmt.Sprintf("%d:%s", instances[i].UserID, instances[i].ProjectID)
		pool, exists := builtinPools[key]
		if !exists {
			pool = s.GetProviderPool(instances[i].UserID, instances[i].ProjectID)
			builtinPools[key] = pool
		}
		summaryAgent := instances[i]
		if full, err := s.store.GetAgentByIDContext(r.Context(), instances[i].ID); err == nil {
			summaryAgent.Config = full.Config
		}
		populateAgentBuiltinSummary(&summaryAgent, pool)
		instances[i].Builtins = summaryAgent.Builtins
		s.enrichAgentRuntime(&instances[i])
		restrictAgentConfig(r, &instances[i])
	}
	if instances == nil {
		instances = []Agent{}
	}
	writeJSONList(w, r, instances)
}

// GET/DELETE /instances/:id
func (s *Server) handleInstance(w http.ResponseWriter, r *http.Request) {
	idStr := strings.TrimPrefix(r.URL.Path, "/instances/")
	// Strip any sub-path (for proxy routes)
	if idx := strings.Index(idStr, "/"); idx >= 0 {
		idStr = idStr[:idx]
	}
	instanceID, err := atoi64(idStr)
	if err != nil {
		http.Error(w, "invalid instance ID", http.StatusBadRequest)
		return
	}

	// Load the agent regardless of user_id — multi-user members may
	// access agents created by other users in a project they're in.
	// Authz comes from the agent's project membership, not the row's
	// user_id.
	inst, err := s.store.GetAgentByIDContext(r.Context(), instanceID)
	if err != nil {
		http.Error(w, "instance not found", http.StatusNotFound)
		return
	}
	// Legacy agents with no project_id stay user-scoped (single-user
	// pre-projects era). Reject anyone else.
	if inst.ProjectID == "" {
		if getUserID(r) != inst.UserID && s.store.GetPlatformRole(getUserID(r)) != PlatformAdmin {
			http.Error(w, "instance not found", http.StatusNotFound)
			return
		}
	} else {
		// Mutations require editor+; reads need viewer.
		need := ProjectViewer
		if r.Method != http.MethodGet {
			need = ProjectEditor
		}
		if _, _, ok := s.requireProjectAccess(w, r, inst.ProjectID, need); !ok {
			return
		}
	}
	userID := getUserID(r)
	_ = userID // retained for downstream paths that read it via getUserID(r)

	switch r.Method {
	case http.MethodGet:
		populateAgentBuiltinSummary(inst, s.GetProviderPool(inst.UserID, inst.ProjectID))
		s.enrichAgentRuntime(inst)
		s.markProviderRestart(inst, true)
		if err := s.store.populateAgentAppearance(inst); err != nil {
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		restrictAgentConfig(r, inst)
		if inst.Kind == "platform_helper" {
			inst.Config = platformHelperResponseConfig(inst.Config)
		}
		writeJSON(w, inst)

	case http.MethodPut, http.MethodPatch:
		// Agent identity is server-owned metadata. Editing it does not
		// mutate core config or wake a running agent.
		var body struct {
			Name      *string `json:"name"`
			Icon      *string `json:"icon"`
			IconColor *string `json:"icon_color"`
			// Labels replaces the agent's labels; {} clears them.
			Labels *map[string]string `json:"labels"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, "invalid JSON", http.StatusBadRequest)
			return
		}
		if body.Name == nil && body.Icon == nil && body.IconColor == nil && body.Labels == nil {
			http.Error(w, "no identity fields provided", http.StatusBadRequest)
			return
		}
		if body.Labels != nil {
			labels, err := validAgentLabels(*body.Labels)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			if err := s.store.setAgentLabels(inst.ID, labels); err != nil {
				http.Error(w, "failed to update labels", http.StatusInternalServerError)
				return
			}
		}
		if body.Name != nil {
			name := strings.TrimSpace(*body.Name)
			if name == "" || len(name) > 100 {
				http.Error(w, "name must be 1–100 characters", http.StatusBadRequest)
				return
			}
			body.Name = &name
		}
		if body.Icon != nil && !agentIcons[*body.Icon] || body.IconColor != nil && !agentIconColors[*body.IconColor] {
			http.Error(w, "invalid agent icon or color", http.StatusBadRequest)
			return
		}
		if err := s.store.updateAgentIdentity(inst.ID, body.Name, body.Icon, body.IconColor); err != nil {
			http.Error(w, "failed to update instance", http.StatusInternalServerError)
			return
		}
		if body.Name != nil {
			inst.Name = *body.Name
		}
		if err := s.store.populateAgentAppearance(inst); err != nil {
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		s.agentActivity(r, inst, "updated", "identity", 0)
		writeJSON(w, inst)

	case http.MethodDelete:
		log.Printf("[LIFECYCLE] DELETE %s agent=%d remote=%s ua=%q referer=%q",
			r.URL.Path, inst.ID, r.RemoteAddr, r.UserAgent(), r.Referer())

		if err := s.removeAgentFamily(inst, userID); err != nil {
			http.Error(w, "delete failed", http.StatusInternalServerError)
			return
		}
		s.agentActivity(r, inst, "deleted", "", 0)
		writeJSON(w, map[string]string{"status": "deleted"})

	default:
		http.Error(w, "GET, PUT, or DELETE", http.StatusMethodNotAllowed)
	}
}

// POST /instances/:id/stop
func (s *Server) handleStopInstance(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	path := strings.TrimPrefix(r.URL.Path, "/instances/")
	idStr := strings.TrimSuffix(path, "/stop")
	instanceID, err := atoi64(idStr)
	if err != nil {
		http.Error(w, "invalid instance ID", http.StatusBadRequest)
		return
	}

	inst, err := s.store.GetAgentByIDContext(r.Context(), instanceID)
	if err != nil {
		http.Error(w, "instance not found", http.StatusNotFound)
		return
	}

	// Disk config.json is the source of truth — no need to save to DB.
	// Core already writes threads/MCP/directive to disk at runtime.
	s.stopAgentWithConfigLock(inst.ID)
	inst.Status = "stopped"
	inst.Pid = 0
	inst.Port = 0
	inst.CoreAPIKey = ""
	s.store.UpdateAgent(inst)
	s.agentActivity(r, inst, "stopped", "", 0)
	writeJSON(w, inst)
}

// POST /instances/:id/start
// ResumeRunningInstances is the boot-time recovery path. When the server
// starts, every user agent in the DB marked `status='running'` was active
// before the previous server process stopped. In detach mode we first try
// to reattach to the old core process using its persisted pid/port/API key.
// If that fails, or detach mode is disabled, we fall back to spawning a
// fresh core. Without this path, a server update would leave the DB saying
// "running" while no in-memory process entry exists for chat/proxy routes.
//
// Any instance that fails to resume (missing provider credentials, port
// already taken, bad config, etc.) is flipped to `stopped` in the DB so
// the dashboard's Start button can try again cleanly.
func (s *Server) ResumeRunningInstances() {
	if s.startupIntent.Reason != "" {
		defer os.Remove(s.lifecycleIntentPath())
	}
	mode := s.agentBootResumeMode()
	if mode == "manual" {
		log.Printf("[RESUME] boot resume disabled by policy — leaving status='running' rows untouched")
		return
	}
	resumePolicy := s.agentUpdatePolicy()
	if s.startupIntent.Reason != "" {
		resumePolicy = s.resolvedShutdownPolicy(s.startupIntent)
	}
	reattachEnabled := resumePolicy != "restart" || os.Getenv("APTEVA_HOST_SOCKET") != ""
	if providerAuthRefreshEnvEnabled() && s.store.RunningAgentsUseCodexProvider() {
		result := s.refreshExpiringCodexProviders(context.Background(), codexProviderRefreshSkew, false)
		if result.ProvidersRefreshed+result.ConnectionsRefreshed > 0 && disableCoreReattachForCodexRefresh() {
			reattachEnabled = false
			log.Printf("[RESUME] OpenAI Codex provider refreshed before resume; forcing fresh core spawn for updated token env")
		}
	}
	rows, err := s.store.ListAgentsByStatus("running")
	if err != nil {
		log.Printf("[RESUME] list running instances: %v", err)
		return
	}
	if len(rows) == 0 {
		return
	}
	log.Printf("[RESUME] found %d instance(s) marked running in DB — reattaching or re-spawning cores", len(rows))

	for i := range rows {
		inst := &rows[i]
		// Platform-owned agents are lazy-managed by their owning paths; skip them
		// here so restart recovery only wakes real user agents.
		if inst.Kind != "" && inst.Kind != "user" {
			log.Printf("[RESUME] instance %d (%s): kind=%s is platform-managed, skipping", inst.ID, inst.Name, inst.Kind)
			s.agents.stopSurvivor(inst)
			inst.Status = "stopped"
			inst.Port = 0
			inst.Pid = 0
			inst.CoreAPIKey = ""
			_ = s.store.UpdateAgent(inst)
			continue
		}
		if s.agents.IsRunning(inst.ID) {
			log.Printf("[RESUME] instance %d (%s): already managed by another boot path, skipping", inst.ID, inst.Name)
			continue
		}
		if reattachEnabled && inst.CoreAPIKey != "" && inst.Port > 0 && inst.Pid > 0 {
			if _, err := s.reattachManagedAgent(inst, s.loadChannelConfigs(inst.ID)...); err == nil {
				s.restoreSlackForInstance(inst)
				s.restoreEmailForInstance(inst)
				log.Printf("[RESUME] instance %d (%s): reattached existing core on port %d pid %d", inst.ID, inst.Name, inst.Port, inst.Pid)
				continue
			} else {
				log.Printf("[RESUME] instance %d (%s): reattach failed: %v — falling back to fresh spawn", inst.ID, inst.Name, err)
			}
		}
		s.agents.stopSurvivor(inst)
		providerEnv, err := s.GetAllProviderEnvVars(inst.UserID, inst.ProjectID)
		if err != nil {
			log.Printf("[RESUME] instance %d (%s): provider env failed: %v — leaving stopped", inst.ID, inst.Name, err)
			inst.Status = "stopped"
			inst.Pid = 0
			inst.Port = 0
			inst.CoreAPIKey = ""
			_ = s.store.UpdateAgent(inst)
			continue
		}
		pool := s.GetProviderPool(inst.UserID, inst.ProjectID)

		if _, err := s.startManagedAgent(
			inst,
			providerEnv,
			pool,
			s.loadChannelConfigs(inst.ID)...,
		); err != nil {
			// "already running" is a benign race with another start
			// path (bootMetaAgents typically) — the process is up,
			// just not via us. Don't flip status to stopped.
			if errors.Is(err, errAgentAlreadyRunning) {
				log.Printf("[RESUME] instance %d (%s): already running via another path, leaving as-is", inst.ID, inst.Name)
				continue
			}
			log.Printf("[RESUME] instance %d (%s): start failed: %v — marking stopped", inst.ID, inst.Name, err)
			inst.Status = "stopped"
			s.store.UpdateAgent(inst)
			continue
		}

		// Start() mutates inst.Port + Pid + Status to the new values;
		// persist them so the UI reflects the fresh process state.
		s.store.UpdateAgent(inst)
		s.restoreSlackForInstance(inst)
		s.restoreEmailForInstance(inst)
		s.notifyAgentSubscriptionStartup(inst)
		log.Printf("[RESUME] instance %d (%s): resumed on port %d pid %d", inst.ID, inst.Name, inst.Port, inst.Pid)
		if mode == "staggered" && i < len(rows)-1 {
			time.Sleep(s.agentBootResumeDelay())
		}
	}

	// The old server leaves the short-lived intent for this replacement to
	// consume. In rolling mode every healthy core is reattached first, then
	// outdated cores are replaced serially so the fleet never cold-starts at
	// once. Preserve mode deliberately leaves versions untouched.
	intent := s.startupIntent
	if intent.Reason != "" && s.resolvedShutdownPolicy(intent) == "rolling" && s.agentRollouts != nil {
		if _, err := s.startCoreRollout(nil, "", "all", true, s.agentRolloutDelay()); err != nil && !strings.Contains(err.Error(), "no running agents") {
			log.Printf("[ROLLOUT] automatic post-%s rollout not started: %v", intent.Reason, err)
		}
	}
}

func (s *Server) agentShutdownPolicy() string {
	raw := strings.TrimSpace(os.Getenv("APTEVA_AGENT_SHUTDOWN_POLICY"))
	if raw == "" && s != nil && s.store != nil {
		raw = strings.TrimSpace(s.store.GetSetting("agent_shutdown_policy"))
	}
	switch strings.ToLower(raw) {
	case "detach", "survive", "reattach":
		return "detach"
	case "", "stop", "respawn", "restart", "false", "0", "off", "disabled":
		return "stop"
	default:
		log.Printf("[SHUTDOWN] unknown APTEVA_AGENT_SHUTDOWN_POLICY=%q — using stop", raw)
		return "stop"
	}
}

func (s *Server) agentBootResumeMode() string {
	raw := strings.TrimSpace(os.Getenv("APTEVA_AGENT_BOOT_RESUME"))
	if raw == "" && s != nil && s.store != nil {
		raw = strings.TrimSpace(s.store.GetSetting("agent_boot_resume"))
	}
	switch strings.ToLower(raw) {
	case "":
		return "staggered"
	case "auto", "true", "1", "yes":
		return "auto"
	case "manual", "off", "false", "0", "no", "disabled":
		return "manual"
	case "stagger", "staggered":
		return "staggered"
	default:
		log.Printf("[RESUME] unknown APTEVA_AGENT_BOOT_RESUME=%q — using staggered", raw)
		return "staggered"
	}
}

func (s *Server) agentBootResumeDelay() time.Duration {
	raw := strings.TrimSpace(os.Getenv("APTEVA_AGENT_BOOT_RESUME_DELAY"))
	if raw == "" && s != nil && s.store != nil {
		raw = strings.TrimSpace(s.store.GetSetting("agent_boot_resume_delay"))
	}
	if raw == "" {
		return 5 * time.Second
	}
	if d, err := time.ParseDuration(raw); err == nil && d > 0 {
		return d
	}
	if seconds, err := strconv.Atoi(raw); err == nil && seconds > 0 {
		return time.Duration(seconds) * time.Second
	}
	log.Printf("[RESUME] invalid boot resume delay %q — using 5s", raw)
	return 5 * time.Second
}

func (s *Server) handleStartInstance(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	userID := getUserID(r)
	path := strings.TrimPrefix(r.URL.Path, "/instances/")
	idStr := strings.TrimSuffix(path, "/start")
	instanceID, err := atoi64(idStr)
	if err != nil {
		http.Error(w, "invalid instance ID", http.StatusBadRequest)
		return
	}

	inst, err := s.store.GetAgentByIDContext(r.Context(), instanceID)
	if err != nil {
		http.Error(w, "instance not found", http.StatusNotFound)
		return
	}

	if s.agents.IsRunning(inst.ID) {
		// Starting is idempotent: the requested state has already been
		// reached, including when boot recovery won the race.
		writeJSON(w, inst)
		return
	}
	if s.store.GetPlatformRole(userID) != PlatformAdmin {
		policy, policyErr := s.loadAccessPolicy()
		if policyErr != nil {
			http.Error(w, "access policy unavailable", http.StatusServiceUnavailable)
			return
		}
		if limit := policy.Limits.RunningAgentsPerProject; limit > 0 && s.store.CountProjectAgents(inst.ProjectID, true) >= limit {
			writeJSONStatus(w, http.StatusConflict, map[string]any{
				"error": "resource_limit", "resource": "running_agents", "limit": limit,
			})
			return
		}
	}

	providerEnv, err := s.GetAllProviderEnvVars(userID, inst.ProjectID)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	pool := s.GetProviderPool(userID, inst.ProjectID)
	// P1 fix — refuse to start with no LLM provider; see the same
	// gate in handleCreateInstance for the rationale.
	if len(pool) == 0 {
		http.Error(w,
			"no LLM provider configured — add one in Settings → Providers before starting an agent",
			http.StatusBadRequest)
		return
	}

	if _, err := s.startManagedAgent(inst, providerEnv, pool, s.loadChannelConfigs(inst.ID)...); err != nil {
		if errors.Is(err, errAgentAlreadyRunning) {
			// Auto-resume or another start request may have won between the
			// IsRunning check and AgentManager.Start. Treat that race exactly
			// like the fast path above instead of leaking a spurious 500.
			if current, getErr := s.store.GetAgentByIDContext(r.Context(), inst.ID); getErr == nil {
				inst = current
			}
			writeJSON(w, inst)
			return
		}
		if !writeCoreStartExit(w, err) {
			http.Error(w, err.Error(), http.StatusInternalServerError)
		}
		return
	}
	s.restoreSlackForInstance(inst)
	s.restoreEmailForInstance(inst)
	s.notifyAgentSubscriptionStartup(inst)

	s.store.UpdateAgent(inst)
	writeJSON(w, inst)
}

// POST /instances/:id/restart
func (s *Server) handleRestartInstance(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	path := strings.TrimPrefix(r.URL.Path, "/instances/")
	idStr := strings.TrimSuffix(path, "/restart")
	instanceID, err := atoi64(idStr)
	if err != nil {
		http.Error(w, "invalid instance ID", http.StatusBadRequest)
		return
	}

	if _, err := s.store.GetAgentByIDContext(r.Context(), instanceID); err != nil {
		http.Error(w, "instance not found", http.StatusNotFound)
		return
	}
	if err := s.updateAgentCore(r.Context(), instanceID); err != nil {
		if !writeCoreStartExit(w, err) {
			http.Error(w, err.Error(), http.StatusInternalServerError)
		}
		return
	}
	writeJSON(w, map[string]string{"status": "restarted"})
}

// /instances/:id/config — GET proxies to core, PUT updates DB + proxies full body to core
func (s *Server) handleUpdateConfig(w http.ResponseWriter, r *http.Request) {
	// Extract instance ID from /instances/:id/config
	path := strings.TrimPrefix(r.URL.Path, "/instances/")
	idStr := strings.TrimSuffix(path, "/config")
	instanceID, err := atoi64(idStr)
	if err != nil {
		http.Error(w, "invalid instance ID", http.StatusBadRequest)
		return
	}

	inst, err := s.store.GetAgentByIDContext(r.Context(), instanceID)
	if err != nil {
		http.Error(w, "instance not found", http.StatusNotFound)
		return
	}

	if isReadOnlyAPIKey(r) {
		var config map[string]any
		_ = json.Unmarshal([]byte(inst.Config), &config)
		out := readOnlyAgentConfig(config)
		out["directive"] = inst.Directive
		out["mode"] = agentMode(inst.Mode)
		out["proactivity"] = inst.Proactivity
		out["controls"] = publicAgentControls(inst)
		out["config_source"] = "saved"
		sanitizeDirectiveFields(out)
		writeJSON(w, out)
		return
	}

	port := s.agents.GetPort(inst.ID)

	// GET — proxy directly to core (with boot-wait retry)
	if r.Method == http.MethodGet {
		if port == 0 {
			// Agent stopped — serve saved config from disk, same as handleProxy.
			s.serveStoppedInstanceData(w, inst, "/config")
			return
		}
		targetURL := fmt.Sprintf("http://127.0.0.1:%d/config", port)
		coreKey := s.agents.GetCoreAPIKey(inst.ID)
		resp, err := s.coreDoWithBootWaitContext(r.Context(), inst.ID, "GET", targetURL, nil, coreKey)
		if err != nil {
			log.Printf("[PROXY] core unreachable agent=%d path=/config: %v", inst.ID, err)
			http.Error(w, fmt.Sprintf("core unreachable: %v", err), http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		s.writeBehaviorResponse(w, resp, inst)
		return
	}

	if r.Method != http.MethodPut {
		http.Error(w, "GET or PUT", http.StatusMethodNotAllowed)
		return
	}

	// Core's PUT /config consumes mcp_servers as one complete desired list.
	// Serialize the read/merge/write here so a directive edit or two
	// simultaneous attachment changes cannot silently disconnect tools.
	// A provider switch that needs a restart releases it early: the restart
	// takes it again.
	var unlockOnce sync.Once
	unlockConfig := s.lockAgentConfig(instanceID)
	releaseConfig := func() { unlockOnce.Do(unlockConfig) }
	defer releaseConfig()
	inst, err = s.store.GetAgentByIDContext(r.Context(), instanceID)
	if err != nil {
		http.Error(w, "instance not found", http.StatusNotFound)
		return
	}
	port = s.agents.GetPort(instanceID)
	if port == 0 && inst.Status == "running" {
		http.Error(w, "agent runtime is transitioning; retry configuration update", http.StatusServiceUnavailable)
		return
	}

	// PUT — read body, update DB fields, then proxy FULL body to core
	bodyBytes, _ := io.ReadAll(r.Body)

	var body struct {
		Directive     string           `json:"directive"`
		Mode          string           `json:"mode"`
		Config        string           `json:"config"`
		Providers     []map[string]any `json:"providers"`
		ModelOverride *string          `json:"model_override"`
	}
	if err := json.Unmarshal(bodyBytes, &body); err != nil {
		http.Error(w, "invalid JSON", http.StatusBadRequest)
		return
	}

	var rawBody map[string]any
	if err := json.Unmarshal(bodyBytes, &rawBody); err != nil || rawBody == nil {
		http.Error(w, "invalid JSON object", http.StatusBadRequest)
		return
	}
	if err := validateAgentAttachmentSettings(body.Config); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	// Core reads automatic_tool_loading only as a top-level key, never from
	// the saved config string, so send it to Core in that shape.
	if value, sent, err := automaticToolLoadingUpdate(rawBody, body.Config); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	} else if sent {
		rawBody[automaticToolLoadingKey] = value
	}
	for _, field := range []string{"bound_app_install_ids", "bound_connection_ids", "mcp_server_ids", "mcp_action"} {
		if _, exists := rawBody[field]; exists {
			http.Error(w, "use /agents/:id/mcp-servers for attachment selectors", http.StatusBadRequest)
			return
		}
	}
	if value, exists := rawBody["proactivity"]; exists {
		n, ok := value.(float64)
		if !ok || n < 0 || n > 100 || n != float64(int(n)) {
			http.Error(w, "proactivity must be an integer from 0 to 100", http.StatusBadRequest)
			return
		}
	}
	if value, exists := rawBody["mode"]; exists {
		mode, ok := value.(string)
		if !ok || !validAgentMode(mode) {
			http.Error(w, "mode must be autonomous, cautious, or learn", http.StatusBadRequest)
			return
		}
		// An agent that was created by an agent cannot loosen any agent's
		// mode past its own.
		if id := s.internalCallerAgent(r); id > 0 {
			caller, err := s.store.GetAgentByIDContext(r.Context(), id)
			if err != nil {
				http.Error(w, "calling agent not found", http.StatusForbidden)
				return
			}
			if err := s.agentGrantCheck(caller, nil, mode); err != nil {
				http.Error(w, err.Error(), http.StatusForbidden)
				return
			}
		}
	}
	if value, exists := rawBody["directive"]; exists {
		if _, ok := value.(string); !ok {
			http.Error(w, "directive must be a string", http.StatusBadRequest)
			return
		}
	}
	if err := checkCoreConfigSettings(rawBody); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	// Memory settings inside the advanced config object used to be saved on the
	// agent row only and never reach Core. They are treated as the top-level
	// settings they name; on a running agent a memory block goes through the
	// memory-settings route, which knows what Core can apply live.
	if body.Config != "" {
		var advanced map[string]any
		if json.Unmarshal([]byte(body.Config), &advanced) == nil {
			saved := s.savedAgentConfig(inst)
			row := map[string]any{}
			_ = json.Unmarshal([]byte(inst.Config), &row)
			for _, key := range []string{"memory", "unconscious"} {
				value, sent := advanced[key]
				if !sent {
					continue
				}
				// A client that sends the saved config back unchanged changes nothing.
				after, _ := json.Marshal(value)
				onDisk, _ := json.Marshal(saved[key])
				onRow, _ := json.Marshal(row[key])
				if string(after) == string(onDisk) || string(after) == string(onRow) {
					continue
				}
				if enabled, ok := value.(bool); key == "unconscious" && ok && enabled == memoryLearnerEnabled(saved) {
					continue
				}
				if _, duplicate := rawBody[key]; duplicate {
					http.Error(w, "specify "+key+" only once", http.StatusBadRequest)
					return
				}
				if key == "memory" && s.agents.IsRunning(inst.ID) {
					http.Error(w, "config.memory is not applied to a running agent from here: use PUT /agents/:id/memory-settings", http.StatusBadRequest)
					return
				}
				rawBody[key] = value
			}
		}
	}
	if err := checkCoreConfigSettings(rawBody); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if memorySent, unconsciousSent := rawBody["memory"], rawBody["unconscious"]; s.agents.IsRunning(inst.ID) {
		_, hasMemory := rawBody["memory"]
		_, hasUnconscious := rawBody["unconscious"]
		restartRequired := func(message string) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusConflict)
			_ = json.NewEncoder(w).Encode(map[string]any{"restart_required": true, "error": message})
		}
		if hasMemory && memorySent != nil && !s.agentMemoryLevels(inst, true) {
			http.Error(w, "this agent's Core does not have memory levels; update it first", http.StatusConflict)
			return
		}
		// Core cannot drop the block while it runs.
		if hasMemory && memorySent == nil && savedMemory(s.savedAgentConfig(inst)) != nil {
			restartRequired("restart required to remove the memory level on a running agent; use PUT /agents/:id/memory-settings with restart")
			return
		}
		// Core starts and stops the learner only with the process.
		if enabled, ok := unconsciousSent.(bool); hasUnconscious && ok && !hasMemory && enabled != memoryLearnerEnabled(s.savedAgentConfig(inst)) {
			restartRequired("restart required to turn the background learner on or off; use PUT /agents/:id/background-memory")
			return
		}
	} else if reset, ok := rawBody["reset"].(map[string]any); ok {
		// A stopped agent has no Core to clear these; saying 200 would read as done.
		for _, key := range []string{"memory", "history"} {
			if wanted, _ := reset[key].(bool); wanted {
				http.Error(w, "reset."+key+" needs a running agent; start it first", http.StatusConflict)
				return
			}
		}
	}
	// Core starts and stops the learner only with the process, so a memory
	// change that flips it is not applied to a running agent from here.
	if value, sent := rawBody["memory"]; sent && value != nil && s.agents.IsRunning(inst.ID) {
		saved := s.savedAgentConfig(inst)
		next := map[string]any{"unconscious": saved["unconscious"], "threads": saved["threads"]}
		if block, err := checkAgentMemory(value); err == nil {
			setMemoryConfig(next, block)
		}
		if memoryLearnerEnabled(next) != memoryLearnerEnabled(saved) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusConflict)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"restart_required": true,
				"error":            "restart required: this memory change turns the background learner on or off; use PUT /agents/:id/memory-settings with restart",
			})
			return
		}
	}
	if _, ok := rawBody["computer"]; ok {
		http.Error(w, "core computer config has been removed; use the Computer app instead", http.StatusGone)
		return
	}
	if inst.Kind == "platform_helper" {
		if _, ok := rawBody["mcp_servers"]; ok || rawBody["_mcp_action"] != nil {
			http.Error(w, "platform Helper capabilities must be updated through /platform/helper/capabilities", http.StatusForbidden)
			return
		}
		if body.Config != "" {
			http.Error(w, "platform Helper runtime config is server-managed", http.StatusForbidden)
			return
		}
	}

	// Advanced config updates are patches. Replacing the saved object here
	// would discard the creation provider pin on an unrelated settings edit,
	// causing provider hydration and the next start to select pool[0].
	if body.Config != "" {
		saved := map[string]any{}
		if strings.TrimSpace(inst.Config) != "" {
			if err := json.Unmarshal([]byte(inst.Config), &saved); err != nil {
				http.Error(w, "invalid stored agent config", http.StatusInternalServerError)
				return
			}
		}
		if saved == nil {
			saved = map[string]any{}
		}
		var patch map[string]any
		// validateAgentAttachmentSettings already validated the incoming object.
		_ = json.Unmarshal([]byte(body.Config), &patch)
		if value, ok := patch["reasoning"]; ok {
			if _, duplicate := rawBody["reasoning"]; duplicate {
				http.Error(w, "specify reasoning only once", 400)
				return
			}
			rawBody["reasoning"] = value
		}
		if err := checkServerToolsPatch(saved, patch); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		for key, value := range patch {
			saved[key] = value
		}
		merged, err := json.Marshal(saved)
		if err != nil {
			http.Error(w, "encode agent config", http.StatusInternalServerError)
			return
		}
		body.Config = string(merged)
		rawBody["config"] = body.Config
	}

	// App installations an MCP remove detached although their bridge row is
	// gone. Their bindings are dropped once the new set is applied.
	var unbridgedAppRemovals []int64
	// The public additive MCP endpoint is rewritten to these internal fields
	// before entering this handler. Resolve inventory ids and merge them while
	// the same per-agent lock used by every other config update is held.
	action, hasMCPAction := rawBody["_mcp_action"].(string)
	if hasMCPAction {
		rawIDs, ok := rawBody["_mcp_server_ids"].([]any)
		if rawBody["_mcp_server_ids"] == nil {
			rawIDs, ok = []any{}, true
		}
		if !ok {
			http.Error(w, "mcp_server_ids must be an array", http.StatusBadRequest)
			return
		}
		serverIDs := make([]int64, 0, len(rawIDs))
		for _, rawID := range rawIDs {
			id, ok := rawID.(float64)
			if !ok || id <= 0 || id != float64(int64(id)) {
				http.Error(w, "mcp_server_ids must contain positive integers", http.StatusBadRequest)
				return
			}
			serverIDs = append(serverIDs, int64(id))
		}
		if action != "add" && action != "remove" && action != "set" {
			http.Error(w, "action must be add, remove, or set", http.StatusBadRequest)
			return
		}
		var removeAppIDs []int64
		if value := rawBody["_app_install_ids"]; value != nil {
			appIDs, err := positiveAttachmentIDs(value)
			if err != nil {
				http.Error(w, "bound_app_install_ids must contain positive integers", http.StatusBadRequest)
				return
			}
			var appMCPIDs []int64
			if action == "remove" {
				appMCPIDs, unbridgedAppRemovals, err = s.resolveAgentAppMCPRemoval(inst, appIDs)
				removeAppIDs = appIDs
			} else {
				appMCPIDs, err = s.resolveAgentAppMCPIDs(inst, appIDs)
			}
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			serverIDs = append(serverIDs, appMCPIDs...)
		}
		if value := rawBody["_connection_ids"]; value != nil {
			connectionIDs, err := positiveAttachmentIDs(value)
			if err != nil {
				http.Error(w, "bound_connection_ids must contain positive integers", http.StatusBadRequest)
				return
			}
			for _, connectionID := range connectionIDs {
				// Removing never creates the connection's MCP server; with
				// none there is nothing attached to remove.
				record, err := s.connectionMCPServer(getUserID(r), connectionID, inst.ProjectID, action != "remove")
				if err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return
				}
				if record != nil {
					serverIDs = append(serverIDs, record.ID)
				}
			}
		}
		current, err := s.currentAgentMCPServers(inst, port)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		selected, err := s.resolveAgentMCPConfigs(getUserID(r), inst, serverIDs, action == "remove")
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		next := mutateMCPServers(current, selected, action)
		for _, installID := range removeAppIDs {
			// The install_id is the durable identity: it matches entries
			// whose name or URL no longer matches a bridge row.
			next = removeAppInstallMCPConfig(next, installID)
		}
		rawBody["mcp_servers"] = mcpMapsAsAny(next)
		delete(rawBody, "_mcp_action")
		delete(rawBody, "_mcp_server_ids")
		delete(rawBody, "_app_install_ids")
		delete(rawBody, "_connection_ids")
	} else if _, hasMCPServers := rawBody["mcp_servers"]; !hasMCPServers {
		// Dashboard and gateway config writes are patch-shaped (directive,
		// mode, provider selection, reset). Core's config endpoint is not:
		// omitting mcp_servers means "detach all non-system MCPs". Preserve
		// the canonical current set explicitly before forwarding.
		current, err := s.currentAgentMCPServers(inst, port)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		rawBody["mcp_servers"] = mcpMapsAsAny(current)
	}
	normalizeAppMCPProjectURLs(rawBody, inst.ProjectID)
	if err := s.authorizeAgentMCPConfig(inst, rawBody); err != nil {
		http.Error(w, err.Error(), http.StatusForbidden)
		return
	}

	beforeActivity, _ := s.store.agentAppInstallIDs(inst.ID)
	serviceConfig := inst.Config
	if body.Config != "" {
		serviceConfig = body.Config
	}
	builtinOverrides := editableAgentBuiltins(serviceConfig)
	builtinPatch, builtinSent := rawBody["builtin_overrides"]
	if patch, ok := builtinPatch.(map[string]any); ok && len(patch) == 0 {
		builtinSent = false
	}
	if body.Config != "" {
		normalized, err := s.prepareAgentBuiltins(r.Context(), body.Config, s.GetProviderPool(inst.UserID, inst.ProjectID))
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		body.Config = normalized
		builtinOverrides = editableAgentBuiltins(normalized)
		builtinSent = true
	}
	if builtinPatch != nil {
		if err := s.mergeAgentBuiltins(r.Context(), builtinOverrides, builtinPatch, s.GetProviderPool(inst.UserID, inst.ProjectID)); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
	} else if _, exists := rawBody["builtin_overrides"]; exists {
		http.Error(w, "builtin_overrides must be an object", http.StatusBadRequest)
		return
	}
	for _, provider := range body.Providers {
		if value, exists := provider["builtins"]; exists {
			name, _ := provider["name"].(string)
			if err := s.mergeAgentBuiltins(r.Context(), builtinOverrides, map[string]any{name: value}, s.GetProviderPool(inst.UserID, inst.ProjectID)); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			delete(provider, "builtins")
			builtinSent = true
		}
	}
	serviceOverrides := savedAgentServiceTiers(serviceConfig)
	servicePatch, servicePatchSent := rawBody["service_tier_overrides"]
	serviceTiersSent := servicePatchSent
	if body.Config != "" {
		var supplied map[string]any
		if err := json.Unmarshal([]byte(body.Config), &supplied); err != nil {
			http.Error(w, "invalid config", http.StatusBadRequest)
			return
		}
		if value, exists := supplied["service_tier_overrides"]; exists {
			patch, ok := value.(map[string]any)
			if !ok {
				http.Error(w, "service_tier_overrides must be an object", http.StatusBadRequest)
				return
			}
			if err := mergeAgentServiceTiers(serviceOverrides, patch, s.GetProviderPool(inst.UserID, inst.ProjectID)); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			serviceTiersSent = true
		}
	}
	if servicePatchSent {
		patch, ok := servicePatch.(map[string]any)
		if !ok {
			http.Error(w, "service_tier_overrides must be an object", http.StatusBadRequest)
			return
		}
		pool := s.GetProviderPool(inst.UserID, inst.ProjectID)
		if err := mergeAgentServiceTiers(serviceOverrides, patch, pool); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
	}
	for _, provider := range body.Providers {
		if tier, sent := provider["service_tier"]; sent {
			name, _ := provider["name"].(string)
			if err := mergeAgentServiceTiers(serviceOverrides, map[string]any{name: tier}, s.GetProviderPool(inst.UserID, inst.ProjectID)); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			serviceTiersSent = true
		}
	}

	rawReasoning, reasoningSent := rawBody["reasoning"]
	effort := configuredReasoning(inst.Config)
	if reasoningSent {
		var err error
		effort, err = checkReasoning(rawReasoning)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if port > 0 && effort != "auto" {
			var current struct {
				Reasoning string `json:"reasoning"`
			}
			if err := s.behaviorCoreJSON(r.Context(), inst, http.MethodGet, "/config", nil, &current); err != nil {
				http.Error(w, "could not verify the active Core reasoning settings", http.StatusBadGateway)
				return
			}
			if current.Reasoning == "" {
				http.Error(w, "restart this agent with the updated Core to set reasoning effort", http.StatusConflict)
				return
			}
		}
	}
	effectiveDefault := ""
	if body.Config != "" {
		configured := configuredAgentDefaultProvider(body.Config)
		override := configuredAgentModelOverride(body.Config, configured)
		if override != "" {
			if err := validateProviderModel(s.GetProviderPool(inst.UserID, inst.ProjectID), configured, override); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
		}
	}
	if body.ModelOverride != nil && len(body.Providers) == 0 {
		configured := configuredAgentDefaultProvider(inst.Config)
		if body.Config != "" {
			configured = configuredAgentDefaultProvider(body.Config)
		}
		selected := effectiveProviderDefault(s.GetProviderPool(inst.UserID, inst.ProjectID), configured)
		if s.modelPolicyForProvider(selected) != nil {
			body.Providers = []map[string]any{{"name": selected, "default": true}}
		}
	}
	savedRealtimeProvider, savedRealtimeModel := configuredAgentRealtimeSelection(inst.Config)
	requestedRealtimeProvider, requestedRealtimeModel := savedRealtimeProvider, savedRealtimeModel
	_, realtimeProviderSent := rawBody["realtime_provider"]
	_, realtimeModelSent := rawBody["realtime_model"]
	if realtimeProviderSent {
		value, ok := rawBody["realtime_provider"].(string)
		if !ok {
			http.Error(w, "realtime_provider must be a string", http.StatusBadRequest)
			return
		}
		requestedRealtimeProvider = strings.TrimSpace(value)
		if !realtimeModelSent && requestedRealtimeProvider != savedRealtimeProvider {
			requestedRealtimeModel = ""
		}
	}
	if realtimeModelSent {
		value, ok := rawBody["realtime_model"].(string)
		if !ok {
			http.Error(w, "realtime_model must be a string", http.StatusBadRequest)
			return
		}
		requestedRealtimeModel = strings.TrimSpace(value)
	}
	if len(body.Providers) > 0 || realtimeProviderSent || realtimeModelSent || serviceTiersSent || builtinSent || (effort != "auto" && (reasoningSent || body.Config != "" || body.ModelOverride != nil)) {
		// Core receives its existing providers[] shape; the new agent choice
		// is server-owned metadata and is translated into that shape below.
		pool := s.GetProviderPool(inst.UserID, inst.ProjectID)
		configuredDefault := configuredAgentDefaultProvider(inst.Config)
		if body.Config != "" {
			configuredDefault = configuredAgentDefaultProvider(body.Config)
		}
		hydrated, selected, err := hydrateCoreProviderConfigs(pool, configuredDefault, mergeSavedRealtimeProviders(s.savedRealtimeConfig(inst), body.Providers))
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		modelOverride := configuredAgentModelOverride(serviceConfig, selected)
		if body.ModelOverride != nil {
			modelOverride = strings.TrimSpace(*body.ModelOverride)
		}
		if err := validateProviderModel(pool, selected, modelOverride); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		applyAgentModelOverride(hydrated, selected, modelOverride)
		if err := applyAgentReasoning(r.Context(), pool, hydrated, selected, modelOverride, effort); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if requestedRealtimeProvider != "" || requestedRealtimeModel != "" {
			provider, model, err := resolveRealtimeSelection(pool, requestedRealtimeProvider, requestedRealtimeModel)
			if err != nil {
				if realtimeProviderSent || realtimeModelSent {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return
				}
				log.Printf("[RUNTIME-MODELS] ignoring incompatible saved realtime choice: %v", err)
			} else {
				applyRealtimeSelection(hydrated, provider, model)
				selectedVoice := ""
				if voice, sent := rawBody["realtime_voice"].(string); sent {
					selectedVoice = voice
					if err := validateRealtimeModelVoice(pool, provider, model, voice); err != nil {
						http.Error(w, err.Error(), http.StatusBadRequest)
						return
					}
				} else if (realtimeProviderSent && requestedRealtimeProvider != savedRealtimeProvider) || (realtimeModelSent && requestedRealtimeModel != savedRealtimeModel) {
					for _, info := range pool {
						if providerKeyFromName(info.Type) == provider {
							rawBody["realtime_voice"] = realtimeDefaultVoice(info, model)
							selectedVoice = realtimeDefaultVoice(info, model)
							break
						}
					}
				}
				if selectedVoice != "" {
					applyRealtimeVoice(hydrated, provider, selectedVoice)
				}
			}
		}
		applyAgentServiceTiers(hydrated, pool, serviceOverrides)
		preserveAgentLegacyImages(hydrated, body.Providers, serviceConfig)
		applyAgentBuiltins(hydrated, builtinOverrides)
		if builtinSent && port > 0 {
			if _, err := s.liveBuiltinConfig(r.Context(), inst); err != nil {
				http.Error(w, err.Error(), http.StatusConflict)
				return
			}
		}
		rawBody["providers"] = hydrated
		effectiveDefault = selected
	}
	// model_override is server-owned agent metadata. Core receives the
	// resulting per-provider model map, not this persistence envelope.
	delete(rawBody, "builtin_overrides")
	delete(rawBody, "service_tier_overrides")
	delete(rawBody, "model_override")
	delete(rawBody, "realtime_provider")
	delete(rawBody, "realtime_model")
	if body.Mode == "autonomous" && s.store.GetPlatformRole(inst.UserID) != PlatformAdmin {
		if policy, err := s.loadAccessPolicy(); err != nil || !policy.Capabilities.AutonomousScheduling {
			body.Mode = "cautious"
			rawBody["mode"] = "cautious"
		}
	}
	_, directiveSent := rawBody["directive"]
	_, modeSent := rawBody["mode"]
	_, proactivitySent := rawBody["proactivity"]
	behaviorChanged := directiveSent || modeSent || proactivitySent
	if behaviorChanged {
		base := withoutAgentControls(body.Directive)
		if !directiveSent {
			state, stateErr := s.store.agentBehaviorState(inst.ID)
			if stateErr != nil {
				http.Error(w, "read behavior state", 500)
				return
			}
			base = inst.Directive
			if state.Revision <= state.MainRevision {
				cfg, readErr := s.behaviorConfig(r.Context(), inst, port)
				if readErr != nil {
					http.Error(w, readErr.Error(), http.StatusBadGateway)
					return
				}
				if latest, ok := cfg["directive"].(string); ok {
					base = withoutAgentControls(latest)
				}
			}
		}
		if modeSent {
			inst.Mode = body.Mode
		}
		if proactivitySent {
			inst.Proactivity = int(rawBody["proactivity"].(float64))
		}
		inst.Directive = withoutAgentControls(base)
		body.Directive = inst.Directive
		rawBody["directive"] = compileAgentDirective(inst.Directive, inst.Mode, inst.Proactivity)
	}
	delete(rawBody, "mode")
	delete(rawBody, "proactivity")
	bodyBytes, err = json.Marshal(rawBody)
	if err != nil {
		http.Error(w, "encode configuration", 500)
		return
	}

	if body.Config != "" {
		inst.Config = withoutCoreMode(body.Config)
	}
	// Save the validated effective provider rather than relying on whichever
	// order SQLite or the dashboard happened to return.
	if effectiveDefault != "" || realtimeProviderSent || realtimeModelSent || serviceTiersSent || builtinSent || reasoningSent {
		var cfg map[string]any
		if strings.TrimSpace(inst.Config) != "" {
			if err := json.Unmarshal([]byte(inst.Config), &cfg); err != nil {
				http.Error(w, "invalid stored agent config", http.StatusInternalServerError)
				return
			}
		}
		if cfg == nil {
			cfg = map[string]any{}
		}
		if reasoningSent {
			cfg["reasoning"] = effort
		}
		if providers, exists := rawBody["providers"]; exists {
			cfg["providers"] = providers
		}
		if builtinSent {
			removeLegacyAgentImages(cfg)
			persistAgentBuiltins(cfg, builtinOverrides)
		}
		if serviceTiersSent {
			cfg["service_tier_overrides"] = serviceOverrides
		}
		if effectiveDefault != "" {
			cfg["default_provider"] = effectiveDefault
		}
		if realtimeProviderSent || realtimeModelSent {
			if requestedRealtimeProvider == "" {
				delete(cfg, "realtime_provider")
			} else {
				cfg["realtime_provider"] = requestedRealtimeProvider
			}
			if requestedRealtimeModel == "" {
				delete(cfg, "realtime_model")
			} else {
				cfg["realtime_model"] = requestedRealtimeModel
			}
		}
		if body.ModelOverride != nil {
			model := strings.TrimSpace(*body.ModelOverride)
			if model == "" {
				delete(cfg, "model_override")
			} else {
				cfg["model_override"] = map[string]string{
					"provider": effectiveDefault,
					"model":    model,
				}
			}
		}
		cfgBytes, _ := json.Marshal(cfg)
		inst.Config = string(cfgBytes)
	}
	// Keep the agent row's copy of the memory block in step with what Core and
	// the config file are given below.
	if value, sent := rawBody["memory"]; sent && value != nil {
		if block, err := checkAgentMemory(value); err == nil {
			setAgentRowMemory(inst, block)
		}
	}
	// Channels-MCP opt-out persistence: when the client sends an
	// mcp_servers list, detect whether the channels entry the server
	// auto-injects at startup (channels / apteva-channels) is present.
	// Absent means "user detached" — we remember that in the instance DB
	// record so the next start respects the choice. Present means "user
	// wants it", which clears any stale opt-out.
	if mcpList, ok := rawBody["mcp_servers"].([]any); ok {
		var instCfg map[string]any
		if inst.Config != "" {
			json.Unmarshal([]byte(inst.Config), &instCfg)
		}
		if instCfg == nil {
			instCfg = map[string]any{}
		}
		hasChannels := false
		hasPlatform := inst.Kind == "platform_helper"
		for _, s := range mcpList {
			if sm, ok := s.(map[string]any); ok {
				n, _ := sm["name"].(string)
				if n == platformMCPName {
					hasPlatform = true
				}
				if isServerOwnedOutputMCP(n) {
					hasChannels = true
				}
			}
		}
		instCfg["include_channels"] = hasChannels
		instCfg["include_apteva_server"] = hasPlatform
		keepSavedMCPs(instCfg, mcpList)
		if out, err := json.Marshal(instCfg); err == nil {
			inst.Config = string(out)
		}
	}

	if err := s.store.UpdateAgent(inst); err != nil {
		http.Error(w, "persist agent config", http.StatusInternalServerError)
		return
	}

	if behaviorChanged {
		if _, err := s.store.dbExecContext(r.Context(), `UPDATE agent_behavior_state SET revision=revision+1,version=? WHERE agent_id=? AND version<>?`, behaviorVersion, inst.ID, behaviorVersion); err != nil {
			http.Error(w, "persist behavior revision", 500)
			return
		}
	}

	// Forward the FULL body to core (includes mcp_servers, providers, etc.)
	if port > 0 {
		targetURL := fmt.Sprintf("http://127.0.0.1:%d/config", port)
		coreKey := s.agents.GetCoreAPIKey(inst.ID)
		resp, err := s.coreDoWithBootWaitContext(r.Context(), inst.ID, "PUT", targetURL, bodyBytes, coreKey, http.Header{"Content-Type": []string{"application/json"}})
		if err != nil {
			log.Printf("[CONFIG] PUT forward to core failed agent=%d: %v", inst.ID, err)
			http.Error(w, fmt.Sprintf("core unreachable: %v", err), http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		if behaviorChanged && (resp.StatusCode < 200 || resp.StatusCode >= 300) {
			_, _ = s.store.dbExecContext(r.Context(), `UPDATE agent_behavior_state SET last_error=? WHERE agent_id=?`, fmt.Sprintf("main behavior pending: core HTTP %d", resp.StatusCode), inst.ID)
		}
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			if behaviorChanged {
				state, stateErr := s.store.agentBehaviorState(inst.ID)
				if stateErr == nil {
					_, stateErr = s.store.dbExecContext(r.Context(), `UPDATE agent_behavior_state SET main_revision=? WHERE agent_id=? AND revision=?`, state.Revision, inst.ID, state.Revision)
				}
				if stateErr == nil {
					_, stateErr = s.store.dbExecContext(r.Context(), `UPDATE agent_behavior_state SET applied_revision=?,last_error='' WHERE agent_id=? AND revision=?`, state.Revision, inst.ID, state.Revision)
				}
				if stateErr != nil {
					_, _ = s.store.dbExecContext(r.Context(), `UPDATE agent_behavior_state SET last_error=? WHERE agent_id=?`, stateErr.Error(), inst.ID)
					resp.StatusCode = http.StatusAccepted
				}
			}
			bindErr := s.syncAppBindingsFromMCPServers(inst.ID, inst.ProjectID, rawBody["mcp_servers"])
			if bindErr == nil {
				bindErr = s.dropAppAgentBindings(inst.ID, unbridgedAppRemovals)
			}
			if bindErr != nil {
				log.Printf("[CONFIG] sync app bindings failed agent=%d: %v", inst.ID, bindErr)
				http.Error(w, "core config updated but app attachment metadata could not be synchronized", http.StatusInternalServerError)
				return
			}
			if directiveSent {
				s.refreshChannelChatConversationDirectives(inst.ID)
			}
			s.configActivity(r, inst, beforeActivity)
			// Core takes the new provider choice but can't run it when its
			// credentials arrived after the core started. Restart so it can.
			if effectiveDefault != "" {
				data, readErr := io.ReadAll(io.LimitReader(resp.Body, (16<<20)+1))
				if readErr != nil || len(data) > 16<<20 {
					http.Error(w, "invalid core response", http.StatusBadGateway)
					return
				}
				resp.Body = io.NopCloser(bytes.NewReader(data))
				var reported struct {
					ProviderUnavailable *coreProviderUnavailable `json:"provider_unavailable"`
				}
				if json.Unmarshal(data, &reported) == nil && reported.ProviderUnavailable != nil {
					releaseConfig()
					s.writeBehaviorResponseWith(w, resp, inst, s.providerSwitchRestart(r.Context(), inst, reported.ProviderUnavailable))
					return
				}
			}
		}
		s.writeBehaviorResponse(w, resp, inst)
		return
	}

	// Stopped: persist to config.json on disk so the next core boot
	// picks up the edit. Fields the client sent are overlaid on the
	// existing file; unset fields are preserved. Supported keys match
	// core.Config (directive, mcp_servers, providers,
	// threads, unconscious) and the `reset` sub-object.
	err = s.writeStoppedConfigAtomic(inst.ID, func(cfg map[string]any) error {
		delete(cfg, "computer")
		if behaviorChanged {
			cfg["directive"] = compileAgentDirective(inst.Directive, inst.Mode, inst.Proactivity)
		}
		delete(cfg, "mode")
		delete(cfg, "proactivity")
		// rawBody was decoded above; re-use it for the surface-level
		// fields the client may set. If a key is absent in the request
		// we keep whatever disk already held. main_pace is accepted only
		// on this stopped-agent path so test/bootstrap callers can preload
		// an exact first wake; a running Core remains the sole pace owner.
		// Values were checked against Core's types above; null removes one.
		for _, setting := range coreConfigSettings {
			v, ok := rawBody[setting.key]
			if !ok {
				continue
			}
			if v == nil {
				delete(cfg, setting.key)
				continue
			}
			cfg[setting.key] = v
		}
		// A memory block decides the learner; keep the older switch and the
		// saved learner thread in step with it.
		if v, ok := rawBody["memory"]; ok && v != nil {
			if block, err := checkAgentMemory(v); err == nil {
				setMemoryConfig(cfg, block)
			}
		} else if enabled, ok := rawBody["unconscious"].(bool); ok {
			// The older switch alone: a saved block's learner switch follows
			// it, or Core would keep following the block.
			setBackgroundMemoryConfig(cfg, enabled)
		}
		// automatic_tool_loading was checked by automaticToolLoadingUpdate
		// above; Core reads it only as a top-level config key.
		if v, ok := rawBody[automaticToolLoadingKey]; ok {
			if v == nil {
				delete(cfg, automaticToolLoadingKey)
			} else {
				cfg[automaticToolLoadingKey] = v
			}
		}
		// Honour the reset envelope on a stopped instance — only
		// threads can realistically be reset without a running core;
		// history lives in session.jsonl which we leave alone.
		if reset, ok := rawBody["reset"].(map[string]any); ok {
			if t, _ := reset["threads"].(bool); t {
				delete(cfg, "threads")
			}
		}
		return nil
	})
	if err != nil {
		log.Printf("[CONFIG] PUT stopped-write failed agent=%d: %v", inst.ID, err)
		http.Error(w, fmt.Sprintf("persist config: %v", err), http.StatusInternalServerError)
		return
	}
	if behaviorChanged {
		if _, err := s.store.dbExecContext(r.Context(), `UPDATE agent_behavior_state SET main_revision=revision,applied_revision=revision,last_error='' WHERE agent_id=?`, inst.ID); err != nil {
			http.Error(w, "config saved but behavior synchronization metadata failed", 500)
			return
		}
	}
	bindErr := s.syncAppBindingsFromMCPServers(inst.ID, inst.ProjectID, rawBody["mcp_servers"])
	if bindErr == nil {
		bindErr = s.dropAppAgentBindings(inst.ID, unbridgedAppRemovals)
	}
	if bindErr != nil {
		log.Printf("[CONFIG] sync stopped app bindings failed agent=%d: %v", inst.ID, bindErr)
		http.Error(w, "config saved but app attachment metadata could not be synchronized", http.StatusInternalServerError)
		return
	}
	if directiveSent {
		s.refreshChannelChatConversationDirectives(inst.ID)
	}
	s.configActivity(r, inst, beforeActivity)
	log.Printf("[CONFIG] PUT stopped agent=%d — persisted to config.json (applies on next start)", inst.ID)
	data, _ := json.Marshal(inst)
	var out map[string]any
	_ = json.Unmarshal(data, &out)
	s.behaviorMetadata(inst, out)
	writeJSON(w, out)
}

func normalizeAppMCPProjectURLs(rawBody map[string]any, projectID string) bool {
	if projectID == "" || rawBody == nil {
		return false
	}
	mcpList, ok := rawBody["mcp_servers"].([]any)
	if !ok {
		return false
	}
	changed := false
	for _, entry := range mcpList {
		sm, ok := entry.(map[string]any)
		if !ok {
			continue
		}
		rawURL, _ := sm["url"].(string)
		if rawURL == "" || !strings.Contains(rawURL, "/api/apps/") || !strings.Contains(rawURL, "/mcp") || strings.Contains(rawURL, "project_id=") {
			continue
		}
		sm["url"] = addQueryParam(rawURL, "project_id", projectID)
		changed = true
	}
	return changed
}

// Proxy handler: forwards to core instance's API
// errInstanceNotRunning signals that the proxy retry loop observed the core
// process disappearing from the instance manager — i.e. the reaper saw core
// exit and removed its entry. Callers translate this to 503.
var errInstanceNotRunning = fmt.Errorf("instance not running")

// coreDoWithBootWait POSTs/GETs to a core URL, retrying for up to 3 seconds
// while the connection is refused. Core takes ~1s to bind its HTTP port after
// exec, so fresh requests that race with the boot window briefly block here
// instead of bubbling up as 502s. The cmd.Wait() reaper is still the single
// source of truth for "core dead": if the entry disappears from the process
// map mid-retry, we bail with errInstanceNotRunning.
//
// headers is optional; when non-nil it's cloned onto every retry so the
// original request's headers (content-type, tracing, etc.) survive.
func (s *Server) coreDoWithBootWait(instanceID int64, method, targetURL string, bodyBytes []byte, coreKey string, headers ...http.Header) (*http.Response, error) {
	return s.coreDoWithBootWaitContext(context.Background(), instanceID, method, targetURL, bodyBytes, coreKey, headers...)
}

func (s *Server) coreDoWithBootWaitContext(ctx context.Context, instanceID int64, method, targetURL string, bodyBytes []byte, coreKey string, headers ...http.Header) (*http.Response, error) {
	deadline := time.Now().Add(3 * time.Second)
	for {
		var body io.Reader
		if bodyBytes != nil {
			body = bytes.NewReader(bodyBytes)
		}
		req, err := http.NewRequestWithContext(ctx, method, targetURL, body)
		if err != nil {
			return nil, err
		}
		if len(headers) > 0 && headers[0] != nil {
			req.Header = headers[0].Clone()
		}
		if coreKey != "" {
			req.Header.Set("Authorization", "Bearer "+coreKey)
		}
		resp, err := coreProxyClient.Do(req)
		// Refusal happens before transmission. EOF/reset may follow a committed
		// mutation and must never cause a blind replay.
		if err == nil || !errors.Is(err, syscall.ECONNREFUSED) || time.Now().After(deadline) {
			return resp, err
		}
		if s.agents.GetPort(instanceID) == 0 {
			return nil, errInstanceNotRunning
		}
		timer := time.NewTimer(100 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
}

func (s *Server) handleProxy(w http.ResponseWriter, r *http.Request) {
	// Parse /instances/:id/<core-path>
	path := strings.TrimPrefix(r.URL.Path, "/instances/")
	parts := strings.SplitN(path, "/", 2)
	if len(parts) < 2 {
		http.Error(w, "invalid path", http.StatusBadRequest)
		return
	}

	instanceID, err := atoi64(parts[0])
	if err != nil {
		http.Error(w, "invalid instance ID", http.StatusBadRequest)
		return
	}

	inst, err := s.store.GetAgentByIDContext(r.Context(), instanceID)
	if err != nil {
		http.Error(w, "instance not found", http.StatusNotFound)
		return
	}

	port := s.agents.GetPort(inst.ID)
	corePath := "/" + parts[1]
	if r.Method == http.MethodDelete && strings.HasPrefix(corePath, "/threads/") {
		threadID := strings.TrimPrefix(corePath, "/threads/")
		if threadID != "" && !strings.Contains(threadID, "/") {
			unlock := lockAsyncThreadDelivery(inst.ID, threadID)
			defer unlock()
		}
	}
	if (r.Method == http.MethodPost || r.Method == http.MethodPut || r.Method == http.MethodDelete) && strings.HasPrefix(corePath, "/threads/") {
		unlock := s.lockAgentConfig(inst.ID)
		defer unlock()
		if latest, err := s.store.GetAgentByIDContext(r.Context(), inst.ID); err == nil {
			inst = latest
		}
		if r.Method != http.MethodDelete && !strings.Contains(strings.TrimPrefix(corePath, "/threads/"), "/") {
			data, err := io.ReadAll(r.Body)
			var payload map[string]any
			if err != nil || json.Unmarshal(data, &payload) != nil || payload == nil {
				http.Error(w, "invalid worker request", 400)
				return
			}
			if directive, ok := payload["directive"].(string); ok && directive != "" {
				payload["directive"] = compileAgentDirective(directive, inst.Mode, inst.Proactivity)
			}
			data, _ = json.Marshal(payload)
			r.Body = io.NopCloser(bytes.NewReader(data))
			r.ContentLength = int64(len(data))
		}
	}

	// Agent stopped — serve static data from saved config for read-only endpoints,
	// and honour a small set of mutations directly against config.json so the dashboard
	// can edit a stopped agent's configuration (add/remove MCPs, drop persisted threads)
	// without needing to boot the core.
	if port == 0 {
		if r.Method == http.MethodGet && (corePath == "/threads" || corePath == "/status" || corePath == "/config") {
			s.serveStoppedInstanceData(w, inst, corePath)
			return
		}
		if s.handleStoppedMutation(w, r, inst, corePath) {
			return
		}
		http.Error(w, "instance not running", http.StatusServiceUnavailable)
		return
	}
	target := &url.URL{Scheme: "http", Host: fmt.Sprintf("127.0.0.1:%d", port), Path: corePath, RawQuery: r.URL.RawQuery}
	if r.URL.RawPath != "" {
		target.RawPath = strings.TrimPrefix(r.URL.EscapedPath(), "/instances/"+parts[0])
	}
	targetURL := target.String()

	// Read the body once so we can replay it across boot-wait retries. SSE/GET
	// paths have no body so this is cheap in practice.
	var bodyBytes []byte
	if r.Body != nil {
		var readErr error
		bodyBytes, readErr = io.ReadAll(r.Body)
		if readErr != nil {
			http.Error(w, "invalid request body", http.StatusBadRequest)
			return
		}
	}

	coreKey := s.agents.GetCoreAPIKey(inst.ID)
	resp, err := s.coreDoWithBootWaitContext(r.Context(), inst.ID, r.Method, targetURL, bodyBytes, coreKey, r.Header)
	if err != nil {
		if err == errInstanceNotRunning {
			http.Error(w, "instance not running", http.StatusServiceUnavailable)
			return
		}
		log.Printf("[PROXY] core unreachable agent=%d port=%d path=%s: %v", inst.ID, port, corePath, err)
		http.Error(w, fmt.Sprintf("core unreachable: %v", err), http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()

	// /events is telemetry-only now (thoughts, tool activity, status).
	// It used to double as "user is present on cli" — the dashboard
	// opened /events and the agent was expected to reply via
	// channels_respond(channel="cli"). That channel has been replaced
	// by the channel-chat app, which tracks its own presence via
	// the hub-subscriber count on /api/apps/channel-chat/stream.
	// So we NO LONGER increment CLIBridge on /events subscriptions —
	// otherwise every dashboard / TUI status reader made the agent
	// think cli was reachable and caused it to respond there by
	// default (stranding messages no one would ever see).
	if resp.StatusCode >= 200 && resp.StatusCode < 300 && r.Method == http.MethodDelete && strings.HasPrefix(corePath, "/threads/") {
		threadID := strings.TrimPrefix(corePath, "/threads/")
		if threadID != "" && !strings.Contains(threadID, "/") {
			if err := s.store.DeleteAgentThreadScope(inst.ID, threadID); err != nil {
				http.Error(w, "thread deleted but resource cleanup failed", http.StatusInternalServerError)
				return
			}
		}
	}
	flusher, canFlush := w.(http.Flusher)
	isSSE := canFlush && resp.Header.Get("Content-Type") == "text/event-stream"

	if isSSE {
		for k, v := range resp.Header {
			w.Header()[k] = v
		}
		w.WriteHeader(resp.StatusCode)
		br := bufio.NewReader(resp.Body)
		for {
			line, err := br.ReadBytes('\n')
			if len(line) > 0 {
				// SSE frames are `data: <json>\n`. Parse just the llm.done
				// frames and inject a server-computed cost_usd before
				// forwarding, so the dashboard's live stream shows cost
				// without another round-trip. Non-llm.done frames (and
				// anything that doesn't parse cleanly) pass through
				// verbatim.
				if bytes.HasPrefix(line, []byte("data: ")) {
					rewritten := enrichLLMDoneSSELine(line)
					rewritten = sanitizeDirectiveSSELine(rewritten)
					if _, err := w.Write(rewritten); err != nil {
						return
					}
				} else {
					if _, err := w.Write(line); err != nil {
						return
					}
				}
				if len(bytes.TrimSpace(line)) == 0 {
					flusher.Flush()
				}
			}
			if err != nil {
				break
			}
		}
	} else {
		needsRewrite := resp.StatusCode >= 200 && resp.StatusCode < 300 && r.Method == http.MethodGet && (corePath == "/status" || corePath == "/threads" || strings.HasPrefix(corePath, "/threads/") || (corePath == "/config" && inst.Kind == "platform_helper"))
		if !needsRewrite {
			for k, v := range resp.Header {
				w.Header()[k] = v
			}
			w.WriteHeader(resp.StatusCode)
			_, _ = io.Copy(w, resp.Body)
			return
		}
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, (16<<20)+1))
		if len(body) > 16<<20 {
			http.Error(w, "core response too large", http.StatusBadGateway)
			return
		}
		if readErr != nil {
			http.Error(w, "failed to read core response", http.StatusBadGateway)
			return
		}
		rewritten := false
		if resp.StatusCode >= 200 && resp.StatusCode < 300 && r.Method == http.MethodGet {
			switch corePath {
			case "/status":
				body, rewritten = s.enrichAgentStatusBody(inst.ID, body, time.Now(), inst)
			case "/threads":
				body, rewritten = s.enrichAgentThreadsBody(inst.ID, body, time.Now())
			case "/config":
				body, rewritten = redactPlatformHelperConfigBody(body)
			default:
				if strings.HasPrefix(corePath, "/threads/") {
					body, rewritten = sanitizeDirectiveJSON(body)
				}
			}
		}
		for k, v := range resp.Header {
			w.Header()[k] = v
		}
		if rewritten {
			w.Header().Del("Content-Length")
			w.Header().Set("Content-Type", "application/json")
		}
		w.WriteHeader(resp.StatusCode)
		_, _ = w.Write(body)
	}
}

// enrichLLMDoneSSELine rewrites a single SSE `data: {...}` line for an
// llm.done event to include a server-computed cost_usd. Used by the
// /api/instances/:id/events proxy so the dashboard's live stream sees
// enriched cost without refetching from the persisted telemetry table.
//
// Any parse failure returns the input unchanged — we never want to
// break the frame if the shape shifts. The event-level JSON shape here
// mirrors what core emits: `{ "id", "type", "thread_id", "data": {...} }`.
func enrichLLMDoneSSELine(line []byte) []byte {
	payload := bytes.TrimPrefix(line, []byte("data: "))
	payload = bytes.TrimRight(payload, "\r\n")
	if len(payload) == 0 {
		return line
	}
	var env map[string]any
	if err := json.Unmarshal(payload, &env); err != nil {
		return line
	}
	if env["type"] != "llm.done" {
		return line
	}
	data, ok := env["data"].(map[string]any)
	if !ok {
		return line
	}
	model, _ := data["model"].(string)
	if model == "" {
		return line
	}
	tokIn, _ := data["tokens_in"].(float64)
	tokCached, _ := data["tokens_cached"].(float64)
	tokOut, _ := data["tokens_out"].(float64)
	if tokIn == 0 && tokOut == 0 {
		return line
	}
	input, cached, output, ok := LookupModelPricing(model)
	if !ok {
		return line
	}
	uncached := tokIn - tokCached
	if uncached < 0 {
		uncached = 0
	}
	cost := (uncached*input + tokCached*cached + tokOut*output) / 1_000_000
	data["cost_usd"] = cost
	env["data"] = data
	out, err := json.Marshal(env)
	if err != nil {
		return line
	}
	return append(append([]byte("data: "), out...), '\n')
}

// POST /instances/:id/channels/telegram — connect telegram bot
// serveStoppedInstanceData returns static data from saved config when instance is stopped.
func (s *Server) serveStoppedInstanceData(w http.ResponseWriter, inst *Agent, path string) {
	// Load config: try disk first, fall back to DB
	var config map[string]any
	dir := s.agents.instanceDir(inst.ID)
	if data, err := os.ReadFile(filepath.Join(dir, "config.json")); err == nil {
		json.Unmarshal(data, &config)
	}
	// Disk is the single source of truth — no DB fallback
	if config == nil {
		config = map[string]any{}
	}

	switch path {
	case "/threads":
		// Convert PersistentThread format to threadJSON format
		var threads []map[string]any
		// Add main
		threads = append(threads, map[string]any{
			"id":          "main",
			"directive":   inst.Directive,
			"depth":       0,
			"iteration":   0,
			"rate":        "stopped",
			"model":       "",
			"age":         "",
			"sleep_state": "stopped",
		})
		// Add persisted threads
		if rawThreads, ok := config["threads"].([]any); ok {
			for _, rt := range rawThreads {
				if t, ok := rt.(map[string]any); ok {
					depth := 0
					if d, ok := t["depth"].(float64); ok {
						depth = int(d)
					}
					threads = append(threads, map[string]any{
						"id":                 t["id"],
						"parent_id":          t["parent_id"],
						"depth":              depth,
						"directive":          withoutAgentControls(sleepStringValue(t["directive"])),
						"tools":              t["tools"],
						"mcp_names":          t["mcp_names"],
						"realtime":           t["realtime"],
						"voice":              t["voice"],
						"provider":           t["provider"],
						"realtime_execution": t["realtime_execution"],
						"iteration":          0,
						"rate":               "stopped",
						"model":              "",
						"age":                "",
						"sleep_state":        "stopped",
					})
				}
			}
		}
		writeJSON(w, threads)

	case "/status":
		executionControl := config["execution_control"]
		if executionControl == nil {
			executionControl = map[string]any{"mode": "auto", "scope": "instance", "follow": "active", "waiting": false}
		}
		writeJSON(w, map[string]any{
			"iteration":          0,
			"rate":               "stopped",
			"model":              "",
			"paused":             false,
			"threads":            0,
			"memories":           0,
			"uptime_seconds":     0,
			"mode":               agentMode(inst.Mode),
			"behavior_sync":      s.behaviorStatus(inst.ID),
			"execution_control":  executionControl,
			"sleep_state":        "stopped",
			"sleep_remaining_ms": 0,
			"memory":             memoryStatusFromConfig(config),
		})

	case "/config":
		directive, _ := config["directive"].(string)
		directive = withoutAgentControls(directive)
		if directive == "" {
			directive = inst.Directive
		}
		if state, err := s.store.agentBehaviorState(inst.ID); err == nil && state.Revision > state.MainRevision {
			directive = inst.Directive
		}

		mode := agentMode(inst.Mode)
		// Provider credentials and catalogs can change while an agent is
		// stopped. Rebuild the same effective provider surface Start will
		// inject so the dashboard never guesses from a differently ordered
		// provider list or displays stale disk defaults.
		if pool := s.GetProviderPool(inst.UserID, inst.ProjectID); len(pool) > 0 {
			config["providers"] = buildAgentCoreProviderConfigs(pool, realtimeConfigFromDisk(inst.Config, config))
		}
		// Return the full persisted config surface — mcp_servers,
		// providers, threads — so the stopped-instance UI
		// renders the real state rather than a placeholder. Before
		// this fix we hard-coded mcp_servers:[] even though the disk
		// config had them; the MCP pane showed empty for every
		// stopped agent.
		out := map[string]any{
			"directive":          directive,
			"mode":               mode,
			"mcp_servers":        config["mcp_servers"],
			"providers":          config["providers"],
			"threads":            config["threads"],
			"reasoning":          configuredReasoning(inst.Config),
			"unconscious":        config["unconscious"],
			"memory":             config["memory"],
			"execution_control":  config["execution_control"],
			"realtime_enabled":   config["realtime_enabled"],
			"realtime_voice":     config["realtime_voice"],
			"realtime_voice_mcp": config["realtime_voice_mcp"],
		}
		if value, ok := config[automaticToolLoadingKey]; ok {
			out[automaticToolLoadingKey] = value
		}
		if out["mcp_servers"] == nil {
			out["mcp_servers"] = []any{}
		}
		if inst.Kind == "platform_helper" {
			out["mcp_servers"] = redactMCPServerEntries(out["mcp_servers"])
		}
		s.behaviorMetadata(inst, out)
		sanitizeDirectiveFields(out)
		writeJSON(w, out)
	}
}

// handleStoppedMutation attempts to satisfy a mutation request against a
// stopped instance by rewriting its on-disk config.json. Returns true if
// the request was handled (response already written). Returns false if
// the operation is one that genuinely needs a running core — caller
// should fall through to the standard 503.
//
// Supported today:
//   - DELETE /threads/:id              → drop a persisted sub-thread from config
//   - PUT    /threads/:id              → upsert fields on a persisted sub-thread
//
// Not supported while stopped (return false, caller 503s):
//   - POST /event, /chat/*, /kill, /invoke — these need the live core
//   - SSE endpoints — no live events to stream
func (s *Server) handleStoppedMutation(w http.ResponseWriter, r *http.Request, inst *Agent, corePath string) bool {
	// DELETE /threads/:id — remove from persisted threads list.
	if r.Method == http.MethodDelete && strings.HasPrefix(corePath, "/threads/") {
		tid := strings.TrimPrefix(corePath, "/threads/")
		if tid == "" || tid == "main" {
			http.Error(w, "cannot delete main thread", http.StatusBadRequest)
			return true
		}
		err := s.writeStoppedConfigAtomic(inst.ID, func(cfg map[string]any) error {
			raw, _ := cfg["threads"].([]any)
			var kept []any
			for _, t := range raw {
				if m, ok := t.(map[string]any); ok {
					if id, _ := m["id"].(string); id == tid {
						continue
					}
				}
				kept = append(kept, t)
			}
			if len(kept) == 0 {
				delete(cfg, "threads")
			} else {
				cfg["threads"] = kept
			}
			return nil
		})
		if err != nil {
			http.Error(w, fmt.Sprintf("persist threads: %v", err), http.StatusInternalServerError)
			return true
		}
		if err := s.store.DeleteAgentThreadScope(inst.ID, tid); err != nil {
			http.Error(w, "thread deleted but resource cleanup failed", http.StatusInternalServerError)
			return true
		}
		log.Printf("[THREADS] stopped agent=%d dropped persisted thread %q", inst.ID, tid)
		writeJSON(w, map[string]any{"status": "deleted", "id": tid, "applies_on": "next_start"})
		return true
	}

	// PUT /threads/:id — update fields on a persisted sub-thread.
	if r.Method == http.MethodPut && strings.HasPrefix(corePath, "/threads/") {
		tid := strings.TrimPrefix(corePath, "/threads/")
		if tid == "" {
			http.Error(w, "missing thread id", http.StatusBadRequest)
			return true
		}
		bodyBytes, _ := io.ReadAll(r.Body)
		var patch map[string]any
		if err := json.Unmarshal(bodyBytes, &patch); err != nil {
			http.Error(w, "invalid JSON", http.StatusBadRequest)
			return true
		}
		err := s.writeStoppedConfigAtomic(inst.ID, func(cfg map[string]any) error {
			raw, _ := cfg["threads"].([]any)
			found := false
			for _, t := range raw {
				if m, ok := t.(map[string]any); ok {
					if id, _ := m["id"].(string); id == tid {
						for k, v := range patch {
							m[k] = v
						}
						found = true
						break
					}
				}
			}
			if !found {
				return fmt.Errorf("thread %q not found", tid)
			}
			cfg["threads"] = raw
			return nil
		})
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return true
		}
		log.Printf("[THREADS] stopped agent=%d updated persisted thread %q", inst.ID, tid)
		writeJSON(w, map[string]any{"status": "updated", "id": tid, "applies_on": "next_start"})
		return true
	}

	return false
}

// writeStoppedConfigAtomic mutates /data/instance_N/config.json directly,
// used when a client asks to edit an instance whose core is not running.
// The mutator receives the current config map (empty if no file) and
// mutates it in place; we then write via tmp+rename so a concurrent core
// boot never sees a half-written file.
//
// Why this exists: for stopped instances the dashboard needs to change
// the directive, add/remove MCPs, drop persisted threads, etc. The core
// is the runtime owner of config.json while it's alive, but when port==0
// there is no core — the file is the only source of truth. Writing it
// directly is safer than spawning a transient core just to apply edits.
func (s *Server) writeStoppedConfigAtomic(instanceID int64, mutator func(cfg map[string]any) error) error {
	dir := s.agents.instanceDir(instanceID)
	if dir == "" {
		return fmt.Errorf("no instance directory for id=%d", instanceID)
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	path := filepath.Join(dir, "config.json")
	var cfg map[string]any
	if data, err := os.ReadFile(path); err == nil {
		if err := json.Unmarshal(data, &cfg); err != nil {
			return fmt.Errorf("decode saved config: %w", err)
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	if cfg == nil {
		cfg = map[string]any{}
	}
	if err := mutator(cfg); err != nil {
		return err
	}
	out, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, out, 0600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// GET /instances/:id/channels — list connected channels for an instance
func (s *Server) handleListChannels(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "GET only", http.StatusMethodNotAllowed)
		return
	}
	path := strings.TrimPrefix(r.URL.Path, "/instances/")
	parts := strings.SplitN(path, "/", 2)
	instanceID, _ := atoi64(parts[0])
	inst, err := s.store.GetAgentByIDContext(r.Context(), instanceID)
	if err != nil {
		http.Error(w, "instance not found", http.StatusNotFound)
		return
	}
	ic := s.agents.GetChannels(inst.ID)
	var channels []map[string]string
	cliStatus := "disconnected"
	if ic != nil && ic.cli != nil && ic.cli.IsConnected() {
		cliStatus = "connected"
	}
	channels = append(channels, map[string]string{"id": "cli", "status": cliStatus})
	if ic != nil && ic.telegram != nil {
		channels = append(channels, map[string]string{
			"id":       "telegram",
			"status":   "connected",
			"bot_name": ic.telegram.BotName(),
		})
	}
	// Include persisted channels (slack, email, etc.)
	if records, _ := s.store.ListChannels(inst.ID); records != nil {
		for _, r := range records {
			switch r.Type {
			case "slack":
				status := "disconnected"
				if getSlackGateway(inst.ProjectID) != nil {
					status = "connected"
				}
				channels = append(channels, map[string]string{"id": "slack", "name": r.Name, "status": status})
			case "email":
				status := "disconnected"
				if getEmailGateway(inst.ProjectID) != nil {
					status = "connected"
				}
				channels = append(channels, map[string]string{"id": "email", "name": r.Name, "status": status})
			}
		}
	}
	writeJSON(w, channels)
}

func proxyPUT(port int, path string, body any, coreAPIKey string) {
	data, _ := json.Marshal(body)
	req, _ := http.NewRequest("PUT", fmt.Sprintf("http://127.0.0.1:%d%s", port, path), strings.NewReader(string(data)))
	req.Header.Set("Content-Type", "application/json")
	if coreAPIKey != "" {
		req.Header.Set("Authorization", "Bearer "+coreAPIKey)
	}
	if resp, err := (&http.Client{Transport: coreProxyClient.Transport, Timeout: 15 * time.Second}).Do(req); err == nil {
		io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()
	}
}

// POST /instances/:id/system-mcp
//
// Body: {"name": "channels", "enable": true|false}
//
// Flips the include_channels flag
// on inst.Config. These flags are only consulted at Start() time
// (agents.go:288-299), so toggling them on a running instance does
// NOT alter the live MCP list until the instance is restarted — we
// report restart_required=true in that case so the UI can prompt.
//
// Also flips the flag off when enable=false, matching the existing PUT
// /config behaviour where omitting the system MCP from mcp_servers
// flips it off. This gives the dashboard a single, clear action for
// re-enabling a previously-opted-out system MCP without having to
// synthesize a full mcp_servers payload.
func (s *Server) handleSystemMCPToggle(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	path := strings.TrimPrefix(r.URL.Path, "/instances/")
	idStr := strings.TrimSuffix(path, "/system-mcp")
	instanceID, err := atoi64(idStr)
	if err != nil {
		http.Error(w, "invalid instance ID", http.StatusBadRequest)
		return
	}
	inst, err := s.store.GetAgentByIDContext(r.Context(), instanceID)
	if err != nil {
		http.Error(w, "instance not found", http.StatusNotFound)
		return
	}

	var body struct {
		Name   string `json:"name"`
		Enable *bool  `json:"enable"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, "invalid JSON", http.StatusBadRequest)
		return
	}
	if body.Enable == nil {
		http.Error(w, "enable (bool) required", http.StatusBadRequest)
		return
	}

	var flag string
	switch body.Name {
	case "channels", "apteva-channels":
		flag = "include_channels"
	default:
		http.Error(w, fmt.Sprintf("unknown system MCP %q (expected channels)", body.Name), http.StatusBadRequest)
		return
	}

	var instCfg map[string]any
	if inst.Config != "" {
		json.Unmarshal([]byte(inst.Config), &instCfg)
	}
	if instCfg == nil {
		instCfg = map[string]any{}
	}
	previous, ok := instCfg[flag].(bool)
	if !ok && flag == "include_channels" {
		previous = true
	}
	instCfg[flag] = *body.Enable
	if out, merr := json.Marshal(instCfg); merr == nil {
		inst.Config = string(out)
	}
	if err := s.store.UpdateAgent(inst); err != nil {
		http.Error(w, "failed to persist", http.StatusInternalServerError)
		return
	}
	if err := s.syncChannelsCapabilityMemory(inst.ID, *body.Enable); err != nil {
		log.Printf("[CAPABILITY-MEMORY] toggle sync agent=%d include_channels=%v: %v", inst.ID, *body.Enable, err)
	}

	running := s.agents.GetPort(inst.ID) > 0
	writeJSON(w, map[string]any{
		"name":             body.Name,
		"enable":           *body.Enable,
		"previous":         previous,
		"restart_required": running && previous != *body.Enable,
	})
}

// GET/PUT /instances/:id/background-memory
//
// GET returns the effective persisted setting. PUT accepts
// {"enabled":bool,"restart":bool}. A running agent must be restarted for
// the core to spawn or tear down its system-owned unconscious thread; callers
// that omit restart receive 409 and no state is changed. Disabling removes the
// persisted unconscious thread definition but deliberately preserves
// memory.jsonl and thread history.
func (s *Server) handleBackgroundMemory(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/instances/")
	idStr := strings.TrimSuffix(path, "/background-memory")
	instanceID, err := atoi64(idStr)
	if err != nil {
		http.Error(w, "invalid instance ID", http.StatusBadRequest)
		return
	}
	inst, err := s.store.GetAgentByIDContext(r.Context(), instanceID)
	if err != nil {
		http.Error(w, "instance not found", http.StatusNotFound)
		return
	}
	previous := s.backgroundMemoryEnabled(inst)
	running := s.agents.IsRunning(inst.ID)

	if r.Method == http.MethodGet {
		writeJSON(w, map[string]any{
			"enabled":          previous,
			"running":          running,
			"restart_required": false,
		})
		return
	}
	if r.Method != http.MethodPut {
		http.Error(w, "GET or PUT only", http.StatusMethodNotAllowed)
		return
	}

	var body struct {
		Enabled *bool `json:"enabled"`
		Restart bool  `json:"restart"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, "invalid JSON", http.StatusBadRequest)
		return
	}
	if body.Enabled == nil {
		http.Error(w, "enabled (bool) required", http.StatusBadRequest)
		return
	}
	changed := previous != *body.Enabled
	if running && changed && !body.Restart {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"enabled":          previous,
			"running":          true,
			"restart_required": true,
			"error":            "restart required to change background memory on a running agent",
		})
		return
	}

	restarted := false
	if running && changed {
		s.stopAgentWithConfigLock(inst.ID)
		inst.Status = "stopped"
		inst.Pid = 0
		inst.Port = 0
		inst.CoreAPIKey = ""
		_ = s.store.UpdateAgent(inst)
	}

	if changed {
		if err := s.writeStoppedConfigAtomic(inst.ID, func(cfg map[string]any) error {
			setBackgroundMemoryConfig(cfg, *body.Enabled)
			return nil
		}); err != nil {
			http.Error(w, "persist background memory: "+err.Error(), http.StatusInternalServerError)
			return
		}
		var instCfg map[string]any
		if inst.Config != "" {
			_ = json.Unmarshal([]byte(inst.Config), &instCfg)
		}
		if instCfg == nil {
			instCfg = map[string]any{}
		}
		setBackgroundMemoryConfig(instCfg, *body.Enabled)
		if out, err := json.Marshal(instCfg); err == nil {
			inst.Config = string(out)
		}
		if err := s.store.UpdateAgent(inst); err != nil {
			http.Error(w, "persist agent background memory: "+err.Error(), http.StatusInternalServerError)
			return
		}
	}

	if running && changed {
		providerEnv, err := s.GetAllProviderEnvVars(inst.UserID, inst.ProjectID)
		if err != nil {
			http.Error(w, "provider environment: "+err.Error(), http.StatusBadGateway)
			return
		}
		pool := s.GetProviderPool(inst.UserID, inst.ProjectID)
		if len(pool) == 0 {
			http.Error(w, "no LLM provider configured", http.StatusBadRequest)
			return
		}
		if _, err := s.startManagedAgent(inst, providerEnv, pool, s.loadChannelConfigs(inst.ID)...); err != nil {
			if !writeCoreStartExit(w, err) {
				http.Error(w, "restart agent: "+err.Error(), http.StatusInternalServerError)
			}
			return
		}
		_ = s.store.UpdateAgent(inst)
		s.restoreSlackForInstance(inst)
		s.restoreEmailForInstance(inst)
		s.notifyAgentSubscriptionStartup(inst)
		restarted = true
	}

	writeJSON(w, map[string]any{
		"enabled":          *body.Enabled,
		"previous":         previous,
		"running":          s.agents.IsRunning(inst.ID),
		"restarted":        restarted,
		"restart_required": false,
		"memory_preserved": true,
	})
}

func (s *Server) backgroundMemoryEnabled(inst *Agent) bool {
	if inst == nil {
		return false
	}
	path := filepath.Join(s.agents.instanceDir(inst.ID), "config.json")
	if data, err := os.ReadFile(path); err == nil {
		var cfg map[string]any
		if json.Unmarshal(data, &cfg) == nil {
			// A memory block may switch the learner on or off by itself.
			if _, ok := cfg["unconscious"].(bool); ok || savedMemory(cfg) != nil {
				return memoryLearnerEnabled(cfg)
			}
		}
	}
	var cfg map[string]any
	if json.Unmarshal([]byte(inst.Config), &cfg) == nil {
		return memoryLearnerEnabled(cfg)
	}
	return false
}

func setBackgroundMemoryConfig(cfg map[string]any, enabled bool) {
	cfg["unconscious"] = enabled
	// With a memory block Core follows its learner switch, so the two are
	// always written together.
	if block := savedMemory(cfg); block != nil {
		if block.Write == nil {
			block.Write = &coreMemoryWrite{}
		}
		block.Write.Learner = &enabled
		cfg["memory"] = block
	}
	if enabled {
		return
	}
	threads, ok := cfg["threads"].([]any)
	if !ok {
		return
	}
	kept := make([]any, 0, len(threads))
	for _, raw := range threads {
		thread, _ := raw.(map[string]any)
		id, _ := thread["id"].(string)
		if id == "unconscious" {
			continue
		}
		kept = append(kept, raw)
	}
	if len(kept) == 0 {
		delete(cfg, "threads")
	} else {
		cfg["threads"] = kept
	}
}

// removeAgentFiles deletes config.json, apteva-core.log, history/*.jsonl and
// workspace/. It comes last, when the row is gone. If it fails, an orphan
// directory stays, but the agent counts as deleted. Logged so that operators
// can clean up by hand.
func (s *Server) removeAgentFiles(id int64) {
	dir := s.agents.instanceDir(id)
	if err := os.RemoveAll(dir); err != nil {
		log.Printf("[LIFECYCLE] dir cleanup failed agent=%d dir=%s err=%v", id, dir, err)
	}
}
