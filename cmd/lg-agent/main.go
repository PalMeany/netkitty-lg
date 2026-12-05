// lg-agent: runs on a tested VPS, dials lg-hub over an outbound WebSocket,
// streams live metrics and executes ping/mtr/traceroute on request.
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/PalMeany/netkitty-lg/internal/agent"
)

var Version = "dev"

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func main() {
	var (
		hubURL      = flag.String("hub", env("LG_HUB", "https://lg.netkitty.dev"), "hub base URL")
		token       = flag.String("token", "", "node token (prefer LG_TOKEN env: flags are visible in ps)")
		every       = flag.Duration("interval", 3*time.Second, "metrics interval")
		timeout     = flag.Duration("cmd-timeout", 30*time.Second, "max run time of one command")
		ipv4        = flag.String("ipv4", env("LG_IPV4", ""), "public IPv4 to show (default: autodetect)")
		ipv6        = flag.String("ipv6", env("LG_IPV6", ""), "public IPv6 to show (default: autodetect)")
		publicHost  = flag.String("public-host", env("LG_PUBLIC_HOST", ""), "public domain for HTTPS test page & file downloads (e.g. alterra.lg.netkitty.dev)")
		httpAddr    = flag.String("http-addr", env("LG_HTTP_ADDR", ""), "HTTP listen addr for downloads/ACME (default :80 when -public-host is set)")
		httpsAddr   = flag.String("https-addr", env("LG_HTTPS_ADDR", ""), "HTTPS listen addr when -public-host is set (default :443)")
		certCache   = flag.String("cert-cache", env("LG_CERT_CACHE", "/var/lib/lg-agent/certs"), "ACME certificate cache directory")
		redirectURL = flag.String("redirect-url", env("LG_REDIRECT_URL", ""), "redirect URL on test page after 15s (default: -hub)")
		testedPath  = flag.String("tested-path", env("LG_TESTED_PATH", agent.DefaultTestedPath), "tested-cli JSON report (file or directory of *.json) to upload to the hub on change; \"off\" disables")
		stateDir    = flag.String("state-dir", env("LG_STATE_DIR", "/var/lib/lg-agent"), "agent state directory")
		root        = flag.String("root", "/", "filesystem root for /proc and /sys (testing)")
		verbose     = flag.Bool("v", false, "debug logging")
		version     = flag.Bool("version", false, "print version")
	)
	flag.Parse()
	if *version {
		fmt.Println("lg-agent", Version)
		return
	}
	tok := *token
	if tok == "" {
		tok = os.Getenv("LG_TOKEN")
	}
	lvl := slog.LevelInfo
	if *verbose {
		lvl = slog.LevelDebug
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: lvl}))
	if tok == "" {
		log.Error("no token: set LG_TOKEN or -token")
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	col := &agent.Collector{Root: *root}
	var pub *agent.PublicServer
	pubCfg := agent.PublicConfig{
		Host:        *publicHost,
		HTTPAddr:    *httpAddr,
		HTTPSAddr:   *httpsAddr,
		CertCache:   *certCache,
		RedirectURL: *redirectURL,
		Collector:   col,
		Log:         log,
	}
	if pubCfg.RedirectURL == "" {
		pubCfg.RedirectURL = *hubURL
	}
	if pubCfg.Enabled() {
		pub = agent.NewPublicServer(pubCfg)
	}
	var tw *agent.TestedWatcher
	if *testedPath != "" && *testedPath != "off" {
		tw = &agent.TestedWatcher{Path: *testedPath, HubURL: *hubURL, Token: tok, Version: Version, StateDir: *stateDir, Log: log}
	}
	log.Info("lg-agent starting", "version", Version, "hub", *hubURL, "public_host", *publicHost, "http_addr", *httpAddr, "tested_path", *testedPath)
	agent.Run(ctx, agent.Config{
		HubURL: *hubURL, Token: tok, Version: Version, MetricsEvery: *every,
		Collector:  col,
		Runner:     &agent.Runner{Timeout: *timeout, MaxTasks: 2},
		Log:        log,
		PublicIPv4: *ipv4, PublicIPv6: *ipv6,
		Public: pub,
		Tested: tw,
	})
}
