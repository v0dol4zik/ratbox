package tui

import (
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/charmbracelet/lipgloss"

	"github.com/v0dol4zik/ratbox/internal/core/process"
	"github.com/v0dol4zik/ratbox/internal/model"
	"github.com/v0dol4zik/ratbox/internal/store"
	"github.com/v0dol4zik/ratbox/internal/textutil"
)

func (a *App) View() string {
	if a.width == 0 {
		return "loading…"
	}
	bodyHeight := a.bodyHeight()
	var body string
	switch a.view {
	case ViewNodes:
		body = a.renderNodes(bodyHeight)
	case ViewSubs:
		body = a.renderSubs(bodyHeight)
	case ViewLogs:
		body = a.renderLogs(bodyHeight)
	case ViewSettings:
		body = a.renderSettings(bodyHeight)
	}
	if a.helpActive {
		body = a.renderHelp(bodyHeight)
	}
	// Keep status and key hints anchored even on sparse tabs.
	lines := strings.Split(body, "\n")
	if len(lines) > bodyHeight {
		lines = lines[:bodyHeight]
	}
	body = strings.Join(lines, "\n") + strings.Repeat("\n", bodyHeight-len(lines))
	rule := dimStyle.Render(strings.Repeat("─", a.width))
	// For terminals too short for all the chrome, keep the body and footer.
	if a.height > 0 && a.height < 4+a.footerHeight()+1 {
		all := strings.Split(body+"\n"+a.renderFooter(), "\n")
		return strings.Join(all[max(0, len(all)-a.height):], "\n")
	}
	return strings.Join([]string{a.renderHeader(), a.renderTabs(), rule, body, a.renderFooter()}, "\n")
}

func (a *App) bodyHeight() int {
	if a.height < 5+a.footerHeight() {
		return max(1, a.height-a.footerHeight())
	}
	return max(1, a.height-4-a.footerHeight())
}

type headerSegment struct {
	text  string
	style lipgloss.Style
}

// renderSegments fits plain-text segments before styling them, so truncation
// never cuts an ANSI escape sequence or a double-width rune.
func renderSegments(width int, separator string, segments []headerSegment) string {
	if width <= 0 {
		width = 80
	}
	var b strings.Builder
	for i, segment := range segments {
		if segment.text == "" {
			continue
		}
		if b.Len() > 0 {
			remaining := width - lipgloss.Width(b.String())
			if remaining <= lipgloss.Width(separator) {
				break
			}
			b.WriteString(dimStyle.Render(separator))
		}
		remaining := width - lipgloss.Width(b.String())
		if remaining <= 0 {
			break
		}
		text := segment.text
		truncated := lipgloss.Width(text) > remaining
		if truncated {
			text = TruncateVisible(text, remaining)
		}
		b.WriteString(segment.style.Render(text))
		if truncated || i == len(segments)-1 {
			break
		}
	}
	return b.String()
}

