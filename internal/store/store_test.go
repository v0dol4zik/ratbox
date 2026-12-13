package store

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/v0dol4zik/ratbox/internal/model"
)

func TestFreshStoreAutoStarts(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.json")
	s, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if !s.AutoStart {
		t.Fatal("a fresh install must connect automatically (Throne-like)")
	}
}

func TestExistingStoreKeepsAutoStart(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "store.json")
	s, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	s.AutoStart = false
	if err := s.Save(); err != nil {
		t.Fatal(err)
	}
	s2, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if s2.AutoStart {
		t.Fatal("an existing store must keep its own autostart setting")
	}
}

func TestUpdateSubMeta(t *testing.T) {
	s, err := Load(filepath.Join(t.TempDir(), "store.json"))
	if err != nil {
		t.Fatal(err)
	}
	sub := s.AddSubscription("test", "https://example.test", nil)
	s.UpdateSubMeta(sub.ID, 100, 200, 300, 1700000000, 42)
	if sub.UploadTotal != 100 || sub.DownloadTotal != 200 || sub.TrafficTotal != 300 ||
		sub.ExpireUnix != 1700000000 || sub.LastUpdateUnix != 42 {
		t.Fatalf("meta not stored: %+v", sub)
	}
	s.UpdateSubMeta("missing", 1, 2, 3, 4, 5) // must not panic
	if err := s.Save(); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(s.path)
	if err != nil {
		t.Fatal(err)
	}
	if !contains(string(data), `"traffic_total": 300`) {
		t.Fatal("meta not persisted")
	}
}

func TestLoadRepairsDuplicateAndReservedNodeTags(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.json")
	s := &Store{
		path:      path,
		Version:   currentVersion,
		MixedPort: 12334,
		Nodes: []*model.Node{
			{ID: "first", Tag: "Test 🇷🇺 #2"},
			{ID: "second", Tag: "Test 🇷🇺 #2"},
			{ID: "selector", Tag: "ratbox"},
			{ID: "urltest", Tag: "auto"},
			{ID: "direct", Tag: "direct"},
			{ID: "empty", Tag: ""},
		},
		ActiveNodeID: "second",
	}
	if err := s.Save(); err != nil {
		t.Fatal(err)
	}

	loaded, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, n := range loaded.Nodes {
		got = append(got, n.Tag)
	}
	want := []string{
		"Test 🇷🇺 #2",
		"Test 🇷🇺 #2 #2",
		"ratbox #2",
		"auto #2",
		"direct #2",
		"node",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("repaired tags = %q, want %q", got, want)
	}
	if loaded.ActiveNodeID != "second" {
		t.Fatalf("active node changed to %q", loaded.ActiveNodeID)
	}
}

func TestSubscriptionNodesGetUniqueTagsWithinBatch(t *testing.T) {
	s, err := Load(filepath.Join(t.TempDir(), "store.json"))
	if err != nil {
		t.Fatal(err)
	}
	s.Nodes = []*model.Node{{ID: "manual", Tag: "Node"}}
	sub := s.AddSubscription("test", "https://example.test", []*model.Node{
		{Tag: "Node"},
		{Tag: "Node"},
		{Tag: "ratbox"},
	})
	assertTags(t, s.Nodes, []string{"Node", "Node #2", "Node #3", "ratbox #2"})

	// The old nodes of this subscription must not force every refreshed node
	// to acquire another suffix. Nodes outside the subscription still count.
	ReplaceSubNodes(s, sub, []*model.Node{{Tag: "Node"}, {Tag: "Node"}})
	assertTags(t, s.Nodes, []string{"Node", "Node #2", "Node #3"})

	if got := s.UniqueTag("direct"); got != "direct #2" {
		t.Fatalf("UniqueTag(direct) = %q, want direct #2", got)
	}
}

func TestLoadRepairsMissingAndDuplicateNodeIDs(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.json")
	s := &Store{
		path:      path,
		Version:   currentVersion,
		MixedPort: 12334,
		Nodes: []*model.Node{
			{Tag: "empty"},
			{ID: "duplicate", Tag: "first"},
			{ID: "duplicate", Tag: "second"},
		},
		ActiveNodeID: "duplicate",
	}
	if err := s.Save(); err != nil {
		t.Fatal(err)
	}
	loaded, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(loaded.Nodes) != 3 {
		t.Fatalf("node count changed to %d", len(loaded.Nodes))
	}
	seen := make(map[string]bool)
	for _, n := range loaded.Nodes {
		if n.ID == "" || seen[n.ID] {
			t.Fatalf("invalid repaired id %q", n.ID)
		}
		seen[n.ID] = true
	}
	if loaded.ActiveNodeID != loaded.Nodes[1].ID {
		t.Fatalf("active id = %q, want first duplicate %q", loaded.ActiveNodeID, loaded.Nodes[1].ID)
	}
}

