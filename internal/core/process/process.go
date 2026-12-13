// Package process manages the external sing-box core.
// ratbox generates the config, supervises the process and talks to its
// clash-api for node switching and traffic stats.
package process

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/v0dol4zik/ratbox/internal/model"
)

const (
	SelectorTag = "ratbox"
	// Dedicated resources: never share sing-box's defaults with other clients.
	TunName       = "ratbox0"
	TunTableIndex = 12334
	TunRuleIndex  = 12300
	logCap        = 500
)

// Config holds runtime parameters for the core process.
type Config struct {
	Binary    string // path to sing-box binary
	MixedPort int    // local http+socks inbound port
	DataDir   string // where to write the generated config
}

type Manager struct {
	lifecycleMu   sync.Mutex // serialize start/stop without blocking the waiter on mu
	mu            sync.Mutex
	cfg           Config
	cmd           *exec.Cmd
	waitDone      chan struct{} // closed once by the single Wait() owner
	logCount      uint64
	logs          []string
	started       bool
	startedAtUnix int64
	controller    string // clash api address, set after Start
	secret        string
	servicePort   int // always-direct loopback inbound port, set after Start
}

func NewManager(cfg Config) *Manager {
	return &Manager{cfg: cfg}
}

// NewTestManager builds a manager for a throwaway no-tun core instance
// used for latency tests when the main core is stopped: random free ports,
// isolated data dir, no capabilities required, killed as soon as the
// probes finish.
func NewTestManager(coreBinary, dataDir string) (*Manager, error) {
	port, err := freeLocalPort()
	if err != nil {
		return nil, err
	}
	return NewManager(Config{Binary: coreBinary, MixedPort: port, DataDir: dataDir}), nil
}

// UpdateConfig refreshes the runtime parameters (mixed port, core binary)
// so a settings change actually applies on the next Start, not only after
// a full ratbox restart.
func (m *Manager) UpdateConfig(binary string, port int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.cfg.Binary, m.cfg.MixedPort = binary, port
}

// Done returns the completion signal for the current child. It is nil
// before the first successful Start.
func (m *Manager) Done() <-chan struct{} {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.waitDone
}

// Running reports whether the core process is alive.
func (m *Manager) Running() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.isRunning()
}

// isRunning answers from our own state only. Never probe
// cmd.ProcessState here: Wait() writes that field without our mutex, so a
// read here races with the waiter goroutine (caught by -race on a live
// machine). m.started is set at Start under the lock and cleared by the
// single waiter before waitDone closes — a single source of truth.
func (m *Manager) isRunning() bool {
	return m.cmd != nil && m.cmd.Process != nil && m.started
}

// ServicePort returns the loopback port of the always-direct service inbound.
func (m *Manager) ServicePort() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.servicePort
}

func (m *Manager) Controller() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.controller
}

func (m *Manager) Secret() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.secret
}

func (m *Manager) StartedAt() int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.startedAtUnix
}

// Logs returns a copy of the captured core logs.
func (m *Manager) Logs() []string {
	lines, _ := m.LogWindow()
	return lines
}

// LogWindow returns the lines and the absolute index of the first retained line.
func (m *Manager) LogWindow() ([]string, uint64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]string, len(m.logs))
	copy(out, m.logs)
	return out, m.logCount - uint64(len(out))
}

func (m *Manager) log(line string) {
	m.logCount++
	m.logs = append(m.logs, line)
	if len(m.logs) > logCap {
		m.logs = m.logs[len(m.logs)-logCap:]
	}
}

// Start launches the core with the given nodes.
// activeTag is preselected in the "ratbox" selector.
// Routing profile knobs (v0.3.0).
const (
	ProfileGlobal   = 0 // everything through the selector
	ProfileRUBypass = 1 // RU sites/IPs bypass the proxy while tun is on
)

// AutoTag is the urltest group that always points to the fastest node.
const AutoTag = "auto"

// ServiceTag is the loopback inbound whose traffic always goes direct.
const ServiceTag = "service-in"

