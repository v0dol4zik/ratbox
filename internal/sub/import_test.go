package sub

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestLinkEncodingAndValidation(t *testing.T) {
	n, err := ParseLink("trojan://a+b%3Ac@example.test:443#A%2520B+C")
	if err != nil || n.Tag != "A%20B+C" || !strings.Contains(string(n.Outbound), `"password":"a+b:c"`) {
		t.Fatal("credentials or fragment decoded twice")
	}
	for _, link := range []string{"trojan://x@:443", "trojan://x@192.0.2.1:0", "vless://dummy@example.test?security=reality", "ss://method:dummy@example.test?plugin=shadow-tls", "hy2://dummy@example.test:600-500"} {
		if _, err := ParseLink(link); err == nil {
			t.Errorf("accepted invalid synthetic input %q", link)
		}
	}
	for _, link := range []string{"hy2://dummy@[2001:db8::1]", "hy2://dummy@example.test:443,500-550"} {
		if _, err := ParseLink(link); err != nil {
			t.Error(err)
		}
	}
	payload := base64.StdEncoding.EncodeToString([]byte(`{"add":"example.test","port":443,"id":"dummy","tls":"none","ps":"fixture"}`))
	n, err = ParseLink("VMESS://" + payload)
	if err != nil || n.Tag != "fixture" || strings.Contains(string(n.Outbound), `"tls"`) {
		t.Fatal("incorrect VMess name or TLS mode")
	}
}

func TestMixedFormatsAndClashTransports(t *testing.T) {
	report, err := ParseSubscriptionBodyReport("trojan://p@example.test:443\nother://dummy\nvless://dummy@example.test?type=xhttp")
	if err != nil || len(report.Nodes) != 1 || report.Skipped != 2 || report.Invalid != 0 {
		t.Fatal("unsupported link count")
	}
	report, err = ParseSubscriptionBodyReport(`{"outbounds":[{"type":"unknown","tag":"x"},{"type":"http","tag":"y","server":"example.test","server_port":"bad"}]}`)
	if err == nil || report.Skipped != 1 || report.Invalid != 1 {
		t.Fatal("invalid outbounds imported")
	}
	for _, network := range []string{"h2", "http", "ws"} {
		opts := "path: [/path], headers: {host: [example.test]}"
		if network == "h2" {
			opts = "path: /path, host: [example.test]"
		}
		if network == "ws" {
			opts = "path: /path, headers: {host: example.test}"
		}
		report, err := ParseClashYAMLReport("proxies:\n  - {type: trojan, server: node.example.test, port: 443, password: dummy, network: " + network + ", " + network + "-opts: {" + opts + "}}")
		if err != nil {
			t.Fatal(err)
		}
		var obj struct {
			Transport json.RawMessage `json:"transport"`
		}
		if err := json.Unmarshal(report.Nodes[0].Outbound, &obj); err != nil || !strings.Contains(string(obj.Transport), "/path") || !strings.Contains(string(obj.Transport), "example.test") {
			t.Error("missing transport options", network)
		}
	}
	if _, err := ParseClashYAMLReport("proxies:\n  - {type: hy2, server: example.test, port: 443, pinSHA256: dummy}"); err != errCertificatePin {
		t.Fatal("unsafe pin conversion")
	}
	for _, v := range []string{"-5", "1.5 Mbps", "10 Gbps"} {
		if clashMbps(v) != 0 {
			t.Fatal("wrong units accepted")
		}
	}
}

func TestFetchPrivacyAndMixedPlaceholder(t *testing.T) {
	if deviceIDRequired("HWID denied") || !deviceIDRequired("X-HWID required") {
		t.Fatal("device registration classification")
	}
	if dispositionFilename(`attachment; FileName="A+B; C"`) != "A+B; C" {
		t.Fatal("bad filename")
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u, p, ok := r.BasicAuth()
		if u != "dummy" || p != "" || !ok {
			t.Error("missing Basic username delimiter")
		}
		if r.URL.Path == "/private" {
			http.Error(w, "private "+r.Header.Get("Authorization"), 400)
			return
		}
		_, _ = w.Write([]byte("trojan://dummy@example.test:443\ntrojan://dummy@0.0.0.0:1#Unsupported"))
	}))
	defer srv.Close()
	raw := strings.Replace(srv.URL, "http://", "http://dummy@", 1)
	for _, suffix := range []string{"/private", "/private/%xx"} {
		if _, err := FetchSub(raw+suffix, time.Second, "", ""); err == nil || strings.Contains(err.Error(), "private") || strings.Contains(err.Error(), "Basic") {
			t.Fatal("reflected request leaked")
		}
	}
	res, err := FetchSub(raw, time.Second, "", "")
	if err != nil || len(res.Nodes) != 1 || res.Skipped != 1 {
		t.Fatal("mixed placeholder not filtered")
	}
}
