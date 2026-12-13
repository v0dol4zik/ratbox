package tui

import (
	"context"
	"encoding/base64"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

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

func TestStaleFetchResultIsIgnored(t *testing.T) {
	a := newStateTestApp(t)
	sub := a.store.AddSubscription("test", "https://example.test", []*model.Node{{Tag: "old"}})
	a.fetchOps[sub.ID] = 2
	a.Update(subFetchedMsg{subID: sub.ID, scope: sub.ID, op: 1, nodes: []*model.Node{{Tag: "new"}}})
	if len(a.store.Nodes) != 1 || a.store.Nodes[0].Tag != "old" {
		t.Fatal("stale fetch replaced current nodes")
	}
}

func TestLegacyDeviceIDIsNotSentWithoutDemand(t *testing.T) {
	var deviceID atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		deviceID.Store(r.Header.Get("X-HWID"))
		_, _ = w.Write([]byte("vless://00000000-0000-4000-8000-000000000001@example.test:443?type=tcp&security=tls#Node"))
	}))
	defer srv.Close()
	a := newStateTestApp(t)
	a.store.AddSubscription("test", srv.URL, nil)
	a.store.DeviceID = "legacy-id"
	msg := a.updateSubCmd()().(subFetchedMsg)
	if got := deviceID.Load(); got != "" {
		t.Fatalf("legacy device id leaked without demand: %v", got)
	}
	a.Update(msg)
	if a.store.Subs[0].DeviceID != "" {
		t.Fatal("successful ordinary fetch unexpectedly bound a device id")
	}
}

func TestDeviceIDRetryScopesMigrationAndPreservesAuto(t *testing.T) {
	for _, add := range []bool{false, true} {
		t.Run(map[bool]string{false: "existing", true: "new"}[add], func(t *testing.T) {
			var deviceID atomic.Value
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				deviceID.Store(r.Header.Get("X-HWID"))
				_, _ = w.Write([]byte("vless://00000000-0000-4000-8000-000000000001@example.test:443?type=tcp&security=tls#Node"))
			}))
			defer srv.Close()
			a := newStateTestApp(t)
			a.store.DeviceID = "legacy-id"
			subID := ""
			if !add {
				subID = a.store.AddSubscription("test", srv.URL, nil).ID
			}
			_, cmd := a.Update(subFetchedMsg{add: add, subID: subID, url: srv.URL, hwid: true, auto: true})
			if cmd == nil {
				t.Fatal("device-id demand did not schedule a retry")
			}
			msg := cmd().(subFetchedMsg)
			if !msg.auto || !msg.hwidRetried {
				t.Fatal("retry lost automatic refresh or retry state")
			}
			if !add && msg.deviceID != "legacy-id" {
				t.Fatalf("legacy id was rotated: %q", msg.deviceID)
			}
			if add && (msg.deviceID == "" || msg.deviceID == "legacy-id") {
				t.Fatalf("new subscription did not get an independent id: %q", msg.deviceID)
			}
			if got := deviceID.Load(); got != msg.deviceID {
				t.Fatalf("request id = %v, message id = %q", got, msg.deviceID)
			}
			a.Update(msg)
			if add {
				if len(a.store.Subs) != 1 || a.store.Subs[0].DeviceID != msg.deviceID {
					t.Fatal("new subscription device id was not persisted")
				}
			} else if a.store.Sub(subID).DeviceID != msg.deviceID {
				t.Fatal("existing subscription device id was not persisted")
			}
		})
	}
}

func TestSubscriptionRenderRedactsURLAndControls(t *testing.T) {
	a := newStateTestApp(t)
	a.width = 80
	a.store.Subs = []*store.Subscription{{Name: "safe\x1b]0;title\a", URL: "https://example.test/token/abcd?secret=xyz"}}
	out := a.renderSubs(10)
	if strings.Contains(out, "abcd") || strings.Contains(out, "xyz") || strings.Contains(out, "\x1b]") || strings.Contains(out, "\a") {
		t.Fatalf("unsafe subscription rendering %q", out)
	}
	if !strings.Contains(out, "example.test") {
		t.Fatal("subscription host was hidden")
	}
}