func (a *App) renderHeader() string {
	width := maxInt(1, a.width)
	coreState, stateStyle := "○ Core stopped", dimStyle
	switch {
	case a.starting:
		coreState, stateStyle = "… Core starting", warnStyle
	case a.running:
		coreState = "● Core running"
		stateStyle = okStyle
	}
	first := []headerSegment{{"ratbox", titleStyle}, {coreState, stateStyle}}
	if a.store.TunMode {
		tunText, tunStyle := "TUN enabled", dimStyle
		if a.running {
			switch a.tunIngress {
			case "checking":
				tunText, tunStyle = "TUN checking", warnStyle
			case "verified":
				tunText, tunStyle = "TUN ingress OK", okStyle
			case "warning":
				tunText, tunStyle = "TUN unverified", warnStyle
			}
		}
		first = append(first, headerSegment{tunText, tunStyle})
	}

	target := "No node selected"
	liveTag, liveAuto := a.liveTarget()
	switch {
	case a.running && a.selectorStale:
		target = "Selector unavailable"
	case liveAuto && liveTag != "":
		target = "Auto → " + cleanTag(liveTag)
	case liveTag != "":
		target = "Via " + cleanTag(liveTag)
	case a.store.AutoMode:
		target = "Mode: Auto"
	default:
		if n := a.store.Node(a.store.ActiveNodeID); n != nil {
			target = "Next: " + cleanTag(n.Tag)
		}
	}
	profile := "All nodes"
	if a.store.ActiveSubID != "" {
		profile = textutil.Safe(a.store.SubName(a.store.ActiveSubID))
	}
	second := []headerSegment{{TruncateVisible(target, maxInt(12, width/2)), normalStyle}}
	if width >= 68 {
		second = append(second, headerSegment{"Profile: " + TruncateVisible(profile, width/5), dimStyle})
	}
	if a.store.RoutingProfile == process.ProfileRUBypass {
		second = append(second, headerSegment{"RU→direct", warnStyle})
	}
	if width >= 58 {
		second = append(second, headerSegment{fmt.Sprintf("Proxy :%d", a.store.MixedPort), dimStyle})
	}
	if width >= 100 && a.running && !a.startedAt.IsZero() {
		second = append(second, headerSegment{"Up " + humanUptime(a.startedAt), dimStyle})
	}
	if width >= 112 && a.running {
		second = append(second, headerSegment{"Total " + humanBytes(a.traffic.UploadTotal+a.traffic.DownloadTotal), dimStyle})
	}
	leftWidth := width
	var traffic string
	if a.running && width >= 60 {
		rates := fmt.Sprintf("↑ %s/s  ↓ %s/s", humanBytes(a.rateUp), humanBytes(a.rateDown))
		if w := lipgloss.Width(rates); width-w >= 38 {
			traffic = dimStyle.Render(rates)
			leftWidth -= w + 2
		} else {
			second = append(second, headerSegment{rates, dimStyle})
		}
	}
	line1 := renderSegments(leftWidth, "  ", first)
	if traffic != "" {
		line1 += strings.Repeat(" ", width-lipgloss.Width(line1)-lipgloss.Width(traffic)) + traffic
	}
	line2 := renderSegments(width, "  ", second)
	return headerStyle.Width(width).MaxWidth(width).Render(line1) + "\n" +
		headerStyle.Width(width).MaxWidth(width).Render(line2)
}

// liveTarget reports the selector target, not a connectivity verdict.
func (a *App) liveTarget() (tag string, auto bool) {
	if !a.running || a.starting || a.selectorStale {
		return "", false
	}
	if a.selectorNow != "" {
		if a.selectorNow == process.AutoTag {
			return a.autoNow, true
		}
		return a.selectorNow, false
	}
	if !a.store.AutoMode {
		if n := a.store.Node(a.store.ActiveNodeID); n != nil {
			return n.Tag, false
		}
	}
	return "", false
}

func (a *App) renderTabs() string {
	names := []string{"Nodes", "Subs", "Logs", "Config"}
	var parts []string
	for i, name := range names {
		if a.width > 0 && a.width < 36 {
			name = name[:1]
		}
		label := fmt.Sprintf(" %d %s ", i+1, name)
		if a.view == i {
			parts = append(parts, tabActiveStyle.Render(label))
			continue
		}
		parts = append(parts, dimStyle.Render(label))
	}
	tabs := strings.Join(parts, " ")
	if a.width > 0 {
		return normalStyle.MaxWidth(a.width).Render(tabs)
	}
	return tabs
}

