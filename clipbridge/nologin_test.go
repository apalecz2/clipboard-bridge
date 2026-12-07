package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func noLoginConfig() *Config {
	cfg := testConfig()
	cfg.RequireLogin = false
	cfg.PasswordSHA256 = ""
	cfg.SessionSecret = nil
	cfg.APIToken = ""
	return cfg
}

func TestConfigWithoutLoginNeedsNoSecrets(t *testing.T) {
	t.Setenv("REQUIRE_LOGIN", "false")
	t.Setenv("APP_PASSWORD_SHA256", "")
	t.Setenv("SESSION_SECRET", "")
	t.Setenv("API_AUTH_TOKEN", "")
	t.Setenv("ALLOWED_ORIGINS", testOrigin)

	cfg, err := LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if cfg.RequireLogin {
		t.Fatal("RequireLogin = true, want false")
	}
}

func TestConfigRequiresSecretsByDefault(t *testing.T) {
	t.Setenv("REQUIRE_LOGIN", "")
	t.Setenv("APP_PASSWORD_SHA256", "")
	t.Setenv("SESSION_SECRET", "")
	t.Setenv("API_AUTH_TOKEN", "")
	t.Setenv("ALLOWED_ORIGINS", testOrigin)

	if _, err := LoadConfig(); err == nil {
		t.Fatal("LoadConfig succeeded with no secrets and REQUIRE_LOGIN unset")
	}
}

func TestWithoutLoginRoutesAreOpen(t *testing.T) {
	cfg := noLoginConfig()
	ts, _ := newTestServer(t, cfg)

	for _, path := range []string{"/api/text", "/api/state"} {
		res := do(t, ts, mustRequest(t, "GET", ts.URL+path, nil))
		if res.StatusCode != http.StatusOK {
			t.Fatalf("GET %s status = %d, want 200", path, res.StatusCode)
		}
	}

	// A script: no Origin, no API key.
	res := do(t, ts, mustRequest(t, "POST", ts.URL+"/api/text", strings.NewReader("from curl")))
	if res.StatusCode != http.StatusOK {
		t.Fatalf("POST /api/text status = %d, want 200", res.StatusCode)
	}
	res = do(t, ts, mustRequest(t, "GET", ts.URL+"/api/text", nil))
	if body, _ := io.ReadAll(res.Body); string(body) != "from curl" {
		t.Fatalf("text = %q, want %q", body, "from curl")
	}
}

func TestWithoutLoginForeignOriginsAreStillRefused(t *testing.T) {
	cfg := noLoginConfig()
	ts, _ := newTestServer(t, cfg)

	req := mustRequest(t, "POST", ts.URL+"/api/text", strings.NewReader("injected"))
	req.Header.Set("Origin", "https://evil.example.net")
	if res := do(t, ts, req); res.StatusCode != http.StatusForbidden {
		t.Fatalf("POST from foreign origin status = %d, want 403", res.StatusCode)
	}

	header := http.Header{}
	header.Set("Origin", "https://evil.example.net")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	url := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws"
	conn, _, err := websocket.Dial(ctx, url, &websocket.DialOptions{HTTPClient: ts.Client(), HTTPHeader: header})
	if err == nil {
		conn.CloseNow()
		t.Fatal("WebSocket from a foreign origin succeeded with login disabled")
	}
}

func TestWithoutLoginBrowserWebSocketConnects(t *testing.T) {
	cfg := noLoginConfig()
	ts, _ := newTestServer(t, cfg)

	header := http.Header{}
	header.Set("Origin", testOrigin)
	conn := dialWS(t, ts, cfg, header)
	awaitFrame(t, conn, "snapshot")
}

func TestWithoutLoginMeReportsItAndLoginIsGone(t *testing.T) {
	cfg := noLoginConfig()
	ts, _ := newTestServer(t, cfg)

	res := do(t, ts, mustRequest(t, "GET", ts.URL+"/api/auth/me", nil))
	if res.StatusCode != http.StatusOK {
		t.Fatalf("/api/auth/me status = %d, want 200", res.StatusCode)
	}
	var me struct {
		LoginRequired *bool `json:"loginRequired"`
	}
	if err := json.NewDecoder(res.Body).Decode(&me); err != nil {
		t.Fatal(err)
	}
	if me.LoginRequired == nil || *me.LoginRequired {
		t.Fatalf("loginRequired = %v, want false", me.LoginRequired)
	}

	// Even the configured password, were one set, gets nothing.
	if res := login(t, ts, "hunter2"); res.StatusCode != http.StatusNotFound {
		t.Fatalf("login status = %d, want 404", res.StatusCode)
	}
}
