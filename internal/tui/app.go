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

	tunIngress string // empty, checking, verified, warning; independent of core liveness
	running    bool
	starting   bool // a Start is in flight; a second s must not kill it
	coreTxMu   sync.Mutex
	coreSeq    uint64
	coreLive   atomic.Uint64
	selectorMu sync.Mutex
	selectSeq  atomic.Uint64
	latency    map[string]int
	// sweep bookkeeping for the latency summary status
	dSem         chan struct{} // caps concurrent delay tests at 5
	testTotal    int
	testDone     int
	testOk       int
	testErr      string
	testSeq      uint64          // identifies the current sweep; stale results are ignored
	testing      map[string]bool // tags in the running sweep: results stay hidden until the whole sweep finishes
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

	fetchSeq uint64
	fetchOps map[string]uint64

	status     string
	statusErr  bool
	helpActive bool

	inputActive bool
	inputTitle  string
	inputPrompt string
	inputBuf    string
	inputMasked bool // hide characters (sudo password)
	inputSubmit func(string) tea.Cmd

	autoNow string

	setIdx       int // settings cursor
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
		dSem:        make(chan struct{}, 5),
		tempTestSem: make(chan struct{}, 1),
		fetchOps:    make(map[string]uint64),
	}
}

// ---------------------------------------------------------------------------
// Messages
// ---------------------------------------------------------------------------

type trafficTickMsg struct {
	traffic clash.Traffic
	err     error
	autoNow string
	at      time.Time
	epoch   uint64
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
	text  string
	err   error
	relog bool   // refresh logs view
	seq   uint64 // sudo/core operation, when non-zero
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
	tunPerm bool // failed with missing CAP_NET_ADMIN (fixable via polkit)
	seq     uint64
}

// ---------------------------------------------------------------------------
// Init / commands
// ---------------------------------------------------------------------------

func (a *App) Init() tea.Cmd {
	cmds := []tea.Cmd{a.autoUpdateSubsCmd()}
	if a.store.AutoStart {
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
	stale := false
	for _, s := range a.store.Subs {
		if s.URL == "" {
			continue
		}
		if s.LastUpdateUnix == 0 || time.Since(time.Unix(s.LastUpdateUnix, 0)) > subUpdateInterval {
			stale = true
			break
		}
	}
	if !stale {
		return nil
	}
	return func() tea.Msg {
		// Re-evaluate staleness per subscription inside the goroutine: the
		// store may change while the fetch is in flight; mutations still
		// happen only in Update.
		return autoSubsTickMsg{}
	}
}

// autoSubsTickMsg asks Update to refresh every stale subscription through
// the normal subFetchCmd flow (one goroutine per subscription, throttled by
// the same machinery as manual updates).
type autoSubsTickMsg struct{}

func (a *App) nextCoreOperation() uint64 {
	a.coreSeq++
	a.coreLive.Store(a.coreSeq)
	return a.coreSeq
}

func (a *App) startCoreCmd() tea.Cmd {
	// snapshot the store in the Update thread: the goroutine below must
	// not read model state that Update may mutate concurrently
	opts := a.startOptions()
	coreBinary := a.store.CoreBinary
	tun := a.store.TunMode
	mgr, tx, live := a.mgr, &a.coreTxMu, &a.coreLive
	seq := a.nextCoreOperation()
	a.starting = true
	return func() tea.Msg {
		tx.Lock()
		defer tx.Unlock()
		if live.Load() != seq {
			return coreStateMsg{seq: seq}
		}
		msg := tryStartCore(mgr, opts, tun)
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
				bin = "sing-box"
			}
			return needSudoPromptMsg{binary: bin, seq: seq}
		}
		return cm
	}
}