func (a *App) renderSettings(height int) string {
	width := a.renderWidth()
	var lines []string
	focus := 0
	for i := 0; i < settingsRows; i++ {
		switch i {
		case setTun:
			lines = append(lines, titleStyle.Render("NETWORK"))
		case setAutostart:
			lines = append(lines, titleStyle.Render("STARTUP"))
		}
		var name, value string
		valueStyle := normalStyle
		switch i {
		case setTun:
			name, value = "System tunnel", onOff(a.store.TunMode)
		case setAuto:
			name, value = "Auto-select node", onOff(a.store.AutoMode)
		case setProfile:
			name, value = "Routing", "Global"
			if a.store.RoutingProfile == process.ProfileRUBypass {
				value = "RU → direct"
			}
		case setAutostart:
			name, value = "Start on launch", onOff(a.store.AutoStart)
		case setMixedPort:
			name, value = "Local proxy port", fmt.Sprint(a.store.MixedPort)
		case setCoreBinary:
			name, value = "Core binary", textutil.Safe(a.store.CoreBinary)
			if a.store.CoreBinary == "" {
				value, valueStyle = "sing-box (PATH)", dimStyle
			}
		}
		cursor := i == a.setIdx
		if cursor {
			focus = len(lines)
		}
		labelW := minInt(21, maxInt(1, width/2))
		valueW := width - labelW - 3
		row := rowCell(cursorMark(cursor)+" "+padRight(name, labelW), normalStyle.Bold(cursor), cursor)
		if valueW > 0 {
			row += rowCell(" "+padRight(value, valueW), valueStyle, cursor)
		}
		row = normalStyle.MaxWidth(width).Render(row)
		lines = append(lines, row)
	}
	height = maxInt(1, height)
	offset := visibleOffset(focus, len(lines), height)
	return strings.Join(lines[offset:minInt(len(lines), offset+height)], "\n")
}

func onOff(b bool) string {
	if b {
		return "● On"
	}
	return "○ Off"
}

type nodeLayout struct {
	nameW, protoW, latW int
}

func getNodeLayout(width int) nodeLayout {
	l := nodeLayout{latW: 11}
	if width >= 70 {
		l.protoW = 11
	}
	if width < 32 {
		l.latW = 7
	}
	l.nameW = maxInt(1, width-4-l.latW)
	if l.protoW > 0 {
		l.nameW -= l.protoW + 1
	}
	return l
}

func (a *App) renderWidth() int {
	if a.width > 0 {
		return a.width
	}
	return 80
}

func cursorMark(cursor bool) string {
	if cursor {
		return "›"
	}
	return " "
}

func (a *App) renderNodes(height int) string {
	if len(a.store.Nodes) == 0 {
		return titleStyle.Render(TruncateVisible("No nodes yet · n add link", a.renderWidth()))
	}
	width, count := a.renderWidth(), len(a.store.Nodes)
	cursorIdx := maxInt(0, minInt(a.nodeIdx, count-1))
	detailsW := 0
	if width >= 110 && height >= 6 {
		detailsW = minInt(44, width/3)
		width -= detailsW + 3
	}
	l := getNodeLayout(width)
	var lines []string
	if height > 1 {
		header := "   " + padRight("NODE", l.nameW)
		if l.protoW > 0 {
			header += " " + padRight("PROTOCOL", l.protoW)
		}
		lines = append(lines, dimStyle.Render(header+" "+padLeft("LATENCY", l.latW)))
	}
	visible := maxInt(1, height-len(lines))
	showPosition := visible > 1
	if showPosition {
		visible--
	}
	offset := visibleOffset(cursorIdx, count, visible)
	end := minInt(count, offset+visible)
	liveTag, _ := a.liveTarget()
	for i := offset; i < end; i++ {
		n := a.store.Nodes[i]
		cursor := i == cursorIdx
		marker, markerStyle := " ", dimStyle
		if liveTag != "" && n.Tag == liveTag {
			marker, markerStyle = "●", okStyle
		} else if !a.running && n.ID != "" && a.store.ActiveNodeID == n.ID {
			marker = "○"
		}
		row := rowCell(cursorMark(cursor), normalStyle.Bold(true), cursor) +
			rowCell(marker+" ", markerStyle, cursor) +
			rowCell(padRight(cleanTag(n.Tag), l.nameW), normalStyle.Bold(cursor), cursor)
		if l.protoW > 0 {
			row += rowCell(" "+padRight(textutil.Safe(strings.ToUpper(n.Type())), l.protoW), dimStyle, cursor)
		}
		lat, style := a.nodeLatency(n.Tag)
		row += rowCell(" "+padLeft(lat, l.latW), style, cursor)
		lines = append(lines, row)
	}
	if showPosition {
		position := fmt.Sprintf("%d nodes", count)
		if end-offset != count {
			position = fmt.Sprintf("%d–%d of %d nodes", offset+1, end, count)
		}
		if n := a.store.Nodes[cursorIdx]; detailsW == 0 && n.SubID != "" {
			position += " · " + textutil.Safe(a.store.SubName(n.SubID))
		}
		lines = append(lines, dimStyle.Render(TruncateVisible(position, width)))
	}
	for i := range lines {
		lines[i] = normalStyle.MaxWidth(width).Render(lines[i])
	}
	if detailsW == 0 {
		return strings.Join(lines, "\n")
	}
	return renderNodeDetails(lines, a.store.Nodes[cursorIdx], a.store.SubName(a.store.Nodes[cursorIdx].SubID), width, detailsW)
}

