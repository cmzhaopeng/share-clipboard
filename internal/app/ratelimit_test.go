package app

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestLoginLockedAfterRepeatedFailures(t *testing.T) {
	application, err := New(Config{
		DataDir:                t.TempDir(),
		BootstrapAdminUsername: "tester",
		BootstrapAdminPassword: "secret-pass",
		SessionSecret:          "test-session-secret-123456",
		PublicBaseURL:          "http://127.0.0.1:9999",
		AllowInsecureHTTP:      true,
	})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	server := httptest.NewServer(application.Handler())
	defer server.Close()

	login := func(password, forwardedFor string) int {
		req, _ := http.NewRequest(http.MethodPost, server.URL+"/api/login", strings.NewReader(`{"username":"tester","password":"`+password+`"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", "http://127.0.0.1:9999")
		if forwardedFor != "" {
			req.Header.Set("X-Forwarded-For", forwardedFor)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("login: %v", err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}

	for i := 0; i < limitPerName; i++ {
		if got := login("wrong", ""); got != http.StatusUnauthorized {
			t.Fatalf("attempt %d: status %d, want 401", i+1, got)
		}
	}
	// a different address doesn't reset the per-name count, and even the right
	// password is refused while locked
	if got := login("secret-pass", "198.51.100.7"); got != http.StatusTooManyRequests {
		t.Fatalf("after %d failures: status %d, want 429", limitPerName, got)
	}
}

func TestClientIPTrustsOnlyLocalProxies(t *testing.T) {
	cases := []struct{ remote, xff, want string }{
		{"203.0.113.5:4000", "1.2.3.4", "203.0.113.5"},
		{"127.0.0.1:5000", "198.51.100.7", "198.51.100.7"},
		{"127.0.0.1:5000", "1.2.3.4, 198.51.100.7", "198.51.100.7"},
		{"172.17.0.1:5000", "2001:db8::9", "2001:db8::9"},
		{"127.0.0.1:5000", "nonsense", "127.0.0.1"},
	}
	for _, c := range cases {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.RemoteAddr = c.remote
		r.Header.Set("X-Forwarded-For", c.xff)
		r.Header.Set("X-Real-IP", "1.2.3.4")
		if got := clientIP(r); got != c.want {
			t.Errorf("remote %s xff %q: got %s, want %s", c.remote, c.xff, got, c.want)
		}
	}
}