// tryStartCore performs a single start attempt and classifies failures.
func tryStartCore(mgr *process.Manager, opts process.StartOptions, tun bool) tea.Msg {
	if mgr.Running() {
		if err := mgr.Stop(); err != nil {
			return coreStateMsg{err: err}
		}
	}
	if err := mgr.Start(opts); err != nil {
		return coreStateMsg{err: err, tunPerm: errors.Is(err, process.ErrTUNAdminRequired)}
	}
	c := clash.New(mgr.Controller(), mgr.Secret())
	if !waitForClash(c, 5*time.Second) {
		_ = mgr.Stop()
		if tun && coreDiedOnPerm(mgr) {
			return coreStateMsg{err: errors.New("insufficient permissions for tun (CAP_NET_ADMIN)"), tunPerm: true}
		}
		detail := lastCoreErr(mgr)
		return coreStateMsg{err: fmt.Errorf("clash api not responding%s", detail)}
	}
	var selectErr error
	if opts.Auto {
		selectErr = c.Select(process.SelectorTag, process.AutoTag)
	} else if opts.ActiveTag != "" {
		selectErr = c.Select(process.SelectorTag, opts.ActiveTag)
	}
	if selectErr != nil {
		_ = mgr.Stop()
		return coreStateMsg{err: fmt.Errorf("select node: %w", selectErr)}
	}
	if opts.TunSystemSetup {
		if err := mgr.ConfigureTUNDNS(); err != nil {
			_ = mgr.Stop()
			return coreStateMsg{err: err}
		}
	}
	text := ""
	if tun {
		diagnostic := mgr.TUNRouteDiagnostic()
		if opts.TunAutoRedirect {
			diagnostic = "TUN uses sing-box auto_redirect + system stack; kernel route lookup alone does not describe nftables redirection"
		}
		mgr.LogDiagnostic(diagnostic)
		if strings.Contains(diagnostic, "warning") {
			text = diagnostic
		}
		if capture := mgr.TUNForeignCaptureDiagnostic(); !opts.TunAutoRedirect && capture != "" {
			mgr.LogDiagnostic(capture)
			text = capture
		}
	}
	return coreStateMsg{running: true, text: text}
}

func waitForClash(c *clash.Client, timeout time.Duration) bool {
	return waitForClashContext(context.Background(), c, timeout)
}

