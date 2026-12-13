package sub

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/v0dol4zik/ratbox/internal/model"
	"github.com/v0dol4zik/ratbox/internal/textutil"
)

// errEmptySubscription marks a response containing no nodes.
var errEmptySubscription = errors.New("empty subscription")
var errResponseTooLarge = errors.New("response exceeds 8 MiB")

// AppVersion is set by the binary so the User-Agent reflects the real build
// instead of a stale hardcoded string.
var AppVersion = "dev"

// Subscription panels commonly gate on the client User-Agent, often by
// prefix: an unknown agent gets a placeholder "app not supported" node
// (server 0.0.0.0:1) or an HTTP error instead of the real list. The first
// identity is a plain browser UA — the FlClash approach: panels rarely gate
// browsers and serve their default format (links/base64/yaml), which the
// parser accepts. Client identities follow for panels that format-switch by
// app; the order was verified against real Remnawave-style panels.
func clientUserAgents() []string {
	home := "github.com/v0dol4zik/ratbox"
	note := "; +" + home
	return []string{
		"Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Safari/537.36",
		"sing-box/1.14.4 (ratbox/" + AppVersion + note + ")",
		"SFM/2.0.8 (ratbox/" + AppVersion + note + ")",
		"singbox/1.11.0 (ratbox/" + AppVersion + note + ")",
		"v2rayNG/1.9.24 (ratbox/" + AppVersion + ")",
		"ClashMetaForAndroid/2.11.5 (ratbox/" + AppVersion + ")",
		"Karing/1.0.13.324 (ratbox/" + AppVersion + ")",
		"ClashforWindows/0.20.39 (ratbox/" + AppVersion + ")",
	}
}

// ErrDeviceIDRequired reports a panel that demands a device-id header
// (X-HWID) before serving the subscription. The caller generates a persistent
// random device id and retries once.
var ErrDeviceIDRequired = errors.New("device id required")

// deviceIDRequired detects the server-side wording observed in the wild
// ("Включите X-HWID в настройках клиента", "device id" variants).
func deviceIDRequired(body string) bool {
	b := strings.ToLower(body)
	for _, phrase := range []string{"hwid required", "hwid is required", "missing x-hwid", "device id required", "device id is required", "включите x-hwid", "нужен id устройства", "требуется id устройства"} {
		if strings.Contains(b, phrase) {
			return true
		}
	}
	return false
}

// SubscriptionInfo carries the provider-side account state panels deliver
// in the subscription-userinfo response header (the FlClash/Throne
// convention: "upload=1; download=2; total=3; expire=1700000000").
type SubscriptionInfo struct {
	Upload   int64
	Download int64
	Total    int64
	Expire   int64 // unix seconds; 0 = unknown
}

// FetchResult is a successful subscription download.
type FetchResult struct {
	Nodes    []*model.Node
	Info     *SubscriptionInfo // nil when the service sends no userinfo header
	Filename string            // content-disposition filename, "" when absent
	Skipped  int               // intentionally unsupported proxy definitions
	Invalid  int               // malformed supported definitions
}

// ParseReport describes an import without hiding partial failures.
type ParseReport struct {
	Nodes   []*model.Node
	Skipped int
	Invalid int
}

