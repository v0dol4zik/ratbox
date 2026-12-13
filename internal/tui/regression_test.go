package tui

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/v0dol4zik/ratbox/internal/core/clash"
	"github.com/v0dol4zik/ratbox/internal/core/process"
	"github.com/v0dol4zik/ratbox/internal/model"
	"github.com/v0dol4zik/ratbox/internal/store"
)

func fixtureNode(tag string) *model.Node {
	return &model.Node{Tag: tag, Outbound: []byte(`{"type":"direct"}`)}
}

func TestProfileControlsSelectionAndSweep(t *testing.T) {
	a := newStateTestApp(t)
	_ = a.Init()
	if a.starting {
		t.Fatal("empty profile autostart")
	}
	target := a.store.AddSubscription("one", "https://example.test/one", []*model.Node{fixtureNode("one")})
	a.store.AddSubscription("two", "https://example.test/two", []*model.Node{fixtureNode("two")})
	a.store.ActiveSubID = target.ID
	a.nodeIdx = 1
	_, cmd := a.handleKey(tea.KeyMsg{Type: tea.KeyEnter})
	if cmd != nil || a.store.ActiveNodeID != "" || a.starting {
		t.Fatal("outside node selected")
	}
	a.client = clash.New("http://127.0.0.1:1", "")
	_, cmd = a.handleKey(testKey('a'))
	if cmd == nil || a.testTotal != 1 || a.tempActive || !a.testing["one"] {
		t.Fatal("sweep ignored profile")
	}
	a.running = true
	ctx := a.testContext
	a.Update(trafficTickMsg{epoch: a.trafficEpoch})
	if a.testInFlight() || ctx.Err() == nil {
		t.Fatal("dead core left sweep active")
	}
}

func TestBoundedSweepQueue(t *testing.T) {
	a := newStateTestApp(t)
	for i := range clash.MaxConcurrentProbes + 2 {
		a.store.AddManualNode(fixtureNode(strconv.Itoa(i)))
	}
	a.client = clash.New("http://127.0.0.1:1", "")
	_, cmd := a.handleKey(testKey('a'))
	if got := len(cmd().(tea.BatchMsg)); got != clash.MaxConcurrentProbes {
		t.Fatalf("initial batch size %d", got)
	}
	_, next := a.Update(delayMsg{tag: "0", sweep: a.testSeq, epoch: a.trafficEpoch, ms: 20})
	if len(a.testQueue) != 1 || next == nil {
		t.Fatal("no replacement probe")
	}
	a.cancelTestSweep()
}

func TestManualStartUsesEditedPortAndOverridesAuto(t *testing.T) {
	bin, err := exec.LookPath("sing-box")
	if err != nil {
		t.Skip("no sing-box")
	}
	a := newStateTestApp(t)
	defer a.Shutdown()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	listener.Close()
	a.editSetting(setCoreBinary)
	a.inputBuf = bin
	a.handleKey(tea.KeyMsg{Type: tea.KeyEnter})
	a.editSetting(setMixedPort)
	a.inputBuf = strconv.Itoa(port)
	a.handleKey(tea.KeyMsg{Type: tea.KeyEnter})
	a.store.AddManualNode(fixtureNode("Alpha"))
	a.store.AddManualNode(fixtureNode("Beta"))
	a.nodeIdx = 1
	a.store.AutoMode = true
	_, cmd := a.handleKey(tea.KeyMsg{Type: tea.KeyEnter})
	msg := cmd().(coreStateMsg)
	if msg.err != nil || !msg.running {
		t.Fatalf("manual start failed: %v", msg.err)
	}
	a.Update(msg)
	p, err := a.client.ProxiesContext(t.Context())
	if err != nil || p[process.SelectorTag].Now != "Beta" {
		t.Fatal("manual choice was overridden by auto")
	}
	c, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), time.Second)
	if err != nil {
		t.Error("saved port was not applied")
	} else {
		c.Close()
	}
}

func TestStartSupersededAndExitObserved(t *testing.T) {
	a := newStateTestApp(t)
	defer a.Shutdown()
	a.store.AddManualNode(fixtureNode("fixture"))
	a.store.CoreBinary = "/bin/false"
	old := a.startCoreCmd()
	next := a.toggleAuto()
	if next == nil || old().(coreStateMsg).seq == a.coreSeq {
		t.Fatal("old launch still current")
	}
	start := time.Now()
	msg := next().(coreStateMsg)
	if msg.err == nil || time.Since(start) > 3*time.Second {
		t.Fatal("did not detect early exit")
	}
}

func TestClearAndDeleteInvalidateLateFetch(t *testing.T) {
	for _, key := range []rune{'c', 'd'} {
		a := newStateTestApp(t)
		s := a.store.AddSubscription("fixture", "https://example.test", []*model.Node{fixtureNode("old")})
		a.view = ViewSubs
		_ = a.updateSubCmd()
		late := subFetchedMsg{op: a.fetchOps[s.ID], subID: s.ID, scope: s.ID, url: s.URL, nodes: []*model.Node{fixtureNode("late")}}
		a.handleKey(testKey(key))
		a.Update(late)
		late.hwid = true
		if _, cmd := a.Update(late); cmd != nil || len(a.store.Nodes) != 0 || len(a.fetchOps) != 0 {
			t.Fatal("stale fetch changed store or retried")
		}
	}
}

func TestFailedSaveRestoresCollection(t *testing.T) {
	st, err := store.Load(filepath.Join(t.TempDir(), "store.json"))
	if err != nil {
		t.Fatal(err)
	}
	st.Nodes, st.ActiveNodeID = testNodes(), "a"
	st.Nodes[1].Outbound = []byte("invalid json")
	a := New(st, process.NewManager(process.Config{}))
	a.handleKey(testKey('d'))
	if len(a.store.Nodes) != 2 || a.store.ActiveNodeID != "a" || !a.statusErr {
		t.Fatal("delete survived failed save")
	}
}