// StartOptions describe the runtime layout selected in the TUI.
type StartOptions struct {
	Nodes           []*model.Node
	ActiveTag       string
	Tun             bool
	TunStack        string // empty uses gvisor; explicit override for diagnostics
	TunAutoRedirect bool   // core-managed Linux TCP redirect
	TunSystemSetup  bool   // preflight shared nft table and discover physical-uplink DNS
	BootstrapDNS    string // physical resolver, never resolved's VPN default
	TunStrictRoute  *bool  // nil keeps strict routing on; diagnostics may disable it
	Auto            bool   // urltest group is the selector default
	RoutingProfile  int    // ProfileGlobal | ProfileRUBypass
	ServicePort     int    // loopback port of the always-direct service inbound
}

func (m *Manager) Start(opts StartOptions) error {
	m.lifecycleMu.Lock()
	defer m.lifecycleMu.Unlock()
	m.mu.Lock()
	cfg, running := m.cfg, m.isRunning()
	m.mu.Unlock()
	if running {
		return fmt.Errorf("core already running")
	}
	binary, err := resolveBinary(cfg.Binary)
	if err != nil {
		return err
	}
	cfg.DataDir, err = filepath.Abs(cfg.DataDir)
	if err != nil {
		return err
	}
	controller, secret, err := freeController(cfg.MixedPort, opts.ServicePort)
	if err != nil {
		return fmt.Errorf("controller: %w", err)
	}
	// Reap only cores matching our exact config path before checking our own
	// interface; otherwise a recoverable orphan would block every new start.
	killOrphanCores(cfg.DataDir, cfg.MixedPort)
	if opts.Tun {
		if err := checkTUNConflicts("/sys/class/net"); err != nil {
			return err
		}
	}
	if len(opts.Nodes) == 0 {
		return fmt.Errorf("no nodes to start with")
	}
	if opts.Tun {
		if opts.TunAutoRedirect {
			if err := preflightRedirect(); err != nil {
				return err
			}
		}
		if opts.TunSystemSetup {
			dns, err := discoverBootstrapDNS()
			if err != nil {
				return err
			}
			opts.BootstrapDNS = dns
		}
	}

	if cfg.MixedPort < 1 || cfg.MixedPort > 65535 || opts.ServicePort == cfg.MixedPort {
		return fmt.Errorf("invalid or conflicting local ports")
	}
	if opts.ServicePort == 0 {
		_, p, _ := net.SplitHostPort(controller)
		ctrlPort, _ := strconv.Atoi(p)
		servicePort, err := freeLocalPort(cfg.MixedPort, ctrlPort)
		if err != nil {
			return fmt.Errorf("service port: %w", err)
		}
		opts.ServicePort = servicePort
	}
	cfgJSON, err := BuildConfig(opts, cfg.MixedPort, controller, secret, cfg.DataDir)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(cfg.DataDir, 0o755); err != nil {
		return err
	}
	cfgPath := filepath.Join(cfg.DataDir, "sing-box.json")
	if err := os.WriteFile(cfgPath, cfgJSON, 0o600); err != nil {
		return fmt.Errorf("write config: %w", err)
	}

	cmd := exec.Command(binary, "run", "-c", cfgPath)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	// os/exec owns the stderr copier. Wait joins that copier before we
	// close the writer and join the reader, keeping logs launch-local.
	stderr, writer := io.Pipe()
	cmd.Stderr = writer
	cmd.WaitDelay = 2 * time.Second
	if err := cmd.Start(); err != nil {
		_ = writer.Close()
		_ = stderr.Close()
		_ = os.Remove(cfgPath)
		return fmt.Errorf("start %s: %w", binary, err)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.servicePort = opts.ServicePort
	m.cmd = cmd
	// Errors and permission diagnostics belong to this launch only. Keeping
	// previous FATAL lines can misclassify a later, unrelated startup failure.
	m.logs = nil
	m.logCount = 0
	m.started = true
	m.controller = "http://" + controller
	m.secret = secret
	m.startedAtUnix = nowUnix()

	logsDone := make(chan struct{})
	go func() { defer close(logsDone); defer stderr.Close(); drainLogs(stderr, m) }()
	// exactly one goroutine must call cmd.Wait(): two concurrent Wait()
	// calls race on ProcessState (the -race build aborted the process on
	// the first stop). Everyone else waits on waitDone instead.
	waitDone := make(chan struct{})
	m.waitDone = waitDone
	go func() {
		_ = cmd.Wait()
		_ = writer.Close()
		<-logsDone
		_ = os.Remove(cfgPath)
		m.mu.Lock()
		if m.cmd == cmd {
			m.started = false
			m.log("[ratbox] core exited")
		}
		m.mu.Unlock()
		close(waitDone)
	}()
	return nil
}

// Stop terminates the core process (SIGINT, then SIGKILL after 5s).
func (m *Manager) Stop() error {
	m.lifecycleMu.Lock()
	defer m.lifecycleMu.Unlock()
	m.mu.Lock()
	cmd, done := m.cmd, m.waitDone
	m.mu.Unlock()
	if cmd == nil || cmd.Process == nil || done == nil {
		return nil
	}
	select {
	case <-done:
		return nil // already reaped; do not signal a potentially recycled PID
	default:
	}
	if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGINT); err != nil {
		if err != syscall.ESRCH {
			return fmt.Errorf("kill: %w", err)
		}
		<-done // process exited between the check and signal; let Wait reap it
		return nil
	}
	select {
	case <-done:
		m.mu.Lock()
		m.log("[ratbox] core stopped")
		m.started = false
		m.mu.Unlock()
		return nil
	case <-after5s():
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		<-done
		m.mu.Lock()
		m.log("[ratbox] core killed")
		m.started = false
		m.mu.Unlock()
		return nil
	}
}

