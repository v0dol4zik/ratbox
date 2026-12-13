// Package sub parses proxy share links and subscriptions and converts them
// into sing-box outbound configs.
package sub

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"

	"github.com/v0dol4zik/ratbox/internal/model"
)

// ParseLink parses a single share link (vless://, vmess://, ss://, trojan://,
// hysteria2://, tuic://) and returns a node with a ready sing-box outbound.
func ParseLink(raw string) (*model.Node, error) {
	raw = strings.TrimSpace(raw)
	u, err := url.Parse(raw)
	if err != nil {
		u, err = parsePortListURL(raw)
	}
	if err != nil {
		return nil, fmt.Errorf("parse uri: invalid share link")
	}
	var (
		outbound map[string]any
		proto    string
		name     string
	)
	switch strings.ToLower(u.Scheme) {
	case "vless":
		outbound, err = parseVLESS(u)
		proto = "vless"
	case "vmess":
		outbound, err = parseVMess(raw, &name)
		proto = "vmess"
	case "ss":
		outbound, err = parseShadowsocksLink(u)
		proto = "shadowsocks"
	case "trojan":
		outbound, err = parseTrojan(u)
		proto = "trojan"
	case "hysteria2", "hy2":
		outbound, err = parseHysteria2(u)
		proto = "hysteria2"
	case "tuic":
		outbound, err = parseTUIC(u)
		proto = "tuic"
	default:
		return nil, fmt.Errorf("unsupported scheme %q", u.Scheme)
	}
	if err != nil {
		return nil, err
	}
	tag := SafeText(strings.TrimSpace(u.Fragment))
	if tag == "" {
		tag = SafeText(name)
	}
	if tag == "" {
		tag = fmt.Sprintf("%v:%v", outbound["server"], outbound["server_port"])
	}
	data, err := json.Marshal(outbound)
	if err != nil {
		return nil, err
	}
	return &model.Node{Tag: tag, Protocol: proto, Outbound: data}, nil
}

// net/url accepts only a single numeric port. Move Hysteria's list
// into the existing mport path without decoding the rest of the URI twice.
func parsePortListURL(raw string) (*url.URL, error) {
	scheme, rest, ok := strings.Cut(raw, "://")
	if !ok || (!strings.EqualFold(scheme, "hy2") && !strings.EqualFold(scheme, "hysteria2")) {
		return nil, fmt.Errorf("invalid URL")
	}
	end := strings.IndexAny(rest, "/?#")
	if end < 0 {
		end = len(rest)
	}
	i := strings.LastIndexByte(rest[:end], ':')
	if i < 0 || !strings.ContainsAny(rest[i+1:end], ",-") {
		return nil, fmt.Errorf("invalid ports")
	}
	ports := rest[i+1 : end]
	first := strings.FieldsFunc(ports, func(r rune) bool { return r == '-' || r == ',' })
	if len(first) == 0 {
		return nil, fmt.Errorf("missing ports")
	}
	u, err := url.Parse(scheme + "://" + rest[:i+1] + first[0] + rest[end:])
	if err != nil {
		return nil, err
	}
	q := u.Query()
	q.Set("mport", ports)
	u.RawQuery = q.Encode()
	return u, nil
}

func userInfo(user *url.Userinfo) string {
	if user == nil {
		return ""
	}
	value := user.Username()
	if pass, ok := user.Password(); ok {
		value += ":" + pass
	}
	return value
}

// ---------------------------------------------------------------------------
// vless
// ---------------------------------------------------------------------------

