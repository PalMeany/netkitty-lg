// Package agent is the lg-agent side: it dials the hub (outbound only, so the
// tested VPS needs no open ports and works behind NAT), reports specs and live
// metrics, and runs Looking Glass commands on request.
package agent

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"github.com/PalMeany/netkitty-lg/internal/proto"
	"github.com/PalMeany/netkitty-lg/internal/target"
)

// Config of the agent.
type Config struct {
	HubURL         string // https://lg.netkitty.dev
	Token          string
	Version        string
	MetricsEvery   time.Duration
	Collector      *Collector
	Runner         *Runner
	Log            *slog.Logger
	PublicIPv4     string // override autodetect
	PublicIPv6     string
	DisableIPProbe bool
	Public         *PublicServer  // optional direct HTTP(S) test page & download server
	Tested         *TestedWatcher // optional tested-cli report uploader
}

// Run connects forever, reconnecting with exponential backoff + jitter.
func Run(ctx context.Context, cfg Config) error {
	if cfg.MetricsEvery <= 0 {
		cfg.MetricsEvery = 3 * time.Second
	}
	if cfg.Collector == nil {
		cfg.Collector = &Collector{Root: "/"}
	}
	if cfg.Runner == nil {
		cfg.Runner = &Runner{}
	}
	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}
	if cfg.Public != nil {
		go func() {
			if err := cfg.Public.Run(ctx); err != nil && ctx.Err() == nil {
				cfg.Log.Error("public server stopped", "err", err)
			}
		}()
	}
	if cfg.Tested != nil {
		go cfg.Tested.Run(ctx)
	}
	backoff := time.Second
	for {
		start := time.Now()
		err := session(ctx, cfg)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if time.Since(start) > time.Minute {
			backoff = time.Second // the session was healthy; start over
		}
		wait := backoff + time.Duration(rand.Int64N(int64(backoff/2)+1))
		cfg.Log.Warn("disconnected from hub", "err", err, "retry_in", wait.Round(time.Millisecond))
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait):
		}
		if backoff *= 2; backoff > time.Minute {
			backoff = time.Minute
		}
	}
}

func wsURL(hub string) string {
	u := strings.TrimRight(hub, "/")
	switch {
	case strings.HasPrefix(u, "https://"):
		u = "wss://" + u[len("https://"):]
	case strings.HasPrefix(u, "http://"):
		u = "ws://" + u[len("http://"):]
	}
	return u + "/api/agent/ws"
}

func session(ctx context.Context, cfg Config) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	dctx, dcancel := context.WithTimeout(ctx, 15*time.Second)
	c, resp, err := websocket.Dial(dctx, wsURL(cfg.HubURL), &websocket.DialOptions{
		HTTPHeader: http.Header{
			"Authorization": {"Bearer " + cfg.Token},
			"User-Agent":    {"lg-agent/" + cfg.Version},
		},
	})
	dcancel()
	if err != nil {
		if resp != nil && resp.StatusCode == http.StatusUnauthorized {
			return fmt.Errorf("hub rejected token (401): %w", err)
		}
		return err
	}
	defer c.CloseNow()
	c.SetReadLimit(1 << 20)
	cfg.Log.Info("connected to hub", "url", cfg.HubURL)

	// All writes go through one goroutine: websocket.Conn allows concurrent
	// writers, but ordering per task is easier to reason about this way.
	out := make(chan proto.Envelope, 256)
	var wg sync.WaitGroup
	errc := make(chan error, 3)
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-ctx.Done():
				return
			case m := <-out:
				wctx, wc := context.WithTimeout(ctx, 10*time.Second)
				err := wsjson.Write(wctx, c, m)
				wc()
				if err != nil {
					errc <- err
					return
				}
			}
		}
	}()
	send := func(m proto.Envelope) {
		select {
		case out <- m:
		case <-ctx.Done():
		}
	}

	specs := cfg.Collector.Specs()
	specs.IPv4, specs.IPv6 = cfg.PublicIPv4, cfg.PublicIPv6
	if !cfg.DisableIPProbe {
		if specs.IPv4 == "" {
			specs.IPv4 = probeIP(ctx, cfg.HubURL, "tcp4")
		}
		if specs.IPv6 == "" {
			specs.IPv6 = probeIP(ctx, cfg.HubURL, "tcp6")
		}
		if specs.IPv4 == "" {
			specs.IPv4 = localPublicIP(false)
		}
		if specs.IPv6 == "" {
			specs.IPv6 = localPublicIP(true)
		}
	}
	if cfg.Public != nil {
		cfg.Public.SetSpecs(specs)
		if u := cfg.Public.PublicURL(specs.IPv4, specs.IPv6); u != "" {
			specs.PublicURL = u
			specs.TestFiles = DefaultTestFiles
		}
	}
	send(proto.Envelope{Type: proto.TypeHello, Version: cfg.Version, Specs: specs})

	// metrics loop
	wg.Add(1)
	go func() {
		defer wg.Done()
		cfg.Collector.Sample() // prime CPU/net counters
		t := time.NewTicker(cfg.MetricsEvery)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				send(proto.Envelope{Type: proto.TypeMetrics, Metrics: cfg.Collector.Sample()})
			}
		}
	}()

	// read loop
	go func() {
		for {
			var m proto.Envelope
			if err := wsjson.Read(ctx, c, &m); err != nil {
				errc <- err
				return
			}
			switch m.Type {
			case proto.TypeRun:
				cfg.Log.Info("run", "task", m.Task, "tool", m.Tool, "target", m.Target)
				cfg.Runner.Start(ctx, m, send)
			case proto.TypeCancel:
				cfg.Runner.Cancel(m.Task)
			}
		}
	}()

	err = <-errc
	cancel()
	wg.Wait()
	return err
}

// probeIP asks the hub "what is my address" over a forced IPv4 or IPv6
// socket. Using our own hub avoids depending on third-party IP echo services.
func probeIP(ctx context.Context, hub, network string) string {
	d := &net.Dialer{Timeout: 5 * time.Second}
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, addr string) (net.Conn, error) { return d.DialContext(ctx, network, addr) },
	}
	cl := &http.Client{Transport: tr, Timeout: 8 * time.Second}
	defer tr.CloseIdleConnections()
	req, err := http.NewRequestWithContext(ctx, "GET", strings.TrimRight(hub, "/")+"/api/myip", nil)
	if err != nil {
		return ""
	}
	resp, err := cl.Do(req)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 128))
	ip := net.ParseIP(strings.TrimSpace(string(b)))
	if ip == nil {
		return ""
	}
	if (network == "tcp4") != (ip.To4() != nil) {
		return ""
	}
	return ip.String()
}

// localPublicIP is the fallback when the hub is unreachable over one address
// family (e.g. the hub has no AAAA record): VPS addresses usually sit right on
// the interface, so take the first global one.
func localPublicIP(v6 bool) string {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return ""
	}
	for _, a := range addrs {
		pn, ok := a.(*net.IPNet)
		if !ok {
			continue
		}
		na, ok := netip.AddrFromSlice(pn.IP)
		if !ok {
			continue
		}
		na = na.Unmap()
		if na.Is6() == v6 && target.IsPublic(na) {
			return na.String()
		}
	}
	return ""
}