func resolveBinary(cfgPath string) (string, error) {
	if cfgPath == "" {
		cfgPath = "sing-box"
	}
	bin, err := exec.LookPath(cfgPath)
	if err != nil {
		return "", fmt.Errorf("cannot find executable core: %w", err)
	}
	bin, err = filepath.Abs(bin)
	if err != nil {
		return "", err
	}
	bin, err = filepath.EvalSymlinks(bin)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(bin)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0111 == 0 {
		return "", fmt.Errorf("core binary must be an executable file")
	}
	return bin, nil
}

// ruRuleSets are the remote rule sets for the RU-bypass profile.
var ruRuleSets = []map[string]any{
	{"type": "remote", "tag": "geoip-ru", "url": "https://raw.githubusercontent.com/SagerNet/sing-geoip/rule-set/geoip-ru.srs", "download_detour": "direct"},
	{"type": "remote", "tag": "geosite-gov-ru", "url": "https://raw.githubusercontent.com/SagerNet/sing-geosite/rule-set/geosite-category-gov-ru.srs", "download_detour": "direct"},
	{"type": "remote", "tag": "geosite-yandex", "url": "https://raw.githubusercontent.com/SagerNet/sing-geosite/rule-set/geosite-yandex.srs", "download_detour": "direct"},
	{"type": "remote", "tag": "geosite-vk", "url": "https://raw.githubusercontent.com/SagerNet/sing-geosite/rule-set/geosite-vk.srs", "download_detour": "direct"},
	{"type": "remote", "tag": "geosite-mailru", "url": "https://raw.githubusercontent.com/SagerNet/sing-geosite/rule-set/geosite-mailru.srs", "download_detour": "direct"},
}

