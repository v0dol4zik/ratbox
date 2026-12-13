package tui

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/muesli/termenv"

	"github.com/v0dol4zik/ratbox/internal/core/clash"
	"github.com/v0dol4zik/ratbox/internal/core/process"
	"github.com/v0dol4zik/ratbox/internal/model"
	"github.com/v0dol4zik/ratbox/internal/store"
)

func testNodes() []*model.Node {
	return []*model.Node{
		{ID: "a", Tag: "Alpha", Outbound: json.RawMessage(`{"type":"vless","server":"192.0.2.1","server_port":443}`)},
		{ID: "b", Tag: "Beta", Outbound: json.RawMessage(`{"type":"trojan","server":"192.0.2.2","server_port":443}`)},
	}
}

func testApp(nodes []*model.Node, activeID string) *App {
	s := &store.Store{Nodes: nodes, ActiveNodeID: activeID}
	return New(s, process.NewManager(process.Config{}))
}

func TestRenderNodesCursorAndActiveMarkers(t *testing.T) {
	a := testApp(testNodes(), "a")
	a.running = true
	a.width, a.height = 80, 12
	a.nodeIdx = 1
	lines := strings.Split(a.renderNodes(10), "\n")
	if !strings.Contains(lines[1], "●") || strings.Contains(lines[1], "›") {
		t.Fatalf("active row must have a marker but no cursor: %q", lines[1])
	}
	if !strings.Contains(lines[2], "›") || strings.Contains(lines[2], "●") {
		t.Fatalf("cursor must not imply a live selection: %q", lines[2])
	}
	a.nodeIdx = 0
	if row := strings.Split(a.renderNodes(10), "\n")[1]; !strings.Contains(row, "›") || !strings.Contains(row, "●") {
		t.Fatalf("active node under cursor needs both markers: %q", row)
	}
}

func TestRenderLiveSelectorWinsOverRememberedMode(t *testing.T) {
	a := testApp(testNodes(), "a")
	a.width, a.running, a.store.AutoMode = 80, true, true
	a.selectorNow, a.autoNow = process.AutoTag, "Beta"
	if got := strings.Split(a.renderNodes(10), "\n")[2]; !strings.Contains(got, "●") {
		t.Fatalf("auto target lost its marker: %q", got)
	}
	if !strings.Contains(a.renderHeader(), "Auto → Beta") {
		t.Fatal("header does not name the live auto target")
	}
	a.selectorNow = "Alpha"
	if !strings.Contains(a.renderHeader(), "Via Alpha") {
		t.Fatal("manual selector override is still shown as auto")
	}
	a.resetClient()
	if a.selectorNow != "" || a.autoNow != "" {
		t.Fatal("new session inherits the old selector")
	}
}

func TestRenderNodesCursorBarAlwaysVisible(t *testing.T) {
	a := testApp(testNodes(), "a")
	a.running = true
	a.width, a.height = 80, 12
	a.nodeIdx = 1 // cursor on Beta, away from the active Alpha
	out := a.renderNodes(10)
	for _, line := range strings.Split(out, "\n") {
		if strings.Contains(line, "Beta") {
			if lipgloss.Width(line) != 80 {
				t.Fatalf("the cursor row must always be a full-width bar, got %d", lipgloss.Width(line))
			}
			return
		}
	}
	t.Fatal("cursor row not rendered")
}

func TestRenderNodesStoppedCoreHollowMarker(t *testing.T) {
	a := testApp(testNodes(), "a")
	a.running = false
	a.width, a.height = 80, 12
	a.nodeIdx = 1 // cursor on Beta: Alpha renders as a plain remembered row
	out := a.renderNodes(10)
	for _, line := range strings.Split(out, "\n") {
		if strings.Contains(line, "Alpha") {
			if strings.Contains(line, "●") {
				t.Fatal("the filled marker must not render while the core is stopped")
			}
			if !strings.Contains(line, "○") {
				t.Fatal("the hollow remembered-node marker is missing")
			}
			if strings.Contains(line, "›") {
				t.Fatal("the remembered node must not look like the cursor")
			}
			return
		}
	}
	t.Fatal("row missing")
}

