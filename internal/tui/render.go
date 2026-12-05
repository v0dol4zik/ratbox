package tui

import (
	"fmt"
	"strings"
	"time"

	"github.com/charmbracelet/lipgloss"

	"github.com/v0dol4zik/ratbox/internal/core/process"
	"github.com/v0dol4zik/ratbox/internal/store"
	"github.com/v0dol4zik/ratbox/internal/textutil"
)

func (a *App) View() string {
	if a.width == 0 {
		return "loading…"
	}
	// Two header lines, one tab line, and a footer with a separating blank line.
	bodyHeight := maxInt(1, a.height-3-a.footerHeight())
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
	return strings.Join([]string{a.renderHeader(), a.renderTabs(), body, a.renderFooter()}, "\n")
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
	coreState := "○ stopped"
	stateStyle := errStyle
	if a.running {
		coreState = "● running " + humanUptime(a.startedAt)
		stateStyle = okStyle
	}
	first := []headerSegment{{"ratbox", titleStyle}, {coreState, stateStyle}}
	if width >= 45 {
		first = append(first, headerSegment{fmt.Sprintf("proxy :%d", a.store.MixedPort), dimStyle})
	}
	if a.store.TunMode {
		tunText, tunStyle := "tun enabled", warnStyle
		if a.running {
			switch a.tunIngress {
			case "checking":
				tunText = "tun checking"
			case "verified":
				tunText, tunStyle = "tun ingress ok", okStyle
			case "warning":
				tunText, tunStyle = "tun unverified", errStyle
			}
		}
		first = append(first, headerSegment{tunText, tunStyle})
	}

	active := "—"
	if a.store.AutoMode {
		active = "auto"
		if a.autoNow != "" {
			active = "auto → " + a.autoNow
		}
	} else if n := a.store.Node(a.store.ActiveNodeID); n != nil {
		active = n.Tag
	}
	active = textutil.Safe(active)
	active = TruncateVisible(active, maxInt(8, width/3))
	second := []headerSegment{{"active: " + active, normalStyle}}
	if a.running {
		second = append(second, headerSegment{fmt.Sprintf("↑ %s/s ↓ %s/s", humanBytes(a.rateUp), humanBytes(a.rateDown)), dimStyle})
	}
	if width >= 70 && a.store.ActiveSubID != "" {
		second = append(second, headerSegment{"profile: " + a.store.SubName(a.store.ActiveSubID), softStyle})
	}
	if a.store.RoutingProfile == process.ProfileRUBypass {
		second = append(second, headerSegment{"RU→direct", warnStyle})
	}
	if width >= 100 && a.running {
		second = append(second, headerSegment{"tot " + humanBytes(a.traffic.UploadTotal+a.traffic.DownloadTotal), dimStyle})
	}
	line1 := renderSegments(width, "  ", first)
	line2 := renderSegments(width, "  ", second)
	return headerStyle.Width(width).MaxWidth(width).Render(line1) + "\n" +
		headerStyle.Width(width).MaxWidth(width).Render(line2)
}

func (a *App) renderTabs() string {
	names := []string{"nodes", "subs", "logs", "config"}
	var parts []string
	for i, name := range names {
		label := " " + name + " "
		if a.view == i {
			parts = append(parts, tabActiveStyle.Render(" "+strings.ToUpper(name)+" "))
			continue
		}
		parts = append(parts, dimStyle.Render(label))
	}
	return " " + strings.Join(parts, " ")
}

