package tui

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/v0dol4zik/ratbox/internal/core/clash"
	"github.com/v0dol4zik/ratbox/internal/core/process"
	"github.com/v0dol4zik/ratbox/internal/model"
	"github.com/v0dol4zik/ratbox/internal/store"
	"github.com/v0dol4zik/ratbox/internal/sub"
	"github.com/v0dol4zik/ratbox/internal/textutil"
)

const (
	ViewNodes = iota
	ViewSubs
	ViewLogs
	ViewSettings
)

const refreshInterval = time.Second
const sudoRefreshInterval = 30 * time.Second

type App struct {
	store     *store.Store
	mgr       *process.Manager
	client    *clash.Client
	startedAt time.Time

	view      int
	width     int
	height    int
	nodeIdx   int
	subIdx    int
	logOffset int
	logPaused bool
	logBase   uint64

	tunIngress      string // empty, checking, verified, warning; independent of core liveness
	running         bool
	starting        bool // a Start is in flight; a second s must not kill it
	coreTxMu        sync.Mutex
	coreSeq         uint64
	startCancel     context.CancelFunc
	bootstrapCancel context.CancelFunc
	selectorStale   bool
	coreLive        atomic.Uint64
	selectorMu      sync.Mutex
	selectSeq       atomic.Uint64
	// A display rename leaves the running core's original tag in place.
	aliases map[string]string
	latency map[string]int
	// sweep bookkeeping for the latency summary status
	dSem         chan struct{} // shared by manual probes and fastest-node bootstrap
	testQueue    []string
	testTotal    int
	testDone     int
	testOk       int
	testErr      string
	testSeq      uint64          // identifies the current sweep; stale results are ignored
	testing      map[string]bool // membership of the current sweep
	testResults  map[string]int
	testContext  context.Context
	testCancel   context.CancelFunc
	tempTestSem  chan struct{} // serializes use of the temporary core's data directory
	tempActive   bool          // a throwaway test core is in flight
	traffic      clash.Traffic
	rateDown     int64
	rateUp       int64
	trafficAt    time.Time
	trafficEpoch uint64 // discard ticks from a previous core/session

	fetchSeq       uint64
	fetchOps       map[string]uint64
	fetchCancel    map[string]context.CancelFunc
	fetchGate      chan struct{}
	rollbackImport func()
	rollbackSeq    uint64

	status     string
	statusErr  bool
	helpActive bool
	helpOffset int

	inputActive bool
	inputTitle  string
	inputPrompt string
	inputBuf    string
	inputMasked bool // hide characters (sudo password)
	inputSubmit func(string) tea.Cmd

	autoNow     string
	selectorNow string

	setIdx       int // settings cursor
	pendingSudo  *needSudoPromptMsg
	manualCaps   bool
	sudoAttempts int
	sudoBin      string
	sudoContext  context.Context
	sudoCancel   context.CancelFunc
}

func New(st *store.Store, mgr *process.Manager) *App {
	return &App{
		store:       st,
		mgr:         mgr,
		latency:     make(map[string]int),
		dSem:        make(chan struct{}, clash.MaxConcurrentProbes),
		tempTestSem: make(chan struct{}, 1),
		fetchOps:    make(map[string]uint64),
		fetchCancel: make(map[string]context.CancelFunc),
		fetchGate:   make(chan struct{}, 4),
	}
}

// ---------------------------------------------------------------------------
// Messages
// ---------------------------------------------------------------------------

type trafficTickMsg struct {
	traffic     clash.Traffic
	err         error
	autoNow     string
	selectorNow string
	selection   uint64
	at          time.Time
	epoch       uint64
}

type delayMsg struct {
	tag   string
	ms    int
	err   error
	sweep uint64
	epoch uint64
	next  tea.Cmd // read the next result from the temporary core, when used
}

// subFetchedMsg carries fetched subscription nodes; all store mutations
// happen in Update, never in the Cmd goroutine (data races otherwise).
type subFetchedMsg struct {
	add         bool   // add as a new subscription vs update an existing one
	subID       string // update target
	name        string // add: parsed name
	url         string // add: subscription url
	nodes       []*model.Node
	info        *sub.SubscriptionInfo
	fname       string // content-disposition filename
	err         error
	reason      string // error context to show in the status
	hwid        bool   // the service demands a device id; Update retries with one
	auto        bool   // silent auto-refresh (no restart when nothing changed)
	op          uint64
	scope       string
	deviceID    string
	hwidRetried bool
	skipped     int
}

// linkParsedMsg carries a single parsed share link node.
type linkParsedMsg struct {
	node *model.Node
	err  error
}

// capsGrantedMsg: sudo setcap succeeded, the core may be started now.
type capsGrantedMsg struct{ seq uint64 }

type sudoRefreshedMsg struct {
	ctx context.Context
	ok  bool
}

// tempCoreMsg reports a failed throwaway test core bootstrap.
type tempCoreMsg struct {
	err   error
	sweep uint64
}

// nodeSelectedMsg carries a finished live selector switch; the model
// (store, active id) is mutated in Update, never in the Cmd goroutine.
type nodeSelectedMsg struct {
	nodeID    string
	tag       string
	epoch     uint64
	selection uint64
	bestMS    int
	err       error
}

var errCoreNotRunning = errors.New("core is not running")

type opDoneMsg struct {
	text string
	err  error
	sudo bool
	seq  uint64 // sudo/core operation, when non-zero
}

// needSudoPromptMsg asks the user for the sudo password inside the TUI.
type needSudoPromptMsg struct {
	binary string
	seq    uint64
}

type tunIngressMsg struct {
	epoch uint64
	err   error
}

func tunIngressCmd(api *clash.Client, epoch uint64) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		return tunIngressMsg{epoch: epoch, err: process.VerifyTUNIngress(ctx, api)}
	}
}

type coreStateMsg struct {
	running bool
	text    string
	err     error
	tunPerm bool // missing authorization for TUN setup
	seq     uint64
}

// ---------------------------------------------------------------------------
// Init / commands
// ---------------------------------------------------------------------------

func (a *App) Init() tea.Cmd {
	cmds := []tea.Cmd{a.autoUpdateSubsCmd(), nextRefresh()}
	if a.store.AutoStart && a.tunnelNodeCount() > 0 {
		cmds = append(cmds, a.startCoreCmd())
	}
	return tea.Batch(cmds...)
}

// subUpdateInterval matches the FlClash/Throne default: refresh stale
// subscriptions once a day. Auto-refreshes never restart the core unless the
// node list actually changed.
const subUpdateInterval = 24 * time.Hour

// autoUpdateSubsCmd refreshes subscriptions whose last update is older than
// subUpdateInterval (FlClash/Throne default). Fetches run through the service
// channel when a core is up, so a broken active node cannot break updates.
func (a *App) autoUpdateSubsCmd() tea.Cmd {
	for _, sub := range a.store.Subs {
		if sub.URL != "" && time.Since(time.Unix(sub.LastUpdateUnix, 0)) >= subUpdateInterval {
			return func() tea.Msg { return autoSubsTickMsg{} }
		}
	}
	return nil
}

type refreshTimerMsg struct{}

func nextRefresh() tea.Cmd {
	return tea.Tick(time.Hour, func(time.Time) tea.Msg { return refreshTimerMsg{} })
}

// autoSubsTickMsg asks Update to refresh every stale subscription through
// the normal subFetchCmd flow (one goroutine per subscription, throttled by
// the same machinery as manual updates).
type autoSubsTickMsg struct{}

func (a *App) nextCoreOperation() uint64 {
	if a.startCancel != nil {
		a.startCancel()
		a.startCancel = nil
	}
	a.cancelBootstrap()
	a.selectSeq.Add(1)
	a.pendingSudo = nil
	a.rollbackImport = nil
	a.coreSeq++
	a.coreLive.Store(a.coreSeq)
	return a.coreSeq
}

func (a *App) startCoreCmd() tea.Cmd { return a.startCore(false) }

