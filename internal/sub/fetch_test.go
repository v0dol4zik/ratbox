package sub

import (
	"github.com/v0dol4zik/ratbox/internal/textutil"

	"encoding/base64"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const fetchRealLink = "vless://uuid@1.2.3.4:443?type=tcp&security=tls#RealNode"

// fetchServer imitates a subscription panel that gates on the client
// User-Agent: unknown agents get HTTP 400 or a placeholder node, while a
// recognized identity receives the real list.
func fetchServer(t *testing.T, known []string, unknownStatus int, placeholder, real string) (*httptest.Server, *int32) {
	t.Helper()
	var requests int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		count := atomic.AddInt32(&requests, 1)
		_ = count
		ua := strings.ToLower(r.Header.Get("User-Agent"))
		for _, token := range known {
			if strings.Contains(ua, token) {
				w.Header().Set("Content-Type", "text/plain")
				_, _ = w.Write([]byte(real))
				return
			}
		}
		if placeholder != "" {
			w.Header().Set("Content-Type", "text/plain")
			_, _ = w.Write([]byte(placeholder))
			return
		}
		http.Error(w, "blocked", unknownStatus)
	}))
	t.Cleanup(srv.Close)
	return srv, &requests
}

func TestFetchAcceptsSingBoxIdentity(t *testing.T) {
	// The browser UA leads the list now; this panel serves it a placeholder,
	// so the sing-box identity must still be reached on the second attempt.
	srv, requests := fetchServer(t, []string{"sing-box"}, 0, "vless://uuid@0.0.0.0:1?type=tcp#Unsupported", fetchRealLink)
	nodes, err := Fetch(srv.URL, 5*time.Second, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(nodes) != 1 || nodes[0].Tag != "RealNode" {
		t.Fatalf("nodes: %+v", nodes)
	}
	if atomic.LoadInt32(requests) != 2 {
		t.Fatalf("expected browser then sing-box, got %d requests", *requests)
	}
}

func TestFetchFallsThroughPlaceholderToRecognizedClient(t *testing.T) {
	// The placeholder every unknown client gets from the panel on the first
	// try: a vless link to 0.0.0.0:1 named "app not supported".
	placeholder := "vless://uuid@0.0.0.0:1?type=tcp#%D0%9F%D1%80%D0%B8%D0%BB%D0%BE%D0%B6%D0%B5%D0%BD%D0%B8%D0%B5%20%D0%BD%D0%B5%20%D0%BF%D0%BE%D0%B4%D0%B4%D0%B5%D1%80%D0%B6%D0%B8%D0%B2%D0%B0%D0%B5%D1%82%D1%81%D1%8F"
	srv, requests := fetchServer(t, []string{"v2rayng"}, 0, placeholder, fetchRealLink)
	nodes, err := Fetch(srv.URL, 5*time.Second, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(nodes) != 1 || nodes[0].Tag != "RealNode" {
		t.Fatalf("nodes: %+v", nodes)
	}
	if atomic.LoadInt32(requests) < 2 {
		t.Fatalf("expected fallback attempts, got %d", *requests)
	}
}

func TestFetchRejectsAllPlaceholderResponse(t *testing.T) {
	placeholder := "vless://uuid@0.0.0.0:1?type=tcp#Unsupported-app"
	srv, _ := fetchServer(t, nil, 0, placeholder, "")
	_, err := Fetch(srv.URL, 5*time.Second, "", "")
	if err == nil || !strings.Contains(err.Error(), "placeholder") {
		t.Fatalf("expected a placeholder error, got %v", err)
	}
}

func TestFetchReportsBlockedStatus(t *testing.T) {
	srv, _ := fetchServer(t, nil, http.StatusBadRequest, "", "")
	_, err := Fetch(srv.URL, 5*time.Second, "", "")
	if err == nil || !strings.Contains(err.Error(), "http 400") {
		t.Fatalf("expected the blocked status, got %v", err)
	}
}

func TestFetchBrowserUADefault(t *testing.T) {
	// The FlClash approach: a plain browser UA gets the default payload from
	// services that do not gate apps. One request must suffice.
	var requests int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&requests, 1)
		if strings.Contains(r.Header.Get("User-Agent"), "Mozilla/5.0") {
			_, _ = w.Write([]byte(fetchRealLink))
			return
		}
		_, _ = w.Write([]byte("vless://uuid@0.0.0.0:1?type=tcp#Unsupported"))
	}))
	defer srv.Close()
	nodes, err := Fetch(srv.URL, 5*time.Second, "", "")
	if err != nil || len(nodes) != 1 {
		t.Fatalf("%v (%d nodes)", err, len(nodes))
	}
	if atomic.LoadInt32(&requests) != 1 {
		t.Fatalf("expected a single request, got %d", requests)
	}
}