// renderSettings draws the vim-style settings menu (opening: :config / :settings).
func (a *App) renderSettings(height int) string {
	voff := visibleOffset(a.setIdx, settingsRows, height)
	showHints := a.width >= 90
	valueW := maxInt(12, a.width-22)
	if showHints {
		valueW = 38
	}
	hintW := a.width - valueW - 22
	var lines []string
	header := "  " + dimStyle.Render(padRight("SETTING", 16)+" "+padRight("VALUE", valueW))
	if showHints && hintW > 5 {
		header += "  " + dimStyle.Render("DESCRIPTION")
	}
	lines = append(lines, header)
	for i := voff; i < settingsRows; i++ {
		marker := " "
		style := normalStyle
		if i == a.setIdx {
			marker = ">"
			style = selectedStyle
		}
		var name, val, hint string
		switch i {
		case setTun:
			name, hint = "tun_mode", "route all system traffic through the core"
			val = onOff(a.store.TunMode)
		case setAuto:
			name, hint = "auto_mode", "selector always on the fastest node"
			val = onOff(a.store.AutoMode)
		case setProfile:
			name, hint = "routing_profile", "global / RU→direct"
			if a.store.RoutingProfile == process.ProfileRUBypass {
				val = "RU→direct"
			} else {
				val = "global"
			}
		case setAutostart:
			name, hint = "autostart", "start the core with ratbox"
			val = onOff(a.store.AutoStart)
		case setMixedPort:
			name, hint = "mixed_port", "local HTTP/SOCKS proxy (enter to change)"
			val = fmt.Sprintf("%d", a.store.MixedPort)
		case setCoreBinary:
			name, hint = "core_binary", "binary path, enter to change (empty = PATH)"
			if a.store.CoreBinary == "" {
				val = "(auto)"
			} else {
				val = a.store.CoreBinary
			}
		}
		row := " " + style.Render(marker+" "+padRight(name, 16)+" "+padRight(val, valueW))
		if showHints && hintW > 5 {
			row += "  " + dimStyle.Render(TruncateVisible(hint, hintW))
		}
		lines = append(lines, row)
	}
	return strings.Join(lines, "\n")
}

func onOff(b bool) string {
	if b {
		return okStyle.Render("on")
	}
	return dimStyle.Render("off")
}

type nodeLayout struct {
	nameW, protoW, addrW, latW int
	showProto, showAddr        bool
}

func getNodeLayout(width int) nodeLayout {
	if width <= 0 {
		width = 80
	}
	l := nodeLayout{latW: 7, showProto: width >= 48, showAddr: width >= 90}
	if l.showProto {
		l.protoW = 10
	}
	if l.showAddr {
		l.addrW = minInt(32, maxInt(18, width*24/100))
	}
	fixed := l.latW + 1
	if l.showProto {
		fixed += l.protoW + 1
	}
	if l.showAddr {
		fixed += l.addrW + 1
	}
	availableName := maxInt(4, width-2-fixed)
	// Keep ordinary rows compact; highlighted rows extend the same columns
	// into a full-width bar without shifting the text.
	l.nameW = minInt(availableName, maxInt(12, width*38/100))
	return l
}