func (a *App) nodeLatency(tag string) (string, lipgloss.Style) {
	ms, ok := a.latency[tag]
	if _, sweeping := a.testing[tag]; sweeping {
		// Pending nodes must not fall back to their previous results.
		ms, ok = a.testResults[tag]
		if !ok {
			return "…", dimStyle
		}
	}
	if ok {
		if ms < 0 {
			if a.renderWidth() < 32 {
				return "Failed", errStyle
			}
			return "Test failed", errStyle
		}
		if ms > 300 {
			return fmt.Sprintf("%d ms", ms), warnStyle
		}
		return fmt.Sprintf("%d ms", ms), normalStyle
	}
	return "—", dimStyle
}

func renderNodeDetails(table []string, node *model.Node, subscription string, tableW, detailsW int) string {
	endpoint := textutil.Safe(node.Addr())
	details := []string{
		titleStyle.Render("NODE DETAILS"),
		normalStyle.Bold(true).Render(TruncateVisible(cleanTag(node.Tag), detailsW)),
		"",
		dimStyle.Render("Address ") + TruncateVisible(endpoint, detailsW-8),
		dimStyle.Render("Subscription ") + TruncateVisible(cleanTag(subscription), detailsW-13),
		dimStyle.Render("Protocol ") + TruncateVisible(textutil.Safe(strings.ToUpper(node.Type())), detailsW-9),
	}
	lines := make([]string, maxInt(len(table), len(details)))
	for i := range lines {
		left, right := "", ""
		if i < len(table) {
			left = table[i]
		}
		if i < len(details) {
			right = details[i]
		}
		lines[i] = padRight(left, tableW) + dimStyle.Render(" │ ") + right
	}
	return strings.Join(lines, "\n")
}

func (a *App) renderSubs(height int) string {
	if len(a.store.Subs) == 0 {
		return titleStyle.Render(TruncateVisible("No subscriptions", a.renderWidth()))
	}
	width := a.renderWidth()
	total := len(a.store.Subs)
	cursorIdx := maxInt(0, minInt(a.subIdx, total-1))
	counts := make(map[string]int, total)
	for _, n := range a.store.Nodes {
		counts[n.SubID]++
	}
	var lines []string
	if height >= 3 {
		lines = append(lines, renderSegments(width, "  ", []headerSegment{
			{"SUBSCRIPTIONS", titleStyle}, {fmt.Sprintf("%d profiles", total), dimStyle},
		}))
	}
	entryH := 1
	if height-len(lines) >= 2 {
		entryH = 2
	}
	maxEntries := maxInt(1, (height-len(lines))/entryH)
	offset := visibleOffset(cursorIdx, total, maxEntries)
	for i := offset; i < minInt(total, offset+maxEntries); i++ {
		s := a.store.Subs[i]
		cursor, marker := i == cursorIdx, " "
		if a.store.ActiveSubID == s.ID {
			marker = "●"
		}
		// Expiry stays on the main row; long quota text cannot push it out.
		expiry, expiryStyle := subExpiry(s)
		info := fmt.Sprintf("%d nodes", counts[s.ID])
		if width < 40 && expiry != "" {
			info = ""
		}
		rightW := lipgloss.Width(info)
		if expiry != "" {
			rightW += lipgloss.Width(expiry) + 2
		}
		if info != "" {
			rightW += 2
		}
		row := rowCell(cursorMark(cursor)+marker+" ", normalStyle.Bold(true), cursor) +
			rowCell(padRight(cleanTag(s.Name), maxInt(1, width-3-rightW)), normalStyle.Bold(cursor), cursor)
		if info != "" {
			row += rowCell("  "+info, dimStyle, cursor)
		}
		if expiry != "" {
			row += rowCell("  "+expiry, expiryStyle, cursor)
		}
		lines = append(lines, normalStyle.MaxWidth(width).Render(row))
		if entryH == 2 {
			quota, quotaStyle := subQuota(s, 6)
			if width < 48 {
				quota, quotaStyle = subQuota(s, 0)
			}
			age := ""
			if s.LastUpdateUnix > 0 {
				age = "upd " + humanAgo(time.Unix(s.LastUpdateUnix, 0))
			}
			details := []headerSegment{{quota, quotaStyle}, {age, dimStyle}}
			if s.URL != "" {
				details = append(details, headerSegment{textutil.RedactURL(s.URL), dimStyle})
			}
			lines = append(lines, normalStyle.MaxWidth(width).Render("   "+renderSegments(maxInt(1, width-3), "  ·  ", details)))
		}
	}
	return strings.Join(lines, "\n")
}

