// Package hub is lg-hub: the public Looking Glass site, the endpoint lg-agents
// dial into, and the HTTPS API that hostwatch reports to.
package hub

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/PalMeany/netkitty-lg/internal/proto"
	"github.com/PalMeany/netkitty-lg/internal/store"
)

// Config of the hub.
type Config struct {
	PublicURL           string        // https://lg.netkitty.dev — used in install one-liners
	AdminToken          string        // empty disables /api/admin
	TrustProxy          bool          // take client IP from X-Real-IP / X-Forwarded-For when the peer is loopback
	CmdTimeout          time.Duration // per Looking Glass command (agent side)
	MaxTasksPerNode     int
	LGRate              float64 // tokens/s per client IP
	LGBurst             float64
	MetricsKeep         time.Duration
	DLDir               string // directory with lg-agent-linux-* binaries served at /dl/
	RIPEstatURL         string
	HostwatchInstallURL string
	Version             string
}

func (c *Config) defaults() {
	if c.CmdTimeout <= 0 {
		c.CmdTimeout = 30 * time.Second
	}
	if c.MaxTasksPerNode <= 0 {
		c.MaxTasksPerNode = 2
	}
	if c.LGRate <= 0 {
		c.LGRate = 1.0 / 6 // one command per 6 s sustained
	}
	if c.LGBurst <= 0 {
		c.LGBurst = 5
	}
	if c.MetricsKeep <= 0 {
		c.MetricsKeep = 48 * time.Hour
	}
	if c.RIPEstatURL == "" {
		c.RIPEstatURL = "https://stat.ripe.net"
	}
	if c.HostwatchInstallURL == "" {
		c.HostwatchInstallURL = "https://raw.githubusercontent.com/PalMeany/hostwatch/main/install.sh"
	}
	c.PublicURL = strings.TrimRight(c.PublicURL, "/")
}

// Server is the hub.
type Server struct {
	cfg  Config
	st   *store.Store
	log  *slog.Logger
	web  fs.FS
	lgRL *Limiter
	apRL *Limiter // ingest API, per node
	http *http.Client

	mu     sync.RWMutex
	agents map[string]*agentConn
	latest map[string]map[string]*proto.Metrics // node → source → last sample
}

// New builds a hub. web is the static UI (embedded in the binary).
func New(cfg Config, st *store.Store, web fs.FS, log *slog.Logger) *Server {
	cfg.defaults()
	if log == nil {
		log = slog.Default()
	}
	return &Server{
		cfg: cfg, st: st, log: log, web: web,
		lgRL:   NewLimiter(cfg.LGRate, cfg.LGBurst),
		apRL:   NewLimiter(5, 60),
		http:   &http.Client{Timeout: 10 * time.Second},
		agents: map[string]*agentConn{},
		latest: map[string]map[string]*proto.Metrics{},
	}
}

// Handler returns the HTTP routes.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	// public
	mux.HandleFunc("GET /api/nodes", s.handleNodes)
	mux.HandleFunc("GET /api/nodes/{id}/metrics", s.handleMetricsHistory)
	mux.HandleFunc("GET /api/nodes/{id}", s.handleNode)
	mux.HandleFunc("GET /api/nodes/{id}/events", s.handleEventsList)
	mux.HandleFunc("GET /api/nodes/{id}/tested", s.handleTestedGet)
	mux.HandleFunc("GET /api/nodes/{id}/tested/{rid}/raw", s.handleTestedRaw)
	mux.HandleFunc("GET /api/lg", s.handleLG)
	mux.HandleFunc("GET /api/myip", s.handleMyIP)
	mux.HandleFunc("GET /api/health", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{"ok": true, "version": s.cfg.Version})
	})
	// node-authenticated
	mux.HandleFunc("GET /api/agent/ws", s.handleAgentWS)
	mux.HandleFunc("POST /api/nodes/{id}/events", s.handleEventsIngest)
	mux.HandleFunc("POST /api/nodes/{id}/metrics", s.handleMetricsIngest)
	mux.HandleFunc("POST /api/node/tested", s.handleTestedIngest)
	// admin
	mux.HandleFunc("GET /api/admin/nodes", s.admin(s.handleAdminList))
	mux.HandleFunc("POST /api/admin/nodes", s.admin(s.handleAdminCreate))
	mux.HandleFunc("PATCH /api/admin/nodes/{id}", s.admin(s.handleAdminUpdate))
	mux.HandleFunc("DELETE /api/admin/nodes/{id}", s.admin(s.handleAdminDelete))
	mux.HandleFunc("POST /api/admin/nodes/{id}/token", s.admin(s.handleAdminToken))
	mux.HandleFunc("GET /api/admin/nodes/{id}/install", s.admin(s.handleAdminInstall))
	mux.HandleFunc("POST /api/admin/nodes/{id}/tested", s.admin(s.handleAdminTested))
	mux.HandleFunc("DELETE /api/admin/nodes/{id}/tested/{rid}", s.admin(s.handleAdminTestedDelete))
	// owner-only admin UI: the page itself is public (it holds no data), every
	// action goes through /api/admin/* with the Bearer token.
	mux.HandleFunc("GET /admin", s.handleAdminPage)
	mux.HandleFunc("GET /admin/", s.handleAdminPage)
	// downloads for install-agent.sh
	mux.HandleFunc("GET /dl/{file}", s.handleDL)
	// hostwatch lives in its own repo; the short URL just points there so the
	// installed code is always the public, auditable version.
	mux.HandleFunc("GET /install-hostwatch.sh", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, s.cfg.HostwatchInstallURL, http.StatusFound)
	})
	// static UI (index.html, app.js, style.css, install-agent.sh)
	static := http.FileServerFS(s.web)
	mux.Handle("GET /", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/admin.html" || r.URL.Path == "/admin.js" {
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("X-Robots-Tag", "noindex, nofollow")
		}
		static.ServeHTTP(w, r)
	}))
	return s.secure(mux)
}