func TestReplaceSubNodesPreservesIdentityAndActiveSelection(t *testing.T) {
	s, err := Load(filepath.Join(t.TempDir(), "store.json"))
	if err != nil {
		t.Fatal(err)
	}
	sub := s.AddSubscription("test", "https://example.test", []*model.Node{
		{Tag: "one", Outbound: []byte(`{"type":"vmess","server":"one.example.test","server_port":443}`)},
		{Tag: "two", Outbound: []byte(`{"type":"vmess","server":"two.example.test","server_port":443}`)},
	})
	selectedID := s.Nodes[1].ID
	s.ActiveNodeID = selectedID

	ReplaceSubNodes(s, sub, []*model.Node{
		{Tag: "renamed", Outbound: []byte(`{"type":"vmess","server":"two.example.test","server_port":443}`)},
		{Tag: "one", Outbound: []byte(`{"type":"vmess","server":"one.example.test","server_port":443}`)},
	})
	if s.ActiveNodeID != selectedID {
		t.Fatalf("active id = %q, want preserved %q", s.ActiveNodeID, selectedID)
	}
	active := s.Node(selectedID)
	if active == nil || active.Tag != "renamed" {
		t.Fatalf("selected node was not matched by identity: %#v", active)
	}

	ReplaceSubNodes(s, sub, []*model.Node{{Tag: "other", Outbound: []byte(`{"type":"direct"}`)}})
	if s.ActiveNodeID != "" {
		t.Fatalf("removed active node left stale id %q", s.ActiveNodeID)
	}
}

func TestManualNodesAndPinnedSubscriptionInvariants(t *testing.T) {
	s, err := Load(filepath.Join(t.TempDir(), "store.json"))
	if err != nil {
		t.Fatal(err)
	}
	s.AddManualNode(&model.Node{Tag: "manual"})
	s.AddManualNode(&model.Node{Tag: "manual"})
	if len(s.Nodes) != 2 || s.Nodes[0].ID == "" || s.Nodes[1].ID == "" || s.Nodes[0].ID == s.Nodes[1].ID {
		t.Fatalf("invalid manual nodes: %#v", s.Nodes)
	}
	if s.ActiveNodeID != s.Nodes[0].ID {
		t.Fatalf("first manual node was not selected")
	}
	s.RemoveNode(s.Nodes[0].ID)
	if len(s.Nodes) != 1 {
		t.Fatalf("removing one manual node left %d", len(s.Nodes))
	}

	sub := s.AddSubscription("test", "https://example.test", nil)
	s.ActiveSubID = sub.ID
	s.RemoveSubscription(sub.ID)
	if s.ActiveSubID != "" {
		t.Fatalf("stale active subscription %q", s.ActiveSubID)
	}
}

func assertTags(t *testing.T, nodes []*model.Node, want []string) {
	t.Helper()
	got := make([]string, 0, len(nodes))
	for _, n := range nodes {
		got = append(got, n.Tag)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("tags = %q, want %q", got, want)
	}
}

func contains(s, sub string) bool {
	return len(s) >= len(sub) && (s == sub || indexOf(s, sub) >= 0)
}

func indexOf(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}

func TestRepairPersistsBeforeReadOnlySnapshot(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.json")
	if err := os.WriteFile(path, []byte(`{"nodes":[{"tag":"auto"}],"active_sub_id":"missing"}`), 0600); err != nil {
		t.Fatal(err)
	}
	st, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	again, err := ReadSnapshot(path)
	if err != nil {
		t.Fatal(err)
	}
	if again.Nodes[0].ID == "" || again.Nodes[0].ID != st.Nodes[0].ID || again.Nodes[0].Tag == "auto" || again.ActiveSubID != "" {
		t.Fatal("repairs were not durable")
	}
}

func TestDuplicateRefreshReservesExactMatch(t *testing.T) {
	var s Store
	node := func(tag string) *model.Node { return &model.Node{Tag: tag, Outbound: []byte(`{"type":"direct"}`)} }
	sub := s.AddSubscription("first", "https://example.test/a", []*model.Node{node("A"), node("B")})
	s.AddManualNode(node("manual"))
	selected := s.Nodes[0].ID
	s.ActiveNodeID = selected
	ReplaceSubNodes(&s, sub, []*model.Node{node("C"), node("A")})
	if s.Nodes[1].ID != selected || s.ActiveNodeID != selected || s.Nodes[2].Tag != "manual" {
		t.Fatal("renamed duplicate displaced an exact match or changed group order")
	}
}

func TestPendingDeviceSurvivesFailedImport(t *testing.T) {
	const raw = "https://example.test/feed"
	path := filepath.Join(t.TempDir(), "store.json")
	s, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	id, err := s.BindDeviceID(raw, "")
	if err != nil {
		t.Fatal(err)
	}
	s, err = Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if id == "" || s.PendingDeviceID(raw) != id || s.PendingDeviceID(raw+"2") != "" {
		t.Fatal("pending registration was lost or shared")
	}
	if s.AddSubscription("fixture", raw, nil).DeviceID != id || s.PendingDeviceID(raw) != "" {
		t.Fatal("pending registration was not transferred")
	}
}

func TestRepeatedNamesSkipReservedSuffixes(t *testing.T) {
	var s Store
	nodes := []*model.Node{{Tag: "node #2"}, {Tag: "node"}, {Tag: "node"}, {Tag: "node #3"}, {Tag: "node"}}
	s.AddSubscription("test", "https://example.test", nodes)
	for i, want := range []string{"node #2", "node", "node #3", "node #3 #2", "node #4"} {
		if nodes[i].Tag != want {
			t.Fatalf("node %d = %q, want %q", i, nodes[i].Tag, want)
		}
	}
}