func trafficUsageBar(used, total int64, width int) string {
	if width <= 0 {
		return ""
	}
	filled := 0
	if total > 0 && used > 0 {
		filled = int(float64(width)*float64(used)/float64(total) + 0.5)
	}
	filled = maxInt(0, minInt(width, filled))
	return strings.Repeat("█", filled) + strings.Repeat("░", width-filled)
}

func subQuota(s *store.Subscription, barWidth int) (string, lipgloss.Style) {
	if s.TrafficTotal <= 0 {
		return "", dimStyle
	}
	used := s.UploadTotal + s.DownloadTotal
	style := dimStyle
	if used >= s.TrafficTotal {
		style = errStyle
	} else if float64(used)/float64(s.TrafficTotal) >= 0.8 {
		style = warnStyle
	}
	label := fmt.Sprintf("%s / %s", humanBytes(used), humanBytes(s.TrafficTotal))
	if barWidth > 0 {
		label += " [" + trafficUsageBar(used, s.TrafficTotal, barWidth) + "]"
	}
	return label, style
}

func subExpiry(s *store.Subscription) (string, lipgloss.Style) {
	if s.ExpireUnix <= 0 {
		return "", dimStyle
	}
	expiry := time.Unix(s.ExpireUnix, 0)
	left := time.Until(expiry)
	switch {
	case left <= 0:
		return "expired", errStyle
	case left < time.Hour:
		return "<1h left", warnStyle
	case left < 72*time.Hour:
		return fmt.Sprintf("%dh left", int(left/time.Hour)), warnStyle
	default:
		return expiry.Format("Jan 2"), dimStyle
	}
}

// humanAgo renders a coarse "2h"-style age for the subs tab.
func humanAgo(t time.Time) string {
	d := time.Since(t)
	switch {
	case d < time.Minute:
		return "now"
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	default:
		return fmt.Sprintf("%dd", int(d.Hours()/24))
	}
}

var logLevel = regexp.MustCompile(`^\s*(?:(?:[+-]\d{4} )?\d{4}-\d{2}-\d{2} [\d:.]+ |[+-]\d{4} \d{4} )?(FATAL|ERROR|WARN|INFO|DEBUG|TRACE|\[ratbox\])(?:\s|$)`)

func colorLogLine(line string) string {
	line = textutil.Safe(line)
	match := logLevel.FindStringSubmatchIndex(line)
	if match == nil {
		return normalStyle.Render(line)
	}
	start, end := match[2], match[3]
	level := line[start:end]
	style := dimStyle
	switch level {
	case "FATAL", "ERROR":
		style = errStyle
	case "WARN":
		style = warnStyle
	}
	return dimStyle.Render(line[:start]) + style.Bold(true).Render(level) + normalStyle.Render(line[end:])
}