func TestRefreshTracksIdentityAndRestoresLastGood(t *testing.T) {
	a := newStateTestApp(t)
	s := a.store.AddSubscription("fixture", "https://example.test", []*model.Node{fixtureNode("old")})
	s.TrafficTotal = 123
	a.store.ActiveNodeID = a.store.Nodes[0].ID
	a.latency["old"] = 42
	a.running = true
	a.selectorNow = "old"
	_, cmd := a.Update(subFetchedMsg{subID: s.ID, auto: true, nodes: []*model.Node{fixtureNode("new")}})
	if cmd != nil || a.latency["new"] != 42 || a.coreTag("new") != "old" || a.selectorNow != "new" || s.TrafficTotal != 123 {
		t.Fatal("rename lost live identity, latency or metadata")
	}
	a.starting = true
	replacement := fixtureNode("new")
	replacement.Outbound = []byte(`{"type":"http","server":"example.test","server_port":80}`)
	_, cmd = a.Update(subFetchedMsg{subID: s.ID, nodes: []*model.Node{replacement}})
	if _, ok := a.latency["new"]; ok || cmd == nil {
		t.Fatal("new endpoint inherited latency or failed to restart")
	}
	_, retry := a.Update(coreStateMsg{seq: a.coreSeq, err: errors.New("fixture failure")})
	if retry == nil || a.store.Nodes[0].Type() != "direct" || a.store.ActiveNodeID == "" {
		t.Fatal("no rollback after failed restart")
	}
	a.cancelOperations()
}

func TestPromptIsolationAndPrivacy(t *testing.T) {
	a := newStateTestApp(t)
	a.Update(opDoneMsg{err: errors.New("try again")})
	if a.inputActive {
		t.Fatal("unrelated error requested password")
	}
	a.handleKey(testKey('n'))
	a.inputBuf = "https://example.test/private\ninjected"
	if out := a.renderInputDialog(); strings.Contains(out, "private") || strings.Contains(out, "injected") {
		t.Fatal("sensitive input visible")
	}
	a.Update(needSudoPromptMsg{binary: "fixture"})
	if a.inputMasked || a.inputBuf == "" {
		t.Fatal("existing prompt replaced")
	}
	_, cmd := a.handleKey(tea.KeyMsg{Type: tea.KeyEsc})
	a.Update(cmd())
	if !a.inputMasked {
		t.Fatal("deferred prompt lost")
	}
	a.handleKey(tea.KeyMsg{Type: tea.KeyEsc})
	a.manualCaps = true
	if _, cmd := a.Update(capsGrantedMsg{seq: a.coreSeq}); cmd != nil || a.starting {
		t.Fatal("manual authorization started stopped core")
	}
}

func TestShortHelpAndLogAnchor(t *testing.T) {
	a := newStateTestApp(t)
	a.width, a.height = 40, 12
	a.handleKey(testKey('?'))
	a.handleKey(testKey('G'))
	if !strings.Contains(a.View(), "leave config") {
		t.Fatal("bottom of help unreachable")
	}
	a.handleKey(testKey('?'))
	for h := 5; h <= 7; h++ {
		a.height = h
		if got := len(strings.Split(a.View(), "\n")); got != h {
			t.Fatalf("got %d rows at %d", got, h)
		}
	}
	a.height = 12
	a.view = ViewLogs
	for i := range 500 {
		a.mgr.LogDiagnostic(fmt.Sprintf("row-%03d", i))
	}
	a.handleKey(testKey('k'))
	before := a.renderLogs(a.bodyHeight())
	a.mgr.LogDiagnostic("new")
	if a.renderLogs(a.bodyHeight()) != before {
		t.Fatal("paused logs moved as ring rotated")
	}
}

func TestStoreFailureBeforeRegistration(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "store.json")
	st, err := store.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	a := New(st, process.NewManager(process.Config{}))
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	if _, cmd := a.Update(subFetchedMsg{add: true, url: "https://example.test", hwid: true}); cmd != nil || len(a.store.PendingIDs) != 0 {
		t.Fatal("registration proceeded without durable ID")
	}
}

func TestKeyCaseAndPaddedWidth(t *testing.T) {
	for _, tc := range []struct {
		key  rune
		want string
	}{{'S', "s"}, {'G', "G"}, {'T', "T"}, {'t', "t"}} {
		if normKey(testKey(tc.key)) != tc.want {
			t.Fatal("key case lost")
		}
	}
	if padRight("界", 4) != "界  " {
		t.Fatal("incorrect display width")
	}
}

func TestManualSelectionCancelsBootstrap(t *testing.T) {
	started := make(chan struct{})
	cancelled := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-r.Context().Done()
		close(cancelled)
	}))
	defer server.Close()
	a := newStateTestApp(t)
	defer a.cancelBootstrap()
	a.client = clash.New(server.URL, "")
	a.store.AddManualNode(fixtureNode("Alpha"))
	probe := a.pickBestNodeCmd()
	result := make(chan tea.Msg, 1)
	go func() { result <- probe() }()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("bootstrap never started")
	}
	_ = a.selectNodeCmd(a.store.Nodes[0])
	select {
	case <-cancelled:
	case <-time.After(2 * time.Second):
		t.Fatal("selection did not cancel the HTTP request")
	}
	if msg := <-result; msg != nil {
		t.Fatal("cancelled bootstrap emitted a result")
	}
}