func testKey(r rune) tea.KeyMsg {
	return tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}}
}

func TestSweepPendingMarkerHidesStaleResults(t *testing.T) {
	a := testApp(testNodes(), "a")
	a.width, a.height = 80, 12
	a.nodeIdx = 1
	// a sweep is in flight: even the already-known latency stays hidden
	a.beginTestSweep([]string{"Alpha", "Beta"})
	a.latency["Alpha"] = 42
	out := a.renderNodes(10)
	if strings.Contains(out, "42") {
		t.Fatal("a stale latency leaked while the sweep is running")
	}
	if !strings.Contains(out, "…") {
		t.Fatal("the static pending marker is missing from the latency column")
	}
	for _, line := range strings.Split(out, "\n") {
		if strings.Contains(line, "Beta") && lipgloss.Width(line) != 80 {
			t.Fatalf("pending state must keep the cursor bar full-width, got %d", lipgloss.Width(line))
		}
	}
}

func TestDelaySweepCompletionClearsTesting(t *testing.T) {
	a := testApp(testNodes(), "")
	a.width = 60
	a.latency["Alpha"], a.latency["Beta"] = 20, 33
	sweep := a.beginTestSweep([]string{"Alpha", "Beta"})
	a.status = "testing " + strings.Repeat("界", 100)
	_, _ = a.Update(delayMsg{tag: "Alpha", ms: 42, sweep: sweep})
	_, _ = a.Update(delayMsg{tag: "Alpha", ms: 999, sweep: sweep})
	footer := a.renderFooter()
	if !strings.Contains(footer, "1/2") {
		t.Fatalf("footer does not show live sweep progress: %q", footer)
	}
	if strings.Contains(footer, "✓") {
		t.Fatal("an unfinished sweep must not show a success checkmark")
	}
	lines := strings.Split(a.renderNodes(10), "\n")
	if !strings.Contains(lines[1], "42 ms") || strings.Contains(lines[1], "…") || strings.Contains(lines[1], "20 ms") {
		t.Fatalf("completed probe must show its fresh result: %q", lines[1])
	}
	if !strings.Contains(lines[2], "…") || strings.Contains(lines[2], "33 ms") {
		t.Fatalf("unfinished probe must show only the pending marker: %q", lines[2])
	}

	_, _ = a.Update(delayMsg{tag: "Beta", ms: 12, sweep: sweep})
	if len(a.testing) != 0 {
		t.Fatalf("the sweep must clear pending markers once all nodes answered, left %v", a.testing)
	}
	if a.latency["Alpha"] != 42 || a.latency["Beta"] != 12 {
		t.Fatal("the result was not recorded")
	}
	if footer := a.renderFooter(); !strings.Contains(footer, "✓") || !strings.Contains(footer, "tested 2") {
		t.Fatalf("the completed sweep did not show its final summary: %q", footer)
	}
}

func TestCancelledSweepKeepsLastCompleteResults(t *testing.T) {
	a := testApp(testNodes(), "")
	a.latency["Alpha"] = 20
	sweep := a.beginTestSweep([]string{"Alpha", "Beta"})
	ctx := a.testContext
	_, _ = a.Update(delayMsg{tag: "Alpha", ms: 42, sweep: sweep})
	a.cancelTestSweep()
	_, _ = a.Update(delayMsg{tag: "Beta", ms: 12, sweep: sweep})
	if ctx.Err() != context.Canceled || a.testInFlight() {
		t.Fatal("cancellation did not end the sweep")
	}
	if a.latency["Alpha"] != 20 || len(a.latency) != 1 {
		t.Fatalf("cancelled sweep published partial results: %v", a.latency)
	}
	if got, _ := a.nodeLatency("Alpha"); got != "20 ms" {
		t.Fatalf("cancelled sweep did not restore the previous result: %q", got)
	}
}

