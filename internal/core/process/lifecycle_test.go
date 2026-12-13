package process

import (
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/v0dol4zik/ratbox/internal/model"
)

func TestControllerExcludesInbounds(t *testing.T) {
	addr, _, err := freeController()
	if err != nil {
		t.Fatal(err)
	}
	_, raw, _ := net.SplitHostPort(addr)
	port, _ := strconv.Atoi(raw)
	other, _, err := freeController(port)
	if err != nil || other == addr {
		t.Fatal("controller collided with an inbound")
	}
}

func TestExactOrphanCommand(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sing-box.json")
	for _, cmd := range []string{"run", "check", "format"} {
		args := []string{"sing-box", cmd, "-c", path, ""}
		if matchesCore(args, path) != (cmd == "run") || matchesCore(args, path+".other") {
			t.Fatal("incorrect child command match")
		}
	}
}

func TestRejectInvalidCoreAndOutbound(t *testing.T) {
	dir := t.TempDir()
	regular := filepath.Join(dir, "fixture")
	if err := os.WriteFile(regular, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{regular, dir} {
		if _, err := ResolveBinaryPath(name); err == nil {
			t.Error("non-executable core accepted")
		}
	}
	for _, raw := range []string{"null", "{}"} {
		opts := StartOptions{Nodes: []*model.Node{{Tag: "fixture", Outbound: []byte(raw)}}}
		if _, err := BuildConfig(opts, 12334, "127.0.0.1:12335", "test", dir); err == nil {
			t.Error("invalid outbound accepted")
		}
	}
}

func TestExitedCoreDrainsLogsAndRemovesConfig(t *testing.T) {
	dir := t.TempDir()
	stub := filepath.Join(dir, "fixture")
	if err := os.WriteFile(stub, []byte("#!/bin/sh\nprintf '%1100000s\\nfinal line\\n' x >&2\n"), 0700); err != nil {
		t.Fatal(err)
	}
	mgr, err := NewTestManager(stub, dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := mgr.Start(StartOptions{Nodes: []*model.Node{{Tag: "fixture", Outbound: []byte(`{"type":"direct"}`)}}}); err != nil {
		t.Fatal(err)
	}
	defer mgr.Stop()
	select {
	case <-mgr.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("stderr stalled process")
	}
	lines := mgr.Logs()
	if len(lines) != 3 || len(lines[0]) > 1<<20 || !strings.Contains(lines[1], "final line") {
		t.Fatal("lost stderr after long line")
	}
	if _, err := os.Stat(filepath.Join(dir, "sing-box.json")); !os.IsNotExist(err) {
		t.Fatal("config remained on disk")
	}
}

func TestDefaultRouteMetricsAndResolverName(t *testing.T) {
	dev, err := defaultUplink([]byte(`[{"dev":"lo"},{"dev":"down","flags":["linkdown"]},{"dev":"second","metric":100},{"dev":"first","metric":5}]`))
	if err != nil || dev != "first" {
		t.Fatal("wrong uplink")
	}
	if firstDNSAddress("Link 1: 192.0.2.1#resolver.example.test") != "192.0.2.1" {
		t.Fatal("named resolver ignored")
	}
}