// BuildConfig renders a sing-box config with mixed inbound, selector
// with all nodes, clash api and a cache file.
func BuildConfig(opts StartOptions, mixedPort int, controller, secret, dataDir string) ([]byte, error) {
	nodes, activeTag, tun := opts.Nodes, opts.ActiveTag, opts.Tun
	if len(nodes) == 0 {
		return nil, fmt.Errorf("no nodes to start with")
	}
	var tags []string
	selector := map[string]any{
		"type":                        "selector",
		"tag":                         SelectorTag,
		"interrupt_exist_connections": true,
	}
	switch {
	case opts.Auto:
		selector["default"] = AutoTag
	case activeTag != "":
		selector["default"] = activeTag
	}
	outbounds := []map[string]any{selector}
	found := activeTag == "" || opts.Auto
	seen := map[string]bool{SelectorTag: true, AutoTag: true, "direct": true}
	for _, n := range nodes {
		if n == nil || n.Tag == "" || seen[n.Tag] {
			return nil, fmt.Errorf("missing or duplicate node tag")
		}
		seen[n.Tag] = true
		if n.Tag == activeTag {
			found = true
		}
		var raw map[string]any
		if err := json.Unmarshal(n.Outbound, &raw); err != nil {
			return nil, fmt.Errorf("node %s: %w", n.Tag, err)
		}
		if kind, ok := raw["type"].(string); !ok || strings.TrimSpace(kind) == "" {
			return nil, fmt.Errorf("empty outbound configuration")
		}
		raw["tag"] = n.Tag
		tags = append(tags, n.Tag)
		outbounds = append(outbounds, raw)
	}
	if !found {
		return nil, fmt.Errorf("selected node is outside the profile")
	}
	// keep "direct" selectable so the user can bypass everything;
	// with auto mode the urltest group is selectable as well
	selOut := append([]string{}, tags...)
	if opts.Auto {
		selOut = append([]string{AutoTag}, selOut...)
		outbounds = append(outbounds, map[string]any{
			"type":      "urltest",
			"tag":       AutoTag,
			"outbounds": append([]string{}, tags...),
			"url":       "https://www.gstatic.com/generate_204",
			"interval":  "5m",
		})
	}
	selOut = append(selOut, "direct")
	selector["outbounds"] = selOut
	outbounds = append(outbounds, map[string]any{"type": "direct", "tag": "direct"})

	// inbounds: tun first (if enabled) + loopback mixed for local tests
	inbounds := []map[string]any{
		{
			"type":        "mixed",
			"tag":         "mixed-in",
			"listen":      "127.0.0.1",
			"listen_port": mixedPort,
		},
	}
	dns := map[string]any{
		"servers": []map[string]any{
			{"type": "local", "tag": "dns-local"},
		},
	}
	route := map[string]any{
		"auto_detect_interface": true,
		"final":                 SelectorTag,
	}
	// service inbound: loopback entry whose traffic always goes direct
	// (subscription updates must survive a dead node under tun)
	inbounds = append(inbounds, map[string]any{
		"type":        "mixed",
		"tag":         ServiceTag,
		"listen":      "127.0.0.1",
		"listen_port": opts.ServicePort,
	})
	rules := []map[string]any{
		{"inbound": []string{ServiceTag}, "action": "route", "outbound": "direct"},
		{"action": "sniff"},
	}
	route["default_domain_resolver"] = "dns-local"
	if opts.BootstrapDNS != "" {
		dns["servers"] = []map[string]any{{"type": "udp", "tag": "dns-local", "server": opts.BootstrapDNS}}
	}

	if tun {
		// Avoid native systemd-resolved configuration and its polkit prompts.
		// Explicit DNS packets entering TUN use the hijack rule. The TUI
		// applies per-link resolved DNS after startup, using bounded sudo -n
		// commands rather than asynchronous polkit prompts from the core.
		inbounds = append([]map[string]any{{
			"type":                 "tun",
			"tag":                  "tun-in",
			"interface_name":       TunName,
			"address":              []string{"172.28.123.1/30", "fdfe:7261:7462::1/126"},
			"mtu":                  1500,
			"auto_route":           true,
			"iproute2_table_index": TunTableIndex,
			"iproute2_rule_index":  TunRuleIndex,
			"strict_route":         tunStrictRoute(opts.TunStrictRoute),
			"dns_mode":             "disabled",
		}}, inbounds...)
		// The core's implicit mixed/system stack reinjects TCP into Linux
		// INPUT, where a common UFW default-deny policy drops it. Userspace
		// TCP avoids requiring firewall exceptions or disabling host security.
		stack := opts.TunStack
		if stack == "" {
			stack = "gvisor"
		}
		inbounds[0]["stack"] = stack
		if opts.TunAutoRedirect {
			inbounds[0]["auto_redirect"] = true
			inbounds[0]["auto_redirect_input_mark"] = "0x7261"
			inbounds[0]["auto_redirect_output_mark"] = "0x7262"
			inbounds[0]["auto_redirect_reset_mark"] = "0x7263"
			inbounds[0]["auto_redirect_nfqueue"] = 123
			inbounds[0]["auto_redirect_iproute2_fallback_rule_index"] = 32769
			inbounds[0]["route_exclude_address"] = []string{"127.0.0.0/8", "255.255.255.255/32"}
		}
		// DNS must be handled before the private-IP bypass (e.g. LAN DNS).
		rules = append(rules, map[string]any{"protocol": "dns", "action": "hijack-dns"})
		// dns through the tunnel to protect from poisoning;
		// node hostnames still resolve via dns-local (domain_resolver above)
		dns["servers"] = append(dns["servers"].([]map[string]any), map[string]any{
			"type":   "https",
			"tag":    "dns-remote",
			"server": "1.1.1.1",
			"detour": SelectorTag,
		})
		dns["final"] = "dns-remote"
	}

	rules = append(rules, map[string]any{"ip_is_private": true, "action": "route", "outbound": "direct"})
	if opts.RoutingProfile == ProfileRUBypass {
		ruTags := []string{}
		for _, rs := range ruRuleSets {
			ruTags = append(ruTags, rs["tag"].(string))
		}
		rules = append(rules, map[string]any{
			"rule_set": ruTags,
			"action":   "route",
			"outbound": "direct",
		})
		route["rule_set"] = ruRuleSets
		if tun {
			// RU domains resolve locally so CDNs return nearby mirrors
			dns["rules"] = []map[string]any{
				{"rule_set": ruTags, "server": "dns-local"},
			}
		}
	}
	route["rules"] = rules

	cfg := map[string]any{
		"log": map[string]any{
			"level":     "info",
			"timestamp": true,
		},
		"dns":       dns,
		"inbounds":  inbounds,
		"outbounds": outbounds,
		"route":     route,
		"experimental": map[string]any{
			"clash_api": map[string]any{
				"external_controller": controller,
				"secret":              secret,
			},
			"cache_file": map[string]any{
				"enabled": true,
				"path":    filepath.Join(dataDir, "clash.db"),
			},
		},
	}
	return json.MarshalIndent(cfg, "", "  ")
}

