// Package store persists ratbox configuration: subscriptions, nodes and settings.
package store

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sync"

	"github.com/v0dol4zik/ratbox/internal/model"
	"github.com/v0dol4zik/ratbox/internal/textutil"
)

type Subscription struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	URL  string `json:"url"`
	// DeviceID is sent only to this subscription after it demands X-HWID.
	DeviceID string `json:"device_id,omitempty"`
	// Provider-side state from the subscription-userinfo header (0 = unknown).
	LastUpdateUnix int64 `json:"last_update,omitempty"`
	UploadTotal    int64 `json:"upload_total,omitempty"`
	DownloadTotal  int64 `json:"download_total,omitempty"`
	TrafficTotal   int64 `json:"traffic_total,omitempty"`
	ExpireUnix     int64 `json:"expire_unix,omitempty"`
}

// UpdateSubMeta records a successful refresh and the provider-side account
// state without touching nodes.
func (s *Store) UpdateSubMeta(id string, upload, download, total, expire, now int64) {
	sub := s.Sub(id)
	if sub == nil {
		return
	}
	sub.LastUpdateUnix = now
	sub.UploadTotal = upload
	sub.DownloadTotal = download
	sub.TrafficTotal = total
	sub.ExpireUnix = expire
}

type Store struct {
	Version        int    `json:"version"`
	MixedPort      int    `json:"mixed_port"`
	TunMode        bool   `json:"tun_mode"`
	AutoMode       bool   `json:"auto_mode"`       // select the fastest node via urltest
	RoutingProfile int    `json:"routing_profile"` // 0=global, 1=RU bypass
	CoreBinary     string `json:"core_binary"`     // optional path to sing-box binary
	AutoStart      bool   `json:"autostart"`
	// DeviceID is the legacy global identifier. New requests use the scoped
	// Subscription.DeviceID; this value is only a migration fallback.
	DeviceID string `json:"device_id,omitempty"`

	// A service may bind an ID before it sends a usable response. Key pending
	// registrations by a digest so an incomplete import need not store the URL.
	PendingIDs   map[string]string `json:"pending_device_ids,omitempty"`
	Subs         []*Subscription   `json:"subs"`
	Nodes        []*model.Node     `json:"nodes"`
	ActiveNodeID string            `json:"active_node_id"`
	// ActiveSubID pins the tunnel to one subscription's nodes ("profile");
	// empty = all nodes from every subscription
	ActiveSubID string `json:"active_sub_id"`

	mu   sync.Mutex
	path string
}

const currentVersion = 1

func DefaultDirs() (dataDir, coreDir string, err error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", "", err
	}
	dataDir = filepath.Join(home, ".local", "share", "ratbox")
	if xdg := os.Getenv("XDG_DATA_HOME"); xdg != "" {
		dataDir = filepath.Join(xdg, "ratbox")
	}
	return dataDir, filepath.Join(dataDir, "bin"), nil
}

func DefaultPath() (string, error) {
	dataDir, _, err := DefaultDirs()
	if err != nil {
		return "", err
	}
	return filepath.Join(dataDir, "store.json"), nil
}

// Load opens (or creates) the store located at path.
func Load(path string) (*Store, error) {
	return load(path, true)
}

// ReadSnapshot reads an atomic store snapshot without creating a missing store.
// It omits write-time repairs so legacy rows never display ephemeral IDs.
func ReadSnapshot(path string) (*Store, error) {
	return load(path, false)
}

func load(path string, writable bool) (*Store, error) {
	s := &Store{path: path, Version: currentVersion, MixedPort: 12334}
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			// Fresh install behaves like Throne: the core connects on its own
			// at the next launch once nodes exist. Existing stores keep their
			// own setting.
			s.AutoStart = true
			if !writable {
				return s, nil
			}
			if err := s.Save(); err != nil {
				return nil, err
			}
			return s, nil
		}
		return nil, err
	}
	if err := json.Unmarshal(data, s); err != nil {
		return nil, fmt.Errorf("store: corrupted %s: %w", path, err)
	}
	if s.MixedPort == 0 {
		s.MixedPort = 12334
	}
	if s.Version == 0 {
		s.Version = currentVersion
	}
	for _, sub := range s.Subs {
		if sub == nil {
			return nil, fmt.Errorf("store: null subscription")
		}
		sub.Name = textutil.Safe(sub.Name)
	}
	for _, n := range s.Nodes {
		if n == nil {
			return nil, fmt.Errorf("store: null node")
		}
	}
	if writable {
		dirty := s.repairNodeIDs()
		dirty = s.repairNodeTags() || dirty
		if s.ActiveSubID != "" && s.Sub(s.ActiveSubID) == nil {
			s.ActiveSubID = ""
			dirty = true
		}
		if n := s.Node(s.ActiveNodeID); s.ActiveNodeID != "" && (n == nil || !s.InProfile(n)) {
			s.ActiveNodeID = ""
			dirty = true
		}
		if dirty {
			if err := s.Save(); err != nil {
				return nil, fmt.Errorf("save store repairs: %w", err)
			}
		}
	}
	return s, nil
}