func TestFetchBasicAuthFromUserinfo(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, pass, ok := r.BasicAuth()
		if !ok || user != "token" || pass != "secret" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte(fetchRealLink))
	}))
	defer srv.Close()
	withCreds := strings.Replace(srv.URL, "http://", "http://token:secret@", 1)
	nodes, err := Fetch(withCreds, 5*time.Second, "", "")
	if err != nil || len(nodes) != 1 {
		t.Fatalf("basic auth fetch: %v (%d nodes)", err, len(nodes))
	}
	clean, authHeader := splitSubCredentials(withCreds)
	if strings.Contains(clean, "secret") || authHeader == "" {
		t.Fatalf("userinfo must not stay in the url: %q %q", clean, authHeader)
	}
}

func TestFetchBasicAuthDecodesUserinfo(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, pass, ok := r.BasicAuth()
		if !ok || user != "token" || pass != "p@ss" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte(fetchRealLink))
	}))
	defer srv.Close()
	withCreds := strings.Replace(srv.URL, "http://", "http://token:p%40ss@", 1)
	if _, err := Fetch(withCreds, time.Second, "", ""); err != nil {
		t.Fatalf("escaped basic auth: %v", err)
	}
}

func TestFetchUsesOneOverallDeadlineAndRedactsErrors(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		<-r.Context().Done()
	}))
	defer srv.Close()
	target := srv.URL + "/token/abcd?secret=xyz"
	started := time.Now()
	_, err := Fetch(target, 80*time.Millisecond, "", "")
	if err == nil {
		t.Fatal("hanging subscription succeeded")
	}
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Fatalf("overall deadline took %s", elapsed)
	}
	if requests.Load() != 1 {
		t.Fatalf("deadline allowed %d fallback requests", requests.Load())
	}
	if strings.Contains(err.Error(), "abcd") || strings.Contains(err.Error(), "xyz") {
		t.Fatalf("error leaked subscription secrets: %v", err)
	}
}

func TestFetchRejectsOversizedResponse(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(fetchRealLink + "\n" + strings.Repeat(" ", 8<<20)))
	}))
	defer srv.Close()
	if _, err := Fetch(srv.URL, 10*time.Second, "", ""); err == nil || !strings.Contains(err.Error(), "exceeds 8 MiB") {
		t.Fatalf("oversized response was not rejected: %v", err)
	}
}

func TestParseReportSeparatesInvalidAndUnsupported(t *testing.T) {
	badVMess := base64.StdEncoding.EncodeToString([]byte(`{"add":"example.test","port":70000,"id":"uuid"}`))
	body := fetchRealLink + "\nvmess://" + badVMess
	report, err := ParseSubscriptionBodyReport(body)
	if err != nil || len(report.Nodes) != 1 || report.Invalid != 1 || report.Skipped != 0 {
		t.Fatalf("unexpected link report: %+v, %v", report, err)
	}

	clash := "proxies:\n" +
		"  - {name: good, type: trojan, server: example.test, port: 443, password: pw}\n" +
		"  - {name: unsupported, type: socks5, server: example.test, port: 1080}\n"
	report, err = ParseSubscriptionBodyReport(clash)
	if err != nil || len(report.Nodes) != 1 || report.Invalid != 0 || report.Skipped != 1 {
		t.Fatalf("unexpected clash report: %+v, %v", report, err)
	}
}

func TestFetchRejectsPartialInvalidImport(t *testing.T) {
	badVMess := base64.StdEncoding.EncodeToString([]byte(`{"add":"example.test","port":70000,"id":"uuid"}`))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(fetchRealLink + "\nvmess://" + badVMess))
	}))
	defer srv.Close()
	if _, err := Fetch(srv.URL, 5*time.Second, "", ""); err == nil || !strings.Contains(err.Error(), "refusing a partial import") {
		t.Fatalf("partial invalid import was accepted: %v", err)
	}
}