func parseVLESS(u *url.URL) (map[string]any, error) {
	if u.User == nil || u.User.String() == "" {
		return nil, fmt.Errorf("vless: missing uuid")
	}
	uuid := u.User.Username()
	host, port, err := splitHostPort(u.Host)
	if err != nil {
		return nil, fmt.Errorf("vless: %w", err)
	}
	q := u.Query()

	out := map[string]any{
		"type":            "vless",
		"server":          host,
		"server_port":     port,
		"uuid":            uuid,
		"packet_encoding": "xudp",
	}
	if flow := q.Get("flow"); flow != "" {
		out["flow"] = flow
	}
	tls, tlsErr := buildTLS(q)
	if tlsErr != nil {
		return nil, tlsErr
	}
	if tls != nil {
		out["tls"] = tls
	}
	tr, terr := buildTransport(q.Get("type"), q)
	if terr != nil {
		return nil, terr
	}
	if tr != nil {
		out["transport"] = tr
	}
	return out, nil
}

// ---------------------------------------------------------------------------
// vmess
// ---------------------------------------------------------------------------

type vmessJSON struct {
	V    any    `json:"v"`
	Ps   string `json:"ps"`
	Add  string `json:"add"`
	Port any    `json:"port"`
	ID   string `json:"id"`
	Aid  any    `json:"aid"`
	Scy  string `json:"scy"`
	Net  string `json:"net"`
	Type string `json:"type"`
	Host string `json:"host"`
	Path string `json:"path"`
	Tls  string `json:"tls"`
	Sni  string `json:"sni"`
	Alpn string `json:"alpn"`
	Fp   string `json:"fp"`
}

func parseVMess(raw string, name *string) (map[string]any, error) {
	payload, _, _ := strings.Cut(raw[len("vmess://"):], "#")
	decoded, err := base64Decode(payload)
	if err != nil {
		return nil, fmt.Errorf("vmess: invalid base64: %w", err)
	}
	var v vmessJSON
	if err := json.Unmarshal(decoded, &v); err != nil {
		return nil, fmt.Errorf("vmess: invalid json payload: %w", err)
	}
	*name = v.Ps
	if v.Add == "" || v.ID == "" {
		return nil, fmt.Errorf("vmess: missing address or uuid")
	}
	port, ok := anyToInt(v.Port)
	if !ok || port < 1 || port > 65535 {
		return nil, fmt.Errorf("vmess: invalid port")
	}
	out := map[string]any{
		"type":        "vmess",
		"server":      v.Add,
		"server_port": port,
		"uuid":        v.ID,
		"security":    "auto",
		"alter_id":    0,
	}
	if v.Scy != "" {
		out["security"] = v.Scy
	}
	if aid, ok := anyToInt(v.Aid); ok && aid > 0 {
		out["alter_id"] = aid
	}
	// Fake Q-Values map to reuse buildTLS/buildTransport helpers.
	q := url.Values{}
	switch strings.ToLower(v.Tls) {
	case "", "none", "0", "false":
	case "tls", "1", "true":
		q.Set("security", "tls")
	default:
		return nil, fmt.Errorf("vmess: unsupported TLS mode")
	}
	if v.Sni != "" {
		q.Set("sni", v.Sni)
	}
	if v.Host != "" {
		q.Set("host", v.Host)
	}
	if v.Alpn != "" {
		q.Set("alpn", v.Alpn)
	}
	if v.Fp != "" {
		q.Set("fp", v.Fp)
	}
	if q.Get("security") != "" {
		tls, tlsErr := buildTLS(q)
		if tlsErr != nil {
			return nil, tlsErr
		}
		if tls != nil {
			out["tls"] = tls
		}
	}
	tr, terr := buildTransport(v.Net, nil)
	if terr != nil {
		return nil, terr
	}
	if tr != nil {
		applyTransportExtras(tr, v)
		out["transport"] = tr
	}
	return out, nil
}

// applyTransportExtras fills path/host/service_name for vmess json links
// since buildTransport only knows about generic query params.
func applyTransportExtras(tr map[string]any, v vmessJSON) {
	switch tr["type"] {
	case "ws", "http", "httpupgrade":
		if v.Path != "" {
			tr["path"] = v.Path
		}
		if v.Host != "" {
			if tr["type"] == "http" {
				tr["host"] = []string{v.Host}
			} else {
				setHeader(tr, "Host", v.Host)
			}
		}
	case "grpc":
		if v.Path != "" {
			tr["service_name"] = v.Path
		}
	}
}