// Save atomically writes the store file.
func (s *Store) Save() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o755); err != nil {
		return err
	}
	if s.path == "" {
		return fmt.Errorf("store path is empty")
	}
	f, err := os.CreateTemp(filepath.Dir(s.path), ".store-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, writeErr := f.Write(data)
	if err := f.Close(); err != nil {
		return err
	}
	if writeErr != nil {
		return writeErr
	}
	return os.Rename(f.Name(), s.path)
}

func NewID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func deviceKey(raw string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(raw))) }

func (s *Store) PendingDeviceID(raw string) string { return s.PendingIDs[deviceKey(raw)] }

// BindDeviceID persists a registration before any request can claim a slot.
func (s *Store) BindDeviceID(raw, id string) (string, error) {
	undo := s.Checkpoint()
	device := s.PendingDeviceID(raw)
	if id != "" {
		sub := s.Sub(id)
		if sub == nil || sub.URL != raw {
			return "", fmt.Errorf("subscription changed")
		}
		if sub.DeviceID != "" {
			return sub.DeviceID, nil
		}
		device = s.DeviceID
		if device == "" {
			device = NewID()
		}
		sub.DeviceID = device
	} else if device == "" {
		device = NewID()
		if s.PendingIDs == nil {
			s.PendingIDs = make(map[string]string)
		}
		s.PendingIDs[deviceKey(raw)] = device
	}
	if err := s.Save(); err != nil {
		undo()
		return "", err
	}
	return device, nil
}

// Checkpoint captures collection edits on the event loop. Published nodes
// are immutable. Replacement creates new nodes and never edits old ones.
func (s *Store) Checkpoint() func() {
	nodes := slices.Clone(s.Nodes)
	subs := slices.Clone(s.Subs)
	for i, sub := range subs {
		c := *sub
		subs[i] = &c
	}
	active, pinned := s.ActiveNodeID, s.ActiveSubID
	pending := maps.Clone(s.PendingIDs)
	return func() {
		s.Nodes, s.Subs, s.ActiveNodeID, s.ActiveSubID, s.PendingIDs = nodes, subs, active, pinned, pending
	}
}

func (s *Store) SubByURL(raw string) *Subscription {
	for _, sub := range s.Subs {
		if sub.URL == raw {
			return sub
		}
	}
	return nil
}

func (s *Store) InProfile(n *model.Node) bool {
	return n.SubID == "" || n.SubID == s.ActiveSubID || s.ActiveSubID == "" || s.Sub(s.ActiveSubID) == nil
}

func (s *Store) ProfileNodes() []*model.Node {
	if s.ActiveSubID == "" || s.Sub(s.ActiveSubID) == nil {
		return slices.Clone(s.Nodes)
	}
	var nodes []*model.Node
	for _, n := range s.Nodes {
		if n.SubID == "" || n.SubID == s.ActiveSubID {
			nodes = append(nodes, n)
		}
	}
	return nodes
}

// AddSubscription adds a new subscription and its nodes.
func (s *Store) AddSubscription(name, subURL string, nodes []*model.Node) *Subscription {
	sub := &Subscription{ID: NewID(), Name: textutil.Safe(name), URL: subURL, DeviceID: s.PendingDeviceID(subURL)}
	delete(s.PendingIDs, deviceKey(subURL))
	if sub.Name == "" {
		sub.Name = "sub-" + sub.ID[:6]
	}
	s.Subs = append(s.Subs, sub)
	ReplaceSubNodes(s, sub, nodes)
	return sub
}

// ReplaceSubNodes reserves all exact matches before assigning IDs to renamed
// nodes. Each outbound is canonicalized once, including duplicate groups.
func ReplaceSubNodes(s *Store, sub *Subscription, nodes []*model.Node) {
	type key struct{ identity, tag string }
	exact := make(map[key][]string)
	remaining := make(map[string][]string)
	seen := reservedNodeTags()
	insert := len(s.Nodes)
	kept := make([]*model.Node, 0, len(s.Nodes)+len(nodes))
	for _, n := range s.Nodes {
		if n.SubID != sub.ID {
			kept = append(kept, n)
			seen[n.Tag] = 2
			continue
		}
		insert = min(insert, len(kept))
		k := key{n.Identity(), n.Tag}
		exact[k] = append(exact[k], n.ID)
		remaining[k.identity] = append(remaining[k.identity], n.ID)
	}
	used := make(map[string]bool)
	ids := make([]string, len(nodes))
	for i, n := range nodes {
		n.SubID, n.ID = sub.ID, ""
		n.Tag = uniqueNodeTag(n.Tag, seen)
		ids[i] = n.Identity()
		k := key{ids[i], n.Tag}
		if q := exact[k]; len(q) > 0 {
			n.ID = q[0]
			used[n.ID] = true
			exact[k] = q[1:]
		}
	}
	for i, n := range nodes {
		if n.ID != "" {
			continue
		}
		q := remaining[ids[i]]
		for len(q) > 0 && used[q[0]] {
			q = q[1:]
		}
		if len(q) == 0 {
			n.ID = NewID()
		} else {
			n.ID = q[0]
			q = q[1:]
		}
		remaining[ids[i]] = q
	}
	s.Nodes = slices.Insert(kept, insert, nodes...)
	if s.Node(s.ActiveNodeID) == nil {
		s.ActiveNodeID = ""
	}
}