// handleAdminPage serves admin.html for /admin and /admin/ (never cached).
func (s *Server) handleAdminPage(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/admin" && r.URL.Path != "/admin/" {
		http.NotFound(w, r)
		return
	}
	b, err := fs.ReadFile(s.web, "admin.html")
	if err != nil {
		http.NotFound(w, r)
		return
	}
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Robots-Tag", "noindex, nofollow")
	w.Write(b)
}

// secure adds conservative headers to every response.
func (s *Server) secure(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hd := w.Header()
		hd.Set("X-Content-Type-Options", "nosniff")
		hd.Set("Referrer-Policy", "no-referrer")
		hd.Set("X-Frame-Options", "DENY")
		hd.Set("Content-Security-Policy", "default-src 'self'; img-src 'self' data:; style-src 'self'; script-src 'self'; connect-src 'self'; base-uri 'none'; frame-ancestors 'none'")
		h.ServeHTTP(w, r)
	})
}

// Maintenance prunes old metrics periodically until ctx is done.
func (s *Server) Maintenance(ctx context.Context) {
	t := time.NewTicker(time.Hour)
	defer t.Stop()
	for {
		if n, err := s.st.Prune(ctx, s.cfg.MetricsKeep); err != nil {
			s.log.Error("prune", "err", err)
		} else if n > 0 {
			s.log.Info("pruned metrics", "rows", n)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// ---- helpers ----

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(true)
	_ = enc.Encode(v)
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}

func bearer(r *http.Request) string {
	h := r.Header.Get("Authorization")
	if len(h) > 7 && strings.EqualFold(h[:7], "bearer ") {
		return strings.TrimSpace(h[7:])
	}
	return ""
}

// authNode checks the node token. For /api/nodes/{id}/… paths, the token must
// also belong to that exact node.
func (s *Server) authNode(w http.ResponseWriter, r *http.Request) (*store.Node, bool) {
	n, err := s.st.NodeByToken(r.Context(), bearer(r))
	if err != nil {
		w.Header().Set("WWW-Authenticate", `Bearer realm="lg-hub"`)
		writeErr(w, http.StatusUnauthorized, "invalid node token")
		return nil, false
	}
	if id := r.PathValue("id"); id != "" && id != n.ID {
		writeErr(w, http.StatusForbidden, "token does not belong to this node")
		return nil, false
	}
	return n, true
}

func (s *Server) admin(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		tok := bearer(r)
		if s.cfg.AdminToken == "" || tok == "" ||
			subtle.ConstantTimeCompare([]byte(tok), []byte(s.cfg.AdminToken)) != 1 {
			writeErr(w, http.StatusUnauthorized, "admin token required")
			return
		}
		h(w, r)
	}
}

// clientIP returns the browser's address, honouring the reverse proxy only
// when the hub is configured to and the TCP peer really is local.
func (s *Server) clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	peer, err := netip.ParseAddr(host)
	if err == nil && s.cfg.TrustProxy && peer.Unmap().IsLoopback() {
		if v := strings.TrimSpace(r.Header.Get("X-Real-IP")); v != "" {
			if a, err := netip.ParseAddr(v); err == nil {
				return a.Unmap().String()
			}
		}
		if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
			parts := strings.Split(xff, ",")
			if a, err := netip.ParseAddr(strings.TrimSpace(parts[len(parts)-1])); err == nil {
				return a.Unmap().String()
			}
		}
	}
	if err == nil {
		return peer.Unmap().String()
	}
	return host
}

func (s *Server) handleMyIP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Write([]byte(s.clientIP(r) + "\n"))
}

func (s *Server) handleDL(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("file")
	ok := name == "SHA256SUMS" || strings.HasPrefix(name, "lg-agent-linux-")
	if s.cfg.DLDir == "" || !ok || strings.ContainsAny(name, "/\\") || strings.Contains(name, "..") {
		http.NotFound(w, r)
		return
	}
	p := filepath.Join(s.cfg.DLDir, name)
	if _, err := os.Stat(p); err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	http.ServeFile(w, r, p)
}

// clean makes user/agent supplied text safe to store: valid UTF-8, bounded.
func clean(s string, max int) string {
	s = strings.ToValidUTF8(s, "�")
	if utf8.RuneCountInString(s) <= max {
		return s
	}
	r := []rune(s)
	return string(r[:max])
}

var errBody = errors.New("bad body")

func decodeBody(w http.ResponseWriter, r *http.Request, v any, limit int64) error {
	r.Body = http.MaxBytesReader(w, r.Body, limit)
	dec := json.NewDecoder(r.Body)
	if err := dec.Decode(v); err != nil {
		return errBody
	}
	return nil
}
