package main

import (
	"context"
	"embed"
	"errors"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"
)

//go:embed web
var webFS embed.FS

func main() {
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{
		Level: logLevel(),
	})))

	if err := run(); err != nil {
		slog.Error("fatal", "err", err)
		os.Exit(1)
	}
}

func run() error {
	cfg, err := LoadConfig()
	if err != nil {
		return err
	}
	if !cfg.RequireLogin {
		slog.Warn("REQUIRE_LOGIN=false: no password or API key; anyone who can reach this port can read and write the clipboard")
	}

	static, err := fs.Sub(webFS, "web")
	if err != nil {
		return err
	}

	hub := NewHub(cfg)
	srv := NewServer(cfg, hub, NewAuth(cfg), static)

	httpSrv := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 15 * time.Second,
		// No WriteTimeout: it would cut off a long-lived WebSocket and a slow
		// download of a large blob alike.
		IdleTimeout: 120 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	sweeperDone := make(chan struct{})
	go func() {
		defer close(sweeperDone)
		runSweeper(ctx, hub, cfg.SweepInterval)
	}()

	errc := make(chan error, 1)
	go func() {
		slog.Info("clipbridge listening",
			"addr", cfg.ListenAddr,
			"origins", cfg.AllowedOrigins,
			"requireLogin", cfg.RequireLogin,
			"fileTTL", cfg.FileTTL,
			"maxFile", humanBytes(cfg.MaxFileBytes),
			"maxTotal", humanBytes(cfg.MaxTotalBytes),
			"history", cfg.HistorySize)
		if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errc <- err
		}
	}()

	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
		slog.Info("shutting down")
	}

	hub.CloseAll()

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := httpSrv.Shutdown(shutdownCtx); err != nil {
		slog.Warn("graceful shutdown incomplete", "err", err)
	}
	<-sweeperDone
	return nil
}

// runSweeper evicts expired blobs on a tick and tells every open client, so a
// stale download link is greyed out rather than handed to the user as a dead
// link.
func runSweeper(ctx context.Context, hub *Hub, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-t.C:
			for _, f := range hub.Sweep(now.UTC()) {
				hub.Broadcast(f)
			}
		}
	}
}

func logLevel() slog.Level {
	switch os.Getenv("LOG_LEVEL") {
	case "debug", "DEBUG":
		return slog.LevelDebug
	case "warn", "WARN":
		return slog.LevelWarn
	case "error", "ERROR":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}