func setHeader(tr map[string]any, k, val string) {
	h, _ := tr["headers"].(map[string]any)
	if h == nil {
		h = map[string]any{}
		tr["headers"] = h
	}
	h[k] = val
}

// ---------------------------------------------------------------------------
// shadowsocks
// ---------------------------------------------------------------------------

func parseShadowsocksLink(u *url.URL) (map[string]any, error) {
	host, port, err := splitHostPort(u.Host)
	if err != nil {
		return nil, fmt.Errorf("ss: %w", err)
	}
	var method, password, plugin, pluginOpts string

	if u.User != nil {
		// SIP002: userinfo is base64(method:password)
		userInfo := decodeUserinfo(userInfo(u.User))
		parts := strings.SplitN(userInfo, ":", 2)
		if len(parts) != 2 {
			return nil, fmt.Errorf("ss: invalid userinfo")
		}
		method, password = parts[0], parts[1]
	} else {
		return nil, fmt.Errorf("ss: missing userinfo")
	}
	if method == "" || password == "" {
		return nil, fmt.Errorf("ss: missing method or password")
	}

	if pluginParam := u.Query().Get("plugin"); pluginParam != "" {
		segs := strings.SplitN(pluginParam, ";", 2)
		plugin = segs[0]
		if len(segs) == 2 {
			pluginOpts = segs[1]
		}
		switch plugin {
		case "obfs-local", "simple-obfs":
			plugin, pluginOpts = "obfs-local", strings.TrimPrefix(pluginOpts, "obfs-local;")
		case "v2ray-plugin":
		default:
			return nil, fmt.Errorf("%w: shadowsocks plugin", errUnsupportedProxy)
		}
	}

	out := map[string]any{
		"type":        "shadowsocks",
		"server":      host,
		"server_port": port,
		"method":      method,
		"password":    password,
	}
	if plugin != "" {
		out["plugin"] = plugin
		if pluginOpts != "" {
			out["plugin_opts"] = pluginOpts
		}
	}
	return out, nil
}

func decodeUserinfo(s string) string {
	decoded, err := base64Decode(s)
	if err != nil {
		return s
	}
	return string(decoded)
}

// ---------------------------------------------------------------------------
// trojan
// ---------------------------------------------------------------------------

func parseTrojan(u *url.URL) (map[string]any, error) {
	if u.User == nil || u.User.String() == "" {
		return nil, fmt.Errorf("trojan: missing password")
	}
	password := userInfo(u.User)
	host, port, err2 := splitHostPort(u.Host)
	if err2 != nil {
		return nil, fmt.Errorf("trojan: %w", err2)
	}
	q := u.Query()

	out := map[string]any{
		"type":        "trojan",
		"server":      host,
		"server_port": port,
		"password":    password,
	}
	// trojan implies TLS by default
	if q.Get("security") == "" {
		q.Set("security", "tls")
	}
	tls, tlsErr := buildTLS(q)
	if tlsErr != nil {
		return nil, tlsErr
	}
	if tls != nil {
		out["tls"] = tls
	}
	tr, terr := buildTransport(q.Get("type"), q)
	if terr != nil {
		return nil, terr
	}
	if tr != nil {
		out["transport"] = tr
	}
	return out, nil
}

// ---------------------------------------------------------------------------
// hysteria2
// ---------------------------------------------------------------------------

// Hysteria fingerprints the full certificate. sing-box's public-key
// pin is a different digest and cannot be derived from this value.
var errCertificatePin = errors.New("hysteria2: certificate pinSHA256 cannot be converted to a public-key pin")

