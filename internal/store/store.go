// Package store persists ratbox configuration: subscriptions, nodes and settings.
package store

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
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

	Subs         []*Subscription `json:"subs"`
	Nodes        []*model.Node   `json:"nodes"`
	ActiveNodeID string          `json:"active_node_id"`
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
		s.repairNodeIDs()
		s.repairNodeTags()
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
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.path)
}

func NewID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// EnsureDeviceID returns the persistent device identifier, generating and
// saving one on first use.
func (s *Store) EnsureDeviceID() (string, error) {
	if s.DeviceID != "" {
		return s.DeviceID, nil
	}
	s.DeviceID = NewID()
	if err := s.Save(); err != nil {
		return "", err
	}
	return s.DeviceID, nil
}

// AddSubscription adds a new subscription and its nodes.
func (s *Store) AddSubscription(name, subURL string, nodes []*model.Node) *Subscription {
	sub := &Subscription{ID: NewID(), Name: textutil.Safe(name), URL: subURL}
	if sub.Name == "" {
		sub.Name = "sub-" + sub.ID[:6]
	}
	s.Subs = append(s.Subs, sub)
	ReplaceSubNodes(s, sub, nodes)
	return sub
}

// ReplaceSubNodes removes all nodes of the subscription and appends new ones,
// assigning tags that are unique across both remaining and incoming nodes.
func ReplaceSubNodes(s *Store, sub *Subscription, nodes []*model.Node) {
	old := s.NodesOfSub(sub.ID)
	matched := make([]bool, len(old))
	for _, n := range nodes {
		// Prefer an exact name+identity match, then allow a provider rename.
		// Tracking matched entries also keeps duplicate outbounds distinct.
		idx := findMatchingNode(old, matched, n, true)
		if idx < 0 {
			idx = findMatchingNode(old, matched, n, false)
		}
		if idx >= 0 {
			n.ID = old[idx].ID
			matched[idx] = true
		} else {
			n.ID = NewID()
		}
	}

	seen := reservedNodeTags()
	kept := s.Nodes[:0]
	for _, n := range s.Nodes {
		if n.SubID != sub.ID {
			kept = append(kept, n)
			seen[n.Tag] = true
		}
	}
	s.Nodes = kept
	for _, n := range nodes {
		n.Tag = uniqueNodeTag(n.Tag, seen)
		n.SubID = sub.ID
		s.Nodes = append(s.Nodes, n)
	}
	if s.ActiveNodeID != "" && s.Node(s.ActiveNodeID) == nil {
		s.ActiveNodeID = ""
	}
}

func findMatchingNode(old []*model.Node, matched []bool, node *model.Node, sameTag bool) int {
	identity := node.Identity()
	for i, candidate := range old {
		if matched[i] || candidate.Identity() != identity {
			continue
		}
		if sameTag && candidate.Tag != node.Tag {
			continue
		}
		return i
	}
	return -1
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
		seen[n.Tag] = true
	}
	return uniqueNodeTag(tag, seen)
}

// repairNodeTags makes stores written by older versions safe to load. The
// generated config uses Node.Tag as the outbound tag, so duplicates and the
// three tags reserved by BuildConfig prevent sing-box from starting.
func (s *Store) repairNodeTags() {
	seen := reservedNodeTags()
	for _, n := range s.Nodes {
		if n == nil {
			continue
		}
		n.Tag = uniqueNodeTag(n.Tag, seen)
	}
}

func (s *Store) repairNodeIDs() {
	seen := make(map[string]bool, len(s.Nodes))
	for _, n := range s.Nodes {
		if n == nil {
			continue
		}
		if n.ID == "" || seen[n.ID] {
			n.ID = NewID()
		}
		seen[n.ID] = true
	}
}

func reservedNodeTags() map[string]bool {
	return map[string]bool{
		"ratbox": true, // main selector
		"auto":   true, // urltest group
		"direct": true, // direct outbound
	}
}

func uniqueNodeTag(tag string, seen map[string]bool) string {
	tag = textutil.Safe(tag)
	if tag == "" {
		tag = "node"
	}
	if !seen[tag] {
		seen[tag] = true
		return tag
	}
	for i := 2; ; i++ {
		candidate := fmt.Sprintf("%s #%d", tag, i)
		if !seen[candidate] {
			seen[candidate] = true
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
