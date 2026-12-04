package tui

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/v0dol4zik/ratbox/internal/core/clash"
	"github.com/v0dol4zik/ratbox/internal/core/process"
	"github.com/v0dol4zik/ratbox/internal/model"
	"github.com/v0dol4zik/ratbox/internal/store"
)

func newStateTestApp(t *testing.T) *App {
	t.Helper()
	st, err := store.Load(filepath.Join(t.TempDir(), "store.json"))
	if err != nil {
		t.Fatal(err)
	}
	return New(st, process.NewManager(process.Config{DataDir: t.TempDir()}))
}

func TestCoreStateFailureReconcilesManager(t *testing.T) {
	a := newStateTestApp(t)
	a.running = true
	a.client = clash.New("http://127.0.0.1:1", "")
	a.coreSeq = 1
	a.coreLive.Store(1)
	a.Update(coreStateMsg{err: errors.New("synthetic restart failure"), seq: 1})
	if a.running || a.client != nil {
		t.Fatalf("stale state: running=%v client=%v", a.running, a.client != nil)
	}
}

func TestStaleCoreStateIsIgnored(t *testing.T) {
	a := newStateTestApp(t)
	a.running = true
	client := clash.New("http://127.0.0.1:1", "")
	a.client = client
	a.coreSeq = 2
	a.Update(coreStateMsg{running: false, seq: 1})
	if !a.running || a.client != client {
		t.Fatal("stale core message replaced current state")
	}
}

func TestPasswordCancelClearsInputAndAuthorization(t *testing.T) {
	a := newStateTestApp(t)
	a.beginPasswordInput("password: ", func(string) tea.Cmd { return nil })
	a.inputBuf = "synthetic-secret"
	a.starting = true
	_, _ = a.handleKey(tea.KeyMsg{Type: tea.KeyEsc})
	if a.inputBuf != "" || a.inputSubmit != nil || a.inputMasked || a.starting {
		t.Fatal("cancel retained password input or authorization state")
	}
	if a.coreSeq != 1 || a.coreLive.Load() != 1 {
		t.Fatalf("password cancellation did not invalidate operation: %d/%d", a.coreSeq, a.coreLive.Load())
	}
}

func TestDeepCopyNodesIsIndependent(t *testing.T) {
	original := &model.Node{ID: "id", Tag: "before", Outbound: []byte(`{"type":"direct"}`)}
	clones := deepCopyNodes([]*model.Node{original})
	clones[0].Tag = "after"
	clones[0].Outbound[2] = 'X'
	if original.Tag != "before" || string(original.Outbound) != `{"type":"direct"}` {
		t.Fatal("clone mutation changed the original node")
	}
}

func TestLatestSelectionWinsBeforeAPIRequest(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()

	a := newStateTestApp(t)
	node := &model.Node{ID: "node", Tag: "node", Outbound: []byte(`{"type":"direct"}`)}
	a.store.Nodes = []*model.Node{node}
	a.client = clash.New(srv.URL, "")
	a.trafficEpoch = 1
	first := a.selectNodeCmd(node)
	second := a.selectNodeCmd(node)
	a.Update(first())
	if requests.Load() != 0 || a.store.ActiveNodeID != "" {
		t.Fatal("stale selection reached the API or store")
	}
	a.Update(second())
	if requests.Load() != 1 || a.store.ActiveNodeID != node.ID {
		t.Fatalf("latest selection did not win: requests=%d active=%q", requests.Load(), a.store.ActiveNodeID)
	}
}

func TestWaitForClashUsesOverallDeadline(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	defer srv.Close()
	started := time.Now()
	if waitForClash(clash.New(srv.URL, ""), 60*time.Millisecond) {
		t.Fatal("hanging API reported ready")
	}
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Fatalf("overall deadline took %s", elapsed)
	}
}

func TestFixCapsUsesConfiguredBinary(t *testing.T) {
	a := newStateTestApp(t)
	a.view = ViewSettings
	binary := filepath.Join(t.TempDir(), "custom-sing-box")
	if err := os.WriteFile(binary, []byte("synthetic"), 0o755); err != nil {
		t.Fatal(err)
	}
	a.store.CoreBinary = binary
	t.Setenv("PATH", "")
	_, _ = a.handleKey(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'x'}})
	if !a.inputActive || !a.inputMasked {
		t.Fatal("configured core binary was not accepted for the sudo prompt")
	}
}

func TestRefreshClampsNodeCursor(t *testing.T) {
	a := newStateTestApp(t)
	sub := a.store.AddSubscription("test", "https://example.test", []*model.Node{
		{Tag: "one"}, {Tag: "two"}, {Tag: "three"},
	})
	a.nodeIdx = 2
	a.latency["three"] = 100

	a.Update(subFetchedMsg{
		subID:  sub.ID,
		reason: "updated test",
		nodes:  []*model.Node{{Tag: "only"}},
	})
	if a.nodeIdx != 0 {
		t.Fatalf("node cursor = %d, want 0", a.nodeIdx)
	}
	if _, ok := a.latency["three"]; ok {
		t.Fatal("removed node latency survived refresh")
	}
	// This used to panic with index out of range before the clamp.
	_, _ = a.handleKey(tea.KeyMsg{Type: tea.KeyEnter})
}

func TestManualImportAssignsDistinctIDs(t *testing.T) {
	a := newStateTestApp(t)
	for range 2 {
		a.Update(linkParsedMsg{node: &model.Node{Tag: "manual", Outbound: []byte(`{"type":"direct"}`)}})
	}
	if len(a.store.Nodes) != 2 || a.store.Nodes[0].ID == "" || a.store.Nodes[1].ID == "" ||
		a.store.Nodes[0].ID == a.store.Nodes[1].ID {
		t.Fatalf("invalid manual ids: %#v", a.store.Nodes)
	}
	a.store.RemoveNode(a.store.Nodes[0].ID)
	if len(a.store.Nodes) != 1 {
		t.Fatalf("deleting one manual node left %d", len(a.store.Nodes))
	}
}

func TestSubscriptionTunnelScope(t *testing.T) {
	a := newStateTestApp(t)
	if !a.subscriptionAffectsTunnel("any") {
		t.Fatal("all-subscriptions mode must include every subscription")
	}
	a.store.ActiveSubID = "selected"
	if !a.subscriptionAffectsTunnel("selected") {
		t.Fatal("active subscription must affect the tunnel")
	}
	if a.subscriptionAffectsTunnel("other") {
		t.Fatal("inactive subscription must not force a restart")
	}
}