func logRows(height int) int {
	return maxInt(1, height-1)
}

func (a *App) logStart(maxOff int, base uint64) int {
	if !a.logPaused {
		return maxOff
	}
	return maxInt(0, minInt(a.logOffset+int(a.logBase)-int(base), maxOff))
}

func (a *App) renderLogs(height int) string {
	width := a.renderWidth()
	lines, base := a.mgr.LogWindow()
	logHeight := logRows(height)
	maxOff := maxInt(0, len(lines)-logHeight)
	off := a.logStart(maxOff, base)
	end := minInt(len(lines), off+logHeight)
	state, stateStyle := "Following", dimStyle
	if a.logPaused {
		state, stateStyle = "Paused", warnStyle
	}
	header := renderSegments(width, "  ·  ", []headerSegment{
		{"LOGS", titleStyle}, {state, stateStyle}, {fmt.Sprintf("%d lines", len(lines)), dimStyle},
	})
	var b strings.Builder
	b.WriteString(header)
	if height <= 1 {
		if end > off {
			return colorLogLine(TruncateVisible(textutil.Safe(lines[end-1]), width))
		}
		return b.String()
	}
	if len(lines) == 0 {
		return b.String() + "\n" + dimStyle.Render(TruncateVisible("No messages yet", width))
	}
	for _, line := range lines[off:end] {
		b.WriteByte('\n')
		b.WriteString(colorLogLine(TruncateVisible(textutil.Safe(line), width)))
	}
	return b.String()
}

func (a *App) footerHeight() int {
	if a.inputActive {
		return 7 // separator plus a six-line bordered input panel
	}
	return 3 // separator, status, key hints
}

func (a *App) renderInputDialog() string {
	width := a.width
	if width <= 0 {
		width = 80
	}
	outer := minInt(64, maxInt(1, width-2))
	contentW := maxInt(1, outer-4) // border and horizontal padding
	title := a.inputTitle
	if title == "" {
		title = "Input"
	}
	shown := textutil.Safe(a.inputBuf)
	if a.inputMasked || strings.Contains(a.inputBuf, "://") {
		shown = strings.Repeat("*", len([]rune(a.inputBuf)))
	}
	input := "> " + tailVisible(shown, maxInt(1, contentW-3)) + "▏"
	content := titleStyle.Render(TruncateVisible(title, contentW)) + "\n" +
		dimStyle.Render(TruncateVisible(textutil.Safe(a.inputPrompt), contentW)) + "\n" +
		normalStyle.Render(input) + "\n" +
		helpStyle.Render(TruncateVisible("enter confirm · esc cancel", contentW))
	return panelStyle.Width(contentW).MaxWidth(outer).Render(content)
}

func (a *App) helpLines(height int) []string {
	width := a.width
	if width <= 0 {
		width = 80
	}
	keyW := 25
	if width < 80 {
		keyW = 20
	}
	type helpRow struct{ key, description string }
	rows := []helpRow{
		{"", "GLOBAL"},
		{"1–4 / ←→ / tab", "switch tabs"},
		{"s · m · y · p", "start/stop · tun · auto · profile"},
		{"? · q", "help · quit"},
		{"", "NODES"},
		{"↑↓ / j/k · enter", "select · connect"},
		{"t · a / T", "test node · test all"},
		{"n · d", "add link · remove node"},
		{"", "SUBSCRIPTIONS"},
		{"enter · u · c", "pin profile · update · clear nodes"},
		{"a · r · d", "add · rename · delete"},
		{"", "LOGS & CONFIG"},
		{"j/k · g/G", "scroll logs · first/last"},
		{"enter / space · x", "apply setting · fix tun caps"},
		{"esc", "leave config"},
	}
	lines := []string{titleStyle.Render("Keyboard help"), ""}
	for _, row := range rows {
		if row.key == "" {
			lines = append(lines, "", titleStyle.Render(row.description))
			continue
		}
		line := " " + helpStyle.Render(padRight(row.key, keyW)) + normalStyle.Render(row.description)
		lines = append(lines, lipgloss.NewStyle().MaxWidth(width).Render(line))
	}
	if height > 0 && len(lines) > height {
		compact := lines[:0]
		for _, line := range lines {
			if line != "" {
				compact = append(compact, line)
			}
		}
		lines = compact
	}
	return lines
}