func TestTemporaryCoreProbesStreamProgress(t *testing.T) {
	unblock := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/proxies/Beta/delay" {
			select {
			case <-unblock:
			case <-req.Context().Done():
				return
			}
		}
		_, _ = fmt.Fprint(w, `{"delay":42}`)
	}))
	defer server.Close()
	a := testApp(testNodes(), "")
	sweep := a.beginTestSweep([]string{"Alpha", "Beta"})
	defer a.cancelTestSweep()
	a.tempActive = true
	ctx, sem := a.testContext, a.dSem
	if cap(sem) != 10 {
		t.Fatalf("probe limit = %d, want 10", cap(sem))
	}
	results := make(chan delayMsg, 2)
	go func() {
		defer close(results)
		probeTempCore(ctx, clash.New(server.URL, ""), []string{"Alpha", "Beta"}, sweep, 0, results, sem)
	}()
	first, ok := nextDelayResult(results)().(delayMsg)
	if !ok || first.tag != "Alpha" || first.err != nil {
		t.Fatalf("expected a successful first result while Beta is blocked: %v", first)
	}
	_, next := a.Update(first)
	if next == nil || !strings.Contains(a.renderFooter(), "1/2") || len(a.latency) != 0 {
		t.Fatal("temporary-core sweep did not report progress without committing partial results")
	}
	if got, _ := a.nodeLatency("Alpha"); got != "42 ms" {
		t.Fatalf("temporary-core probe result was not shown as soon as it arrived: %q", got)
	}
	close(unblock)
	_, _ = a.Update(next())
	if a.testInFlight() || a.latency["Alpha"] != 42 || a.latency["Beta"] != 42 {
		t.Fatal("completed temporary-core sweep did not publish both results")
	}
}

func TestLatencyTestDispatch(t *testing.T) {
	tests := []struct {
		name      string
		running   bool
		key       rune
		wantTotal int
	}{
		{name: "running single", running: true, key: 't', wantTotal: 1},
		{name: "running all", running: true, key: 'a', wantTotal: 2},
		{name: "stopped single", key: 't', wantTotal: 1},
		{name: "stopped all", key: 'a', wantTotal: 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("XDG_DATA_HOME", t.TempDir())
			a := testApp(testNodes(), "")
			if tt.running {
				// Only command construction is exercised; no network request is run.
				a.client = clash.New("http://127.0.0.1:1", "")
			}
			_, cmd := a.handleKey(testKey(tt.key))
			if cmd == nil {
				t.Fatal("test key did not schedule any work")
			}
			if a.testTotal != tt.wantTotal || len(a.testing) != tt.wantTotal {
				t.Fatalf("wrong sweep membership: total=%d pending=%v", a.testTotal, a.testing)
			}
			if a.testSeq == 0 {
				t.Fatal("the sweep has no operation id")
			}
			if tt.running {
				if a.tempActive {
					t.Fatal("a running-core test must not schedule a temporary core")
				}
				if tt.key == 'a' {
					batch, ok := cmd().(tea.BatchMsg)
					if !ok || len(batch) != len(a.store.Nodes) {
						t.Fatalf("test all must dispatch one probe per node, got %#v", cmd())
					}
				}
			} else if !a.tempActive {
				t.Fatal("a stopped-core test must schedule its temporary core")
			}
		})
	}
}