func TestErrShortKeepsUTF8(t *testing.T) {
	if got := errShort(errors.New(strings.Repeat("я", 100))); !utf8.ValidString(got) {
		t.Fatalf("invalid UTF-8 in %q", got)
	}
}

func TestInvalidPartialRefreshKeepsLastGoodNodes(t *testing.T) {
	badVMess := base64.StdEncoding.EncodeToString([]byte(`{"add":"example.test","port":70000,"id":"uuid"}`))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("vless://00000000-0000-4000-8000-000000000001@example.test:443?type=tcp&security=tls#New\nvmess://" + badVMess))
	}))
	defer srv.Close()
	a := newStateTestApp(t)
	a.store.AddSubscription("test", srv.URL, []*model.Node{{Tag: "old", Outbound: []byte(`{"type":"direct"}`)}})
	msg := a.updateSubCmd()().(subFetchedMsg)
	if msg.err == nil {
		t.Fatal("partial invalid refresh succeeded")
	}
	a.Update(msg)
	if len(a.store.Nodes) != 1 || a.store.Nodes[0].Tag != "old" {
		t.Fatal("partial invalid refresh replaced last-good nodes")
	}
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

func TestSudoSessionSurvivesCoreOperationButEndsWhenTUNIsDisabled(t *testing.T) {
	a := newStateTestApp(t)
	if a.beginSudoSession() != nil {
		t.Fatal("mixed mode started sudo refresh")
	}
	a.store.TunMode = true
	seq := a.nextCoreOperation()
	_, _ = a.Update(capsGrantedMsg{seq: seq})
	ctx := a.sudoContext
	if ctx == nil || a.beginSudoSession() != nil {
		t.Fatal("authorization did not start exactly one sudo refresh session")
	}
	_ = a.startCoreCmd()
	_, next := a.Update(sudoRefreshedMsg{ctx: ctx, ok: true})
	if next == nil || a.sudoContext != ctx || a.inputActive {
		t.Fatal("core restart invalidated the TUN sudo session")
	}
	a.toggleTun()
	if ctx.Err() == nil || a.sudoContext != nil || next() != nil {
		t.Fatal("disabling TUN did not cancel the pending sudo refresh")
	}
	_, next = a.Update(sudoRefreshedMsg{ctx: ctx, ok: true})
	if next != nil || a.inputActive {
		t.Fatal("stale refresh revived the old sudo session")
	}
}

func TestExpiredSudoSessionDoesNotPromptInBackground(t *testing.T) {
	a := newStateTestApp(t)
	a.store.TunMode = true
	_ = a.beginSudoSession()
	ctx := a.sudoContext
	_, next := a.Update(sudoRefreshedMsg{ctx: ctx})
	if next != nil || a.sudoContext != nil || ctx.Err() == nil || a.inputActive {
		t.Fatal("failed refresh must end the session without prompting")
	}
	a.coreSeq = 1
	_, _ = a.Update(needSudoPromptMsg{binary: "sing-box", seq: 1})
	if !a.inputActive || !a.inputMasked {
		t.Fatal("a later TUN authorization request did not open the masked prompt")
	}
}

func TestQuitCancelsSudoRefresh(t *testing.T) {
	a := newStateTestApp(t)
	a.store.TunMode = true
	refresh := a.beginSudoSession()
	ctx := a.sudoContext
	_, _ = a.handleKey(tea.KeyMsg{Type: tea.KeyCtrlC})
	if ctx.Err() == nil || refresh() != nil {
		t.Fatal("quit did not cancel the pending sudo refresh")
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
	if waitForClashContext(context.Background(), clash.New(srv.URL, ""), 60*time.Millisecond, nil) {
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
	if !a.subscriptionAffectsTunnel("other") {
		t.Fatal("missing profile must fall back to all nodes")
	}
	a.store.Subs = []*store.Subscription{{ID: "selected"}}
	if !a.subscriptionAffectsTunnel("selected") {
		t.Fatal("active subscription must affect the tunnel")
	}
	if a.subscriptionAffectsTunnel("other") {
		t.Fatal("inactive subscription must not force a restart")
	}
}
