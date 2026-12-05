package agent

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"html/template"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"golang.org/x/crypto/acme/autocert"

	"github.com/PalMeany/netkitty-lg/internal/proto"
)

// DefaultTestFiles are the on-the-fly speedtest payloads served by lg-agent.
var DefaultTestFiles = []string{"10M", "100M", "1G"}

var testFileSizes = map[string]int64{
	"10M":  10 << 20,
	"100M": 100 << 20,
	"1G":   1 << 30,
}

// incompressible 64 KiB chunk filled deterministically once at startup so
// streaming downloads use zero disk I/O and almost zero CPU while defeating
// transparent HTTP compression.
var payloadChunk [64 << 10]byte

func init() {
	r := rand.New(rand.NewPCG(0x6e6b6c67, 0x20261205))
	for i := 0; i < len(payloadChunk); i += 8 {
		v := r.Uint64()
		payloadChunk[i+0] = byte(v)
		payloadChunk[i+1] = byte(v >> 8)
		payloadChunk[i+2] = byte(v >> 16)
		payloadChunk[i+3] = byte(v >> 24)
		payloadChunk[i+4] = byte(v >> 32)
		payloadChunk[i+5] = byte(v >> 40)
		payloadChunk[i+6] = byte(v >> 48)
		payloadChunk[i+7] = byte(v >> 56)
	}
}

// PublicConfig configures the optional direct HTTP/HTTPS server on lg-agent
// (test web page on :443 + on-the-fly speedtest file downloads).
type PublicConfig struct {
	Host          string // public domain, e.g. alterra.lg.netkitty.dev (enables ACME HTTPS)
	HTTPAddr      string // HTTP listen addr (default ":80" when Host != "")
	HTTPSAddr     string // HTTPS listen addr (default ":443" when Host != "")
	CertCache     string // autocert directory cache (default "/var/lib/lg-agent/certs")
	RedirectURL   string // destination after countdown (default HubURL)
	RedirectSec   int    // countdown seconds (default 15)
	MaxConcurrent int    // concurrent download cap (default 16)
	Collector     *Collector
	Log           *slog.Logger
}

// Enabled reports whether the agent should open a public HTTP(S) listener.
func (c PublicConfig) Enabled() bool {
	return strings.TrimSpace(c.Host) != "" || strings.TrimSpace(c.HTTPAddr) != ""
}

// PublicInfo is the dynamic server metadata rendered on the landing page.
type PublicInfo struct {
	Hostname string
	IPv4     string
	IPv6     string
	CPUModel string
	CPUCores int
	Virt     string
	MemTotal uint64
}

// PublicServer serves the landing test page and on-the-fly download streams.
type PublicServer struct {
	cfg   PublicConfig
	slots chan struct{}
	info  atomic.Pointer[PublicInfo]
}

// NewPublicServer creates a PublicServer with sane defaults.
func NewPublicServer(cfg PublicConfig) *PublicServer {
	cfg.Host = strings.ToLower(strings.TrimSpace(cfg.Host))
	cfg.HTTPAddr = strings.TrimSpace(cfg.HTTPAddr)
	cfg.HTTPSAddr = strings.TrimSpace(cfg.HTTPSAddr)
	if cfg.Host != "" {
		if cfg.HTTPAddr == "" {
			cfg.HTTPAddr = ":80"
		}
		if cfg.HTTPSAddr == "" {
			cfg.HTTPSAddr = ":443"
		}
	}
	if cfg.CertCache == "" {
		cfg.CertCache = "/var/lib/lg-agent/certs"
	}
	if cfg.RedirectURL == "" {
		cfg.RedirectURL = "https://lg.netkitty.dev"
	}
	if cfg.RedirectSec <= 0 {
		cfg.RedirectSec = 15
	}
	if cfg.MaxConcurrent <= 0 {
		cfg.MaxConcurrent = 16
	}
	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}
	return &PublicServer{
		cfg:   cfg,
		slots: make(chan struct{}, cfg.MaxConcurrent),
	}
}

// SetSpecs updates the server passport shown on the test page.
func (p *PublicServer) SetSpecs(sp *proto.Specs) {
	if sp == nil {
		return
	}
	p.info.Store(&PublicInfo{
		Hostname: sp.Hostname,
		IPv4:     sp.IPv4,
		IPv6:     sp.IPv6,
		CPUModel: sp.CPUModel,
		CPUCores: sp.CPUCores,
		Virt:     sp.Virt,
		MemTotal: sp.MemTotal,
	})
}