func waitForClashContext(parent context.Context, c *clash.Client, timeout time.Duration) bool {
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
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
	if a.mgr.Running() {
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
	if a.mgr.Running() {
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
	if a.mgr.Running() {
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
	setAutostart
	setMixedPort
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
			if a.mgr.Running() {
				a.syncManagerConfig()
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
			if a.mgr.Running() {
				a.syncManagerConfig()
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

// pickBestNodeCmd delay-tests the active profile and returns a candidate.
// The selector is changed later by selectBestNodeCmd in the normal selection
// sequence, never from inside this probe worker.
func (a *App) pickBestNodeCmd() tea.Cmd {
	c, epoch := a.client, a.trafficEpoch
	selection := a.selectSeq.Load()
	tags := a.tunnelNodeTags()
	return func() tea.Msg {
		if c == nil || len(tags) == 0 {
			return nil
		}
		type result struct {
			tag string
			ms  int
		}
		results := make(chan result, len(tags))
		semi := make(chan struct{}, 5)
		var wg sync.WaitGroup
		for _, tag := range tags {
			wg.Add(1)
			semi <- struct{}{}
			go func(tag string) {
				defer wg.Done()
				defer func() { <-semi }()
				ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
				ms, err := c.DelayContext(ctx, tag, 3*time.Second, clash.DefaultTestURL)
				cancel()
				if err == nil {
					results <- result{tag, ms}
				}
			}(tag)
		}
		wg.Wait()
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
	nodes := deepCopyNodes(a.store.Nodes) // snapshots taken in Update
	epoch := a.trafficEpoch
	ctx, gate := a.testContext, a.tempTestSem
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
		if !waitForClashContext(ctx, cc, 5*time.Second) {
			return tempCoreMsg{err: errors.New("temporary core: clash api not responding"), sweep: sweep}
		}
		probeTempCore(ctx, cc, tags, sweep, epoch, results)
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

func probeTempCore(ctx context.Context, cc *clash.Client, tags []string, sweep, epoch uint64, results chan<- delayMsg) {
	sem := make(chan struct{}, 5)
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
			probeCtx, cancel := context.WithTimeout(ctx, 6*time.Second)
			defer cancel()
			ms, err := cc.DelayContext(probeCtx, tag, 5*time.Second, clash.DefaultTestURL)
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
	if n := a.store.Node(a.store.ActiveNodeID); n != nil {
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
	if id := a.store.ActiveSubID; id != "" && a.store.Sub(id) != nil {
		picked := make([]*model.Node, 0, len(a.store.Nodes))
		for _, n := range a.store.Nodes {
			if n.SubID == "" || n.SubID == id {
				picked = append(picked, n)
			}
		}
		return deepCopyNodes(picked)
	}
	return deepCopyNodes(a.store.Nodes)
}

func (a *App) tunnelNodeTags() []string {
	tags := make([]string, 0, a.tunnelNodeCount())
	for _, n := range a.store.Nodes {
		if a.store.ActiveSubID != "" && a.store.Sub(a.store.ActiveSubID) != nil &&
			n.SubID != "" && n.SubID != a.store.ActiveSubID {
			continue
		}
		tags = append(tags, n.Tag)
	}
	return tags
}

func (a *App) nodeInTunnel(node *model.Node) bool {
	id := a.store.ActiveSubID
	return id == "" || a.store.Sub(id) == nil || node.SubID == "" || node.SubID == id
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
	return tea.Tick(refreshInterval, func(time.Time) tea.Msg {
		t, err := c.Traffic()
		msg := trafficTickMsg{traffic: t, err: err, at: time.Now(), epoch: epoch}
		if p, perr := c.Proxies(); perr == nil {
			if pr, ok := p[process.AutoTag]; ok {
				msg.autoNow = pr.Now
			}
		}
		return msg
	})
}

func delayCmd(app *App, tag string, sweep uint64) tea.Cmd {
	c, sem, epoch := app.client, app.dSem, app.trafficEpoch // snapshots: see trafficTickCmd
	parent := app.testContext
	return func() tea.Msg {
		if c == nil {
			return delayMsg{tag: tag, err: errCoreNotRunning, sweep: sweep, epoch: epoch}
		}
		// at most 5 probes in flight: a full-strength volley trips over
		// wifi aps and ISP rate-limits and paints every node dead
		if sem != nil {
			select {
			case <-parent.Done():
				return nil
			case sem <- struct{}{}:
			}
			defer func() { <-sem }()
		}
		ctx, cancel := context.WithTimeout(parent, 6*time.Second)
		defer cancel()
		ms, err := c.DelayContext(ctx, tag, 5*time.Second, clash.DefaultTestURL)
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
	deviceID := ""
	if !add {
		if sub := a.store.Sub(subID); sub != nil {
			deviceID = sub.DeviceID
		}
	}
	return a.subFetchCmdWithID(raw, add, subID, reason, auto, deviceID, false)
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
	a.fetchSeq++
	op := a.fetchSeq
	if a.fetchOps == nil {
		a.fetchOps = make(map[string]uint64)
	}
	a.fetchOps[scope] = op
	proxyURL := a.serviceProxy()
	return func() tea.Msg {
		res, err := sub.FetchSub(subURL, 15*time.Second, proxyURL, deviceID)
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
		if err == nil && len(msg.nodes) == 0 && !add {
			// an update that yields nothing must not wipe the current nodes
			msg.err = errors.New("subscription returned 0 nodes — keeping the current set")
		}
		return msg
	}
}

// linkParseCmd parses a pasted share link in the background.
func (a *App) linkParseCmd(raw string) tea.Cmd {
	if isHTTPURL(raw) {
		return a.subFetchCmd(raw, true, "", "")
	}
	return func() tea.Msg {
		node, err := sub.ParseLink(raw)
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
	a.status = "updating " + s.Name + "…"
	return a.subFetchCmd(s.URL, false, s.ID, "updated "+s.Name)
}

func (a *App) selectNodeCmd(node *model.Node) tea.Cmd {
	return a.selectCmd(node, -1)
}

func (a *App) selectBestNodeCmd(node *model.Node, ms int) tea.Cmd {
	return a.selectCmd(node, ms)
}

func (a *App) selectCmd(node *model.Node, bestMS int) tea.Cmd {
	c, epoch, id, tag := a.client, a.trafficEpoch, node.ID, node.Tag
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
		if err := c.Select(process.SelectorTag, tag); err != nil {
			return nodeSelectedMsg{epoch: epoch, selection: seq, bestMS: bestMS, err: err}
		}
		return nodeSelectedMsg{nodeID: id, tag: tag, epoch: epoch, selection: seq, bestMS: bestMS}
	}
}

// syncManagerConfig pushes the current store values (mixed port, core
// binary) into the manager so restarts use what the settings tab shows.
func (a *App) syncManagerConfig() {
	dataDir, _, err := store.DefaultDirs()
	if err != nil {
		return
	}
	a.mgr.UpdateConfig(process.Config{
		Binary:    a.store.CoreBinary,
		MixedPort: a.store.MixedPort,
		DataDir:   filepath.Join(dataDir, "core"),
	})
}

// restartCoreCmd rebuilds the running core with the current store state
// (nodes, tun, profile, port). Drain-and-restart happens inside tryStartCore,
// which is goroutine-safe (Manager is locked); the result arrives as a
// coreStateMsg, so the model still mutates only in Update.
func (a *App) restartCoreCmd() tea.Cmd {
	if !a.mgr.Running() {
		return nil
	}
	// nothing left to route through? stop cleanly instead of feeding the
	// core an empty node set (it refuses to start at all)
	if a.tunnelNodeCount() == 0 {
		a.status, a.statusErr = "no nodes left in the profile — core stopped; press u to re-import or a to add", true
		return a.stopCoreCmd()
	}
	a.syncManagerConfig()
	return a.startCoreCmd()
}

// tunnelNodeCount counts nodes the running profile would use.
func (a *App) tunnelNodeCount() int {
	if id := a.store.ActiveSubID; id != "" {
		n := 0
		for _, node := range a.store.Nodes {
			if node.SubID == "" || node.SubID == id {
				n++
			}
		}
		return n
	}
	return len(a.store.Nodes)
}

func (a *App) resetClient() {
	a.trafficEpoch++
	a.selectSeq.Add(1)
	a.tunIngress = ""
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
		a.autoNow = m.autoNow
		// the core may die outside of our control (crash, kill, port conflict);
		// the tick is a cheap watchdog
		if a.running && !a.mgr.Running() {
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
				a.status, a.statusErr = fmt.Sprintf("tested %d: %d alive, %d dead", a.testTotal, a.testOk, a.testTotal-a.testOk), false
			}
			return a, nil
		}
		return a, m.next

	case needSudoPromptMsg:
		if m.seq != a.coreSeq {
			return a, nil
		}
		a.endSudoSession()
		a.starting = false
		a.cancelTestSweep()
		a.running = a.mgr.Running()
		a.resetClient()
		if !a.running {
			a.startedAt = time.Time{}
		}
		if a.sudoAttempts >= 3 {
			a.status, a.statusErr = "run manually: sudo setcap 'cap_net_admin,cap_net_raw=ep' "+m.binary, true
			return a, nil
		}
		a.sudoBin = m.binary
		a.sudoAttempts++
		bin := m.binary
		if bin == "" {
			if b, err := process.ResolveBinaryPath(a.store.CoreBinary); err == nil {
				bin = b
			} else {
				bin = "<sing-box>"
			}
		}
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
		a.cancelTestSweep()
		a.running = a.mgr.Running()
		a.resetClient()
		if a.running {
			a.startedAt = time.Unix(a.mgr.StartedAt(), 0)
		} else {
			a.startedAt = time.Time{}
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
			a.status, a.statusErr = "node bootstrap failed: "+m.err.Error()+" — press m to turn tun off", true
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

	case autoSubsTickMsg:
		var cmds []tea.Cmd
		for _, s := range a.store.Subs {
			if s.URL == "" || s.LastUpdateUnix == 0 {
				cmds = append(cmds, a.subFetchCmdOpt(s.URL, false, s.ID, "updated "+s.Name, true))
				continue
			}
			if time.Since(time.Unix(s.LastUpdateUnix, 0)) > subUpdateInterval {
				cmds = append(cmds, a.subFetchCmdOpt(s.URL, false, s.ID, "updated "+s.Name, true))
			}
		}
		return a, tea.Batch(cmds...)

	case subFetchedMsg:
		if m.op != 0 && a.fetchOps[m.scope] != m.op {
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
			deviceID := store.NewID()
			if !m.add && a.store.DeviceID != "" {
				// Migrate the legacy global id without rotating it. New
				// subscriptions always get an independent scoped id.
				deviceID = a.store.DeviceID
			}
			a.status = "device id required — retrying…"
			return a, a.subFetchCmdWithID(raw, m.add, m.subID, m.reason, m.auto, deviceID, true)
		}
		if m.op != 0 {
			delete(a.fetchOps, m.scope)
		}
		if m.err != nil {
			pre := m.reason
			if pre != "" {
				pre += ": "
			}
			a.status, a.statusErr = pre+errShort(m.err), true
			return a, nil
		}
		if m.add {
			name := m.name
			if name == "" {
				name = m.fname // content-disposition beats sub-XXXXXX
			}
			a.cancelTestSweep()
			subObj := a.store.AddSubscription(name, m.url, m.nodes)
			subObj.DeviceID = m.deviceID
			up, down, tot, exp := subInfoFields(m.info)
			a.store.UpdateSubMeta(subObj.ID, up, down, tot, exp, time.Now().Unix())
			if err := a.store.Save(); err != nil {
				a.status, a.statusErr = "save failed: "+err.Error(), true
				return a, nil
			}
			a.status = fmt.Sprintf("subscription %q: %d nodes%s", subObj.Name, len(m.nodes), skippedSuffix(m.skipped))
			a.statusErr = m.skipped > 0
			if !a.subscriptionAffectsTunnel(subObj.ID) {
				return a, nil
			}
			return a, a.restartCoreCmd()
		}
		subObj := a.store.Sub(m.subID)
		if subObj == nil {
			a.status, a.statusErr = "subscription vanished", true
			return a, nil
		}
		if m.deviceID != "" {
			subObj.DeviceID = m.deviceID
		}
		up, down, tot, exp := subInfoFields(m.info)
		a.store.UpdateSubMeta(m.subID, up, down, tot, exp, time.Now().Unix())
		// Restart only when the node set really changed: silent daily
		// auto-refreshes must not churn a running tunnel (Throne behavior).
		old := a.store.NodesOfSub(m.subID)
		if m.auto && nodesEqual(old, m.nodes) {
			if err := a.store.Save(); err != nil {
				a.status, a.statusErr = "save failed: "+err.Error(), true
				return a, nil
			}
			a.status = fmt.Sprintf("%s: up to date (%d nodes)%s", subObj.Name, len(m.nodes), skippedSuffix(m.skipped))
			a.statusErr = m.skipped > 0
			return a, nil
		}
		a.cancelTestSweep()
		store.ReplaceSubNodes(a.store, subObj, m.nodes)
		a.pruneLatency()
		if err := a.store.Save(); err != nil {
			a.status, a.statusErr = "save failed: "+err.Error(), true
			return a, nil
		}
		a.status = fmt.Sprintf("%s: %d nodes%s", m.reason, len(m.nodes), skippedSuffix(m.skipped))
		a.statusErr = m.skipped > 0
		if !a.subscriptionAffectsTunnel(subObj.ID) {
			return a, nil
		}
		return a, a.restartCoreCmd()

	case linkParsedMsg:
		if m.err != nil {
			a.status, a.statusErr = "add node: "+errShort(m.err), true
			return a, nil
		}
		node := m.node
		a.cancelTestSweep()
		a.store.AddManualNode(node)
		if err := a.store.Save(); err != nil {
			a.status, a.statusErr = "save failed: "+err.Error(), true
			return a, nil
		}
		a.status, a.statusErr = fmt.Sprintf("node %q added", node.Tag), false
		return a, a.restartCoreCmd()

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
		a.store.ActiveNodeID = m.nodeID
		if err := a.store.Save(); err != nil {
			a.status, a.statusErr = "save failed: "+err.Error(), true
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
		if m.err != nil && process.IsAuthError(m.err) {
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
			cmd := a.inputSubmit(raw)
			a.inputSubmit = nil
			return a, cmd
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
			a.status = "cancelled"
			return a, nil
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
		a.helpActive = true
		return a, nil
	case "q", "ctrl+c":
		a.endSudoSession()
		a.cancelTestSweep()
		a.nextCoreOperation()
		a.coreTxMu.Lock()
		_ = a.mgr.Stop()
		a.coreTxMu.Unlock()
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
		if len(a.store.Nodes) == 0 {
			a.status, a.statusErr = "no nodes: add a subscription first", true
			return a, nil
		}
		a.status = "starting core…"
		a.starting = true
		return a, a.startCoreCmd()
	}

	switch a.view {
	case ViewNodes:
		switch normKey(k) {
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
			a.starting = true
			return a, a.startCoreCmd()
		case "t":
			if len(a.store.Nodes) == 0 {
				return a, nil
			}
			if a.testInFlight() {
				return a, nil
			}
			n := a.store.Nodes[a.nodeIdx]
			sweep := a.beginTestSweep([]string{n.Tag})
			if a.client == nil || !a.nodeInTunnel(n) {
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
			if a.testInFlight() {
				return a, nil
			}
			tags := make([]string, 0, len(a.store.Nodes))
			for _, n := range a.store.Nodes {
				tags = append(tags, n.Tag)
			}
			sweep := a.beginTestSweep(tags)
			if a.client == nil || (a.store.ActiveSubID != "" && a.store.Sub(a.store.ActiveSubID) != nil) {
				// no core: probe through a throwaway no-tun instance
				a.tempActive = true
				a.status = "testing all nodes (temporary core…)…"
				return a, a.tempTestCmd(tags, sweep)
			}
			a.status = "testing all nodes…"
			var cmds []tea.Cmd
			for _, tag := range tags {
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
			a.cancelTestSweep()
			a.store.RemoveNode(n.ID)
			a.pruneLatency()
			if !a.saveStore() {
				return a, nil
			}
			if a.nodeIdx >= len(a.store.Nodes) && a.nodeIdx > 0 {
				a.nodeIdx--
			}
			a.status = "removed " + n.Tag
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
			if err := a.store.Save(); err != nil {
				a.status, a.statusErr = "save failed: "+err.Error(), true
				return a, nil
			}
			return a, a.restartCoreCmd()
		case "a":
			a.beginInput("Add subscription", "subscription url or share link: ", func(s string) tea.Cmd {
				if isHTTPURL(s) {
					return a.subFetchCmd(s, true, "", "")
				}
				return a.linkParseCmd(s)
			})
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
			a.cancelTestSweep()
			a.store.ClearSubscription(sub.ID)
			if a.store.ActiveSubID == sub.ID {
				a.store.ActiveSubID = ""
			}
			a.nodeIdx = 0
			a.pruneLatency()
			if err := a.store.Save(); err != nil {
				a.status, a.statusErr = "save failed: "+err.Error(), true
				return a, nil
			}
			a.status, a.statusErr = "cleared "+sub.Name+" — press u to re-import", false
			return a, a.restartCoreCmd()
		case "r":
			// rename the subscription (display name only)
			if len(a.store.Subs) == 0 {
				return a, nil
			}
			sub := a.store.Subs[a.subIdx]
			a.beginInput("Rename subscription", "new name ["+sub.Name+"]: ", func(newName string) tea.Cmd {
				newName = strings.TrimSpace(newName)
				if newName == "" || newName == sub.Name {
					return func() tea.Msg { return opDoneMsg{text: sub.Name + " unchanged"} }
				}
				a.store.RenameSubscription(sub.ID, newName)
				if err := a.store.Save(); err != nil {
					return func() tea.Msg { return opDoneMsg{text: "save failed", err: err} }
				}
				return func() tea.Msg { return opDoneMsg{text: "renamed to " + newName} }
			})
		case "d":
			if len(a.store.Subs) == 0 {
				return a, nil
			}
			s := a.store.Subs[a.subIdx]
			a.cancelTestSweep()
			a.store.RemoveSubscription(s.ID)
			a.pruneLatency()
			if !a.saveStore() {
				return a, nil
			}
			if a.subIdx >= len(a.store.Subs) && a.subIdx > 0 {
				a.subIdx--
			}
			a.nodeIdx = 0
			a.status = "removed sub " + s.Name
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
		case "enter", " ", "m", "y", "p":
			return a, a.applySetting(a.setIdx)
		case "x":
			// re-run the one-time tun caps grant for the core binary
			// (needed after a sing-box upgrade or path change)
			bin, err := process.ResolveBinaryPath(a.store.CoreBinary)
			if err != nil {
				a.status, a.statusErr = err.Error(), true
				return a, nil
			}
			seq := a.nextCoreOperation()
			a.beginPasswordInput("sudo password: ", func(pw string) tea.Cmd {
				return a.sudoSetcapCmd(pw, bin, seq)
			})
		case "esc":
			a.view = ViewNodes
		}
	case ViewLogs:
		lines := a.mgr.Logs()
		maxOff := maxInt(0, len(lines)-visibleLogLines(a.height))
		switch normKey(k) {
		case "up", "k":
			if a.logOffset > 0 {
				a.logOffset--
			}
		case "down", "j":
			if a.logOffset < maxOff {
				a.logOffset++
			}
		case "g":
			a.logOffset = 0
		case "G":
			a.logOffset = maxOff
		}
	}
	return a, nil
}

func (a *App) beginInput(title, prompt string, submit func(string) tea.Cmd) {
	a.inputMasked = false
	a.inputActive = true
	a.inputTitle = title
	a.inputPrompt = prompt
	a.inputBuf = ""
	a.inputSubmit = submit
}

func (a *App) saveStore() bool {
	if err := a.store.Save(); err != nil {
		a.status, a.statusErr = "save failed: "+err.Error(), true
		return false
	}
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
				return opDoneMsg{text: "wrong sudo password", err: err, seq: seq}
			}
			return opDoneMsg{text: "setcap", err: err, seq: seq}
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
	return a.store.ActiveSubID == "" || a.store.ActiveSubID == subID
}

// subInfoFields unpacks provider metadata for UpdateSubMeta (0s when absent).
func subInfoFields(info *sub.SubscriptionInfo) (upload, download, total, expire int64) {
	if info == nil {
		return 0, 0, 0, 0
	}
	return info.Upload, info.Download, info.Total, info.Expire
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

func visibleLogLines(height int) int {
	h := height - 7
	if h < 1 {
		h = 1
	}
	return h
}