// tunStrictRoute keeps the long-time strict default unless a diagnostic
// override is provided. Semantics stay explicit rather than defaulting on a
// zero bool, so unrelated options can never silently loosen routing.
func tunStrictRoute(opt *bool) bool {
	if opt != nil {
		return *opt
	}
	return true
}

// ResolveBinaryPath resolves the core binary location (store path, or PATH lookup).
func ResolveBinaryPath(cfgPath string) (string, error) {
	return resolveBinary(cfgPath)
}

func matchesCore(args []string, cfgPath string) bool {
	return len(args) == 5 && args[4] == "" && filepath.Base(args[0]) == "sing-box" &&
		args[1] == "run" && args[2] == "-c" && filepath.IsAbs(cfgPath) && args[3] == cfgPath
}

// CorePresent is a read-only hint for status after an unclean exit.
// Only the exact supervised command and an existing generated file qualify.
func CorePresent(dataDir string) bool {
	absolute, err := filepath.Abs(dataDir)
	if err != nil {
		return false
	}
	cfg := filepath.Join(absolute, "sing-box.json")
	if _, err := os.Stat(cfg); err != nil {
		return false
	}
	found := false
	visitCores(cfg, func(_ int, _ []byte) { found = true })
	return found
}

// killOrphanCores finds leftover sing-box processes started by a previous
// ratbox run (identified by our generated config path) and terminates them
// so a fresh start can bind its ports. A crashed/killed TUI leaves the
// supervised core running otherwise, and the next start fails with a busy
// mixed port.
func killOrphanCores(dataDir string, mixedPort int) {
	cfgPath := filepath.Join(dataDir, "sing-box.json")
	recovered := false
	visitCores(cfgPath, func(pid int, raw []byte) {
		recovered = true
		// Give the old core time to clean up its own TUN rules.
		_ = syscall.Kill(pid, syscall.SIGINT)
		for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); {
			if err := syscall.Kill(pid, 0); err != nil {
				return
			}
			time.Sleep(50 * time.Millisecond)
		}
		// Verify identity again before a force kill in case the PID was reused.
		if current, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "cmdline")); err == nil && bytes.Equal(current, raw) {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	})
	if !recovered || mixedPort <= 0 {
		return
	}
	for range 20 {
		ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", mixedPort))
		if err == nil {
			_ = ln.Close()
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func visitCores(cfgPath string, visit func(int, []byte)) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return
	}
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid == os.Getpid() {
			continue
		}
		raw, err := os.ReadFile(filepath.Join("/proc", e.Name(), "cmdline"))
		if err != nil {
			continue
		}
		args := strings.Split(string(raw), "\x00")
		if !matchesCore(args, cfgPath) {
			continue
		}
		visit(pid, raw)
	}
}

