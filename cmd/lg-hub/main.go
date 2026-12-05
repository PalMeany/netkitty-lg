// lg-hub: Looking Glass + live server status + hostwatch reports.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/PalMeany/netkitty-lg/internal/hub"
	"github.com/PalMeany/netkitty-lg/internal/store"
	"github.com/PalMeany/netkitty-lg/web"
)

var Version = "dev"

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func envDur(k string, def time.Duration) time.Duration {
	if v := os.Getenv(k); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			return d
		}
	}
	return def
}

func envBool(k string) bool { b, _ := strconv.ParseBool(os.Getenv(k)); return b }

func main() {
	var (
		listen     = flag.String("listen", env("LG_LISTEN", "127.0.0.1:8088"), "HTTP listen address (put nginx in front for TLS)")
		dbPath     = flag.String("db", env("LG_DB", "lg-hub.db"), "SQLite database path")
		publicURL  = flag.String("public-url", env("LG_PUBLIC_URL", "https://lg.netkitty.dev"), "public base URL (install one-liners)")
		trustProxy = flag.Bool("trust-proxy", envBool("LG_TRUST_PROXY"), "trust X-Real-IP/X-Forwarded-For from a loopback peer")
		dlDir      = flag.String("dl-dir", env("LG_DL_DIR", ""), "directory with lg-agent-linux-{amd64,arm64} + SHA256SUMS served at /dl/")
		cmdTimeout = flag.Duration("cmd-timeout", envDur("LG_CMD_TIMEOUT", 30*time.Second), "Looking Glass command timeout")
		keep       = flag.Duration("metrics-keep", envDur("LG_METRICS_KEEP", 48*time.Hour), "metrics retention")
		ripe       = flag.String("ripestat-url", env("LG_RIPESTAT_URL", "https://stat.ripe.net"), "RIPEstat base URL")
		verbose    = flag.Bool("v", false, "debug logging")
		version    = flag.Bool("version", false, "print version")
	)
	flag.Parse()
	if *version {
		fmt.Println("lg-hub", Version)
		return
	}
	lvl := slog.LevelInfo
	if *verbose {
		lvl = slog.LevelDebug
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: lvl}))

	admin := os.Getenv("ADMIN_TOKEN")
	if admin == "" {
		log.Warn("ADMIN_TOKEN is not set: /api/admin is disabled")
	} else if len(admin) < 16 {
		log.Error("ADMIN_TOKEN is too short (need ≥16 chars)")
		os.Exit(2)
	}

	st, err := store.Open(*dbPath)
	if err != nil {
		log.Error("open db", "err", err)
		os.Exit(1)
	}
	defer st.Close()

	srv := hub.New(hub.Config{
		PublicURL: *publicURL, AdminToken: admin, TrustProxy: *trustProxy, CmdTimeout: *cmdTimeout,
		MetricsKeep: *keep, DLDir: *dlDir, RIPEstatURL: *ripe, Version: Version,
		HostwatchInstallURL: os.Getenv("LG_HOSTWATCH_INSTALL_URL"),
	}, st, web.FS(), log)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go srv.Maintenance(ctx)

	hs := &http.Server{
		Addr:              *listen,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
		// no WriteTimeout: SSE and WebSocket streams are long-lived
	}
	go func() {
		<-ctx.Done()
		sctx, c := context.WithTimeout(context.Background(), 5*time.Second)
		defer c()
		hs.Shutdown(sctx)
	}()
	log.Info("lg-hub listening", "addr", *listen, "version", Version, "db", *dbPath)
	if err := hs.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Error("listen", "err", err)
		os.Exit(1)
	}
}