func TestLatencySweepRejectsRepeatedKeys(t *testing.T) {
	a := testApp(testNodes(), "")
	a.client = clash.New("http://127.0.0.1:1", "")
	_, cmd := a.handleKey(testKey('a'))
	if cmd == nil {
		t.Fatal("initial sweep was not scheduled")
	}
	sweep, status := a.testSeq, a.status
	for _, key := range []rune{'t', 'a', 'T'} {
		_, repeated := a.handleKey(testKey(key))
		if repeated != nil {
			t.Fatalf("%q scheduled overlapping work", key)
		}
		if a.testSeq != sweep || a.testDone != 0 || a.testTotal != 2 || a.status != status {
			t.Fatalf("%q reset the active sweep", key)
		}
	}
}

func TestStaleSweepMessagesIgnored(t *testing.T) {
	a := testApp(testNodes(), "")
	a.client = clash.New("http://127.0.0.1:1", "")
	_, _ = a.handleKey(testKey('a'))
	oldSweep := a.testSeq
	_, _ = a.Update(delayMsg{tag: "Alpha", ms: 42, sweep: oldSweep})
	_, _ = a.Update(delayMsg{tag: "Beta", ms: 12, sweep: oldSweep})

	_, _ = a.handleKey(testKey('a'))
	if a.testSeq == oldSweep {
		t.Fatal("a new sweep reused the old operation id")
	}
	_, _ = a.Update(delayMsg{tag: "Alpha", ms: 999, sweep: oldSweep})
	_, _ = a.Update(tempCoreMsg{err: errors.New("stale bootstrap failure"), sweep: oldSweep})
	if a.testDone != 0 || a.latency["Alpha"] != 42 || len(a.testing) != 2 {
		t.Fatalf("stale messages changed the active sweep: done=%d latency=%d pending=%v", a.testDone, a.latency["Alpha"], a.testing)
	}
}

func TestTempCoreFailureEndsSweep(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	a := testApp(testNodes(), "")
	a.store.CoreBinary = filepath.Join(t.TempDir(), "missing-sing-box")
	_, cmd := a.handleKey(testKey('a'))
	sweep := a.testSeq
	batch, ok := cmd().(tea.BatchMsg)
	if !ok || len(batch) != 2 {
		t.Fatal("temporary core must schedule a worker and a result reader")
	}
	failure, ok := batch[0]().(tempCoreMsg)
	if !ok || failure.sweep != sweep || failure.err == nil {
		t.Fatal("missing binary did not produce a scoped bootstrap error")
	}
	if msg := batch[1](); msg != nil {
		t.Fatal("result reader did not close when bootstrap failed")
	}
	_, _ = a.Update(failure)
	if a.tempActive || len(a.testing) != 0 {
		t.Fatal("a temporary-core bootstrap failure left the sweep pending")
	}
	if !a.statusErr || !strings.Contains(a.status, "test core:") {
		t.Fatalf("bootstrap failure was not surfaced: %q", a.status)
	}
	_, _ = a.Update(delayMsg{tag: "Alpha", ms: 42, sweep: sweep})
	if _, ok := a.latency["Alpha"]; ok {
		t.Fatal("a result arriving after bootstrap failure changed latency state")
	}
}

func TestRenderHeaderResponsive(t *testing.T) {
	if _, transparent := headerStyle.GetBackground().(lipgloss.NoColor); !transparent {
		t.Fatal("header must use the terminal background, not a gray panel")
	}
	a := testApp(testNodes(), "a")
	a.running = true
	a.startedAt = time.Now()
	a.store.MixedPort = 12334
	a.store.TunMode = true
	a.tunIngress = "verified"
	a.store.Subs = []*store.Subscription{{ID: "sub", Name: "Personal"}}
	a.store.ActiveSubID = "sub"
	for _, width := range []int{60, 120} {
		a.width = width
		lines := strings.Split(a.renderHeader(), "\n")
		if len(lines) != 2 {
			t.Fatalf("width %d: header must have two lines, got %d", width, len(lines))
		}
		for _, line := range lines {
			if got := lipgloss.Width(line); got != width {
				t.Fatalf("width %d: header line width = %d", width, got)
			}
		}
		if width == 60 && strings.Contains(lines[1], "Profile:") {
			t.Fatal("compact header must omit the secondary profile field")
		}
		if width == 120 && !strings.Contains(lines[1], "Profile: Personal") {
			t.Fatal("wide header lost its profile field")
		}
	}
}

