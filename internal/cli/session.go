package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"github.com/v0dol4zik/ratbox/internal/core/clash"
	"github.com/v0dol4zik/ratbox/internal/core/process"
	"github.com/v0dol4zik/ratbox/internal/model"
	"github.com/v0dol4zik/ratbox/internal/store"
	"github.com/v0dol4zik/ratbox/internal/textutil"
)

const controlFile = "control.sock"

type stateView struct {
	State       string `json:"state"`
	MixedPort   int    `json:"mixed_port"`
	SavedTUN    bool   `json:"saved_tun"`
	ActiveSubID string `json:"active_subscription_id,omitempty"`
	SavedNodeID string `json:"saved_node_id,omitempty"`
	Proxy       string `json:"proxy,omitempty"`
	Selection   string `json:"selection,omitempty"`
}

func savedState(s *store.Store, state string) stateView {
	return stateView{
		State: state, MixedPort: s.MixedPort, SavedTUN: s.TunMode,
		ActiveSubID: textutil.Safe(s.ActiveSubID), SavedNodeID: textutil.Safe(s.ActiveNodeID),
	}
}

func (v stateView) print(o output) error {
	if v.State == "running" {
		return o.line(v, "CLI proxy listening on %s (TUN off; selection: %s)\n", v.Proxy, v.Selection)
	}
	return o.line(v, "State: %s | Saved mixed port: %d | Saved TUN: %t\n", v.State, v.MixedPort, v.SavedTUN)
}

func unsupervisedCore(dir string) bool {
	for _, root := range []string{dir, runtimePath(dir)} {
		for _, name := range []string{"core", "core-test"} {
			if process.CorePresent(filepath.Join(root, name)) {
				return true
			}
		}
	}
	return false
}

func status(ctx context.Context, dir, path string, o output) error {
	busy, err := lockHeld(dir)
	if err != nil {
		return err
	}
	state := "idle"
	if busy {
		var running stateView
		if err := controlRequest(ctx, dir, http.MethodGet, "/status", &running); err == nil && running.State == "running" {
			return running.print(o)
		}
		// The lock is held by the TUI, a one-shot CLI command or a CLI
		// session still starting. None of these imply a running core.
		state = "busy"
	} else if unsupervisedCore(dir) {
		state = "orphaned"
	}
	s, err := store.ReadSnapshot(path)
	if err != nil {
		return err
	}
	return savedState(s, state).print(o)
}

func stop(ctx context.Context, dir string, o output) error {
	busy, err := lockHeld(dir)
	if err != nil {
		return err
	}
	if !busy {
		if unsupervisedCore(dir) {
			return errors.New("core found without a supervisor, no CLI session to stop")
		}
		return errors.New("no foreground CLI session")
	}
	if err := controlRequest(ctx, dir, http.MethodPost, "/stop", nil); err != nil {
		return errors.New("no reachable foreground CLI session; stop the TUI from its own terminal")
	}
	return o.line(map[string]string{"state": "stopping"}, "CLI shutdown requested.\n")
}

func runtimePath(dir string) string { return filepath.Join(dir, "cli") }

func privateRuntime(dir string) (string, error) {
	path := runtimePath(dir)
	if err := os.Mkdir(path, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return "", err
	}
	info, err := os.Lstat(path)
	if err != nil {
		return "", err
	}
	if !info.IsDir() || info.Mode().Perm()&0o077 != 0 {
		return "", errors.New("CLI runtime directory must be private and not a symlink")
	}
	return path, nil
}

func controlRequest(ctx context.Context, dir, method, endpoint string, response any) error {
	dialer := &net.Dialer{}
	transport := &http.Transport{DisableKeepAlives: true, DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return dialer.DialContext(ctx, "unix", filepath.Join(runtimePath(dir), controlFile))
	}}
	client := &http.Client{Transport: transport, Timeout: time.Second, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	req, err := http.NewRequestWithContext(ctx, method, "http://ratbox"+endpoint, nil)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if response == nil && resp.StatusCode == http.StatusAccepted {
		return nil
	}
	if response != nil && resp.StatusCode == http.StatusOK {
		return json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(response)
	}
	return errors.New("unexpected CLI control response")
}