// RunSetCapsSudo grants CAP_NET_ADMIN/CAP_NET_RAW to the core binary with
// a sudo password supplied by the user. The password goes directly into
// the sudo stdin pipe, is zeroized afterwards and is never written to
// disk.
// A valid cached sudo ticket (or NOPASSWD) skips the password entirely.
func RunSetCapsSudo(binary string, password []byte) error {
	defer func() {
		for i := range password {
			password[i] = 0
		}
	}()
	sudo, err := exec.LookPath("sudo")
	if err != nil {
		return fmt.Errorf("sudo not found")
	}
	setcap, err := exec.LookPath("setcap")
	if err != nil {
		return fmt.Errorf("setcap not found (install libcap)")
	}
	sh, err := exec.LookPath("bash")
	if err != nil {
		sh, err = exec.LookPath("sh")
		if err != nil {
			return fmt.Errorf("sh not found")
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	script := GrantScript(setcap, binary)
	// 1) try without touching the password reader: cached ticket / NOPASSWD
	if err := exec.CommandContext(ctx, sudo, "-n", sh, "-c", script).Run(); err == nil {
		for i := range password {
			password[i] = 0
		}
		return nil
	}
	// 2) feed the password via stdin (-S), empty prompt (-p)
	cmd := exec.CommandContext(ctx, sudo, "-S", "-p", "", sh, "-c", script)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Start(); err != nil {
		return err
	}
	// the append() copy of the password used to live on the heap until GC;
	// hold it in an explicit buffer and wipe it right after the write
	pwb := make([]byte, len(password)+1)
	defer func() {
		for i := range pwb {
			pwb[i] = 0
		}
	}()
	copy(pwb, password)
	pwb[len(password)] = '\n'
	_, writeErr := stdin.Write(pwb)
	_ = stdin.Close()
	for i := range pwb {
		pwb[i] = 0
	}
	waitErr := cmd.Wait()
	for i := range password {
		password[i] = 0 // cleared; copy for -n path above cleared too
	}
	password = nil
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if writeErr != nil && waitErr == nil {
		return fmt.Errorf("sudo input: %w", writeErr)
	}
	if waitErr != nil {
		return fmt.Errorf("%s", firstLine(out.String()))
	}
	return nil
}

// GrantScript builds the admin script executed via sudo: grant the core
// binary network capabilities. Idempotent.
func GrantScript(setcap, binary string) string {
	const caps = "cap_net_admin,cap_net_raw=ep"
	return "set -e\n" +
		shQuote(setcap) + " " + caps + " " + shQuote(binary) + "\n" +
		"echo ratbox-grant-ok\n"
}

func shQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'"
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i > 0 {
		s = s[:i]
	}
	return s
}

// IsAuthError reports whether the sudo failure looks like a rejected password
// (both english and localized variants) rather than a system problem.
func IsAuthError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	// NOTE: the non-english entries below match localized sudo output
	// (e.g. "Попробуйте ещё раз"), they are detection patterns, not UI.
	for _, p := range []string{
		"incorrect password",
		"no password was provided",
		"try again",
		"попробуйте ещё раз",
		"authentication failure",
	} {
		if strings.Contains(msg, p) {
			return true
		}
	}
	return false
}