func (a *App) startCore(manual bool) tea.Cmd {
	// snapshot the store in the Update thread: the goroutine below must
	// not read model state that Update may mutate concurrently
	opts := a.startOptions()
	a.aliases = nil
	a.statusErr = false
	if manual {
		opts.Auto = false
	}
	coreBinary, mixedPort := a.store.CoreBinary, a.store.MixedPort
	tun := a.store.TunMode
	mgr, tx, live := a.mgr, &a.coreTxMu, &a.coreLive
	seq := a.nextCoreOperation()
	ctx, cancel := context.WithCancel(context.Background())
	a.startCancel = cancel
	a.starting = true
	a.cancelTestSweep()
	return func() tea.Msg {
		tx.Lock()
		defer tx.Unlock()
		if live.Load() != seq {
			return coreStateMsg{seq: seq}
		}
		mgr.UpdateConfig(coreBinary, mixedPort)
		msg := tryStartCore(ctx, mgr, opts, tun)
		cm, ok := msg.(coreStateMsg)
		if ok {
			cm.seq = seq
		}
		if ok && cm.running {
			return cm
		}
		// a failed start under tun with missing capabilities:
		// ask for the sudo password right in the TUI. polkit/pkexec is
		// deliberately NOT used here: without a GUI agent pkexec builds a
		// textual prompt in the terminal on top of the TUI and bubbletea
		// steals the keystrokes — a separate /dev/tty reader cannot coexist.
		if ok && cm.tunPerm {
			bin, binErr := process.ResolveBinaryPath(coreBinary)
			if binErr != nil {
				return cm
			}
			return needSudoPromptMsg{binary: bin, seq: seq}
		}
		return cm
	}
}

// tryStartCore performs a single start attempt and classifies failures.
func tryStartCore(ctx context.Context, mgr *process.Manager, opts process.StartOptions, tun bool) tea.Msg {
	if mgr.Running() {
		if err := mgr.Stop(); err != nil {
			return coreStateMsg{err: err}
		}
	}
	if ctx.Err() != nil {
		return coreStateMsg{err: ctx.Err()}
	}
	if err := mgr.Start(opts); err != nil {
		return coreStateMsg{err: err, tunPerm: errors.Is(err, process.ErrTUNAdminRequired)}
	}
	c := clash.New(mgr.Controller(), mgr.Secret())
	if !waitForClashContext(ctx, c, 5*time.Second, mgr.Done()) {
		_ = mgr.Stop()
		if tun && coreDiedOnPerm(mgr) {
			return coreStateMsg{err: errors.New("insufficient permissions for tun (CAP_NET_ADMIN)"), tunPerm: true}
		}
		detail := lastCoreErr(mgr)
		return coreStateMsg{err: fmt.Errorf("clash api not responding%s", detail)}
	}
	var selectErr error
	if opts.Auto {
		selectErr = c.SelectContext(ctx, process.SelectorTag, process.AutoTag)
	} else if opts.ActiveTag != "" {
		selectErr = c.SelectContext(ctx, process.SelectorTag, opts.ActiveTag)
	}
	if selectErr != nil {
		_ = mgr.Stop()
		return coreStateMsg{err: fmt.Errorf("select node: %w", selectErr)}
	}
	if ctx.Err() != nil {
		_ = mgr.Stop()
		return coreStateMsg{err: ctx.Err()}
	}
	if opts.TunSystemSetup {
		if err := mgr.ConfigureTUNDNS(); err != nil {
			_ = mgr.Stop()
			return coreStateMsg{err: err}
		}
	}
	text := ""
	if tun && opts.TunAutoRedirect {
		mgr.LogDiagnostic("TUN uses sing-box auto_redirect + system stack")
	} else if tun {
		diagnostic := mgr.TUNRouteDiagnostic()
		mgr.LogDiagnostic(diagnostic)
		if strings.Contains(diagnostic, "warning") {
			text = diagnostic
		}
		if capture := mgr.TUNForeignCaptureDiagnostic(); capture != "" {
			mgr.LogDiagnostic(capture)
			text = capture
		}
	}
	return coreStateMsg{running: true, text: text}
}