// listenControl must be called with the shared instance lock held. A crashed
// supervisor may have left its socket pathname behind, but never a live
// supervisor holding this same lock.
func listenControl(path string) (*net.UnixListener, error) {
	if len(path) >= 108 {
		return nil, errors.New("CLI socket path too long, shorten XDG_DATA_HOME")
	}
	info, err := os.Lstat(path)
	switch {
	case err == nil:
		if info.Mode()&os.ModeSocket == 0 {
			return nil, errors.New("CLI control path is not a socket")
		}
		if err := os.Remove(path); err != nil {
			return nil, err
		}
	case !errors.Is(err, os.ErrNotExist):
		return nil, err
	}
	return net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
}

func startOptions(s *store.Store, id string) (process.StartOptions, error) {
	nodes := s.ProfileNodes()
	if len(nodes) == 0 {
		return process.StartOptions{}, errors.New("no nodes in the active profile")
	}
	target := nodes[0]
	for _, n := range nodes {
		if s.ActiveNodeID != "" && n.ID == s.ActiveNodeID {
			target = n
			break
		}
	}
	if id != "" {
		target = nodeByID(nodes, id)
		if target == nil {
			return process.StartOptions{}, errors.New("node ID not found in the active profile; see ratbox nodes")
		}
	}
	// Headless start is intentionally mixed-only. No host TUN, sudo or
	// remote rule set downloads, regardless of saved TUI settings.
	return process.StartOptions{Nodes: nodes, ActiveTag: target.Tag, Auto: id == "" && s.AutoMode}, nil
}

func start(ctx context.Context, s *store.Store, dir, id string, o output) (retErr error) {
	opts, err := startOptions(s, id)
	if err != nil {
		return err
	}
	if s.MixedPort < 1 || s.MixedPort > 65535 {
		return errors.New("saved mixed port is invalid")
	}
	runtime, err := privateRuntime(dir)
	if err != nil {
		return err
	}
	l, err := listenControl(filepath.Join(runtime, controlFile))
	if err != nil {
		return fmt.Errorf("CLI control socket: %w", err)
	}
	defer l.Close()

	mgr := process.NewManager(process.Config{Binary: s.CoreBinary, MixedPort: s.MixedPort, DataDir: filepath.Join(runtime, "core")})
	_, err = startCore(ctx, mgr, opts)
	defer func() { retErr = errors.Join(retErr, mgr.Stop()) }()
	if err != nil {
		return err
	}

	v := savedState(s, "running")
	v.Proxy = net.JoinHostPort("127.0.0.1", strconv.Itoa(s.MixedPort))
	v.Selection = textutil.Safe(opts.ActiveTag)
	if opts.Auto {
		v.Selection = process.AutoTag
	}
	return serveSession(ctx, l, mgr.Done(), v, o)
}

func serveSession(ctx context.Context, l net.Listener, coreDone <-chan struct{}, v stateView, o output) error {
	stopping, cancel := context.WithCancel(ctx)
	defer cancel()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /status", func(w http.ResponseWriter, _ *http.Request) {
		select {
		case <-stopping.Done():
			http.Error(w, "stopping", http.StatusServiceUnavailable)
		case <-coreDone:
			http.Error(w, "stopped", http.StatusServiceUnavailable)
		default:
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(v)
		}
	})
	mux.HandleFunc("POST /stop", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusAccepted)
		cancel()
	})
	server := &http.Server{Handler: mux, ReadHeaderTimeout: time.Second, ReadTimeout: time.Second, WriteTimeout: time.Second}
	server.SetKeepAlivesEnabled(false)
	serveErr := make(chan error, 1)
	go func() { serveErr <- server.Serve(l) }()
	defer func() {
		shutdown, stop := context.WithTimeout(context.Background(), time.Second)
		defer stop()
		if server.Shutdown(shutdown) != nil {
			_ = server.Close()
		}
	}()
	if err := v.print(o); err != nil {
		return err
	}
	select {
	case <-stopping.Done():
		return nil
	case <-coreDone:
		if stopping.Err() != nil {
			return nil
		}
		return errors.New("sing-box exited unexpectedly")
	case err := <-serveErr:
		return fmt.Errorf("CLI control server: %w", err)
	}
}

