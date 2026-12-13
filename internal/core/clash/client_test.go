package clash

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestProbeDelay(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		q := r.URL.Query()
		if r.URL.Path != "/proxies/Alpha/delay" || q.Get("timeout") != "3000" ||
			q.Get("url") != "https://www.gstatic.com/generate_204" {
			t.Errorf("unexpected probe: %s", r.URL)
		}
		_, _ = w.Write([]byte(`{"delay":42}`))
	}))
	defer srv.Close()
	ms, err := New(srv.URL, "").ProbeDelay(t.Context(), "Alpha")
	if err != nil || ms != 42 || calls.Load() != 1 {
		t.Fatalf("got %d ms, %d requests, error %v", ms, calls.Load(), err)
	}
}

func TestConnections(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/connections" || r.Header.Get("Authorization") != "Bearer test" {
			t.Error("unexpected request")
		}
		_, _ = w.Write([]byte(`{"connections":[{"metadata":{"type":"tun/tun-in","sourcePort":"12345","destinationIP":"1.1.1.1","destinationPort":"80"}}]}`))
	}))
	defer srv.Close()
	c := New(srv.URL, "test")
	result, err := c.Connections(context.Background())
	if err != nil || len(result) != 1 {
		t.Fatalf("%+v %v", result, err)
	}
	m := result[0].Metadata
	if m.Type != "tun/tun-in" || m.SourcePort != "12345" || m.DestinationIP != "1.1.1.1" || m.DestinationPort != "80" {
		t.Fatalf("wrong metadata: %+v", m)
	}
}

func TestConnectionsDeadline(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := New(srv.URL, "").Connections(ctx); err == nil {
		t.Fatal("deadline ignored")
	}
}

func TestMissingAPIFields(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("{}")) }))
	defer srv.Close()
	c := New(srv.URL, "")
	if _, err := c.Version(); err == nil {
		t.Error("empty readiness response")
	}
	if _, err := c.ProxiesContext(t.Context()); err == nil {
		t.Error("missing proxy map")
	}
	if _, err := c.ProbeDelay(t.Context(), "fixture"); err == nil {
		t.Error("missing delay treated as 0 ms")
	}
}