// PublicURL returns the advertised base URL for this node's test page & files.
func (p *PublicServer) PublicURL(ipv4, ipv6 string) string {
	if p.cfg.Host != "" {
		_, port, err := net.SplitHostPort(p.cfg.HTTPSAddr)
		if err == nil && port != "" && port != "443" {
			return "https://" + net.JoinHostPort(p.cfg.Host, port)
		}
		return "https://" + p.cfg.Host
	}
	if p.cfg.HTTPAddr == "" {
		return ""
	}
	host := ipv4
	if host == "" {
		host = ipv6
	}
	if host == "" {
		return ""
	}
	_, port, err := net.SplitHostPort(p.cfg.HTTPAddr)
	if err != nil || port == "" || port == "80" {
		if strings.Contains(host, ":") {
			return "http://[" + host + "]"
		}
		return "http://" + host
	}
	return "http://" + net.JoinHostPort(host, port)
}

// Handler returns the main HTTP handler (test page, /dl/*, /healthz).
// In Go 1.22+, "GET" patterns automatically match both GET and HEAD.
func (p *PublicServer) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", p.handleHealth)
	mux.HandleFunc("GET /dl/{size}", p.handleDownload)
	mux.HandleFunc("GET /", p.handleRoot)
	return mux
}

// Run starts the HTTP (and HTTPS with Let's Encrypt if Host is set) listeners
// and shuts them down cleanly when ctx is cancelled.
func (p *PublicServer) Run(ctx context.Context) error {
	mainHandler := p.Handler()

	if p.cfg.Host == "" {
		srv := &http.Server{
			Addr:              p.cfg.HTTPAddr,
			Handler:           mainHandler,
			ReadHeaderTimeout: 10 * time.Second,
		}
		go func() {
			<-ctx.Done()
			shCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = srv.Shutdown(shCtx)
		}()
		p.cfg.Log.Info("public http server listening", "addr", p.cfg.HTTPAddr)
		err := srv.ListenAndServe()
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	}

	cacheDir := p.cfg.CertCache
	if err := os.MkdirAll(cacheDir, 0o700); err != nil {
		fallback := filepath.Join(os.TempDir(), "lg-agent-certs")
		p.cfg.Log.Warn("cert cache dir unavailable, using temp", "dir", cacheDir, "fallback", fallback, "err", err)
		cacheDir = fallback
		_ = os.MkdirAll(cacheDir, 0o700)
	}
	mgr := &autocert.Manager{
		Prompt:     autocert.AcceptTOS,
		HostPolicy: autocert.HostWhitelist(p.cfg.Host),
		Cache:      autocert.DirCache(cacheDir),
	}

	// On :80 we serve ACME HTTP-01 challenges, allow direct /dl/* and *.bin
	// downloads (so plain `curl http://...` works without -L), and redirect
	// everything else to HTTPS.
	httpFallback := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/dl/") || parseSizeSlug(strings.TrimPrefix(r.URL.Path, "/")) != "" || r.URL.Path == "/healthz" {
			mainHandler.ServeHTTP(w, r)
			return
		}
		target := "https://" + p.cfg.Host + r.URL.RequestURI()
		http.Redirect(w, r, target, http.StatusMovedPermanently)
	})

	httpSrv := &http.Server{
		Addr:              p.cfg.HTTPAddr,
		Handler:           mgr.HTTPHandler(httpFallback),
		ReadHeaderTimeout: 10 * time.Second,
	}
	tlsCfg := mgr.TLSConfig()
	tlsCfg.MinVersion = tls.VersionTLS12
	httpsSrv := &http.Server{
		Addr:              p.cfg.HTTPSAddr,
		Handler:           mainHandler,
		TLSConfig:         tlsCfg,
		ReadHeaderTimeout: 10 * time.Second,
	}

	errc := make(chan error, 2)
	go func() {
		p.cfg.Log.Info("public http server listening (acme + downloads)", "addr", p.cfg.HTTPAddr, "host", p.cfg.Host)
		if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errc <- fmt.Errorf("http %s: %w", p.cfg.HTTPAddr, err)
		}
	}()
	go func() {
		p.cfg.Log.Info("public https server listening (autocert)", "addr", p.cfg.HTTPSAddr, "host", p.cfg.Host)
		if err := httpsSrv.ListenAndServeTLS("", ""); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errc <- fmt.Errorf("https %s: %w", p.cfg.HTTPSAddr, err)
		}
	}()

	select {
	case <-ctx.Done():
		shCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(shCtx)
		_ = httpsSrv.Shutdown(shCtx)
		return nil
	case err := <-errc:
		shCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(shCtx)
		_ = httpsSrv.Shutdown(shCtx)
		return err
	}
}

