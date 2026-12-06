package sub

import (
	"net/http"
	"testing"
)

func TestSubscriptionRedirectScopesCredentials(t *testing.T) {
	origin, err := http.NewRequest("GET", "https://panel.example.test/token", nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		target string
		keep   bool
	}{
		{"https://panel.example.test/next", true},
		{"https://other.example.test/next", false},
		{"https://panel.example.test:444/next", false},
		{"http://panel.example.test/next", false},
	} {
		req, err := http.NewRequest("GET", tc.target, nil)
		if err != nil {
			t.Fatal(err)
		}
		headers := []string{"X-HWID", "Authorization", "Referer"}
		for _, name := range headers {
			req.Header.Set(name, "dummy-sensitive-value")
		}
		if err := checkSubRedirect(req, []*http.Request{origin}); err != nil {
			t.Fatal(err)
		}
		for _, name := range headers {
			if got := req.Header.Get(name) != ""; got != tc.keep {
				t.Errorf("%s: %s presence = %t, want %t", tc.target, name, got, tc.keep)
			}
		}
	}
}