func (a *App) maxHelpOffset() int {
	h := a.bodyHeight()
	return max(0, len(a.helpLines(h))-h)
}

func (a *App) renderHelp(height int) string {
	lines := a.helpLines(height)
	start := min(a.helpOffset, max(0, len(lines)-height))
	return strings.Join(lines[start:min(len(lines), start+height)], "\n")
}

func (a *App) renderFooter() string {
	width := a.width
	if width <= 0 {
		width = 80
	}
	if a.inputActive {
		return "\n" + a.renderInputDialog()
	}
	if a.helpActive {
		return "\n " + titleStyle.Render("Keyboard help") + "\n" + helpStyle.Render(TruncateVisible(" j/k scroll · esc/? close help", width))
	}
	var keys string
	switch a.view {
	case ViewNodes:
		keys = "↑↓ select · enter connect · t test · a all · n add · ? help"
	case ViewSubs:
		keys = "↑↓ select · enter profile · a add · u update · ? help"
	case ViewLogs:
		keys = "j/k scroll · g/G ends · ? help"
	case ViewSettings:
		keys = "↑↓ select · enter apply · x fix caps · ? help"
	}
	if a.width > 0 && a.width < 65 {
		switch a.view {
		case ViewNodes:
			keys = "↑↓ · enter · t test · a all · ? help"
		case ViewSubs:
			keys = "↑↓ · enter · a add · u upd · ? help"
		case ViewLogs:
			keys = "j/k · g/G · ? help"
		case ViewSettings:
			keys = "↑↓ · enter · x caps · ? help"
		}
	}
	keys += " · q quit"
	keys = TruncateVisible(keys, width)
	var status string
	if a.testInFlight() {
		// Pending work is not a success: show progress without a completion mark.
		text := fmt.Sprintf("%d/%d · %s", a.testDone, a.testTotal, textutil.Safe(a.status))
		status = warnStyle.Render(" … ") + normalStyle.Render(TruncateVisible(text, width-3))
	} else if a.starting || len(a.fetchOps) > 0 {
		text := a.status
		if text == "" {
			text = "updating subscriptions…"
		}
		status = warnStyle.Render(" … ") + normalStyle.Render(TruncateVisible(textutil.Safe(text), width-3))
	} else if a.status != "" {
		if a.statusErr {
			status = errStyle.Render(" ! ") + errStyle.Render(TruncateVisible(textutil.Safe(a.status), width-3))
		} else {
			status = okStyle.Render(" ✓ ") + normalStyle.Render(TruncateVisible(textutil.Safe(a.status), width-3))
		}
	}
	return "\n" + status + "\n" + helpStyle.Render(keys)
}

// cleanTag strips variation selectors (U+FE0F) and zero-width joiners that
// some terminals count as printable cells, breaking column alignment entirely
// (e.g. "⚡️" renders as ⚡ + a stray box that eats the rest of the row).
func cleanTag(s string) string {
	s = textutil.Safe(s)
	s = strings.ReplaceAll(s, "\ufe0f", "")
	s = strings.ReplaceAll(s, "\u200d", "")
	return s
}

// visibleOffset keeps the list pinned to the top until the cursor
// reaches the bottom edge, then scrolls one line at a time (and pinned to
// the bottom near the end) — no more center-jumping while browsing.
func visibleOffset(cursor, total, visible int) int {
	if total <= visible || visible <= 0 {
		return 0
	}
	if cursor < visible-1 {
		return 0
	}
	// cursor rides the bottom edge; at the list end the offset naturally
	// reaches total-visible, so no extra clamp branch is needed
	return cursor - visible + 1
}
