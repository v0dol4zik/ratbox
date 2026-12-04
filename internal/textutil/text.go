// Package textutil sanitizes untrusted text for terminal output and URLs.
package textutil

import (
	"net/url"
	"strings"
	"unicode"
)

// Safe removes terminal control and formatting characters. Newlines become
// spaces so provider data cannot create fake status or log rows.
func Safe(text string) string {
	return strings.Map(func(r rune) rune {
		switch r {
		case '\n', '\r', '\t':
			return ' '
		}
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return -1
		}
		return r
	}, text)
}

// RedactURL keeps only the host. Paths, queries, fragments and userinfo can
// all contain subscription credentials.
func RedactURL(raw string) string {
	if u, err := url.Parse(raw); err == nil && u.Host != "" {
		return u.Host + "/…"
	}
	return "[redacted URL]"
}
