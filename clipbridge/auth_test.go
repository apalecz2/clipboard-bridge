package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func login(t *testing.T, ts *httptest.Server, password string) *http.Response {
	t.Helper()
	req := mustRequest(t, "POST", ts.URL+"/api/auth/login", strings.NewReader(`{"password":"`+password+`"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", testOrigin)
	return do(t, ts, req)
}

func TestLoginIssuesASessionCookieThatWorks(t *testing.T) {
	cfg := testConfig()
	ts, _ := newTestServer(t, cfg)

	res := login(t, ts, "hunter2")
	if res.StatusCode != http.StatusOK {
		t.Fatalf("login status = %d, want 200", res.StatusCode)
	}

	var session *http.Cookie
	for _, c := range res.Cookies() {
		if c.Name == sessionCookie {
			session = c
		}
	}
	if session == nil {
		t.Fatal("no session cookie set")
	}
	if !session.HttpOnly {
		t.Error("session cookie is not HttpOnly")
	}
	if session.SameSite != http.SameSiteLaxMode {
		t.Error("session cookie is not SameSite=Lax")
	}
	if session.Secure {
		t.Error("cookie marked Secure with COOKIE_SECURE=false")
	}

	req := mustRequest(t, "GET", ts.URL+"/api/state", nil)
	req.AddCookie(session)
	if got := do(t, ts, req); got.StatusCode != http.StatusOK {
		t.Fatalf("cookie-authenticated request status = %d, want 200", got.StatusCode)
	}
}

func TestLoginRejectsTheWrongPassword(t *testing.T) {
	cfg := testConfig()
	ts, _ := newTestServer(t, cfg)

	res := login(t, ts, "not the password")
	if res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", res.StatusCode)
	}
	for _, c := range res.Cookies() {
		if c.Name == sessionCookie && c.Value != "" {
			t.Fatal("failed login still set a session cookie")
		}
	}
}

func TestLoginIsRateLimited(t *testing.T) {
	cfg := testConfig()
	ts, _ := newTestServer(t, cfg)

	var limited bool
	for i := 0; i < loginMaxAttempts+3; i++ {
		if login(t, ts, "wrong").StatusCode == http.StatusTooManyRequests {
			limited = true
			break
		}
	}
	if !limited {
		t.Fatal("brute force was never rate limited")
	}
}

func TestForgedSessionCookieIsRejected(t *testing.T) {
	cfg := testConfig()
	ts, _ := newTestServer(t, cfg)

	forged := []string{
		"9999999999|deadbeef",
		"9999999999|",
		"|",
		"not-a-session",
	}
	for _, value := range forged {
		req := mustRequest(t, "GET", ts.URL+"/api/state", nil)
		req.AddCookie(&http.Cookie{Name: sessionCookie, Value: value})
		if res := do(t, ts, req); res.StatusCode != http.StatusUnauthorized {
			t.Fatalf("forged cookie %q got status %d, want 401", value, res.StatusCode)
		}
	}
}

func TestExpiredSessionCookieIsRejected(t *testing.T) {
	cfg := testConfig()
	auth := NewAuth(cfg)
	ts, _ := newTestServer(t, cfg)

	stale := auth.sessionValue(time.Now().Add(-time.Minute))
	req := mustRequest(t, "GET", ts.URL+"/api/state", nil)
	req.AddCookie(&http.Cookie{Name: sessionCookie, Value: stale})

	if res := do(t, ts, req); res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", res.StatusCode)
	}
}

func TestWrongAPIKeyIsRejected(t *testing.T) {
	cfg := testConfig()
	ts, _ := newTestServer(t, cfg)

	req := mustRequest(t, "GET", ts.URL+"/api/state", nil)
	req.Header.Set("X-API-Key", "test-token-0123456780")
	if res := do(t, ts, req); res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", res.StatusCode)
	}
}

func TestLogoutClearsTheCookie(t *testing.T) {
	cfg := testConfig()
	ts, _ := newTestServer(t, cfg)

	res := do(t, ts, mustRequest(t, "POST", ts.URL+"/api/auth/logout", nil))
	if res.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", res.StatusCode)
	}
	for _, c := range res.Cookies() {
		if c.Name == sessionCookie {
			if c.Value != "" || c.MaxAge >= 0 {
				t.Fatalf("logout cookie = %+v, want cleared", c)
			}
			return
		}
	}
	t.Fatal("logout did not clear the cookie")
}

func TestMutatingRequestsFromAForeignOriginAreRefused(t *testing.T) {
	cfg := testConfig()
	ts, _ := newTestServer(t, cfg)

	res := login(t, ts, "hunter2")
	var session *http.Cookie
	for _, c := range res.Cookies() {
		if c.Name == sessionCookie {
			session = c
		}
	}
	if session == nil {
		t.Fatal("no session cookie")
	}

	req := mustRequest(t, "POST", ts.URL+"/api/text", strings.NewReader("injected"))
	req.AddCookie(session)
	req.Header.Set("Origin", "https://evil.example.net")

	if got := do(t, ts, req); got.StatusCode != http.StatusForbidden {
		t.Fatalf("status = %d, want 403", got.StatusCode)
	}
}

func TestLoginFromAForeignOriginIsRefused(t *testing.T) {
	cfg := testConfig()
	ts, _ := newTestServer(t, cfg)

	req := mustRequest(t, "POST", ts.URL+"/api/auth/login", strings.NewReader(`{"password":"hunter2"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", "https://evil.example.net")

	if res := do(t, ts, req); res.StatusCode != http.StatusForbidden {
		t.Fatalf("status = %d, want 403", res.StatusCode)
	}
}

func TestOriginMatching(t *testing.T) {
	cfg := testConfig()
	cfg.AllowedOrigins = []string{"https://clip.example.com", "http://192.168.1.10:8090"}

	allowed := []string{"https://clip.example.com", "https://clip.example.com/", "HTTPS://CLIP.EXAMPLE.COM", "http://192.168.1.10:8090"}
	for _, o := range allowed {
		if !cfg.OriginAllowed(o) {
			t.Errorf("OriginAllowed(%q) = false, want true", o)
		}
	}

	denied := []string{"", "https://clip.example.com.evil.net", "http://clip.example.com", "https://evil.net", "null"}
	for _, o := range denied {
		if cfg.OriginAllowed(o) {
			t.Errorf("OriginAllowed(%q) = true, want false", o)
		}
	}

	hosts := cfg.OriginHosts()
	if len(hosts) != 2 || hosts[0] != "clip.example.com" || hosts[1] != "192.168.1.10:8090" {
		t.Fatalf("OriginHosts() = %v", hosts)
	}
}