// FetchSubContext bounds all request attempts and honors caller cancellation.
func FetchSubContext(parent context.Context, subURL string, timeout time.Duration, proxyURL, deviceID string) (*FetchResult, error) {
	subURL = strings.TrimSpace(subURL)
	parsed, parseErr := url.Parse(subURL)
	if parseErr != nil || parsed.Hostname() == "" || (parsed.Scheme != "https" && parsed.Scheme != "http") {
		return nil, errors.New("subscription: invalid URL")
	}
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	transport := http.DefaultTransport.(*http.Transport).Clone()
	defer transport.CloseIdleConnections()
	transport.Proxy = nil
	if proxyURL != "" {
		pu, err := url.Parse(proxyURL)
		if err != nil || pu.Host == "" || (pu.Scheme != "http" && pu.Scheme != "https") {
			return nil, fmt.Errorf("subscription: invalid service proxy")
		}
		transport.Proxy = http.ProxyURL(pu)
	}
	client := &http.Client{Transport: transport, CheckRedirect: checkSubRedirect}
	// Credentials in the url userinfo (https://user:pass@host/…) move to the
	// Authorization header — the FlClash pattern; the request url keeps no
	// userinfo so it never leaks into logs or errors.
	target, authHeader := splitSubCredentials(subURL)
	var lastErr error
	for _, ua := range clientUserAgents() {
		res, err := fetchOnce(ctx, client, target, ua, deviceID, authHeader)
		if errors.Is(err, ErrDeviceIDRequired) {
			return nil, fmt.Errorf("subscription: %w", ErrDeviceIDRequired)
		}
		if err != nil {
			if errors.Is(err, errEmptySubscription) {
				return nil, fmt.Errorf("subscription: service served no nodes in this response")
			}
			if errors.Is(err, errResponseTooLarge) {
				return nil, err
			}
			lastErr = err
			if ctx.Err() != nil {
				break
			}
			continue
		}
		if placeholderNodes(res.Nodes) {
			lastErr = errors.New("subscription: received only placeholder nodes")
			continue
		}
		count := len(res.Nodes)
		res.Nodes = slices.DeleteFunc(res.Nodes, isPlaceholderNode)
		res.Skipped += count - len(res.Nodes)
		if res.Invalid > 0 {
			lastErr = fmt.Errorf("subscription: %d proxy definitions failed validation; refusing a partial import", res.Invalid)
			continue
		}
		return res, nil
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("subscription: no share links found")
	}
	return nil, lastErr
}

func checkSubRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return errors.New("stopped after 10 redirects")
	}
	origin := via[0].URL
	prev := via[len(via)-1].URL
	if req.URL.Scheme != origin.Scheme || !strings.EqualFold(req.URL.Host, origin.Host) {
		// net/http can forward custom headers across origins.
		req.Header.Del("X-HWID")
		req.Header.Del("Authorization")
	}
	if req.URL.Scheme != prev.Scheme || !strings.EqualFold(req.URL.Host, prev.Host) {
		// The previous URL's path or query may contain a subscription token.
		req.Header.Del("Referer")
	}
	return nil
}

// splitSubCredentials extracts user:pass@ from the url into a Basic auth
// header. A token-only userinfo (https://token@host/) is sent as the user.
func splitSubCredentials(raw string) (target, authHeader string) {
	u, err := url.Parse(raw)
	if err != nil || u.User == nil {
		return raw, ""
	}
	password, _ := u.User.Password()
	credentials := u.User.Username() + ":" + password
	authHeader = "Basic " + base64.StdEncoding.EncodeToString([]byte(credentials))
	u.User = nil
	return u.String(), authHeader
}

// SafeText removes terminal control and formatting characters from untrusted
// provider data. Newlines become spaces so status/log rows stay single-line.
func SafeText(text string) string {
	return textutil.Safe(text)
}

func fetchOnce(ctx context.Context, client *http.Client, target, ua, deviceID, authHeader string) (*FetchResult, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, errors.New("subscription: invalid request")
	}
	req.Header.Set("User-Agent", ua)
	if deviceID != "" {
		req.Header.Set("X-HWID", deviceID)
	}
	if authHeader != "" {
		req.Header.Set("Authorization", authHeader)
	}
	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errors.New("subscription: request failed")
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		if resp.StatusCode == http.StatusBadRequest && deviceIDRequired(string(body)) {
			return nil, ErrDeviceIDRequired
		}
		// Do not echo arbitrary provider messages, which can reflect credentials.
		if strings.Contains(strings.ToLower(string(body)), "лимит устройств") {
			return nil, fmt.Errorf("subscription: http %d (лимит устройств)", resp.StatusCode)
		}
		return nil, fmt.Errorf("subscription: http %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20+1))
	if err != nil {
		return nil, errors.New("subscription: response read failed")
	}
	if len(body) > 8<<20 {
		return nil, fmt.Errorf("subscription: %w", errResponseTooLarge)
	}
	report, err := ParseSubscriptionBodyReport(string(body))
	if err != nil {
		return nil, err
	}
	return &FetchResult{
		Nodes:    report.Nodes,
		Info:     parseSubscriptionUserInfo(resp.Header.Get("Subscription-Userinfo")),
		Filename: dispositionFilename(resp.Header.Get("Content-Disposition")),
		Skipped:  report.Skipped,
		Invalid:  report.Invalid,
	}, nil
}

