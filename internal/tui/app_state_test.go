package tui

import (
	"path/filepath"
	"testing"

	tea "github.com/charmbracelet/bubbletea"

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
