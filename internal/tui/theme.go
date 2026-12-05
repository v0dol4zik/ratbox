package tui

import (
	"fmt"
	"strings"
	"time"

	"github.com/charmbracelet/lipgloss"
)

var (
	titleStyle     = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("39"))
	dimStyle       = lipgloss.NewStyle().Foreground(lipgloss.Color("241"))
	normalStyle    = lipgloss.NewStyle()
	activeStyle    = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("39"))
	selectedStyle  = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("220"))
	errStyle       = lipgloss.NewStyle().Foreground(lipgloss.Color("196"))
	okStyle        = lipgloss.NewStyle().Foreground(lipgloss.Color("46"))
	warnStyle      = lipgloss.NewStyle().Foreground(lipgloss.Color("214"))
	helpStyle      = lipgloss.NewStyle().Foreground(lipgloss.Color("241"))
	softStyle      = lipgloss.NewStyle().Foreground(lipgloss.Color("250"))
	headerStyle    = lipgloss.NewStyle().Foreground(lipgloss.Color("252"))
	tabActiveStyle = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("252")).Background(lipgloss.Color(cursorRowBg))
	panelStyle     = lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).BorderForeground(lipgloss.Color(cursorRowBg)).Padding(0, 1)
	// rowBarStyle highlights the active node row: a dark full-width bar so
	// the connected server is findable at a glance while scanning latencies.
	rowBarStyle = lipgloss.NewStyle().Background(lipgloss.Color(activeRowBg))
	// cursorBarStyle highlights the cursor row on every screen: a blue bar
	// distinct from the active node's gray one, so scrolling a long list
	// never loses the cursor position.
	cursorBarStyle = lipgloss.NewStyle().Background(lipgloss.Color(cursorRowBg))
)

// activeRowBg is the background color of the active node's row bar.
const activeRowBg = "236"

// cursorRowBg is the background color of the cursor's row bar.
const cursorRowBg = "24"

func padRight(s string, w int) string {
	if w <= 0 {
		return s
	}
	width := lipgloss.Width(s)
	if width >= w {
		// TruncateVisible handles multibyte correctly; w-1 has no meaning
		// for empty strings, and a byte slice on multibyte runes panics
		return TruncateVisible(s, maxInt(w, 1))
	}
	return s + strings.Repeat(" ", w-width)
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func padLeft(s string, w int) string {
	if w <= 0 {
		return ""
	}
	if width := lipgloss.Width(s); width < w {
		return strings.Repeat(" ", w-width) + s
	}
	return TruncateVisible(s, w)
}

// TruncateVisible cuts a string considering double-width runes.
func TruncateVisible(s string, w int) string {
	if w <= 0 {
		return ""
	}
	if lipgloss.Width(s) <= w {
		return s
	}
	var b strings.Builder
	cw := 0
	for _, r := range s {
		rw := lipgloss.Width(string(r))
		if cw+rw > w-1 {
			b.WriteString("…")
			return b.String()
		}
		b.WriteRune(r)
		cw += rw
	}
	return b.String()
}

// tailVisible keeps the end of a long input next to the cursor.
func tailVisible(s string, w int) string {
	if w <= 0 {
		return ""
	}
	if lipgloss.Width(s) <= w {
		return s
	}
	if w == 1 {
		return "…"
	}
	runes := []rune(s)
	start, width := len(runes), 0
	for i := len(runes) - 1; i >= 0; i-- {
		rw := lipgloss.Width(string(runes[i]))
		if width+rw > w-1 {
			break
		}
		width += rw
		start = i
	}
	return "…" + string(runes[start:])
}

func humanBytes(b int64) string {
	const (
		KB = 1024
		MB = KB * 1024
		GB = MB * 1024
	)
	switch {
	case b >= GB:
		return fmt.Sprintf("%.1f GB", float64(b)/float64(GB))
	case b >= MB:
		return fmt.Sprintf("%.1f MB", float64(b)/float64(MB))
	case b >= KB:
		return fmt.Sprintf("%.1f KB", float64(b)/float64(KB))
	default:
		return fmt.Sprintf("%d B", b)
	}
}

func humanUptime(since time.Time) string {
	if since.IsZero() {
		return "—"
	}
	d := time.Since(since).Round(time.Second)
	if d < time.Minute {
		return d.String()
	}
	if d < time.Hour {
		return fmt.Sprintf("%02d:%02d", int(d.Minutes()), int(d.Seconds())%60)
	}
	h := int(d.Hours())
	return fmt.Sprintf("%d:%02d:%02d", h, int(d.Minutes())%60, int(d.Seconds())%60)
}