func TestFetchReportsUnsupportedNodes(t *testing.T) {
	body := `{"outbounds":[` +
		`{"type":"vless","tag":"ok","server":"1.2.3.4","server_port":443,"uuid":"u"},` +
		`{"type":"vless","tag":"xh","server":"1.2.3.4","server_port":443,"uuid":"u","transport":{"type":"xhttp"}}]}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()
	res, err := FetchSub(srv.URL, 5*time.Second, "", "")
	if err != nil || res.Skipped != 1 || res.Invalid != 0 || len(res.Nodes) != 1 {
		t.Fatalf("unexpected fetch report: %+v, %v", res, err)
	}
}

func TestSafeTextRemovesTerminalControls(t *testing.T) {
	got := SafeText("ok\x1b]0;title\a\nnext\u200d")
	if strings.ContainsAny(got, "\x1b\a\n\r\t") || strings.Contains(got, "\u200d") {
		t.Fatalf("unsafe terminal text %q", got)
	}
	if !strings.Contains(got, "ok") || !strings.Contains(got, "next") {
		t.Fatalf("printable content lost %q", got)
	}
}

func TestParseSubscriptionUserInfo(t *testing.T) {
	info := parseSubscriptionUserInfo("upload=1111; download=2222; total=3333; expire=1700000000")
	if info == nil || info.Upload != 1111 || info.Download != 2222 || info.Total != 3333 || info.Expire != 1700000000 {
		t.Fatalf("%+v", info)
	}
	if parseSubscriptionUserInfo("") != nil {
		t.Fatal("empty header must produce nil")
	}
	if parseSubscriptionUserInfo("upload=bogus; total=-5") != nil {
		t.Fatal("garbage fields must not fabricate an info struct")
	}
}

func TestDispositionFilename(t *testing.T) {
	if got := dispositionFilename("attachment; filename=\"My Sub.yaml\""); got != "My Sub.yaml" {
		t.Fatalf("filename: %q", got)
	}
	if got := dispositionFilename("attachment; filename*=UTF-8''%D0%9C%D0%BE%D1%8F.yaml"); got != "Моя.yaml" {
		t.Fatalf("filename*: %q", got)
	}
	if dispositionFilename("") != "" || dispositionFilename("inline") != "" {
		t.Fatal("absent or bare dispositions must stay empty")
	}
}

func TestFetchSubCarriesMetadata(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Subscription-Userinfo", "upload=10; download=20; total=30; expire=1893456000")
		w.Header().Set("Content-Disposition", "attachment; filename=\"provider.yaml\"")
		_, _ = w.Write([]byte(fetchRealLink))
	}))
	defer srv.Close()
	res, err := FetchSub(srv.URL, 5*time.Second, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if res.Info == nil || res.Info.Total != 30 || res.Info.Expire != 1893456000 {
		t.Fatalf("info: %+v", res.Info)
	}
	if res.Filename != "provider.yaml" {
		t.Fatalf("filename: %q", res.Filename)
	}
}

func TestFetchStopsOnAuthoritativeEmptyResponse(t *testing.T) {
	// Mirror of the observed Remnawave-style panel behavior: most identities get a
	// placeholder, ClashforWindows passes the gate and receives a valid
	// but empty config. The fetch must stop there with a clear verdict.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ua := strings.ToLower(r.Header.Get("User-Agent"))
		if strings.Contains(ua, "clashforwindows") {
			_, _ = w.Write([]byte("mixed-port: 7890\nproxies: []\n"))
			return
		}
		_, _ = w.Write([]byte("vless://uuid@0.0.0.0:1?type=tcp#Unsupported"))
	}))
	defer srv.Close()
	_, err := Fetch(srv.URL, 5*time.Second, "", "")
	if err == nil || !strings.Contains(err.Error(), "served no nodes") {
		t.Fatalf("expected the empty-subscription verdict, got %v", err)
	}
}

func TestParseClashYAMLEmptyIsAuthoritative(t *testing.T) {
	_, err := ParseSubscriptionBody("proxies: []\n")
	if !errors.Is(err, errEmptySubscription) {
		t.Fatalf("expected the empty sentinel, got %v", err)
	}
}

func TestFetchDeviceIDDemand(t *testing.T) {
	// Mirror of an HWID-gating provider: without X-HWID every identity gets
	// http 400 "Для подписки нужен ID устройства. Включите X-HWID…"; with
	// the header the service serves a real payload and binds a device slot.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-HWID") == "" {
			http.Error(w, "Для подписки нужен ID устройства. Включите X-HWID в настройках клиента.", http.StatusBadRequest)
			return
		}
		_, _ = w.Write([]byte(fetchRealLink))
	}))
	defer srv.Close()
	_, err := Fetch(srv.URL, 5*time.Second, "", "")
	if !errors.Is(err, ErrDeviceIDRequired) {
		t.Fatalf("expected the device-id demand, got %v", err)
	}
	nodes, err := Fetch(srv.URL, 5*time.Second, "", "0123456789abcdef")
	if err != nil || len(nodes) != 1 {
		t.Fatalf("with a device id: %v (%d nodes)", err, len(nodes))
	}
}

func TestFetchSurfacesPlainTextRefusals(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "Достигнут лимит устройств (1). Отключите лишнее устройство.", http.StatusForbidden)
	}))
	defer srv.Close()
	_, err := Fetch(srv.URL, 5*time.Second, "", "someid")
	if err == nil || !strings.Contains(err.Error(), "лимит устройств") {
		t.Fatalf("expected the refusal text, got %v", err)
	}
}

func TestFetchRedactsQueryTokens(t *testing.T) {
	redacted := textutil.RedactURL("https://sub.example.test/token/abcd?secret=xyz")
	if strings.Contains(redacted, "secret=xyz") || strings.Contains(redacted, "abcd") || strings.Contains(redacted, "token") {
		t.Fatalf("token leaked: %s", redacted)
	}
	if !strings.HasPrefix(redacted, "sub.example.test") {
		t.Fatalf("host lost: %s", redacted)
	}
}

func TestPlaceholderParsing(table *testing.T) {
	table.Run("unspecified server", func(t *testing.T) {
		n, err := ParseLink(fetchRealLink)
		if err != nil {
			t.Fatal(err)
		}
		if isPlaceholderNode(n) {
			t.Fatal("real node misclassified as placeholder")
		}
	})
}

// Panels of the Marzban kind serve a full sing-box config to a sing-box
// client identity instead of share links.
const fetchConfigBody = `{
  "outbounds": [
    {"type": "selector", "tag": "ratbox", "outbounds": ["a", "b"]},
    {"type": "vless", "tag": "a", "server": "1.2.3.4", "server_port": 443, "uuid": "u"},
    {"type": "trojan", "tag": "b", "server": "5.6.7.8", "server_port": 443, "password": "p"},
    {"type": "direct", "tag": "direct"}
  ]
}`

func TestParseSingBoxConfigBody(t *testing.T) {
	nodes, err := ParseSubscriptionBody(fetchConfigBody)
	if err != nil {
		t.Fatal(err)
	}
	if len(nodes) != 2 || nodes[0].Tag != "a" || nodes[1].Tag != "b" || nodes[0].Protocol != "vless" {
		t.Fatalf("nodes: %+v", nodes)
	}
}

func TestParseSingBoxConfigBase64Wrapped(t *testing.T) {
	wrapped := base64Std(fetchConfigBody)
	nodes, err := ParseSubscriptionBody(wrapped)
	if err != nil {
		t.Fatal(err)
	}
	if len(nodes) != 2 {
		t.Fatalf("nodes: %+v", nodes)
	}
}

func TestClashYAMLGetsNamedFormat(t *testing.T) {
	_, err := ParseSubscriptionBody("mixed-port: 7890\nproxies:\n  - name: x\n    type: ss\n")
	if err == nil || !strings.Contains(err.Error(), "clash yaml") {
		t.Fatalf("expected a clash yaml hint, got %v", err)
	}
}

func TestHTMLResponseGetsNamedFormat(t *testing.T) {
	_, err := ParseSubscriptionBody("<html><body>login required</body></html>")
	if err == nil || !strings.Contains(err.Error(), "html") {
		t.Fatalf("expected an html hint, got %v", err)
	}
}

func TestConfigWithoutProxiesFails(t *testing.T) {
	_, err := ParseSubscriptionBody(`{"outbounds":[{"type":"selector","tag":"s","outbounds":["direct"]},{"type":"direct","tag":"direct"}]}`)
	if err == nil || !strings.Contains(err.Error(), "no proxy outbounds") {
		t.Fatalf("expected the no-proxies error, got %v", err)
	}
}

func base64Std(s string) string {
	return base64.StdEncoding.EncodeToString([]byte(s))
}