// parseSubscriptionUserInfo parses "upload=1; download=2; total=3;
// expire=1700000000" into an info struct. Unknown or malformed fields are
// skipped rather than failing the whole header.
func parseSubscriptionUserInfo(h string) *SubscriptionInfo {
	if strings.TrimSpace(h) == "" {
		return nil
	}
	info := &SubscriptionInfo{}
	seen := false
	for _, field := range strings.Split(h, ";") {
		i := strings.Index(field, "=")
		if i < 0 {
			continue
		}
		key := strings.ToLower(strings.TrimSpace(field[:i]))
		value, err := strconv.ParseInt(strings.TrimSpace(field[i+1:]), 10, 64)
		if err != nil || value < 0 {
			continue
		}
		switch key {
		case "upload":
			info.Upload = value
		case "download":
			info.Download = value
		case "total":
			info.Total = value
		case "expire":
			info.Expire = value
		default:
			continue
		}
		seen = true
	}
	if !seen {
		return nil
	}
	return info
}

// dispositionFilename extracts a usable name from a content-disposition
// header ("attachment; filename=\"name\"" or filename*=UTF-8”name).
func dispositionFilename(h string) string {
	_, params, err := mime.ParseMediaType(h)
	if err != nil {
		return ""
	}
	return SafeText(strings.TrimSpace(params["filename"]))
}

// ParseSubscriptionBodyReport parses a payload and reports unsupported and
// malformed entries separately. Callers can show the former and reject the
// latter instead of silently accepting a partial refresh.
func ParseSubscriptionBodyReport(body string) (ParseReport, error) {
	var report ParseReport
	content := strings.TrimSpace(body)
	// try base64 first (the most common case for raw subscriptions)
	if decoded, err := base64Decode(content); err == nil {
		if d := strings.TrimSpace(string(decoded)); recognizedPayload(d) {
			content = d
		}
	}
	if configReport, isConfig, err := parseSingBoxConfig(content); isConfig {
		return configReport, err
	}
	if looksLikeClashYAML(content) {
		return ParseClashYAMLReport(content)
	}
	errs := 0
	for _, line := range strings.Split(content, "\n") {
		line = strings.TrimSpace(line)
		if !isSupportedLink(line) {
			if scheme, _, ok := strings.Cut(line, "://"); ok && scheme != "" && !strings.ContainsAny(scheme, " \t#") {
				report.Skipped++
			}
			continue
		}
		node, err := ParseLink(line)
		if err != nil {
			if errors.Is(err, errUnsupportedProxy) {
				report.Skipped++
				continue
			}
			if errors.Is(err, errCertificatePin) {
				return report, err
			}
			errs++
			report.Invalid++
			continue
		}
		report.Nodes = append(report.Nodes, node)
	}
	if len(report.Nodes) == 0 && errs > 0 {
		return report, fmt.Errorf("subscription: %d links failed to parse", errs)
	}
	if len(report.Nodes) == 0 {
		if content == "" {
			return report, fmt.Errorf("subscription: empty response: %w", errEmptySubscription)
		}
		return report, fmt.Errorf("subscription: %s", bodyFormatHint(content))
	}
	return report, nil
}