func TestRenderTabsActiveBackground(t *testing.T) {
	a := testApp(testNodes(), "")
	out := a.renderTabs()
	if !strings.Contains(out, tabActiveStyle.Render(" 1 Nodes ")) {
		t.Fatal("active tab does not use the accented background style")
	}
}

func TestNodeLayoutShowsOnlyCursorDetailsAtWideWidths(t *testing.T) {
	a := testApp(testNodes(), "a")
	a.store.Nodes[1].SubID = "sub"
	a.store.Subs = []*store.Subscription{{ID: "sub", Name: "Demo subscription"}}
	a.nodeIdx = 1
	for _, width := range []int{60, 80} {
		a.width = width
		out := a.renderNodes(10)
		if strings.Contains(out, "NODE DETAILS") || strings.Contains(out, "192.0.2.") {
			t.Fatalf("width %d: compact node list displays an address", width)
		}
		if hasProtocol := strings.Contains(out, "PROTOCOL"); hasProtocol != (width == 80) {
			t.Fatalf("width %d: unexpected protocol column: %v", width, hasProtocol)
		}
	}
	a.width = 120
	out := a.renderNodes(10)
	if !strings.Contains(out, "NODE DETAILS") || !strings.Contains(out, "192.0.2.2:443") ||
		!strings.Contains(out, "Demo subscription") || strings.Contains(out, "192.0.2.1") {
		t.Fatalf("details must belong to the cursor, not the live node: %q", out)
	}
	if short := a.renderNodes(3); strings.Contains(short, "NODE DETAILS") {
		t.Fatal("details should not open on short terminals")
	}
}

func TestRenderNodesScrollIndicatorsKeepCursor(t *testing.T) {
	nodes := make([]*model.Node, 8)
	for i := range nodes {
		nodes[i] = &model.Node{ID: fmt.Sprint(i), Tag: fmt.Sprintf("Node-%d", i),
			Outbound: json.RawMessage(`{"type":"vless","server":"node.example.test","server_port":443}`)}
	}
	a := testApp(nodes, "")
	a.width = 80
	a.nodeIdx = 4
	out := a.renderNodes(5) // one header, three nodes, one scroll line
	if !strings.Contains(out, "3–5 of 8 nodes") {
		t.Fatalf("missing scroll context: %q", out)
	}
	for _, line := range strings.Split(out, "\n") {
		if strings.Contains(line, "Node-4") && lipgloss.Width(line) == 80 {
			return
		}
	}
	t.Fatal("the cursor row was not kept visible as a full-width bar")
}

func TestTrafficUsageBar(t *testing.T) {
	if got := trafficUsageBar(50, 100, 10); got != "█████░░░░░" {
		t.Fatalf("50%% bar = %q", got)
	}
	if got := trafficUsageBar(150, 100, 10); got != "██████████" {
		t.Fatalf("over-limit bar must be capped: %q", got)
	}
	view, _ := subQuota(&store.Subscription{TrafficTotal: 100, UploadTotal: 40, DownloadTotal: 10}, 10)
	if !strings.Contains(view, "[█████░░░░░]") {
		t.Fatalf("subscription metadata has no traffic bar: %q", view)
	}
}