func (p *PublicServer) handleHealth(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	if r.Method == http.MethodHead {
		return
	}
	_, _ = w.Write([]byte("ok\n"))
}

func (p *PublicServer) handleRoot(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		if slug := parseSizeSlug(strings.TrimPrefix(r.URL.Path, "/")); slug != "" {
			p.serveFile(w, r, slug)
			return
		}
		http.NotFound(w, r)
		return
	}
	p.serveLanding(w, r)
}

func (p *PublicServer) handleDownload(w http.ResponseWriter, r *http.Request) {
	slug := parseSizeSlug(r.PathValue("size"))
	if slug == "" {
		http.Error(w, "unknown test file size; use 10M, 100M, or 1G\n", http.StatusNotFound)
		return
	}
	p.serveFile(w, r, slug)
}

// parseSizeSlug normalizes "10m", "10MB", "10mb.bin", "1G.bin" → "10M" / "100M" / "1G".
func parseSizeSlug(raw string) string {
	s := strings.ToUpper(strings.TrimSpace(raw))
	s = strings.TrimSuffix(s, ".BIN")
	s = strings.TrimSuffix(s, "B")
	if _, ok := testFileSizes[s]; ok {
		return s
	}
	return ""
}

func (p *PublicServer) serveFile(w http.ResponseWriter, r *http.Request, slug string) {
	total := testFileSizes[slug]
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", strconv.FormatInt(total, 10))
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="test-%s.bin"`, slug))
	w.Header().Set("Cache-Control", "no-store, no-transform")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Access-Control-Allow-Origin", "*")

	if r.Method == http.MethodHead {
		w.WriteHeader(http.StatusOK)
		return
	}

	select {
	case p.slots <- struct{}{}:
		defer func() { <-p.slots }()
	default:
		w.Header().Set("Retry-After", "5")
		http.Error(w, "too many concurrent downloads, try again shortly\n", http.StatusServiceUnavailable)
		return
	}

	w.WriteHeader(http.StatusOK)
	ctx := r.Context()
	rem := total
	for rem > 0 {
		if ctx.Err() != nil {
			return
		}
		n := int64(len(payloadChunk))
		if rem < n {
			n = rem
		}
		written, err := w.Write(payloadChunk[:n])
		if err != nil {
			return
		}
		rem -= int64(written)
	}
}

type landingData struct {
	Host        string
	RedirectURL string
	RedirectSec int
	IPv4        string
	IPv6        string
	HWLine      string
	Files       []string
}

func (p *PublicServer) serveLanding(w http.ResponseWriter, r *http.Request) {
	host := p.cfg.Host
	if host == "" {
		host = r.Host
	}
	info := p.info.Load()
	data := landingData{
		Host:        host,
		RedirectURL: p.cfg.RedirectURL,
		RedirectSec: p.cfg.RedirectSec,
		Files:       DefaultTestFiles,
	}
	if info != nil {
		data.IPv4 = info.IPv4
		data.IPv6 = info.IPv6
		var parts []string
		if info.CPUCores > 0 {
			parts = append(parts, fmt.Sprintf("%d vCPU", info.CPUCores))
		}
		if info.MemTotal > 0 {
			gb := float64(info.MemTotal) / (1 << 30)
			if gb >= 10 {
				parts = append(parts, fmt.Sprintf("%.0f ГБ RAM", gb))
			} else {
				parts = append(parts, fmt.Sprintf("%.1f ГБ RAM", gb))
			}
		}
		if info.Virt != "" {
			parts = append(parts, strings.ToUpper(info.Virt))
		}
		data.HWLine = strings.Join(parts, " · ")
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if r.Method == http.MethodHead {
		return
	}
	_ = landingTmpl.Execute(w, data)
}

var landingTmpl = template.Must(template.New("landing").Parse(`<!doctype html>
<html lang="ru">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<title>{{.Host}} — тест сервера · lg.netkitty.dev</title>
<meta name="color-scheme" content="dark">
<noscript><meta http-equiv="refresh" content="{{.RedirectSec}};url={{.RedirectURL}}"></noscript>
<style>
:root{
  --bg:#141210;--bg2:#1b1815;--bg3:#211d19;--line:#2c2722;--line2:#3a332c;
  --fg:#efe9df;--mut:#9a9186;--dim:#6d655c;--cream:#f6f2ea;
  --acc:#e8c48a;--ok:#9fcf8f;
  --mono:ui-monospace,SFMono-Regular,Menlo,Consolas,"Liberation Mono",monospace;
}
*{box-sizing:border-box}
html,body{margin:0;min-height:100vh;background:var(--bg);color:var(--fg);
  font:15px/1.55 ui-sans-serif,system-ui,-apple-system,"Segoe UI",Roboto,sans-serif;
  -webkit-font-smoothing:antialiased}
body{display:grid;place-items:center;padding:24px;
  background:radial-gradient(ellipse 80% 55% at 50% -5%,#231e19 0%,var(--bg) 62%)}
.card{width:100%;max-width:520px;background:var(--bg2);border:1px solid var(--line);
  border-radius:12px;overflow:hidden;box-shadow:0 24px 60px rgba(0,0,0,.45)}
.inner{padding:28px 26px 24px}
.badge{display:inline-flex;align-items:center;gap:8px;font:12px var(--mono);color:var(--ok);
  background:rgba(159,207,143,.08);border:1px solid #2f3d2a;border-radius:999px;padding:4px 12px}
.dot{width:8px;height:8px;border-radius:50%;background:var(--ok);
  box-shadow:0 0 0 0 rgba(159,207,143,.55);animation:pulse 2s ease-out infinite}
@keyframes pulse{0%{box-shadow:0 0 0 0 rgba(159,207,143,.55)}70%{box-shadow:0 0 0 8px rgba(159,207,143,0)}100%{box-shadow:0 0 0 0 rgba(159,207,143,0)}}
h1{font:600 24px/1.2 var(--mono);color:var(--cream);margin:16px 0 6px;letter-spacing:-.5px;overflow-wrap:anywhere}
.sub{margin:0;color:var(--mut);font-size:14px}
.meta{display:flex;flex-wrap:wrap;gap:8px 14px;margin:16px 0 0;padding:10px 12px;
  background:var(--bg);border:1px solid var(--line);border-radius:7px;font:12.5px var(--mono);color:var(--mut)}
.meta b{color:var(--acc);font-weight:500}
.timer{display:flex;align-items:center;gap:18px;margin:22px 0 18px}
.ring-wrap{position:relative;width:68px;height:68px;flex:0 0 auto}
.ring{width:68px;height:68px;transform:rotate(-90deg)}
.ring circle{fill:none;stroke-width:4}
.ring .bg{stroke:var(--line2)}
.ring .fg{stroke:var(--acc);stroke-linecap:round;transition:stroke .2s}
.ring-num{position:absolute;inset:0;display:grid;place-items:center;font:600 20px var(--mono);color:var(--cream)}
.t-txt{font-size:14px;color:var(--mut)}
.t-txt b{color:var(--cream);font-family:var(--mono);font-weight:500}
.actions{display:flex;flex-wrap:wrap;gap:8px}
.btn{display:inline-flex;align-items:center;justify-content:center;font:600 13px var(--mono);
  border-radius:6px;padding:9px 16px;text-decoration:none;cursor:pointer;border:1px solid transparent}
.btn-acc{background:var(--acc);color:#1a1612;border-color:var(--acc)}
.btn-acc:hover{background:#f0d3a3}
.btn-ghost{background:none;color:var(--mut);border-color:var(--line2)}
.btn-ghost:hover{color:var(--cream);border-color:var(--dim)}
.dl{margin-top:20px;padding-top:16px;border-top:1px solid var(--line)}
.dl-h{font:11.5px var(--mono);letter-spacing:1.2px;text-transform:uppercase;color:var(--dim);margin:0 0 10px}
.dl-row{display:flex;flex-wrap:wrap;gap:8px}
.dl-row a{font:12.5px var(--mono);color:var(--fg);text-decoration:none;
  padding:6px 12px;border:1px solid var(--line2);border-radius:6px;background:var(--bg)}
.dl-row a:hover{border-color:var(--acc);color:var(--acc)}
.bar{height:3px;background:var(--line);width:100%}
.bar i{display:block;height:100%;width:100%;background:linear-gradient(90deg,var(--acc),var(--ok));
  transform-origin:left center;will-change:transform}
</style>
</head>
<body>
<main class="card">
  <div class="inner">
    <span class="badge"><span class="dot"></span>всё работает · страница отдана напрямую</span>
    <h1>{{.Host}}</h1>
    <p class="sub">Соединение с сервером установлено, веб-страница загрузилась без ошибок.</p>
    {{if or .IPv4 .IPv6 .HWLine}}
    <div class="meta">
      {{if .IPv4}}<span>IPv4 <b>{{.IPv4}}</b></span>{{end}}
      {{if .IPv6}}<span>IPv6 <b>{{.IPv6}}</b></span>{{end}}
      {{if .HWLine}}<span>{{.HWLine}}</span>{{end}}
    </div>
    {{end}}

    <div class="timer">
      <div class="ring-wrap">
        <svg class="ring" viewBox="0 0 68 68" aria-hidden="true">
          <circle class="bg" cx="34" cy="34" r="29"></circle>
          <circle class="fg" id="ring" cx="34" cy="34" r="29" stroke-dasharray="182.21" stroke-dashoffset="0"></circle>
        </svg>
        <span class="ring-num" id="sec">{{.RedirectSec}}</span>
      </div>
      <div class="t-txt" id="status">
        Переход на <b>lg.netkitty.dev</b> через <span id="sec-w">{{.RedirectSec}}</span> с
      </div>
    </div>

    <div class="actions">
      <a class="btn btn-acc" href="{{.RedirectURL}}">Перейти сейчас →</a>
      <button type="button" class="btn btn-ghost" id="pause">Пауза</button>
    </div>

    <div class="dl">
      <div class="dl-h">Прямая загрузка с этого сервера</div>
      <div class="dl-row" id="dl-links">
        {{range .Files}}<a href="/dl/{{.}}" download>↓ {{.}}</a>{{end}}
      </div>
    </div>
  </div>
  <div class="bar"><i id="bar"></i></div>
</main>
<script>
(() => {
  const TOTAL = {{.RedirectSec}} * 1000;
  const DEST = {{.RedirectURL}};
  const CIRC = 2 * Math.PI * 29;
  const ring = document.getElementById('ring');
  const bar = document.getElementById('bar');
  const sec = document.getElementById('sec');
  const secW = document.getElementById('sec-w');
  const status = document.getElementById('status');
  const pauseBtn = document.getElementById('pause');
  let rem = TOTAL, last = performance.now(), paused = false, done = false;

  function render() {
    const frac = Math.max(0, Math.min(1, rem / TOTAL));
    ring.style.strokeDashoffset = (CIRC * (1 - frac)).toFixed(2);
    bar.style.transform = 'scaleX(' + frac.toFixed(4) + ')';
    const s = Math.ceil(rem / 1000);
    sec.textContent = s;
    if (secW) secW.textContent = s;
  }
  function tick(now) {
    if (!paused && !done) {
      rem = Math.max(0, rem - (now - last));
      render();
      if (rem <= 0) {
        done = true;
        status.textContent = 'Переходим на lg.netkitty.dev…';
        location.href = DEST;
        return;
      }
    }
    last = now;
    requestAnimationFrame(tick);
  }
  function setPaused(v) {
    paused = v;
    last = performance.now();
    pauseBtn.textContent = paused ? 'Продолжить' : 'Пауза';
    if (paused) status.textContent = 'Редирект на паузе — можно тестировать загрузку.';
    else status.innerHTML = 'Переход на <b>lg.netkitty.dev</b> через <span id="sec-w">' + Math.ceil(rem / 1000) + '</span> с';
  }
  pauseBtn.addEventListener('click', () => setPaused(!paused));
  document.getElementById('dl-links').addEventListener('click', () => { if (!paused) setPaused(true); });
  render();
  requestAnimationFrame(tick);
})();
</script>
</body>
</html>
`))