// ClearSubscription removes all nodes of the subscription but keeps the
// subscription itself (its url), so a later update re-imports them.
func (s *Store) ClearSubscription(id string) {
	if s.ActiveSubID == id {
		s.ActiveSubID = ""
	}
	var nodes []*model.Node
	for _, n := range s.Nodes {
		if n.SubID != id {
			nodes = append(nodes, n)
		} else if n.ID == s.ActiveNodeID {
			s.ActiveNodeID = ""
		}
	}
	s.Nodes = nodes
}

// RenameSubscription renames a subscription (display only).
func (s *Store) RenameSubscription(id, name string) {
	if sub := s.Sub(id); sub != nil {
		sub.Name = textutil.Safe(name)
	}
}

// RemoveSubscription deletes a subscription and its nodes.
func (s *Store) RemoveSubscription(id string) {
	if s.ActiveSubID == id {
		s.ActiveSubID = ""
	}
	var subs []*Subscription
	for _, sub := range s.Subs {
		if sub.ID == id {
			continue
		}
		subs = append(subs, sub)
	}
	s.Subs = subs
	var nodes []*model.Node
	for _, n := range s.Nodes {
		if n.SubID != id {
			nodes = append(nodes, n)
		} else if n.ID == s.ActiveNodeID {
			s.ActiveNodeID = ""
		}
	}
	s.Nodes = nodes
}

// RemoveNode removes a node by id.
func (s *Store) RemoveNode(id string) {
	var nodes []*model.Node
	for _, n := range s.Nodes {
		if n.ID != id {
			nodes = append(nodes, n)
		} else if n.ID == s.ActiveNodeID {
			s.ActiveNodeID = ""
		}
	}
	s.Nodes = nodes
}

func (s *Store) Node(id string) *model.Node {
	if id == "" {
		return nil
	}
	for _, n := range s.Nodes {
		if n.ID == id {
			return n
		}
	}
	return nil
}

// AddManualNode appends a share-link node with the same invariants as nodes
// loaded from disk: a stable unique id, a unique tag and no subscription.
func (s *Store) AddManualNode(node *model.Node) {
	node.ID = NewID()
	node.Tag = s.UniqueTag(node.Tag)
	node.SubID = ""
	s.Nodes = append(s.Nodes, node)
	if s.ActiveNodeID == "" {
		s.ActiveNodeID = node.ID
	}
}

func (s *Store) Sub(id string) *Subscription {
	for _, sub := range s.Subs {
		if sub.ID == id {
			return sub
		}
	}
	return nil
}

func (s *Store) SubName(id string) string {
	if sub := s.Sub(id); sub != nil {
		return sub.Name
	}
	return "manual"
}

// UniqueTag returns a tag that cannot collide with nodes or generated
// selector, urltest and direct outbounds.
func (s *Store) UniqueTag(tag string) string {
	seen := reservedNodeTags()
	for _, n := range s.Nodes {
		seen[n.Tag] = 2
	}
	return uniqueNodeTag(tag, seen)
}

// repairNodeTags makes stores written by older versions safe to load. The
// generated config uses Node.Tag as the outbound tag, so duplicates and the
// three tags reserved by BuildConfig prevent sing-box from starting.
func (s *Store) repairNodeTags() bool {
	dirty := false
	seen := reservedNodeTags()
	for _, n := range s.Nodes {
		if n == nil {
			continue
		}
		tag := uniqueNodeTag(n.Tag, seen)
		dirty = dirty || tag != n.Tag
		n.Tag = tag
	}
	return dirty
}

func (s *Store) repairNodeIDs() bool {
	dirty := false
	seen := make(map[string]bool, len(s.Nodes))
	for _, n := range s.Nodes {
		if n == nil {
			continue
		}
		if n.ID == "" || seen[n.ID] {
			n.ID = NewID()
			dirty = true
		}
		seen[n.ID] = true
	}
	return dirty
}

// A nonzero value reserves the name and records the next suffix to try.
// A large subscription may contain thousands of nodes with the same label.
func reservedNodeTags() map[string]int {
	return map[string]int{"ratbox": 2, "auto": 2, "direct": 2}
}

func uniqueNodeTag(tag string, next map[string]int) string {
	tag = textutil.Safe(tag)
	if tag == "" {
		tag = "node"
	}
	if next[tag] == 0 {
		next[tag] = 2
		return tag
	}
	for i := next[tag]; ; i++ {
		candidate := fmt.Sprintf("%s #%d", tag, i)
		if next[candidate] == 0 {
			next[tag] = i + 1
			next[candidate] = 2
			return candidate
		}
	}
}

func (s *Store) NodesOfSub(id string) []*model.Node {
	var out []*model.Node
	for _, n := range s.Nodes {
		if n.SubID == id {
			out = append(out, n)
		}
	}
	return out
}
