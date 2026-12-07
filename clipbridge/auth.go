package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	sessionCookie = "clipbridge_session"
	sessionTTL    = 30 * 24 * time.Hour

	loginWindow      = time.Minute
	loginMaxAttempts = 10
)

// Auth issues and validates session cookies and API keys.
type Auth struct {
	cfg     *Config
	limiter *attemptLimiter
}

func NewAuth(cfg *Config) *Auth {
	return &Auth{cfg: cfg, limiter: newAttemptLimiter(loginMaxAttempts, loginWindow)}
}

// Middleware rejects any request that carries neither a valid session cookie
// nor a valid X-API-Key. The WebSocket handshake is an ordinary HTTP request,
// so it is covered by the same check; the API-key branch is simply unreachable
// from a browser, which cannot set headers on an upgrade.
func (a *Auth) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if a.Authenticated(r) {
			next.ServeHTTP(w, r)
			return
		}
		writeJSONError(w, http.StatusUnauthorized, "unauthorized")
	})
}

// Authenticated reports whether a request carries valid credentials. With
// login disabled every request does.
func (a *Auth) Authenticated(r *http.Request) bool {
	if !a.cfg.RequireLogin {
		return true
	}
	if key := r.Header.Get("X-API-Key"); key != "" {
		if subtle.ConstantTimeCompare([]byte(key), []byte(a.cfg.APIToken)) == 1 {
			return true
		}
	}
	if ck, err := r.Cookie(sessionCookie); err == nil {
		return a.validSession(ck.Value)
	}
	return false
}

// HandleLogin exchanges the shared password for a session cookie.
func (a *Auth) HandleLogin(w http.ResponseWriter, r *http.Request) {
	if !a.cfg.RequireLogin {
		writeJSONError(w, http.StatusNotFound, "login is disabled (REQUIRE_LOGIN=false)")
		return
	}
	ip := clientIP(r)
	if !a.limiter.allow(ip) {
		writeJSONError(w, http.StatusTooManyRequests, "too many attempts, wait a minute")
		return
	}

	var body struct {
		Password string `json:"password"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSONError(w, http.StatusBadRequest, "expected {\"password\": \"...\"}")
		return
	}

	sum := sha256.Sum256([]byte(body.Password))
	got := hex.EncodeToString(sum[:])
	if subtle.ConstantTimeCompare([]byte(got), []byte(a.cfg.PasswordSHA256)) != 1 {
		slog.Warn("failed login", "ip", ip)
		writeJSONError(w, http.StatusUnauthorized, "wrong password")
		return
	}

	a.limiter.reset(ip)
	expiry := time.Now().Add(sessionTTL)
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookie,
		Value:    a.sessionValue(expiry),
		Path:     "/",
		Expires:  expiry,
		MaxAge:   int(sessionTTL.Seconds()),
		HttpOnly: true,
		Secure:   a.cfg.CookieSecure,
		SameSite: http.SameSiteLaxMode,
	})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "expiresAt": expiry.UTC()})
}

// HandleLogout clears the cookie.
func (a *Auth) HandleLogout(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookie,
		Value:    "",
		Path:     "/",
		Expires:  time.Unix(0, 0),
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   a.cfg.CookieSecure,
		SameSite: http.SameSiteLaxMode,
	})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// HandleMe is the frontend's probe on load: is this browser already signed in?
func (a *Auth) HandleMe(w http.ResponseWriter, r *http.Request) {
	if !a.Authenticated(r) {
		writeJSONError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	// loginRequired tells the frontend whether a "Sign out" button means
	// anything.
	writeJSON(w, http.StatusOK, map[string]any{
		"authenticated": true,
		"loginRequired": a.cfg.RequireLogin,
	})
}

// sessionValue builds "expiry|HMAC-SHA256(secret, expiry)".
func (a *Auth) sessionValue(expiry time.Time) string {
	exp := strconv.FormatInt(expiry.Unix(), 10)
	return exp + "|" + a.sign(exp)
}

func (a *Auth) sign(msg string) string {
	mac := hmac.New(sha256.New, a.cfg.SessionSecret)
	mac.Write([]byte(msg))
	return hex.EncodeToString(mac.Sum(nil))
}

func (a *Auth) validSession(value string) bool {
	exp, sig, ok := strings.Cut(value, "|")
	if !ok {
		return false
	}
	if !hmac.Equal([]byte(sig), []byte(a.sign(exp))) {
		return false
	}
	ts, err := strconv.ParseInt(exp, 10, 64)
	if err != nil {
		return false
	}
	return time.Now().Before(time.Unix(ts, 0))
}

// attemptLimiter is a fixed-window per-IP counter. Not in the design, but a
// shared password reachable from the internet deserves something between it
// and an unbounded guessing loop.
type attemptLimiter struct {
	mu      sync.Mutex
	max     int
	window  time.Duration
	buckets map[string]*bucket
}

type bucket struct {
	count int
	start time.Time
}

func newAttemptLimiter(max int, window time.Duration) *attemptLimiter {
	return &attemptLimiter{max: max, window: window, buckets: make(map[string]*bucket)}
}

func (l *attemptLimiter) allow(key string) bool {
	now := time.Now()
	l.mu.Lock()
	defer l.mu.Unlock()

	// Opportunistic cleanup keeps the map from tracking every IP forever.
	if len(l.buckets) > 4096 {
		for k, b := range l.buckets {
			if now.Sub(b.start) > l.window {
				delete(l.buckets, k)
			}
		}
	}

	b, ok := l.buckets[key]
	if !ok || now.Sub(b.start) > l.window {
		l.buckets[key] = &bucket{count: 1, start: now}
		return true
	}
	b.count++
	return b.count <= l.max
}

func (l *attemptLimiter) reset(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.buckets, key)
}

// clientIP is the address used to key the login rate limiter. Behind
// `tailscale serve` every request arrives from loopback, so the proxy's
// X-Forwarded-For is the only way to tell callers apart. Take its rightmost
// entry: that is the one the proxy appended, and anything to its left was
// supplied by the client and could be rotated to dodge the limiter.
func clientIP(r *http.Request) string {
	if v := r.Header.Get("X-Forwarded-For"); v != "" {
		parts := strings.Split(v, ",")
		if last := strings.TrimSpace(parts[len(parts)-1]); last != "" {
			return last
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}