func waitForClashContext(parent context.Context, c *clash.Client, timeout time.Duration, done <-chan struct{}) bool {
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	if done != nil {
		go func() {
			select {
			case <-done:
				cancel()
			case <-ctx.Done():
			}
		}()
	}
	for {
		if _, err := c.VersionContext(ctx); err == nil {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// toggleTun flips the tun mode (restarts the core when running).
func (a *App) toggleTun() tea.Cmd {
	old := a.store.TunMode
	a.store.TunMode = !a.store.TunMode
	if !a.saveStore() {
		a.store.TunMode = old
		return nil
	}
	state := "off"
	if a.store.TunMode {
		state = "on"
	} else {
		a.endSudoSession()
	}
	if a.starting || a.mgr.Running() {
		a.status = "tun " + state + " — restarting core…"
		return a.startCoreCmd()
	}
	a.status, a.statusErr = "tun "+state+" (applies at start)", false
	return nil
}

// toggleAuto flips the urltest "auto" group as the selector target.
func (a *App) toggleAuto() tea.Cmd {
	old := a.store.AutoMode
	a.store.AutoMode = !a.store.AutoMode
	if !a.saveStore() {
		a.store.AutoMode = old
		return nil
	}
	a.autoNow = ""
	state := "off"
	if a.store.AutoMode {
		state = "on"
	}
	if a.starting || a.mgr.Running() {
		a.status = "auto " + state + " — restarting core…"
		return a.startCoreCmd()
	}
	a.status, a.statusErr = "auto "+state+" (applies at start)", false
	return nil
}

// cycleProfile switches the routing profile: global -> RU bypass.
func (a *App) cycleProfile() tea.Cmd {
	old := a.store.RoutingProfile
	a.store.RoutingProfile++
	if a.store.RoutingProfile > process.ProfileRUBypass {
		a.store.RoutingProfile = process.ProfileGlobal
	}
	if !a.saveStore() {
		a.store.RoutingProfile = old
		return nil
	}
	return a.applyProfileStatus()
}

func (a *App) applyProfileStatus() tea.Cmd {
	name := "global"
	if a.store.RoutingProfile == process.ProfileRUBypass {
		name = "RU→direct"
	}
	if a.starting || a.mgr.Running() {
		a.status = "routing " + name + " — restarting core…"
		return a.startCoreCmd()
	}
	a.status, a.statusErr = "routing "+name+" (applies at start)", false
	return nil
}

// toggleAutostart flips the startup core launch (applies at next start).
func (a *App) toggleAutostart() tea.Cmd {
	old := a.store.AutoStart
	a.store.AutoStart = !a.store.AutoStart
	if !a.saveStore() {
		a.store.AutoStart = old
		return nil
	}
	state := "off"
	if a.store.AutoStart {
		state = "on"
	}
	a.status, a.statusErr = "autostart "+state, false
	return nil
}

// settings row order must match applySetting below and renderSettings.
const (
	setTun = iota
	setAuto
	setProfile
	setMixedPort
	setAutostart
	setCoreBinary
	settingsRows
)

// applySetting toggles the setting at the given row index.
func (a *App) applySetting(idx int) tea.Cmd {
	switch idx {
	case setTun:
		return a.toggleTun()
	case setAuto:
		return a.toggleAuto()
	case setProfile:
		return a.cycleProfile()
	case setAutostart:
		return a.toggleAutostart()
	case setMixedPort:
		return a.editSetting(setMixedPort)
	case setCoreBinary:
		return a.editSetting(setCoreBinary)
	}
	return nil
}

// editSetting opens an input for the value-editable settings.
func (a *App) editSetting(idx int) tea.Cmd {
	switch idx {
	case setMixedPort:
		a.beginInput("Mixed port", fmt.Sprintf("mixed port [%d]: ", a.store.MixedPort), func(s string) tea.Cmd {
			port, err := strconv.Atoi(strings.TrimSpace(s))
			if err != nil || port < 1 || port > 65535 {
				return func() tea.Msg {
					return opDoneMsg{text: "port: expected an integer 1-65535", err: fmt.Errorf("%q", s)}
				}
			}
			if port == a.store.MixedPort {
				return func() tea.Msg { return opDoneMsg{text: "port unchanged", err: nil} }
			}
			old := a.store.MixedPort
			a.store.MixedPort = port
			if !a.saveStore() {
				a.store.MixedPort = old
				return nil
			}
			if a.starting || a.mgr.Running() {
				a.status = fmt.Sprintf("port %d — restarting core…", port)
				return a.startCoreCmd()
			}
			return func() tea.Msg {
				return opDoneMsg{text: fmt.Sprintf("mixed port %d (applies at start)", port), err: nil}
			}
		})
	case setCoreBinary:
		cur := a.store.CoreBinary
		if cur == "" {
			cur = "(auto: sing-box from PATH)"
		}
		a.beginInput("Core binary", fmt.Sprintf("core binary [%s]: ", cur), func(s string) tea.Cmd {
			s = strings.TrimSpace(s)
			if s != "" {
				if _, err := process.ResolveBinaryPath(s); err != nil {
					return func() tea.Msg { return opDoneMsg{text: "binary not found", err: err} }
				}
			}
			old := a.store.CoreBinary
			a.store.CoreBinary = s
			if !a.saveStore() {
				a.store.CoreBinary = old
				return nil
			}
			if a.starting || a.mgr.Running() {
				a.status = "core binary — restarting core…"
				return a.startCoreCmd()
			}
			return func() tea.Msg { return opDoneMsg{text: "core binary updated", err: nil} }
		})
	}
	return nil
}

// errShort strips the node tag prefix the clash client prepends and the
// url noise, leaving the actionable part of the error.
func errShort(err error) string {
	msg := textutil.Safe(err.Error())
	if i := strings.LastIndex(msg, ": "); i >= 0 {
		msg = msg[i+2:]
	}
	msg = strings.ReplaceAll(msg, "\n", " ")
	return TruncateVisible(msg, 90)
}

// normKey lower-cases a single ASCII letter so hotkeys survive Caps Lock
// being on: the terminal gives us "S" and the app wants "s". The two keys
// where case IS the meaning ("g"/"G" — list top/end, and the legacy "T"
// test-all alias) keep their spelling.
func normKey(k tea.KeyMsg) string {
	s := k.String()
	if len(s) == 1 && s[0] >= 'A' && s[0] <= 'Z' && s != "G" && s != "T" {
		return strings.ToLower(s)
	}
	return s
}

// bestNodeMsg reports the bootstrap node pick result; the node id is
// resolved from the tag in Update (no store reads from the goroutine).
type bestNodeMsg struct {
	tag       string
	ms        int
	err       error
	epoch     uint64
	selection uint64
}

func (a *App) cancelBootstrap() {
	if a.bootstrapCancel != nil {
		a.bootstrapCancel()
		a.bootstrapCancel = nil
	}
}

// pickBestNodeCmd delay-tests the active profile and returns a candidate.
// The selector is changed later by selectBestNodeCmd in the normal selection
// sequence, never from inside this probe worker.
func (a *App) pickBestNodeCmd() tea.Cmd {
	a.cancelBootstrap()
	ctx, cancel := context.WithCancel(context.Background())
	a.bootstrapCancel = cancel
	c, epoch := a.client, a.trafficEpoch
	sem := a.dSem
	selection := a.selectSeq.Load()
	tags := a.tunnelNodeTags()
	coreTags := make(map[string]string, len(tags))
	for _, tag := range tags {
		coreTags[tag] = a.coreTag(tag)
	}
	return func() tea.Msg {
		defer cancel()
		if c == nil || len(tags) == 0 {
			return nil
		}
		type result struct {
			tag string
			ms  int
		}
		results := make(chan result, len(tags))
		var wg sync.WaitGroup
		for _, tag := range tags {
			select {
			case <-ctx.Done():
				wg.Wait()
				return nil
			case sem <- struct{}{}:
			}
			wg.Add(1)
			go func(tag string) {
				defer wg.Done()
				defer func() { <-sem }()
				ms, err := c.ProbeDelay(ctx, coreTags[tag])
				if err == nil {
					results <- result{tag, ms}
				}
			}(tag)
		}
		wg.Wait()
		if ctx.Err() != nil {
			return nil
		}
		close(results)
		best, bestMs := "", int(^uint(0)>>1)
		for r := range results {
			if r.ms < bestMs {
				best, bestMs = r.tag, r.ms
			}
		}
		if best == "" {
			return bestNodeMsg{err: errors.New("all nodes failed the delay test"), epoch: epoch, selection: selection}
		}
		return bestNodeMsg{tag: best, ms: bestMs, epoch: epoch, selection: selection}
	}
}

// tempTestCmd runs latency probes through a throwaway no-tun core started
// just for the test: works with the main core stopped, never touches system
// routes, dies right after collecting the results.
func (a *App) tempTestCmd(tags []string, sweep uint64) tea.Cmd {
	wanted := make(map[string]bool, len(tags))
	for _, tag := range tags {
		wanted[tag] = true
	}
	var picked []*model.Node
	for _, n := range a.store.ProfileNodes() {
		if wanted[n.Tag] {
			picked = append(picked, n)
		}
	}
	nodes := deepCopyNodes(picked)
	epoch := a.trafficEpoch
	ctx, gate := a.testContext, a.tempTestSem
	sem := a.dSem
	binary := a.store.CoreBinary
	dataDir, _, err := store.DefaultDirs()
	if err != nil {
		return func() tea.Msg { return tempCoreMsg{err: err, sweep: sweep} }
	}
	// A full buffer lets the worker finish and clean up even when the UI
	// cancels the sweep and stops reading results.
	results := make(chan delayMsg, len(tags))
	return tea.Batch(func() tea.Msg {
		defer close(results)
		select {
		case <-ctx.Done():
			return nil
		case gate <- struct{}{}:
		}
		defer func() { <-gate }()
		if ctx.Err() != nil {
			return nil
		}
		testDir := filepath.Join(dataDir, "core-test")
		tm, err := process.NewTestManager(binary, testDir)
		if err != nil {
			return tempCoreMsg{err: err, sweep: sweep}
		}
		if err := tm.Start(process.StartOptions{Nodes: nodes}); err != nil {
			return tempCoreMsg{err: err, sweep: sweep}
		}
		defer func() { _ = tm.Stop() }()
		cc := clash.New(tm.Controller(), tm.Secret())
		if !waitForClashContext(ctx, cc, 5*time.Second, tm.Done()) {
			return tempCoreMsg{err: errors.New("temporary core: clash api not responding"), sweep: sweep}
		}
		probeTempCore(ctx, cc, tags, sweep, epoch, results, sem)
		return nil
	}, nextDelayResult(results))
}

func nextDelayResult(results <-chan delayMsg) tea.Cmd {
	return func() tea.Msg {
		m, ok := <-results
		if !ok {
			return nil
		}
		m.next = nextDelayResult(results)
		return m
	}
}

func probeTempCore(ctx context.Context, cc *clash.Client, tags []string, sweep, epoch uint64, results chan<- delayMsg, sem chan struct{}) {
	var wg sync.WaitGroup
	defer wg.Wait()
	for _, tag := range tags {
		select {
		case <-ctx.Done():
			return
		case sem <- struct{}{}:
		}
		wg.Add(1)
		go func(tag string) {
			defer wg.Done()
			defer func() { <-sem }()
			ms, err := cc.ProbeDelay(ctx, tag)
			results <- delayMsg{tag: tag, ms: ms, err: err, sweep: sweep, epoch: epoch}
		}(tag)
	}
}

// serviceProxy returns the always-direct subscription channel of a running
// core, or "" when the core is stopped (plain direct fetch is fine then).
func (a *App) serviceProxy() string {
	if !a.mgr.Running() {
		return ""
	}
	if p := a.mgr.ServicePort(); p > 0 {
		return "http://127.0.0.1:" + strconv.Itoa(p)
	}
	return ""
}

// startOptions assembles the core start request from the store state.
// With an active subscription picked only its nodes (plus manual ones)
// feed the tunnel: a subscription works as a separate profile.
func (a *App) startOptions() process.StartOptions {
	var activeTag string
	if n := a.store.Node(a.store.ActiveNodeID); n != nil && a.store.InProfile(n) {
		activeTag = n.Tag
	}
	nodes := a.tunnelNodes()
	return process.StartOptions{
		Nodes:           nodes,
		ActiveTag:       activeTag,
		Tun:             a.store.TunMode,
		TunStack:        "system",
		TunAutoRedirect: a.store.TunMode,
		TunSystemSetup:  a.store.TunMode,
		TunStrictRoute:  new(bool),
		Auto:            a.store.AutoMode,
		RoutingProfile:  a.store.RoutingProfile,
	}
}

func (a *App) tunnelNodes() []*model.Node {
	return deepCopyNodes(a.store.ProfileNodes())
}

func (a *App) tunnelNodeTags() []string {
	nodes := a.store.ProfileNodes()
	tags := make([]string, 0, len(nodes))
	for _, n := range nodes {
		tags = append(tags, n.Tag)
	}
	return tags
}

// lastCoreErr extracts the last FATAL/ERROR line from the core logs, if any.
func lastCoreErr(mgr *process.Manager) string {
	logs := mgr.Logs()
	for i := len(logs) - 1; i >= 0; i-- {
		l := logs[i]
		if strings.Contains(l, "FATAL") || strings.Contains(l, "ERROR") {
			// cut ansi/log prefixes: keep the tail after "FATAL]"
			if j := strings.LastIndex(l, "] "); j >= 0 {
				l = l[j+2:]
			}
			return ": " + strings.TrimSpace(l)
		}
	}
	return ", see the logs tab (3)"
}

// coreDiedOnPerm reports whether the core died because of missing capabilities.
func coreDiedOnPerm(mgr *process.Manager) bool {
	for _, l := range mgr.Logs() {
		if strings.Contains(l, "operation not permitted") {
			return true
		}
	}
	return false
}

func (a *App) stopCoreCmd() tea.Cmd {
	mgr, tx, live := a.mgr, &a.coreTxMu, &a.coreLive
	seq := a.nextCoreOperation()
	a.starting = false
	return func() tea.Msg {
		tx.Lock()
		defer tx.Unlock()
		if live.Load() != seq {
			return coreStateMsg{seq: seq}
		}
		err := mgr.Stop()
		return coreStateMsg{err: err, seq: seq}
	}
}

func trafficTickCmd(app *App) tea.Cmd {
	c := app.client // snapshot: Update may swap/reset it while we tick
	if c == nil {
		return nil
	}
	epoch := app.trafficEpoch
	sequence := &app.selectSeq
	return tea.Tick(refreshInterval, func(time.Time) tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		t, err := c.TrafficContext(ctx)
		msg := trafficTickMsg{traffic: t, err: err, at: time.Now(), epoch: epoch}
		msg.selection = sequence.Load()
		if p, perr := c.ProxiesContext(ctx); perr == nil {
			msg.autoNow = p[process.AutoTag].Now
			msg.selectorNow = p[process.SelectorTag].Now
		}
		return msg
	})
}

func delayCmd(app *App, tag string, sweep uint64) tea.Cmd {
	c, sem, epoch := app.client, app.dSem, app.trafficEpoch // snapshots: see trafficTickCmd
	parent := app.testContext
	coreTag := app.coreTag(tag)
	return func() tea.Msg {
		if c == nil {
			return delayMsg{tag: tag, err: errCoreNotRunning, sweep: sweep, epoch: epoch}
		}
		select {
		case <-parent.Done():
			return nil
		case sem <- struct{}{}:
		}
		defer func() { <-sem }()
		ms, err := c.ProbeDelay(parent, coreTag)
		return delayMsg{tag: tag, ms: ms, err: err, sweep: sweep, epoch: epoch}
	}
}

// subFetchCmd fetches a subscription (or the raw url) in the background.
// Store mutations happen in Update on subFetchedMsg. The device id snapshot
// is taken here (Update thread), never in the goroutine.
func (a *App) subFetchCmd(raw string, add bool, subID, reason string) tea.Cmd {
	return a.subFetchCmdOpt(raw, add, subID, reason, false)
}

func (a *App) subFetchCmdOpt(raw string, add bool, subID, reason string, auto bool) tea.Cmd {
	_, target := parseSubInput(raw)
	deviceID := a.store.PendingDeviceID(target)
	if add && a.store.SubByURL(target) != nil {
		a.status, a.statusErr = "subscription already exists — press u to update", true
		return nil
	}
	if !add {
		if sub := a.store.Sub(subID); sub != nil {
			deviceID = sub.DeviceID
		}
	}
	return a.subFetchCmdWithID(raw, add, subID, reason, auto, deviceID, false)
}

func (a *App) cancelFetch(scope string) {
	if cancel := a.fetchCancel[scope]; cancel != nil {
		cancel()
	}
	delete(a.fetchCancel, scope)
	delete(a.fetchOps, scope)
}

func (a *App) subFetchCmdWithID(raw string, add bool, subID, reason string, auto bool, deviceID string, retried bool) tea.Cmd {
	name, subURL := parseSubInput(raw)
	if subURL == "" {
		return func() tea.Msg {
			return opDoneMsg{text: "invalid url", err: errors.New("expected a subscription url")}
		}
	}
	scope := "add:" + subURL
	if !add {
		scope = subID
	}
	a.cancelFetch(scope)
	a.fetchSeq++
	op := a.fetchSeq
	ctx, cancel := context.WithCancel(context.Background())
	a.fetchOps[scope], a.fetchCancel[scope] = op, cancel
	proxyURL, gate, binary := a.serviceProxy(), a.fetchGate, a.store.CoreBinary
	return func() tea.Msg {
		defer cancel()
		select {
		case <-ctx.Done():
			return nil
		case gate <- struct{}{}:
		}
		defer func() { <-gate }()
		res, err := sub.FetchSubContext(ctx, subURL, 15*time.Second, proxyURL, deviceID)
		if err == nil && res != nil && len(res.Nodes) > 0 {
			err = process.CheckNodes(ctx, binary, res.Nodes)
		}
		msg := subFetchedMsg{add: add, subID: subID, reason: reason, name: name, url: subURL,
			auto: auto, op: op, scope: scope, deviceID: deviceID, hwidRetried: retried}
		if res != nil {
			msg.nodes, msg.info, msg.fname = res.Nodes, res.Info, res.Filename
			msg.skipped = res.Skipped
		}
		msg.err = err
		if errors.Is(err, sub.ErrDeviceIDRequired) {
			msg.hwid = true
			return msg
		}
		if err == nil && len(msg.nodes) == 0 {
			// an update that yields nothing must not wipe the current nodes
			msg.err = errors.New("subscription returned 0 nodes — keeping the current set")
		}
		return msg
	}
}

// linkParseCmd parses a pasted share link in the background.
func (a *App) linkParseCmd(raw string) tea.Cmd {
	_, target := parseSubInput(raw)
	if isHTTPURL(target) {
		return a.subFetchCmd(raw, true, "", "")
	}
	binary := a.store.CoreBinary
	return func() tea.Msg {
		node, err := sub.ParseLink(raw)
		if err == nil {
			err = process.CheckNodes(context.Background(), binary, []*model.Node{node})
		}
		if err != nil {
			return opDoneMsg{text: "invalid link", err: err}
		}
		return linkParsedMsg{node: node}
	}
}

// updateSubCmd refetches the selected subscription in the background.
func (a *App) updateSubCmd() tea.Cmd {
	if a.subIdx >= len(a.store.Subs) {
		return nil
	}
	s := a.store.Subs[a.subIdx]
	a.status, a.statusErr = "updating "+s.Name+"…", false
	return a.subFetchCmd(s.URL, false, s.ID, "updated "+s.Name)
}

func (a *App) coreTag(tag string) string {
	if original, ok := a.aliases[tag]; ok {
		return original
	}
	return tag
}

func (a *App) displayTag(tag string) string {
	for name, original := range a.aliases {
		if original == tag {
			return name
		}
	}
	return tag
}

func (a *App) selectNodeCmd(node *model.Node) tea.Cmd {
	return a.selectCmd(node, -1)
}

func (a *App) selectBestNodeCmd(node *model.Node, ms int) tea.Cmd {
	return a.selectCmd(node, ms)
}

func (a *App) selectCmd(node *model.Node, bestMS int) tea.Cmd {
	a.cancelBootstrap()
	c, epoch, id, tag := a.client, a.trafficEpoch, node.ID, node.Tag
	coreTag := a.coreTag(tag)
	selection, mu := &a.selectSeq, &a.selectorMu
	seq := selection.Add(1)
	return func() tea.Msg {
		if c == nil {
			return nodeSelectedMsg{epoch: epoch, selection: seq, bestMS: bestMS, err: errCoreNotRunning}
		}
		mu.Lock()
		defer mu.Unlock()
		if selection.Load() != seq {
			return nodeSelectedMsg{epoch: epoch, selection: seq, bestMS: bestMS}
		}
		if err := c.Select(process.SelectorTag, coreTag); err != nil {
			return nodeSelectedMsg{epoch: epoch, selection: seq, bestMS: bestMS, err: err}
		}
		return nodeSelectedMsg{nodeID: id, tag: tag, epoch: epoch, selection: seq, bestMS: bestMS}
	}
}

// restartCoreCmd rebuilds the running core with the current store state
// (nodes, tun, profile, port). Drain-and-restart happens inside tryStartCore,
// which is goroutine-safe (Manager is locked); the result arrives as a
// coreStateMsg, so the model still mutates only in Update.
func (a *App) restartCoreCmd() tea.Cmd {
	if !a.starting && !a.mgr.Running() {
		return nil
	}
	// nothing left to route through? stop cleanly instead of feeding the
	// core an empty node set (it refuses to start at all)
	if a.tunnelNodeCount() == 0 {
		a.status, a.statusErr = "no nodes left in profile — stopping core", true
		return a.stopCoreCmd()
	}
	return a.startCoreCmd()
}

// tunnelNodeCount counts nodes the running profile would use.
func (a *App) tunnelNodeCount() int { return len(a.store.ProfileNodes()) }

func (a *App) resetClient() {
	a.cancelBootstrap()
	a.cancelTestSweep()
	a.selectorStale = false
	a.logPaused = false
	a.trafficEpoch++
	a.selectSeq.Add(1)
	a.tunIngress = ""
	a.autoNow, a.selectorNow = "", ""
	a.rateUp, a.rateDown = 0, 0
	a.traffic = clash.Traffic{}
	a.trafficAt = time.Now()
	if a.mgr.Running() {
		a.client = clash.New(a.mgr.Controller(), a.mgr.Secret())
	} else {
		a.client = nil
	}
}

func (a *App) testInFlight() bool {
	return len(a.testing) > 0 || a.tempActive
}

// beginTestSweep resets all result bookkeeping together. The sequence number
// travels with every asynchronous result so an old sweep cannot complete or
// overwrite a newer one.
func (a *App) beginTestSweep(tags []string) uint64 {
	a.cancelTestSweep()
	a.testTotal = len(tags)
	a.testContext, a.testCancel = context.WithCancel(context.Background())
	a.testResults = make(map[string]int, len(tags))
	a.testing = make(map[string]bool, len(tags))
	for _, tag := range tags {
		a.testing[tag] = true
	}
	a.statusErr = false
	return a.testSeq
}

func (a *App) cancelTestSweep() {
	a.testSeq++
	a.testTotal, a.testDone, a.testOk, a.testErr = 0, 0, 0, ""
	a.clearTestSweep()
}

func (a *App) clearTestSweep() {
	if a.testCancel != nil {
		a.testCancel()
	}
	a.testContext, a.testCancel = nil, nil
	a.testQueue = nil
	a.testing, a.testResults = nil, nil
	a.tempActive = false
}

// ---------------------------------------------------------------------------
// Update
// ---------------------------------------------------------------------------

func (a *App) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	defer a.clampCursors()
	switch m := msg.(type) {
	case tea.WindowSizeMsg:
		a.width, a.height = m.Width, m.Height
		return a, nil

	case trafficTickMsg:
		if m.epoch != a.trafficEpoch {
			return a, nil // old tick must not update or spawn a second timer chain
		}
		if m.selection == a.selectSeq.Load() {
			a.selectorStale = m.selectorNow == ""
			a.autoNow, a.selectorNow = a.displayTag(m.autoNow), a.displayTag(m.selectorNow)
		}
		// the core may die outside of our control (crash, kill, port conflict);
		// the tick is a cheap watchdog
		if a.running && !a.starting && !a.mgr.Running() {
			a.running = false
			a.starting = false
			a.startedAt = time.Time{}
			a.resetClient()
			a.status, a.statusErr = "core died — see the logs tab (3)", true
		}
		if a.client != nil && m.err == nil {
			// /connections totals include closed connections. Use them directly,
			// and divide deltas by actual elapsed time (API calls can be slow).
			a.rateDown = trafficRate(m.traffic.DownloadTotal, a.traffic.DownloadTotal, m.at.Sub(a.trafficAt))
			a.rateUp = trafficRate(m.traffic.UploadTotal, a.traffic.UploadTotal, m.at.Sub(a.trafficAt))
			a.traffic, a.trafficAt = m.traffic, m.at
		} else if m.err != nil {
			a.rateDown, a.rateUp = 0, 0
		}
		return a, trafficTickCmd(a)

	case delayMsg:
		if m.epoch != a.trafficEpoch || m.sweep != a.testSeq || !a.testInFlight() || !a.testing[m.tag] {
			return a, nil
		}
		if _, received := a.testResults[m.tag]; received {
			return a, nil
		}
		if m.err != nil {
			a.testResults[m.tag] = -1
			if a.testErr == "" {
				a.testErr = m.err.Error() // first failure carries the cause
			}
		} else {
			a.testResults[m.tag] = m.ms
			a.testOk++
		}
		a.testDone++
		if a.testDone >= a.testTotal {
			for tag, ms := range a.testResults {
				a.latency[tag] = ms
			}
			a.clearTestSweep()
			if a.testTotal == 1 {
				if m.err != nil {
					a.status, a.statusErr = m.tag+": "+errShort(m.err), true
				} else {
					a.status, a.statusErr = fmt.Sprintf("%s: %d ms", m.tag, m.ms), false
				}
			} else if a.testOk == 0 && a.testErr != "" {
				// everything failed: the first error tells why
				a.status, a.statusErr = "all "+fmt.Sprint(a.testTotal)+" nodes failed: "+errShort(errors.New(a.testErr)), true
			} else {
				a.status, a.statusErr = fmt.Sprintf("tested %d: %d passed, %d failed", a.testTotal, a.testOk, a.testTotal-a.testOk), false
			}
			return a, nil
		}
		if len(a.testQueue) > 0 {
			tag := a.testQueue[0]
			a.testQueue = a.testQueue[1:]
			return a, delayCmd(a, tag, m.sweep)
		}
		return a, m.next

	case needSudoPromptMsg:
		if m.seq != a.coreSeq {
			return a, nil
		}
		if a.inputActive {
			a.pendingSudo = &m
			return a, nil
		}
		a.helpActive = false
		a.manualCaps = false
		a.endSudoSession()
		a.starting = false
		a.running = a.mgr.Running()
		a.resetClient()
		if !a.running {
			a.startedAt = time.Time{}
		}
		if a.sudoAttempts >= 3 {
			a.status, a.statusErr = "run manually: sudo setcap 'cap_net_admin,cap_net_raw=ep' "+m.binary, true
			return a, nil
		}
		a.sudoAttempts++
		bin := m.binary
		if bin == "" {
			if b, err := process.ResolveBinaryPath(a.store.CoreBinary); err == nil {
				bin = b
			} else {
				a.status, a.statusErr = "core binary unavailable", true
				return a, nil
			}
		}
		a.sudoBin = bin
		a.beginPasswordInput("sudo password: ", func(pw string) tea.Cmd {
			return a.sudoSetcapCmd(pw, bin, m.seq)
		})
		return a, nil

	case tunIngressMsg:
		if m.epoch != a.trafficEpoch || !a.running {
			return a, nil
		}
		if m.err != nil {
			a.tunIngress = "warning"
			a.mgr.LogDiagnostic(m.err.Error())
			a.status, a.statusErr = m.err.Error(), true
		} else {
			a.tunIngress = "verified"
			a.mgr.LogDiagnostic("TUN ingress verified: probe reached this core (node speed not tested)")
		}
		return a, nil

	case coreStateMsg:
		if m.seq != a.coreSeq {
			return a, nil
		}
		a.starting = false
		a.running = a.mgr.Running()
		a.resetClient()
		if a.running {
			a.startedAt = time.Unix(a.mgr.StartedAt(), 0)
		} else {
			a.startedAt = time.Time{}
		}
		if undo := a.rollbackImport; undo != nil && a.rollbackSeq == m.seq {
			a.rollbackImport = nil
			if !a.running && (m.running || m.err != nil) {
				current := a.store.Checkpoint()
				undo()
				if !a.saveEdit(current) {
					return a, nil
				}
				a.latency = make(map[string]int)
				a.status, a.statusErr = "import failed to start — restored previous nodes", true
				if a.tunnelNodeCount() > 0 {
					cmd := a.startCoreCmd()
					a.statusErr = true
					return a, cmd
				}
				return a, nil
			}
		}
		if m.err != nil {
			a.status, a.statusErr = "core: "+m.err.Error(), true
			if a.running {
				return a, trafficTickCmd(a)
			}
			return a, nil
		}
		if m.running {
			if !a.running {
				a.status, a.statusErr = "core exited during startup — see the logs tab (3)", true
				return a, nil
			}
			a.sudoAttempts = 0
			a.status, a.statusErr = "core started", false
			if m.text != "" {
				a.status, a.statusErr = m.text, true
			}
			cmds := []tea.Cmd{trafficTickCmd(a)}
			if a.store.TunMode {
				a.tunIngress = "checking"
				cmds = append(cmds, tunIngressCmd(a.client, a.trafficEpoch))
			}
			// no node selected and no auto mode: the selector would fall
			// back to the first (often dead) node — under tun that kills
			// the whole system connectivity; bootstrap to the fastest node
			if a.store.ActiveNodeID == "" && !a.store.AutoMode {
				a.status, a.statusErr = "core started — picking the fastest node…", false
				cmds = append(cmds, a.pickBestNodeCmd())
			}
			return a, tea.Batch(cmds...)
		}
		a.status, a.statusErr = "core stopped", false
		return a, nil

	case bestNodeMsg:
		if m.epoch != a.trafficEpoch || m.selection != a.selectSeq.Load() {
			return a, nil
		}
		if m.err != nil {
			a.status, a.statusErr = "node bootstrap failed: "+m.err.Error(), true
			if a.store.TunMode {
				a.status += " — press m to turn tun off"
			}
			return a, nil
		}
		if a.store.ActiveNodeID != "" {
			return a, nil
		}
		for _, n := range a.store.Nodes {
			if n.Tag == m.tag {
				return a, a.selectBestNodeCmd(n, m.ms)
			}
		}
		return a, nil

	case refreshTimerMsg:
		return a, tea.Batch(nextRefresh(), a.autoUpdateSubsCmd())
	case autoSubsTickMsg:
		var cmds []tea.Cmd
		for _, s := range a.store.Subs {
			if s.URL == "" || a.fetchOps[s.ID] != 0 {
				continue
			}
			if time.Since(time.Unix(s.LastUpdateUnix, 0)) >= subUpdateInterval {
				cmds = append(cmds, a.subFetchCmdOpt(s.URL, false, s.ID, "updated "+s.Name, true))
			}
		}
		return a, tea.Batch(cmds...)

	case subFetchedMsg:
		if m.op != 0 && a.fetchOps[m.scope] != m.op {
			return a, nil
		}
		if m.op != 0 {
			a.cancelFetch(m.scope)
		}
		if !m.add {
			target := a.store.Sub(m.subID)
			if target == nil || (m.url != "" && target.URL != m.url) {
				return a, nil
			}
		} else if a.store.SubByURL(m.url) != nil {
			return a, nil
		}
		if m.hwid && !m.hwidRetried && m.deviceID == "" {
			raw := m.url
			if !m.add {
				if s := a.store.Sub(m.subID); s != nil {
					raw = s.URL
				}
			}
			if raw == "" {
				a.status, a.statusErr = "subscription: device id required, retry failed", true
				return a, nil
			}
			deviceID, err := a.store.BindDeviceID(raw, m.subID)
			if err != nil {
				a.status, a.statusErr = "could not save device id — request cancelled", true
				return a, nil
			}
			a.rollbackImport = nil
			if m.name != "" {
				raw = m.name + " " + raw
			}
			a.status, a.statusErr = "device id required — retrying…", false
			return a, a.subFetchCmdWithID(raw, m.add, m.subID, m.reason, m.auto, deviceID, true)
		}
		if m.err != nil {
			pre := m.reason
			if pre != "" {
				pre += ": "
			}
			a.status, a.statusErr = pre+errShort(m.err), true
			return a, nil
		}
		if len(m.nodes) == 0 {
			a.status, a.statusErr = "subscription returned no nodes", true
			return a, nil
		}
		return a, a.applySubscription(m)

	case linkParsedMsg:
		if m.err != nil {
			a.status, a.statusErr = "add node: "+errShort(m.err), true
			return a, nil
		}
		node := m.node
		undo := a.store.Checkpoint()
		a.store.AddManualNode(node)
		if !a.saveEdit(undo) {
			return a, nil
		}
		a.cancelTestSweep()
		a.status, a.statusErr = fmt.Sprintf("node %q added", node.Tag), false
		return a, a.restartAfterImport(undo)

	case tempCoreMsg:
		if m.sweep != a.testSeq || !a.tempActive {
			return a, nil
		}
		a.cancelTestSweep()
		a.status, a.statusErr = "test core: "+errShort(m.err), true
		return a, nil

	case capsGrantedMsg:
		if m.seq != a.coreSeq {
			return a, nil
		}
		if a.manualCaps {
			a.manualCaps = false
			a.sudoAttempts = 0
			a.status, a.statusErr = "core capabilities updated", false
			return a, nil
		}
		a.status, a.statusErr = "TUN authorization granted — starting core…", false
		return a, tea.Batch(a.startCoreCmd(), a.beginSudoSession())

	case sudoRefreshedMsg:
		if m.ctx != a.sudoContext {
			return a, nil
		}
		if !m.ok {
			a.endSudoSession()
			return a, nil
		}
		return a, refreshSudoCmd(m.ctx, sudoRefreshInterval)

	case nodeSelectedMsg:
		if m.epoch != a.trafficEpoch || m.selection != a.selectSeq.Load() {
			return a, nil
		}
		if m.err != nil {
			a.status, a.statusErr = "select failed: "+m.err.Error(), true
			return a, nil
		}
		if m.bestMS >= 0 && a.store.ActiveNodeID != "" {
			return a, nil
		}
		n := a.store.Node(m.nodeID)
		if n == nil || n.Tag != m.tag {
			return a, nil
		}
		undo := a.store.Checkpoint()
		a.store.ActiveNodeID = m.nodeID
		a.selectorStale = false
		a.selectorNow = m.tag
		a.selectSeq.Add(1) // discard polls issued before this switch was acknowledged
		if !a.saveEdit(undo) {
			return a, nil
		}
		if m.bestMS >= 0 {
			a.status, a.statusErr = fmt.Sprintf("auto-picked the fastest node: %s (%dms)", m.tag, m.bestMS), false
		} else {
			a.status, a.statusErr = "selected: "+m.tag, false
		}
		return a, nil

	case opDoneMsg:
		if m.seq != 0 && m.seq != a.coreSeq {
			return a, nil
		}
		if m.sudo && m.seq != 0 && m.err != nil && process.IsAuthError(m.err) {
			if a.inputActive {
				a.status, a.statusErr = "authorization failed — retry after finishing input", true
				return a, nil
			}
			a.helpActive = false
			if a.sudoAttempts < 3 {
				a.sudoAttempts++
				a.status, a.statusErr = "wrong password, try again", true
				a.beginPasswordInput("sudo password: ", func(pw string) tea.Cmd {
					return a.sudoSetcapCmd(pw, a.sudoBin, m.seq)
				})
				return a, nil
			}
			a.status, a.statusErr = "run manually: sudo setcap 'cap_net_admin,cap_net_raw=ep' "+a.sudoBin, true
			return a, nil
		}
		if m.err != nil {
			txt := m.text
			if txt == m.err.Error() {
				txt = ""
			}
			if txt != "" {
				txt += ": "
			}
			a.status, a.statusErr = txt+m.err.Error(), true
		} else if m.text != "" {
			a.status, a.statusErr = m.text, false
		}
		return a, nil

	case tea.KeyMsg:
		return a.handleKey(m)
	}
	return a, nil
}

func (a *App) handleKey(k tea.KeyMsg) (tea.Model, tea.Cmd) {
	defer a.clampCursors()
	if a.inputActive {
		switch k.Type {
		case tea.KeyEnter:
			raw := a.inputBuf
			a.inputActive = false
			a.inputBuf = "" // drop the secret from memory asap
			a.inputMasked = false
			a.statusErr = false
			cmd := a.inputSubmit(raw)
			a.inputSubmit = nil
			return a, a.resumePrompt(cmd)
		case tea.KeyEsc, tea.KeyCtrlC:
			masked := a.inputMasked
			a.inputActive = false
			a.inputBuf = ""
			a.inputMasked = false
			a.inputSubmit = nil
			if masked {
				a.nextCoreOperation()
				a.starting = false
			}
			a.status, a.statusErr = "cancelled", false
			return a, a.resumePrompt(nil)
		case tea.KeyBackspace:
			if len(a.inputBuf) > 0 {
				rs := []rune(a.inputBuf)
				a.inputBuf = string(rs[:len(rs)-1])
			}
			return a, nil

		default:
			if k.Type == tea.KeyRunes || k.Type == tea.KeySpace {
				a.inputBuf += string(k.Runes)
			}
			return a, nil
		}
	}
	if a.helpActive {
		switch normKey(k) {
		case "j", "down":
			a.helpOffset = min(a.maxHelpOffset(), a.helpOffset+1)
			return a, nil
		case "k", "up":
			a.helpOffset = max(0, a.helpOffset-1)
			return a, nil
		case "g":
			a.helpOffset = 0
			return a, nil
		case "G":
			a.helpOffset = a.maxHelpOffset()
			return a, nil
		case "esc", "?":
			a.helpActive = false
			return a, nil
		case "q", "ctrl+c":
			// Keep the global quit binding available from the help screen.
		default:
			return a, nil
		}
	}

	switch normKey(k) {
	case "?":
		a.helpOffset = 0
		a.helpActive = true
		return a, nil
	case "q", "ctrl+c":
		a.cancelOperations()
		return a, tea.Quit
	case "1":
		a.view = ViewNodes
		return a, nil
	case "2":
		a.view = ViewSubs
		return a, nil
	case "3":
		a.view = ViewLogs
		return a, nil
	case "4":
		a.view = ViewSettings
		return a, nil
	case "tab":
		a.view = (a.view + 1) % 4
		return a, nil
	case "left":
		a.view = (a.view + 3) % 4
		return a, nil
	case "right":
		a.view = (a.view + 1) % 4
		return a, nil
	case "m":
		return a, a.toggleTun()
	case "y":
		return a, a.toggleAuto()
	case "p":
		return a, a.cycleProfile()
	case "s":
		if a.starting {
			a.status, a.statusErr = "core is already starting — wait a moment", true
			return a, nil
		}
		if a.mgr.Running() {
			if time.Since(a.startedAt) < 3*time.Second {
				// right after a start people mash s to "make sure" —
				// that must not instantly undo the start they waited for
				a.status, a.statusErr = "core just started — press s again to stop", true
				return a, nil
			}
			return a, a.stopCoreCmd()
		}
		if a.tunnelNodeCount() == 0 {
			a.status, a.statusErr = "no nodes in profile: add a subscription first", true
			return a, nil
		}
		a.status = "starting core…"
		return a, a.startCoreCmd()
	}

	switch a.view {
	case ViewNodes:
		switch normKey(k) {
		case "g":
			a.nodeIdx = 0
		case "G":
			a.nodeIdx = max(0, len(a.store.Nodes)-1)
		case "up", "k":
			if a.nodeIdx > 0 {
				a.nodeIdx--
			}
		case "down", "j":
			if a.nodeIdx < len(a.store.Nodes)-1 {
				a.nodeIdx++
			}
		case "enter":
			// Enter = connect: selects the node and, when the core is
			// stopped, starts it right away with that node
			if len(a.store.Nodes) == 0 {
				return a, nil
			}
			n := a.store.Nodes[a.nodeIdx]
			if a.starting {
				a.status, a.statusErr = "core is already starting", true
				return a, nil
			}
			if !a.store.InProfile(n) {
				a.status, a.statusErr = "node outside pinned profile — unpin in Subs first", true
				return a, nil
			}
			if a.mgr.Running() {
				return a, a.selectNodeCmd(n)
			}
			oldActive := a.store.ActiveNodeID
			a.store.ActiveNodeID = n.ID
			if !a.saveStore() {
				a.store.ActiveNodeID = oldActive
				return a, nil
			}
			a.status = "starting core on " + n.Tag + "…"
			return a, a.startCore(true)
		case "t":
			if len(a.store.Nodes) == 0 {
				return a, nil
			}
			if a.starting || a.testInFlight() {
				return a, nil
			}
			n := a.store.Nodes[a.nodeIdx]
			if !a.store.InProfile(n) {
				a.status, a.statusErr = "node outside pinned profile", true
				return a, nil
			}
			sweep := a.beginTestSweep([]string{n.Tag})
			if a.client == nil {
				// no core: probe through a throwaway no-tun instance
				a.tempActive = true
				a.status = "testing " + n.Tag + " (temporary core…)…"
				return a, a.tempTestCmd([]string{n.Tag}, sweep)
			}
			a.status = "testing " + n.Tag + "…"
			return a, delayCmd(a, n.Tag, sweep)
		case "a", "T":
			// "a" = test ALL without reaching for shift; "T" kept for
			// muscle memory of older releases
			if len(a.store.Nodes) == 0 {
				return a, nil
			}
			if a.starting || a.testInFlight() {
				return a, nil
			}
			tags := a.tunnelNodeTags()
			if len(tags) == 0 {
				a.status, a.statusErr = "no nodes in profile", true
				return a, nil
			}
			sweep := a.beginTestSweep(tags)
			if a.client == nil {
				// no core: probe through a throwaway no-tun instance
				a.tempActive = true
				a.status = "testing all nodes (temporary core…)…"
				return a, a.tempTestCmd(tags, sweep)
			}
			a.status = "testing all nodes…"
			var cmds []tea.Cmd
			count := min(len(tags), clash.MaxConcurrentProbes)
			a.testQueue = tags[count:]
			for _, tag := range tags[:count] {
				cmds = append(cmds, delayCmd(a, tag, sweep))
			}
			return a, tea.Batch(cmds...)
		case "n":
			a.beginInput("Add node", "share link or subscription url: ", a.linkParseCmd)
		case "d":
			if len(a.store.Nodes) == 0 {
				return a, nil
			}
			n := a.store.Nodes[a.nodeIdx]
			undo := a.store.Checkpoint()
			affects := a.store.InProfile(n)
			a.cancelFetch(n.SubID)
			a.store.RemoveNode(n.ID)
			if !a.saveEdit(undo) {
				return a, nil
			}
			if a.nodeIdx >= len(a.store.Nodes) && a.nodeIdx > 0 {
				a.nodeIdx--
			}
			a.pruneLatency()
			a.status, a.statusErr = "removed "+n.Tag, false
			if !affects {
				return a, nil
			}
			a.cancelTestSweep()
			return a, a.restartCoreCmd()
		}
	case ViewSubs:
		switch normKey(k) {
		case "up", "k":
			if a.subIdx > 0 {
				a.subIdx--
			}
		case "down", "j":
			if a.subIdx < len(a.store.Subs)-1 {
				a.subIdx++
			}
		case "enter":
			// a subscription is its own profile: pressing enter pins the
			// tunnel to this subscription's nodes; enter again unpins
			if len(a.store.Subs) == 0 {
				return a, nil
			}
			sub := a.store.Subs[a.subIdx]
			undo := a.store.Checkpoint()
			if a.store.ActiveSubID == sub.ID {
				a.store.ActiveSubID = ""
				a.status, a.statusErr = "profile: all subscriptions", false
			} else {
				a.store.ActiveSubID = sub.ID
				a.status, a.statusErr = "profile: "+sub.Name, false
				// the active node may not belong to the new profile
				if n := a.store.Node(a.store.ActiveNodeID); n != nil && n.SubID != "" && n.SubID != sub.ID {
					a.store.ActiveNodeID = ""
				}
			}
			if !a.saveEdit(undo) {
				return a, nil
			}
			a.cancelTestSweep()
			return a, a.restartCoreCmd()
		case "a":
			a.beginInput("Add subscription", "subscription url or share link: ", a.linkParseCmd)
		case "u":
			if len(a.store.Subs) == 0 {
				return a, nil
			}
			return a, a.updateSubCmd()
		case "c":
			// clear the profile: drop its nodes, keep the subscription
			// itself — press u later to re-import them from the url
			if len(a.store.Subs) == 0 {
				return a, nil
			}
			sub := a.store.Subs[a.subIdx]
			affects := a.subscriptionAffectsTunnel(sub.ID)
			a.cancelFetch(sub.ID)
			undo := a.store.Checkpoint()
			a.store.ClearSubscription(sub.ID)
			if !a.saveEdit(undo) {
				return a, nil
			}
			a.pruneLatency()
			a.status, a.statusErr = "cleared "+sub.Name+" — press u to re-import", false
			if !affects {
				return a, nil
			}
			a.cancelTestSweep()
			return a, a.restartCoreCmd()
		case "r":
			// rename the subscription (display name only)
			if len(a.store.Subs) == 0 {
				return a, nil
			}
			sub := a.store.Subs[a.subIdx]
			a.beginInput("Rename subscription", "new name ["+sub.Name+"]: ", func(newName string) tea.Cmd {
				sub := a.store.Sub(sub.ID)
				if sub == nil {
					return nil
				}
				newName = strings.TrimSpace(newName)
				if newName == "" || newName == sub.Name {
					return func() tea.Msg { return opDoneMsg{text: sub.Name + " unchanged"} }
				}
				undo := a.store.Checkpoint()
				a.store.RenameSubscription(sub.ID, newName)
				if !a.saveEdit(undo) {
					return nil
				}
				return func() tea.Msg { return opDoneMsg{text: "renamed to " + newName} }
			})
		case "d":
			if len(a.store.Subs) == 0 {
				return a, nil
			}
			s := a.store.Subs[a.subIdx]
			affects := a.subscriptionAffectsTunnel(s.ID)
			a.cancelFetch(s.ID)
			undo := a.store.Checkpoint()
			a.store.RemoveSubscription(s.ID)
			if !a.saveEdit(undo) {
				return a, nil
			}
			a.pruneLatency()
			a.status, a.statusErr = "removed sub "+s.Name, false
			if !affects {
				return a, nil
			}
			a.cancelTestSweep()
			return a, a.restartCoreCmd()
		}
	case ViewSettings:
		switch normKey(k) {
		case "up", "k":
			if a.setIdx > 0 {
				a.setIdx--
			}
		case "down", "j":
			if a.setIdx < settingsRows-1 {
				a.setIdx++
			}
		case "enter", " ":
			return a, a.applySetting(a.setIdx)
		case "x":
			// re-run the one-time tun caps grant for the core binary
			// (needed after a sing-box upgrade or path change)
			bin, err := process.ResolveBinaryPath(a.store.CoreBinary)
			if err != nil {
				a.status, a.statusErr = err.Error(), true
				return a, nil
			}
			if a.starting {
				a.status, a.statusErr = "wait for core startup", true
				return a, nil
			}
			seq := a.nextCoreOperation()
			a.manualCaps, a.sudoBin, a.sudoAttempts = true, bin, 1
			a.beginPasswordInput("sudo password: ", func(pw string) tea.Cmd {
				return a.sudoSetcapCmd(pw, bin, seq)
			})
		case "esc":
			a.view = ViewNodes
		}
	case ViewLogs:
		lines, base := a.mgr.LogWindow()
		maxOff := maxInt(0, len(lines)-logRows(a.bodyHeight()))
		offset := a.logStart(maxOff, base)
		a.logBase, a.logOffset = base, offset
		switch normKey(k) {
		case "up", "k":
			if offset > 0 {
				a.logOffset, a.logPaused = offset-1, true
			}
		case "down", "j":
			a.logOffset = minInt(offset+1, maxOff)
			a.logPaused = a.logOffset < maxOff
		case "g":
			a.logOffset, a.logPaused = 0, maxOff > 0
		case "G":
			a.logOffset, a.logPaused = 0, false
		}
	}
	return a, nil
}

func (a *App) resumePrompt(cmd tea.Cmd) tea.Cmd {
	if a.pendingSudo == nil {
		return cmd
	}
	prompt := *a.pendingSudo
	a.pendingSudo = nil
	return tea.Batch(cmd, func() tea.Msg { return prompt })
}

func (a *App) cancelOperations() {
	a.endSudoSession()
	a.cancelTestSweep()
	a.nextCoreOperation()
	for scope := range a.fetchCancel {
		a.cancelFetch(scope)
	}
}

// Shutdown runs after the event loop, including on signals. Workers queued
// behind these locks check their cancelled context before starting a child.
func (a *App) Shutdown() error {
	a.cancelOperations()
	a.coreTxMu.Lock()
	defer a.coreTxMu.Unlock()
	err := a.mgr.Stop()
	a.tempTestSem <- struct{}{}
	<-a.tempTestSem
	return err
}

func (a *App) beginInput(title, prompt string, submit func(string) tea.Cmd) {
	a.inputMasked = false
	a.inputActive = true
	a.inputTitle = title
	a.inputPrompt = prompt
	a.inputBuf = ""
	a.inputSubmit = submit
}

func (a *App) saveEdit(undo func()) bool {
	if !a.saveStore() {
		undo()
		return false
	}
	return true
}

func (a *App) saveStore() bool {
	if err := a.store.Save(); err != nil {
		a.status, a.statusErr = "save failed: "+err.Error(), true
		return false
	}
	// Never undo a later, independently saved edit on a failed restart.
	a.rollbackImport = nil
	return true
}

// beginPasswordInput starts a hidden input used for sudo credentials.
func (a *App) beginPasswordInput(prompt string, submit func(string) tea.Cmd) {
	a.beginInput("TUN authorization", prompt, submit)
	a.inputMasked = true
}

// Keep the OS's timestamp alive only for this authorized TUN session. An
// expired or revoked timestamp must be reacquired through the masked prompt
// on demand, not from a background worker.
func (a *App) beginSudoSession() tea.Cmd {
	if !a.store.TunMode || a.sudoCancel != nil {
		return nil
	}
	a.sudoContext, a.sudoCancel = context.WithCancel(context.Background())
	return refreshSudoCmd(a.sudoContext, sudoRefreshInterval)
}

func (a *App) endSudoSession() {
	if a.sudoCancel != nil {
		a.sudoCancel()
		a.sudoContext, a.sudoCancel = nil, nil
	}
}

func refreshSudoCmd(ctx context.Context, interval time.Duration) tea.Cmd {
	return func() tea.Msg {
		timer := time.NewTimer(interval)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return nil
		case <-timer.C:
			return sudoRefreshedMsg{ctx: ctx, ok: process.RefreshSudoAuthorization(ctx)}
		}
	}
}