func (a *App) renderNodes(height int) string {
	if len(a.store.Nodes) == 0 {
		return "\n " + titleStyle.Render("No nodes yet") +
			"\n " + dimStyle.Render("Press 2, then a to add a subscription, or n to paste a share link")
	}
	l := getNodeLayout(a.width)
	header := "  " + padRight("NAME", l.nameW)
	if l.showProto {
		header += " " + padRight("PROTOCOL", l.protoW)
	}
	if l.showAddr {
		header += " " + padRight("ENDPOINT", l.addrW)
	}
	header += " " + padLeft("LATENCY", l.latW)
	lines := []string{dimStyle.Render(header)}

	// Reserve one line for scroll context whenever the list continues above or
	// below the viewport. The cursor calculation uses this exact row budget.
	visible := maxInt(1, height-2)
	offset := visibleOffset(a.nodeIdx, len(a.store.Nodes), visible)
	shown := 0
	for i := offset; i < len(a.store.Nodes) && shown < visible; i++ {
		n := a.store.Nodes[i]
		name := cleanTag(n.Tag)
		if len(a.store.Subs) > 1 && n.SubID != "" {
			name = cleanTag(a.store.SubName(n.SubID) + "/" + n.Tag)
		}
		lat, latSt := "—", dimStyle
		if _, sweeping := a.testing[n.Tag]; sweeping {
			// No per-row animation: stale and partial verdicts stay hidden until
			// the whole sweep finishes; live progress remains in the footer.
			lat = "…"
		} else if ms, ok := a.latency[n.Tag]; ok {
			if ms < 0 {
				lat, latSt = "✗", errStyle // dead node
			} else {
				lat = fmt.Sprintf("%d ms", ms)
				switch {
				case ms <= 150:
					latSt = okStyle
				case ms <= 300:
					latSt = warnStyle
				default:
					latSt = errStyle
				}
			}
		}
		active := a.store.ActiveNodeID == n.ID
		cursor := i == a.nodeIdx
		// A gray bar is reserved for the live selection. With the core stopped,
		// the remembered node gets only a quiet hollow marker.
		if !a.running {
			active = false
		}
		typeText := strings.ToUpper(n.Type())
		if !active && !cursor {
			marker := " "
			if a.store.ActiveNodeID == n.ID {
				marker = dimStyle.Render("○") // selected for the next start
			}
			row := marker + " " + padRight(normalStyle.Render(TruncateVisible(name, l.nameW)), l.nameW)
			if l.showProto {
				row += " " + padRight(dimStyle.Render(TruncateVisible(typeText, l.protoW)), l.protoW)
			}
			if l.showAddr {
				row += " " + padRight(dimStyle.Render(TruncateVisible(textutil.Safe(n.Addr()), l.addrW)), l.addrW)
			}
			row += " " + latSt.Render(padLeft(lat, l.latW))
			lines = append(lines, row)
			shown++
			continue
		}
		// Cursor style wins when both bars coincide; the marker still
		// distinguishes the live node (●) from the remembered one (○).
		barStyle, marker, fg := rowBarStyle, " ", lipgloss.Color("39")
		if cursor {
			barStyle, fg = cursorBarStyle, lipgloss.Color("220")
		}
		if a.store.ActiveNodeID == n.ID {
			if active {
				marker = "●"
			} else {
				marker = "○"
			}
		}
		nameStyle := lipgloss.NewStyle().Bold(true).Foreground(fg).Background(barStyle.GetBackground())
		mutedBarStyle := softStyle.Background(barStyle.GetBackground())
		latStyle := latSt.Background(barStyle.GetBackground())
		_, tested := a.latency[n.Tag]
		_, sweeping := a.testing[n.Tag]
		if !tested || sweeping {
			latStyle = mutedBarStyle
		}
		cell := func(plain string, w int, st lipgloss.Style) string {
			s := st.Render(TruncateVisible(plain, w))
			if gap := w + 1 - lipgloss.Width(s); gap > 0 {
				s += barStyle.Render(strings.Repeat(" ", gap))
			}
			return s
		}
		row := cell(marker, 1, nameStyle) + cell(name, l.nameW, nameStyle)
		if l.showProto {
			row += cell(typeText, l.protoW, mutedBarStyle)
		}
		if l.showAddr {
			row += cell(textutil.Safe(n.Addr()), l.addrW, mutedBarStyle)
		}
		row += latStyle.Render(padLeft(lat, l.latW))
		if gap := a.width - lipgloss.Width(row); gap > 0 {
			row += barStyle.Render(strings.Repeat(" ", gap))
		}
		lines = append(lines, row)
		shown++
	}
	var scroll []string
	if offset > 0 {
		scroll = append(scroll, fmt.Sprintf("↑ %d more", offset))
	}
	if below := len(a.store.Nodes) - offset - shown; below > 0 {
		scroll = append(scroll, fmt.Sprintf("↓ %d more", below))
	}
	if len(scroll) > 0 {
		lines = append(lines, "  "+dimStyle.Render(strings.Join(scroll, "  ")))
	}
	return strings.Join(lines, "\n")
}

func (a *App) renderSubs(height int) string {
	if len(a.store.Subs) == 0 {
		return "\n " + titleStyle.Render("No subscriptions") + "\n " + dimStyle.Render("Press a to add one")
	}
	width := a.width
	if width <= 0 {
		width = 80
	}
	nameW := 24
	barW := 10
	if width < 80 {
		nameW = 18
		barW = 6
	}
	if width < 55 {
		barW = 0
	}
	maxEntries := maxInt(1, (height-1)/2) // every entry uses two physical lines
	offset := visibleOffset(a.subIdx, len(a.store.Subs), maxEntries)
	var lines []string
	for i := offset; i < len(a.store.Subs) && len(lines) < maxEntries; i++ {
		s := a.store.Subs[i]
		style, marker := normalStyle, " "
		if a.store.ActiveSubID == s.ID {
			marker, style = "*", activeStyle
		}
		if i == a.subIdx {
			style = selectedStyle
		}
		count := 0
		for _, n := range a.store.Nodes {
			if n.SubID == s.ID {
				count++
			}
		}
		name := style.Render(TruncateVisible(textutil.Safe(s.Name), nameW))
		row := marker + " " + padRight(name, nameW) + "  " + dimStyle.Render(fmt.Sprintf("%d nodes", count))
		if meta := subMetaViewBar(s, barW); meta != "" {
			row += "  " + meta
		}
		row += "\n   " + dimStyle.Render(TruncateVisible(textutil.RedactURL(s.URL), maxInt(1, width-5)))
		lines = append(lines, lipgloss.NewStyle().MaxWidth(width).Render(row))
	}
	return strings.Join(lines, "\n")
}