func TestRenderLogsLevelColorAndFollowState(t *testing.T) {
	prefix := "2026-12-01 12:00:00 "
	line := prefix + "ERROR synthetic failure"
	want := dimStyle.Render(prefix) + errStyle.Bold(true).Render("ERROR") + normalStyle.Render(" synthetic failure")
	if got := colorLogLine(line); got != want {
		t.Fatalf("log coloring must affect timestamp and level only: %q", got)
	}

	a := testApp(testNodes(), "")
	a.width, a.height, a.view = 80, 11, ViewLogs
	for i := 0; i < 10; i++ {
		a.mgr.LogDiagnostic(fmt.Sprintf("synthetic message %d", i))
	}
	if out := a.renderLogs(4); !strings.Contains(out, "Following") || !strings.Contains(out, "message 9") {
		t.Fatal("logs should open at the tail")
	}
	a.handleKey(testKey('g'))
	a.mgr.LogDiagnostic("tail only")
	if out := a.renderLogs(4); !strings.Contains(out, "Paused") ||
		!strings.Contains(out, "message 0") || strings.Contains(out, "tail only") {
		t.Fatal("scrolling back must pause the viewport even as new lines arrive")
	}
	a.handleKey(testKey('G'))
	a.mgr.LogDiagnostic("newest")
	if out := a.renderLogs(4); !strings.Contains(out, "Following") || !strings.Contains(out, "newest") {
		t.Fatal("jump to end must follow subsequent log lines")
	}
	if got := colorLogLine("proxy name contains ERROR in the middle"); got != "proxy name contains ERROR in the middle" {
		t.Fatalf("message text must not be styled as a log level: %q", got)
	}
}

func TestConfigGroupsAndKeepsShortViewportCursor(t *testing.T) {
	a := testApp(testNodes(), "")
	a.width = 60
	out := a.renderSettings(12)
	if !strings.Contains(out, "NETWORK") || !strings.Contains(out, "STARTUP") ||
		strings.Index(out, "Local proxy port") > strings.Index(out, "STARTUP") ||
		strings.Index(out, "Start on launch") < strings.Index(out, "STARTUP") {
		t.Fatalf("settings are not grouped by purpose: %q", out)
	}
	a.setIdx = setCoreBinary
	lines := strings.Split(a.renderSettings(2), "\n")
	if len(lines) != 2 || !strings.Contains(lines[1], "›") || !strings.Contains(lines[1], "Core binary") {
		t.Fatalf("short settings viewport lost its cursor: %q", lines)
	}
}

func TestHelpOpensAndCloses(t *testing.T) {
	a := testApp(testNodes(), "")
	a.width, a.height = 80, 24
	_, cmd := a.handleKey(testKey('?'))
	if cmd != nil || !a.helpActive {
		t.Fatal("? did not open keyboard help")
	}
	if out := a.View(); !strings.Contains(out, "Keyboard help") || !strings.Contains(out, "test node · test all") {
		t.Fatal("help screen is missing key bindings")
	}
	_, _ = a.handleKey(tea.KeyMsg{Type: tea.KeyEsc})
	if a.helpActive {
		t.Fatal("esc did not close keyboard help")
	}
}

func TestInputDialogMasksAndFitsLongUnicodeInput(t *testing.T) {
	a := testApp(testNodes(), "")
	a.width = 60
	a.beginPasswordInput("sudo password: ", nil)
	a.inputBuf = "secret"
	out := a.renderInputDialog()
	if strings.Contains(out, "secret") || !strings.Contains(out, "******") {
		t.Fatal("password dialog did not mask its input")
	}
	if !strings.Contains(out, "TUN authorization") || !strings.Contains(out, "enter confirm · esc cancel") {
		t.Fatal("input panel is missing its shared title or hints")
	}
	a.beginInput("Add node", "share link or subscription url: ", nil)
	a.inputBuf = strings.Repeat("界", 50) + "tail"
	out = a.renderInputDialog()
	if !strings.Contains(out, "tail") {
		t.Fatal("long input must keep its tail next to the cursor")
	}
	for _, line := range strings.Split(out, "\n") {
		if got := lipgloss.Width(line); got > 60 {
			t.Fatalf("input panel line is %d cells wide at width 60", got)
		}
	}
}

