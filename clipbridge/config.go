package main

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

// Config is the full runtime configuration, read once from the environment at
// startup. Everything is validated up front so a misconfigured container fails
// immediately rather than at the first upload.
type Config struct {
	// RequireLogin gates the browser behind the shared password and scripts
	// behind X-API-Key. With it off, reaching the port is the only check:
	// meant for a deployment that is already private, such as one behind
	// `tailscale serve`, where the network decides who gets in.
	RequireLogin   bool
	PasswordSHA256 string
	SessionSecret  []byte
	APIToken       string
	ListenAddr     string
	AllowedOrigins []string
	CookieSecure   bool
	FileTTL        time.Duration
	SweepInterval  time.Duration
	MaxFileBytes   int64
	MaxTotalBytes  int64
	HistorySize    int
	MaxTextBytes   int64
}

// LoadConfig reads configuration from the environment.
func LoadConfig() (*Config, error) {
	c := &Config{}
	var err error

	if c.RequireLogin, err = envBool("REQUIRE_LOGIN", true); err != nil {
		return nil, err
	}
	if c.RequireLogin {
		if err := c.loadCredentials(); err != nil {
			return nil, err
		}
	}

	origins, err := requiredEnv("ALLOWED_ORIGINS")
	if err != nil {
		return nil, err
	}
	for _, o := range strings.Split(origins, ",") {
		o = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(o), "/"))
		if o != "" {
			c.AllowedOrigins = append(c.AllowedOrigins, o)
		}
	}
	if len(c.AllowedOrigins) == 0 {
		return nil, fmt.Errorf("ALLOWED_ORIGINS is set but contains no origins")
	}

	c.ListenAddr = envString("LISTEN_ADDR", ":8080")
	if c.CookieSecure, err = envBool("COOKIE_SECURE", true); err != nil {
		return nil, err
	}

	ttl, err := envInt("FILE_TTL_SECONDS", 300)
	if err != nil {
		return nil, err
	}
	c.FileTTL = time.Duration(ttl) * time.Second

	sweep, err := envInt("SWEEP_INTERVAL_SECONDS", 30)
	if err != nil {
		return nil, err
	}
	if sweep <= 0 {
		return nil, fmt.Errorf("SWEEP_INTERVAL_SECONDS must be positive")
	}
	c.SweepInterval = time.Duration(sweep) * time.Second

	if c.MaxFileBytes, err = envInt("MAX_FILE_BYTES", 64<<20); err != nil {
		return nil, err
	}
	if c.MaxTotalBytes, err = envInt("MAX_TOTAL_BYTES", 256<<20); err != nil {
		return nil, err
	}
	if c.MaxFileBytes <= 0 || c.MaxTotalBytes <= 0 {
		return nil, fmt.Errorf("MAX_FILE_BYTES and MAX_TOTAL_BYTES must be positive")
	}
	if c.MaxFileBytes > c.MaxTotalBytes {
		return nil, fmt.Errorf("MAX_FILE_BYTES (%d) exceeds MAX_TOTAL_BYTES (%d)", c.MaxFileBytes, c.MaxTotalBytes)
	}

	size, err := envInt("HISTORY_SIZE", 20)
	if err != nil {
		return nil, err
	}
	if size < 0 {
		return nil, fmt.Errorf("HISTORY_SIZE must not be negative")
	}
	c.HistorySize = int(size)

	// Not in the design table: the ceiling on a single text value. Text rides
	// the WebSocket and lives in the ring, so it needs a bound of its own or
	// HISTORY_SIZE copies of an enormous paste become the memory problem the
	// file caps were written to prevent.
	if c.MaxTextBytes, err = envInt("MAX_TEXT_BYTES", 1<<20); err != nil {
		return nil, err
	}
	if c.MaxTextBytes <= 0 {
		return nil, fmt.Errorf("MAX_TEXT_BYTES must be positive")
	}

	return c, nil
}

// loadCredentials reads the three secrets that only matter when login is
// required. With REQUIRE_LOGIN=false they are ignored entirely, so a
// leftover placeholder cannot stop the container from starting.
func (c *Config) loadCredentials() error {
	var err error
	if c.PasswordSHA256, err = requiredEnv("APP_PASSWORD_SHA256"); err != nil {
		return err
	}
	c.PasswordSHA256 = strings.ToLower(strings.TrimSpace(c.PasswordSHA256))
	if len(c.PasswordSHA256) != 64 {
		return fmt.Errorf("APP_PASSWORD_SHA256 must be 64 hex characters, got %d", len(c.PasswordSHA256))
	}

	secret, err := requiredEnv("SESSION_SECRET")
	if err != nil {
		return err
	}
	if len(secret) < 16 {
		return fmt.Errorf("SESSION_SECRET must be at least 16 characters")
	}
	c.SessionSecret = []byte(secret)

	if c.APIToken, err = requiredEnv("API_AUTH_TOKEN"); err != nil {
		return err
	}
	if len(c.APIToken) < 16 {
		return fmt.Errorf("API_AUTH_TOKEN must be at least 16 characters")
	}
	return nil
}

// OriginHosts returns the host[:port] of each allowed origin, for the
// WebSocket library's own origin check.
func (c *Config) OriginHosts() []string {
	hosts := make([]string, 0, len(c.AllowedOrigins))
	for _, o := range c.AllowedOrigins {
		h := o
		if i := strings.Index(h, "://"); i >= 0 {
			h = h[i+3:]
		}
		if h != "" {
			hosts = append(hosts, h)
		}
	}
	return hosts
}

// OriginAllowed reports whether an Origin header value is configured.
func (c *Config) OriginAllowed(origin string) bool {
	origin = strings.TrimSuffix(strings.TrimSpace(origin), "/")
	if origin == "" {
		return false
	}
	for _, o := range c.AllowedOrigins {
		if strings.EqualFold(o, origin) {
			return true
		}
	}
	return false
}

func requiredEnv(key string) (string, error) {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return "", fmt.Errorf("%s is required", key)
	}
	return v, nil
}

func envString(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}

func envInt(key string, def int64) (int64, error) {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return def, nil
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("%s must be an integer: %w", key, err)
	}
	return n, nil
}

func envBool(key string, def bool) (bool, error) {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return def, nil
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		return false, fmt.Errorf("%s must be a boolean: %w", key, err)
	}
	return b, nil
}