// subMetaView renders the provider-side account state (subscription-userinfo
// header): used traffic and the expiry date, dim by default, warn near the
// end, error once expired.
func subMetaView(s *store.Subscription) string {
	return subMetaViewBar(s, 10)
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

func subMetaViewBar(s *store.Subscription, barWidth int) string {
	var parts []string
	if s.TrafficTotal > 0 {
		used := s.UploadTotal + s.DownloadTotal
		pct := float64(used) / float64(s.TrafficTotal)
		style := dimStyle
		if pct >= 1 {
			style = errStyle
		} else if pct >= 0.8 {
			style = warnStyle
		}
		parts = append(parts, style.Render(fmt.Sprintf("%s / %s", humanBytes(used), humanBytes(s.TrafficTotal))))
		if barWidth > 0 {
			parts = append(parts, style.Render("["+trafficUsageBar(used, s.TrafficTotal, barWidth)+"]"))
		}
	}
	if s.ExpireUnix > 0 {
		left := time.Until(time.Unix(s.ExpireUnix, 0))
		style := dimStyle
		label := time.Unix(s.ExpireUnix, 0).Format("Jan 2")
		switch {
		case left < 0:
			style, label = errStyle, "expired"
		case left < 72*time.Hour:
			style = warnStyle
			label = fmt.Sprintf("%dd left", int(left.Hours()/24)+1)
		}
		parts = append(parts, style.Render(label))
	}
	if s.LastUpdateUnix > 0 {
		parts = append(parts, dimStyle.Render("upd "+humanAgo(time.Unix(s.LastUpdateUnix, 0))))
	}
	return strings.Join(parts, " ")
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

func colorLogLine(line string) string {
	line = textutil.Safe(line)
	type levelToken struct {
		text  string
		style lipgloss.Style
	}
	tokens := []levelToken{{"FATAL", errStyle}, {"ERROR", errStyle}, {"WARN", warnStyle},
		{"INFO", titleStyle}, {"DEBUG", dimStyle}, {"[ratbox]", titleStyle}}
	idx, token := -1, levelToken{}
	for _, candidate := range tokens {
		if i := strings.Index(line, candidate.text); i >= 0 && (idx < 0 || i < idx) {
			idx, token = i, candidate
		}
	}
	if idx < 0 {
		return normalStyle.Render(line)
	}
	prefix := dimStyle.Render(line[:idx])
	level := token.style.Render(token.text)
	remainder := normalStyle.Render(line[idx+len(token.text):])
	return prefix + level + remainder
}

func (a *App) renderLogs(height int) string {
	width := a.width
	if width <= 0 {
		width = 80
	}
	lines := a.mgr.Logs()
	if len(lines) == 0 {
		return "\n " + titleStyle.Render("Logs") + "\n " + dimStyle.Render("No messages yet")
	}
	logHeight := maxInt(1, height-1)
	maxOff := maxInt(0, len(lines)-logHeight)
	off := maxInt(0, minInt(a.logOffset, maxOff))
	end := minInt(len(lines), off+logHeight)
	state, stateStyle := "following", dimStyle
	if off < maxOff {
		state, stateStyle = "paused", warnStyle
	}
	header := renderSegments(width-1, "  ", []headerSegment{
		{"LOGS", titleStyle}, {state, stateStyle}, {fmt.Sprintf("%d lines", len(lines)), dimStyle},
	})
	var b strings.Builder
	b.WriteByte(' ')
	b.WriteString(header)
	for _, line := range lines[off:end] {
		b.WriteString("\n ")
		colored := colorLogLine(line)
		b.WriteString(lipgloss.NewStyle().MaxWidth(maxInt(1, width-1)).Render(colored))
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
	shown := a.inputBuf
	if a.inputMasked {
		shown = strings.Repeat("*", len([]rune(a.inputBuf)))
	}
	input := "> " + tailVisible(shown, maxInt(1, contentW-3)) + "▏"
	content := titleStyle.Render(TruncateVisible(title, contentW)) + "\n" +
		dimStyle.Render(TruncateVisible(a.inputPrompt, contentW)) + "\n" +
		normalStyle.Render(input) + "\n" +
		helpStyle.Render(TruncateVisible("enter confirm · esc cancel", contentW))
	return panelStyle.Width(contentW).MaxWidth(outer).Render(content)
}

func (a *App) renderHelp(height int) string {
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
	if height > 0 && len(lines) > height {
		lines = lines[:height]
	}
	return strings.Join(lines, "\n")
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
		return "\n " + titleStyle.Render("Keyboard help") + "\n" + helpStyle.Render(" esc/? close help")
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