func TestViewFitsResponsiveWidths(t *testing.T) {
	for _, width := range []int{32, 60, 80, 120} {
		for _, view := range []int{ViewNodes, ViewSubs, ViewLogs, ViewSettings} {
			t.Run(fmt.Sprintf("width_%d_view_%d", width, view), func(t *testing.T) {
				nodes := testNodes()
				nodes[0].Tag = "Alpha-" + strings.Repeat("界", 20)
				a := testApp(nodes, "a")
				a.width, a.height, a.view = width, 24, view
				a.running, a.startedAt = true, time.Now()
				a.store.MixedPort = 12334
				a.store.TunMode = true
				a.tunIngress = "verified"
				a.store.Subs = []*store.Subscription{{
					ID: "sub", Name: "Personal-" + strings.Repeat("long-", 20),
					URL:          "https://example.test/" + strings.Repeat("x", 100),
					TrafficTotal: 100, UploadTotal: 50,
				}}
				a.store.ActiveSubID = "sub"
				a.store.CoreBinary = "/opt/" + strings.Repeat("sing-box-", 12)
				a.mgr.LogDiagnostic("synthetic log " + strings.Repeat("detail ", 30))
				for _, height := range []int{8, 12, 24} {
					a.height = height
					lines := strings.Split(a.View(), "\n")
					if len(lines) != height {
						t.Fatalf("view is %d rows tall, want %d", len(lines), height)
					}
					for _, line := range lines {
						if got := lipgloss.Width(line); got > width {
							t.Fatalf("line is %d cells wide at width %d: %q", got, width, line)
						}
					}
				}
			})
		}
	}
}

func TestTerminalPalette(t *testing.T) {
	// Exercise actual escape sequences even when go test runs without a TTY.
	oldProfile, oldDark := lipgloss.ColorProfile(), lipgloss.HasDarkBackground()
	t.Cleanup(func() {
		lipgloss.SetColorProfile(oldProfile)
		lipgloss.SetHasDarkBackground(oldDark)
	})
	a := testApp(testNodes(), "a")
	a.width, a.height, a.running = 120, 24, true
	a.latency["Alpha"] = 320
	a.latency["Beta"] = -1
	a.store.Subs = []*store.Subscription{{ID: "fixture", Name: "Example"}}
	a.mgr.LogDiagnostic("fixture")
	for _, profile := range []termenv.Profile{termenv.ANSI, termenv.ANSI256, termenv.TrueColor, termenv.Ascii} {
		lipgloss.SetColorProfile(profile)
		for _, dark := range []bool{false, true} {
			lipgloss.SetHasDarkBackground(dark)
			var screen strings.Builder
			for _, view := range []int{ViewNodes, ViewSubs, ViewLogs, ViewSettings} {
				a.view = view
				screen.WriteString(a.View())
			}
			screen.WriteString(a.renderInputDialog())
			screen.WriteString(a.renderHelp(24))
			a.nodeIdx = 1
			screen.WriteString(a.renderNodes(8)) // expose the slow result off the cursor
			a.nodeIdx = 0
			out := screen.String()
			if profile == termenv.Ascii {
				if strings.Contains(out, "\x1b[") {
					t.Fatal("plain output contains terminal styling")
				}
				continue
			}
			if strings.Contains(out, "38;") || strings.Contains(out, "48;") {
				t.Fatalf("%s, dark=%t: extended color bypasses terminal theme", profile.Name(), dark)
			}
			for _, code := range []string{"31m", "32m", "33m", "36m", "90m"} {
				if !strings.Contains(out, code) {
					t.Errorf("%s, dark=%t: missing ANSI code %s", profile.Name(), dark, code)
				}
			}
			if !strings.Contains(out, "\x1b[7;36m") || rowCell("failed", errStyle, true) != focusStyle.Render("failed") {
				t.Fatal("focus must use one inverted terminal accent across all cells")
			}
		}
	}
}
