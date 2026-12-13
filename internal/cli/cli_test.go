package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/v0dol4zik/ratbox/internal/model"
	"github.com/v0dol4zik/ratbox/internal/store"
	"github.com/v0dol4zik/ratbox/internal/sub"
)

func run(t *testing.T, input string, args ...string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	err := Run(t.Context(), args, strings.NewReader(input), &out)
	return out.String(), err
}

func TestReadOnlyAndManualImport(t *testing.T) {
	root := t.TempDir()
	t.Setenv("XDG_DATA_HOME", root)
	path := filepath.Join(root, "ratbox", "store.json")
	for _, cmd := range []string{"nodes", "subs"} {
		out, err := run(t, "", cmd, "--json")
		if err != nil || out != "[]\n" {
			t.Fatalf("%s: %q, %v", cmd, out, err)
		}
	}
	out, err := run(t, "", "status", "--json")
	if err != nil || !strings.Contains(out, `"state":"idle"`) {
		t.Fatalf("status: %q, %v", out, err)
	}
	if _, err := os.Stat(filepath.Dir(path)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("read commands created data dir: %v", err)
	}

	const link = "trojan://dummy-password@node.example.test:443#Example%20node"
	for i := range 2 {
		out, err := run(t, link+"\n", "add-node", "--json", "-")
		if err != nil {
			t.Fatal(err)
		}
		var row nodeView
		wantName := "Example node"
		if i > 0 {
			wantName += " #2"
		}
		if err := json.Unmarshal([]byte(out), &row); err != nil || row.ID == "" || row.Name != wantName {
			t.Fatalf("unexpected result: %q (%v)", out, err)
		}
		if strings.Contains(out, "dummy-password") || strings.Contains(out, "example.test") {
			t.Fatalf("sensitive fields in output: %q", out)
		}
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	lock, err := Lock(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if _, err := run(t, "", "add-node", link); !errors.Is(err, errBusy) {
		t.Fatalf("expected busy write error, got %v", err)
	}
	if _, err := run(t, "", "start"); !errors.Is(err, errBusy) {
		t.Fatalf("expected busy start error, got %v", err)
	}
	if out, err := run(t, "", "status", "--json"); err != nil || !strings.Contains(out, `"state":"busy"`) {
		t.Fatalf("status with lock: %q, %v", out, err)
	}
	if _, err := run(t, "", "stop"); err == nil {
		t.Fatal("stop should not act on a lock without a CLI supervisor")
	}
	out, err = run(t, "", "nodes", "--json")
	var rows []nodeView
	if err != nil || json.Unmarshal([]byte(out), &rows) != nil || len(rows) != 2 || rows[0].ID == rows[1].ID {
		t.Fatalf("nodes with lock: %q, %v", out, err)
	}
	after, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatal("store changed with lock held")
	}
}

func TestArgumentsAndPrivacy(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	for _, args := range [][]string{
		{"credential-in-unknown-command"},
		{"add-node", "--credential-in-flag"},
		{"add-node", "invalid://credential-in-link"},
		{"add-sub", "file:///credential-in-url"},
		{"test", "--all", "credential-in-arg"},
	} {
		out, err := run(t, "", args...)
		if err == nil || strings.Contains(err.Error()+out, "credential-in") {
			t.Fatalf("expected safe failure, got %q, %v", out, err)
		}
	}
	if _, err := run(t, strings.Repeat("a", (64<<10)+1), "add-node", "-"); err == nil || !strings.Contains(err.Error(), "too long") {
		t.Fatalf("expected oversize input to fail, got %v", err)
	}
}

func TestStartOptionsKeepHeadlessStartMixedOnly(t *testing.T) {
	s := &store.Store{
		TunMode: true, AutoMode: true, RoutingProfile: 1, ActiveSubID: "a", ActiveNodeID: "outside",
		Subs: []*store.Subscription{{ID: "a"}, {ID: "b"}},
		Nodes: []*model.Node{
			{ID: "outside", SubID: "b", Tag: "outside"},
			{ID: "inside", SubID: "a", Tag: "inside"},
			{ID: "manual", Tag: "manual"},
		},
	}
	opts, err := startOptions(s, "")
	if err != nil || opts.Tun || opts.TunAutoRedirect || opts.TunSystemSetup || opts.RoutingProfile != 0 || !opts.Auto ||
		len(opts.Nodes) != 2 || opts.ActiveTag != "inside" {
		t.Fatalf("unexpected launch options: %+v, %v", opts, err)
	}
	opts, err = startOptions(s, "manual")
	if err != nil || opts.Auto || opts.ActiveTag != "manual" {
		t.Fatalf("explicit selection did not override auto: %+v, %v", opts, err)
	}
	if _, err := startOptions(s, "outside"); err == nil {
		t.Fatal("accepted a node outside the profile")
	}
}

func TestForegroundControl(t *testing.T) {
	// A short path also works on systems with the Linux sockaddr_un limit.
	dir, err := os.MkdirTemp("", "ratbox-cli-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	lock, err := Lock(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	runtime, err := privateRuntime(dir)
	if err != nil {
		t.Fatal(err)
	}
	l, err := listenControl(filepath.Join(runtime, controlFile))
	if errors.Is(err, syscall.EPERM) {
		t.Skipf("Unix socket listener is blocked by sandbox: %v", err)
	}
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	exit := make(chan error, 1)
	v := stateView{State: "running", Proxy: "127.0.0.1:12334", Selection: strings.Repeat("x", 17000)}
	go func() {
		exit <- serveSession(ctx, l, make(chan struct{}), v, output{io.Discard, false})
	}()
	var observed stateView
	if err := controlRequest(ctx, dir, http.MethodGet, "/status", &observed); err != nil || observed != v {
		t.Fatalf("control status mismatch: %v", err)
	}
	var out bytes.Buffer
	if err := stop(ctx, dir, output{&out, true}); err != nil || !strings.Contains(out.String(), `"state":"stopping"`) {
		t.Fatalf("stop: %q, %v", out.String(), err)
	}
	select {
	case err := <-exit:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("foreground session did not exit")
	}
}

func TestMeasureNodesKeepsOrderAndBoundsConcurrency(t *testing.T) {
	nodes := make([]*model.Node, 12)
	for i := range nodes {
		tag := fmt.Sprint(i)
		nodes[i] = &model.Node{ID: tag, Tag: tag}
	}
	var mu sync.Mutex
	active, peak := 0, 0
	calls := make(map[string]int)
	full := make(chan struct{})
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	rows := measureNodes(ctx, nodes, func(ctx context.Context, tag string) (int, error) {
		mu.Lock()
		calls[tag]++
		active++
		if active == 10 && peak < 10 {
			close(full)
		}
		peak = max(active, peak)
		mu.Unlock()
		select {
		case <-full:
		case <-ctx.Done():
			return 0, ctx.Err()
		}
		mu.Lock()
		active--
		mu.Unlock()
		if tag == "2" {
			return 0, errors.New("private upstream error")
		}
		return 0, nil
	})
	if peak != 10 {
		t.Fatalf("peak simultaneous probes = %d, want 10", peak)
	}
	for i, row := range rows {
		if calls[nodes[i].Tag] != 1 {
			t.Fatalf("expected one probe per node, got %v", calls)
		}
		if row.ID != nodes[i].ID || row.OK != (i != 2) || (row.DelayMS != nil) != row.OK {
			t.Fatalf("row %d: %+v", i, row)
		}
	}
}

func TestImportAndRefreshSubscription(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.json")
	s, err := store.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	const raw = "https://panel.example.test/private-token"
	mkNode := func(tag string) *model.Node {
		return &model.Node{Tag: tag, Outbound: json.RawMessage(`{"type":"trojan","server":"example.test","server_port":443,"password":"dummy"}`)}
	}
	var out bytes.Buffer
	o := output{&out, true}
	err = importSub(t.Context(), s, false, raw, "", o, func(_ context.Context, got string, _ time.Duration, _, hwid string) (*sub.FetchResult, error) {
		if got != raw || hwid != "" {
			t.Fatal("new subscription did not use its URL or sent a device ID")
		}
		return &sub.FetchResult{
			Nodes: []*model.Node{mkNode("old name")}, Filename: "fixture",
			Info: &sub.SubscriptionInfo{Total: 100}, Skipped: 2,
		}, nil
	})
	if err != nil || len(s.Subs) != 1 || len(s.Nodes) != 1 || !strings.Contains(out.String(), `"skipped":2`) || strings.Contains(out.String(), "private-token") {
		t.Fatalf("bad import: %q, %v", out.String(), err)
	}
	target := s.Subs[0]
	target.DeviceID = "dummy-device"
	s.ActiveNodeID = s.Nodes[0].ID
	if err := s.Save(); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	err = importSub(t.Context(), s, true, target.ID, "", o, func(_ context.Context, _ string, _ time.Duration, _, _ string) (*sub.FetchResult, error) {
		return nil, errors.New("private-token")
	})
	if err == nil || strings.Contains(err.Error(), "private-token") {
		t.Fatalf("expected sanitized error, got %v", err)
	}
	after, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatal("failed refresh overwrote the store")
	}
	out.Reset()
	err = importSub(t.Context(), s, true, target.ID, "", o, func(_ context.Context, got string, _ time.Duration, _, hwid string) (*sub.FetchResult, error) {
		if got != raw || hwid != target.DeviceID {
			t.Fatal("refresh did not use the saved URL and scoped device ID")
		}
		return &sub.FetchResult{Nodes: []*model.Node{mkNode("new name")}}, nil
	})
	if err != nil || len(s.Nodes) != 1 || s.Nodes[0].Tag != "new name" || s.Nodes[0].ID != s.ActiveNodeID || s.ActiveNodeID == "" {
		t.Fatalf("refresh did not preserve selection: %v", err)
	}
	if target.TrafficTotal != 100 {
		t.Fatal("missing metadata erased quota")
	}
	if err := importSub(t.Context(), s, false, raw, "", o, nil); err == nil {
		t.Fatal("duplicate subscription accepted")
	}
	if strings.Contains(out.String(), "dummy-device") {
		t.Fatal("refresh output contained a device ID")
	}
}

// pipeListener runs the actual HTTP handlers without OS socket permissions.
type pipeListener struct {
	server net.Conn
	once   sync.Once
	closed chan struct{}
}

func (l *pipeListener) Accept() (net.Conn, error) {
	if l.server != nil {
		c := l.server
		l.server = nil
		return c, nil
	}
	<-l.closed
	return nil, net.ErrClosed
}

func (l *pipeListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}

func (l *pipeListener) Addr() net.Addr { return &net.UnixAddr{Name: "pipe", Net: "unix"} }

func TestControlStopAcknowledgedBeforeExit(t *testing.T) {
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	l := &pipeListener{server: a, closed: make(chan struct{})}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if err := b.SetDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		done <- serveSession(ctx, l, make(chan struct{}), stateView{State: "running"}, output{io.Discard, false})
	}()
	if _, err := io.WriteString(b, "POST /stop HTTP/1.1\r\nHost: ratbox\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(b), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("expected accepted, got %s", resp.Status)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("stop did not cancel the foreground session")
	}
}

func TestLongControlPath(t *testing.T) {
	if _, err := listenControl(filepath.Join(t.TempDir(), strings.Repeat("a", 108))); err == nil || !strings.Contains(err.Error(), "XDG_DATA_HOME") {
		t.Fatal("missing socket path diagnostic")
	}
}