// sudoSetcapCmd grants caps via sudo using the entered password and
// restarts the core on success. The password lives only in memory:
// cleared on submit, zeroized in RunSetCapsSudo, never stored anywhere.
func (a *App) sudoSetcapCmd(pw, bin string, seq uint64) tea.Cmd {
	return func() tea.Msg {
		err := process.RunSetCapsSudo(bin, []byte(pw))
		if err != nil {
			msg := err.Error()
			if strings.Contains(msg, "incorrect password") || strings.Contains(msg, "no password was provided") {
				return opDoneMsg{text: "wrong sudo password", err: err, seq: seq, sudo: true}
			}
			return opDoneMsg{text: "setcap", err: err, seq: seq, sudo: true}
		}
		return capsGrantedMsg{seq: seq}
	}
}

// ---------------------------------------------------------------------------
// helpers
// ---------------------------------------------------------------------------

// isHTTPURL reports whether the input looks like an http(s) subscription url
// rather than a proxy share link.
func isHTTPURL(raw string) bool {
	low := strings.ToLower(strings.TrimSpace(raw))
	return strings.HasPrefix(low, "http://") || strings.HasPrefix(low, "https://")
}

func deepCopyNodes(src []*model.Node) []*model.Node {
	out := make([]*model.Node, len(src))
	for i, n := range src {
		if n == nil {
			continue
		}
		clone := *n
		clone.Outbound = append(n.Outbound[:0:0], n.Outbound...)
		out[i] = &clone
	}
	return out
}

