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