// Callers must stop the manager on both success and failure: readiness can
// fail after launch. Don't expose raw core/API errors.
func startCore(parent context.Context, mgr *process.Manager, opts process.StartOptions) (*clash.Client, error) {
	if err := parent.Err(); err != nil {
		return nil, err
	}
	if err := mgr.Start(opts); err != nil {
		return nil, errors.New("could not launch sing-box; check the core binary and local configuration")
	}
	c := clash.New(mgr.Controller(), mgr.Secret())
	ctx, cancel := context.WithTimeout(parent, 5*time.Second)
	defer cancel()
	for {
		if _, err := c.VersionContext(ctx); err == nil {
			break
		}
		select {
		case <-mgr.Done():
			return nil, errors.New("sing-box exited before readiness; check the configuration and local port")
		case <-ctx.Done():
			if parent.Err() != nil {
				return nil, parent.Err()
			}
			return nil, errors.New("sing-box control API did not become ready")
		case <-time.After(100 * time.Millisecond):
		}
	}
	tag := opts.ActiveTag
	if opts.Auto {
		tag = process.AutoTag
	}
	if tag != "" {
		if err := c.SelectContext(ctx, process.SelectorTag, tag); err != nil {
			return nil, errors.New("could not select the requested node")
		}
	}
	return c, nil
}

func nodeByID(nodes []*model.Node, id string) *model.Node {
	for _, n := range nodes {
		if n.ID == id {
			return n
		}
	}
	return nil
}

type testRow struct {
	nodeView
	OK      bool `json:"ok"`
	DelayMS *int `json:"delay_ms,omitempty"`
}

func (r testRow) print(o output) error {
	if !r.OK {
		return o.printf("%s  %s  failed\n", r.ID, r.Name)
	}
	return o.printf("%s  %s  %d ms\n", r.ID, r.Name, *r.DelayMS)
}

func testNodes(ctx context.Context, s *store.Store, dir, id string, all bool, o output) (retErr error) {
	nodes := s.ProfileNodes()
	if !all {
		n := nodeByID(nodes, id)
		if n == nil {
			return errors.New("node ID not found in the active profile; see ratbox nodes")
		}
		nodes = []*model.Node{n}
	}
	if len(nodes) == 0 {
		return errors.New("no nodes in the active profile")
	}
	runtime, err := privateRuntime(dir)
	if err != nil {
		return err
	}
	mgr, err := process.NewTestManager(s.CoreBinary, filepath.Join(runtime, "core-test"))
	if err != nil {
		return err
	}
	api, err := startCore(ctx, mgr, process.StartOptions{Nodes: nodes})
	defer func() { retErr = errors.Join(retErr, mgr.Stop()) }()
	if err != nil {
		return err
	}
	rows := measureNodes(ctx, nodes, api.ProbeDelay)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err := o.write(rows, func() error {
		return printRows(o, rows, "No nodes.", testRow.print)
	}); err != nil {
		return err
	}
	for _, row := range rows {
		if !row.OK {
			return errors.New("one or more latency probes failed")
		}
	}
	return nil
}

func measureNodes(ctx context.Context, nodes []*model.Node, delay func(context.Context, string) (int, error)) []testRow {
	rows := make([]testRow, len(nodes))
	sem := make(chan struct{}, clash.MaxConcurrentProbes)
	var wg sync.WaitGroup
	for i, n := range nodes {
		if ctx.Err() != nil {
			break
		}
		select {
		case <-ctx.Done():
			wg.Wait()
			return rows
		case sem <- struct{}{}:
		}
		wg.Go(func() {
			defer func() { <-sem }()
			ms, err := delay(ctx, n.Tag)
			row := testRow{nodeView: showNode(n)}
			if err == nil && ms >= 0 {
				row.OK = true
				row.DelayMS = &ms
			}
			rows[i] = row
		})
	}
	wg.Wait()
	return rows
}