func (a *App) clampCursors() {
	if a.nodeIdx < 0 || len(a.store.Nodes) == 0 {
		a.nodeIdx = 0
	} else if a.nodeIdx >= len(a.store.Nodes) {
		a.nodeIdx = len(a.store.Nodes) - 1
	}
	if a.subIdx < 0 || len(a.store.Subs) == 0 {
		a.subIdx = 0
	} else if a.subIdx >= len(a.store.Subs) {
		a.subIdx = len(a.store.Subs) - 1
	}
}

func (a *App) subscriptionAffectsTunnel(subID string) bool {
	return a.store.ActiveSubID == "" || a.store.ActiveSubID == subID || a.store.Sub(a.store.ActiveSubID) == nil
}

func skippedSuffix(skipped int) string {
	if skipped == 0 {
		return ""
	}
	return fmt.Sprintf("; %d unsupported skipped", skipped)
}

// nodesEqual compares two node lists by outbound identity (everything except
// the display tag): a refresh that renames nodes but keeps the same servers
// and credentials must not restart the tunnel.
func nodesEqual(a, b []*model.Node) bool {
	if len(a) != len(b) {
		return false
	}
	counts := make(map[string]int, len(a))
	for _, n := range a {
		counts[n.Identity()]++
	}
	for _, n := range b {
		k := n.Identity()
		counts[k]--
		if counts[k] < 0 {
			return false
		}
	}
	return true
}

// pruneLatency drops stale delay entries for nodes that no longer exist.
func (a *App) pruneLatency() {
	alive := make(map[string]bool, len(a.store.Nodes))
	for _, n := range a.store.Nodes {
		alive[n.Tag] = true
	}
	for tag := range a.latency {
		if !alive[tag] {
			delete(a.latency, tag)
		}
	}
}

func parseSubInput(raw string) (name, subURL string) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", ""
	}
	if !strings.Contains(raw, "://") && !strings.Contains(raw, "http") {
		return "", ""
	}
	// "name url" form
	parts := strings.SplitN(raw, " ", 2)
	if len(parts) == 2 && strings.Contains(parts[1], "://") {
		return strings.TrimSpace(parts[0]), strings.TrimSpace(parts[1])
	}
	return "", raw
}