func parseHysteria2(u *url.URL) (map[string]any, error) {
	auth := userInfo(u.User)
	host, port, err := splitHostPort(u.Host)
	if err != nil {
		return nil, fmt.Errorf("hysteria2: %w", err)
	}
	q := u.Query()

	tls := map[string]any{"enabled": true}
	if q.Get("sni") != "" {
		tls["server_name"] = q.Get("sni")
	}
	if q.Get("insecure") == "1" || strings.EqualFold(q.Get("insecure"), "true") {
		tls["insecure"] = true
	}
	if alpn := q.Get("alpn"); alpn != "" {
		tls["alpn"] = strings.Split(alpn, ",")
	} else {
		tls["alpn"] = []string{"h3"}
	}
	for key := range q {
		if strings.EqualFold(key, "pinSHA256") || strings.EqualFold(key, "pin-sha256") {
			return nil, errCertificatePin
		}
	}

	out := map[string]any{
		"type":        "hysteria2",
		"server":      host,
		"server_port": port,
		"tls":         tls,
	}
	if auth != "" {
		out["password"] = auth
	}
	if obfs := q.Get("obfs"); obfs != "" {
		out["obfs"] = map[string]any{
			"type":     obfs,
			"password": q.Get("obfs-password"),
		}
	}
	if ports := q.Get("mport"); ports != "" {
		var ranges []string
		for _, p := range strings.Split(ports, ",") {
			lo, hi, pair := strings.Cut(strings.ReplaceAll(p, "-", ":"), ":")
			if !pair {
				hi = lo
			}
			left, e1 := atoiStrict(lo)
			right, e2 := atoiStrict(hi)
			if e1 != nil || e2 != nil || right < left {
				return nil, fmt.Errorf("hysteria2: invalid port range")
			}
			ranges = append(ranges, lo+":"+hi)
		}
		out["server_ports"] = ranges
		if hop := q.Get("hop_interval"); hop != "" {
			out["hop_interval"] = normalizeMillis(hop)
		}
	}
	if up := q.Get("upmbps"); up != "" {
		if n, err := strconv.Atoi(up); err == nil && n > 0 {
			out["up_mbps"] = n
		}
	}
	if down := q.Get("downmbps"); down != "" {
		if n, err := strconv.Atoi(down); err == nil && n > 0 {
			out["down_mbps"] = n
		}
	}
	return out, nil
}

// ---------------------------------------------------------------------------
// tuic
// ---------------------------------------------------------------------------

func parseTUIC(u *url.URL) (map[string]any, error) {
	if u.User == nil {
		return nil, fmt.Errorf("tuic: missing credentials")
	}
	uuid := u.User.Username()
	password, _ := u.User.Password()
	if uuid == "" || password == "" {
		return nil, fmt.Errorf("tuic: missing uuid or password")
	}
	host, port, err := splitHostPort(u.Host)
	if err != nil {
		return nil, fmt.Errorf("tuic: %w", err)
	}
	q := u.Query()

	tls := map[string]any{"enabled": true}
	if q.Get("sni") != "" {
		tls["server_name"] = q.Get("sni")
	}
	if q.Get("alpn") != "" {
		tls["alpn"] = strings.Split(q.Get("alpn"), ",")
	} else {
		tls["alpn"] = []string{"h3"}
	}
	if q.Get("disable_sni") == "1" || strings.EqualFold(q.Get("disable_sni"), "true") {
		tls["disable_sni"] = true
	}
	if q.Get("allow_insecure") == "1" || strings.EqualFold(q.Get("allow_insecure"), "true") {
		tls["insecure"] = true
	}

	out := map[string]any{
		"type":        "tuic",
		"server":      host,
		"server_port": port,
		"uuid":        uuid,
		"tls":         tls,
	}
	if password != "" {
		out["password"] = password
	}
	if cc := q.Get("congestion_control"); cc != "" {
		out["congestion_control"] = cc
	} else {
		out["congestion_control"] = "bbr"
	}
	if m := q.Get("udp_relay_mode"); m != "" {
		out["udp_relay_mode"] = m
	}
	return out, nil
}