// parseSingBoxConfig extracts proxy outbounds from a full sing-box config
// JSON. Panels of the Marzban kind serve exactly this to a sing-box client
// identity, so it must become nodes instead of a parse failure. The second
// return reports whether the body was a config at all.
func parseSingBoxConfig(content string) (ParseReport, bool, error) {
	var report ParseReport
	if !isSingBoxConfigText(content) {
		return report, false, nil
	}
	var cfg struct {
		Outbounds []json.RawMessage `json:"outbounds"`
	}
	if err := json.Unmarshal([]byte(content), &cfg); err != nil {
		return report, true, errors.New("subscription: invalid sing-box config")
	}
	nonProxy := map[string]bool{"selector": true, "urltest": true, "direct": true, "block": true, "dns": true}
	// sing-box supports a fixed transport set; panels occasionally mix in
	// xray-only transports (xhttp) that make the core reject the whole config.
	supportedTransport := map[string]bool{"http": true, "ws": true, "grpc": true, "quic": true, "httpupgrade": true}
	for _, raw := range cfg.Outbounds {
		var o struct {
			Type      string   `json:"type"`
			Tag       string   `json:"tag"`
			Server    string   `json:"server"`
			Port      int      `json:"server_port"`
			Ports     []string `json:"server_ports"`
			Transport *struct {
				Type string `json:"type"`
			} `json:"transport"`
		}
		if err := json.Unmarshal(raw, &o); err != nil {
			report.Invalid++
			continue
		}
		if nonProxy[o.Type] {
			continue
		}
		if o.Type == "" || o.Tag == "" {
			report.Invalid++
			continue
		}
		switch o.Type {
		case "socks", "http", "shadowsocks", "vmess", "trojan", "vless", "shadowtls", "ssh", "anytls", "tuic", "naive", "hysteria", "hysteria2":
			hopping := (o.Type == "hysteria" || o.Type == "hysteria2") && len(o.Ports) > 0
			if strings.TrimSpace(o.Server) == "" || o.Port < 0 || o.Port > 65535 || (o.Port == 0 && !hopping) {
				report.Invalid++
				continue
			}
		case "wireguard", "tor", "mieru":
			// These have their own endpoint and port options.
		default:
			report.Skipped++
			continue
		}
		if o.Transport != nil && !supportedTransport[o.Transport.Type] {
			report.Skipped++
			continue
		}
		report.Nodes = append(report.Nodes, &model.Node{Tag: SafeText(o.Tag), Protocol: o.Type, Outbound: raw})
	}
	if len(report.Nodes) == 0 {
		if report.Skipped > 0 || report.Invalid > 0 {
			return report, true, fmt.Errorf("subscription: no usable proxy outbounds (%d unsupported, %d invalid)", report.Skipped, report.Invalid)
		}
		return report, true, fmt.Errorf("subscription: sing-box config contains no proxy outbounds: %w", errEmptySubscription)
	}
	return report, true, nil
}

func isSingBoxConfigText(s string) bool {
	return strings.HasPrefix(s, "{") && strings.Contains(s, "\"outbounds\"")
}

func recognizedPayload(s string) bool {
	return looksLikeLinks(s) || looksLikeClashYAML(s) || isSingBoxConfigText(s)
}

func looksLikeClashYAML(s string) bool {
	// clash configs appear both as yaml and as json (a json document is
	// valid yaml; panels of this kind serve json-shaped clash payloads)
	if strings.HasPrefix(s, "{") && strings.Contains(s, "\"proxies\"") {
		return true
	}
	for _, line := range strings.Split(s, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "proxies:") {
			return true
		}
	}
	return false
}

// bodyFormatHint names the received format when no links were found, so the
// user sees what the panel actually served instead of a generic complaint.
// Never echo the body: payloads carry credentials.
func bodyFormatHint(content string) string {
	trimmed := strings.TrimSpace(content)
	switch {
	case strings.HasPrefix(trimmed, "<"):
		return "html response (likely an error or login page); check the url"
	case looksLikeClashYAML(trimmed):
		return "invalid clash yaml"
	case strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "["):
		return "json without proxy outbounds"
	case trimmed == "":
		return "empty response"
	default:
		return "no share links found"
	}
}

// placeholderNodes reports a response made entirely of "app not supported"
// filler nodes that panels send to user agents they refuse to recognize.
func placeholderNodes(nodes []*model.Node) bool {
	if len(nodes) == 0 {
		return false
	}
	for _, n := range nodes {
		if !isPlaceholderNode(n) {
			return false
		}
	}
	return true
}

func isPlaceholderNode(n *model.Node) bool {
	tag := strings.ToLower(n.Tag)
	if strings.Contains(tag, "unsupported") || strings.Contains(tag, "не поддерживается") {
		return true
	}
	var o struct {
		Server string `json:"server"`
	}
	if err := json.Unmarshal(n.Outbound, &o); err == nil {
		if ip := net.ParseIP(o.Server); ip != nil && (ip.IsUnspecified() || ip.IsLoopback()) {
			return true
		}
	}
	return false
}

var supportedSchemes = []string{
	"vless", "vmess", "ss", "trojan", "hysteria2", "hy2", "tuic",
}

func isSupportedLink(line string) bool {
	low := strings.ToLower(line)
	for _, scheme := range supportedSchemes {
		if strings.HasPrefix(low, scheme+"://") {
			return true
		}
	}
	return false
}

func looksLikeLinks(s string) bool {
	for _, line := range strings.Split(s, "\n") {
		if isSupportedLink(line) {
			return true
		}
	}
	return false
}
