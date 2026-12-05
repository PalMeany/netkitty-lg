package hub

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/PalMeany/netkitty-lg/internal/agent"
	"github.com/PalMeany/netkitty-lg/internal/store"
)

const admin = "test-admin-token-0123456789"

type env struct {
	t   *testing.T
	srv *Server
	ts  *httptest.Server
}

func newEnv(t *testing.T, mod func(*Config)) *env {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "hub.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	cfg := Config{AdminToken: admin, PublicURL: "https://lg.example", CmdTimeout: 5 * time.Second}
	if mod != nil {
		mod(&cfg)
	}
	web := fstest.MapFS{"index.html": {Data: []byte("<!doctype html><title>lg</title>")}}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	s := New(cfg, st, web, log)
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)
	return &env{t: t, srv: s, ts: ts}
}

func (e *env) do(method, path, token string, body any) (int, map[string]any) {
	e.t.Helper()
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, e.ts.URL+path, rd)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

func (e *env) createNode(id string) string {
	e.t.Helper()
	code, out := e.do("POST", "/api/admin/nodes", admin, map[string]any{"id": id, "name": "Test " + id, "provider": "Hoster", "location": "Франкфурт, DE"})
	if code != 201 {
		e.t.Fatalf("create node: %d %v", code, out)
	}
	return out["token"].(string)
}

func TestAdminAuthAndCRUD(t *testing.T) {
	e := newEnv(t, nil)
	if code, _ := e.do("GET", "/api/admin/nodes", "", nil); code != 401 {
		t.Fatalf("no token: %d", code)
	}
	if code, _ := e.do("GET", "/api/admin/nodes", "wrong-token-xxxxxxxxxxxx", nil); code != 401 {
		t.Fatalf("bad token: %d", code)
	}
	code, out := e.do("POST", "/api/admin/nodes", admin, map[string]any{"id": "aeza-fra", "name": "Aeza", "ipv4": "203.0.113.5"})
	if code != 201 {
		t.Fatalf("create: %d %v", code, out)
	}
	tok := out["token"].(string)
	inst := out["install"].(map[string]any)
	if !strings.Contains(inst["agent"].(string), tok) || !strings.Contains(inst["hostwatch"].(string), "--node-id aeza-fra") {
		t.Fatalf("install one-liners: %v", inst)
	}
	if code, _ := e.do("POST", "/api/admin/nodes", admin, map[string]any{"id": "aeza-fra", "name": "dup"}); code != 409 {
		t.Fatalf("duplicate: %d", code)
	}
	if code, _ := e.do("POST", "/api/admin/nodes", admin, map[string]any{"id": "Bad ID;", "name": "x"}); code != 400 {
		t.Fatalf("bad id: %d", code)
	}
	if code, _ := e.do("PATCH", "/api/admin/nodes/aeza-fra", admin, map[string]any{"location": "Амстердам, NL", "ipv4": "not-ip"}); code != 400 {
		t.Fatalf("bad ip accepted: %d", code)
	}
	if code, _ := e.do("PATCH", "/api/admin/nodes/aeza-fra", admin, map[string]any{"location": "Амстердам, NL"}); code != 200 {
		t.Fatalf("patch: %d", code)
	}
	_, pub := e.do("GET", "/api/nodes", "", nil)
	n := pub["nodes"].([]any)[0].(map[string]any)
	if n["location"] != "Амстердам, NL" || n["ipv4"] != "203.0.113.5" || n["online"] != false {
		t.Fatalf("public node: %v", n)
	}
	if _, ok := n["token_hash"]; ok {
		t.Fatal("token hash leaked")
	}
	// rotate: old token stops working
	_, rot := e.do("POST", "/api/admin/nodes/aeza-fra/token", admin, nil)
	newTok := rot["token"].(string)
	ev := map[string]any{"id": "e1", "ts": "2026-12-05T10:00:00Z", "severity": "info", "type": "test_alert", "title": "t"}
	if code, _ := e.do("POST", "/api/nodes/aeza-fra/events", tok, ev); code != 401 {
		t.Fatalf("old token after rotation: %d", code)
	}
	if code, _ := e.do("POST", "/api/nodes/aeza-fra/events", newTok, ev); code != 200 {
		t.Fatalf("new token: %d", code)
	}
	if code, _ := e.do("DELETE", "/api/admin/nodes/aeza-fra", admin, nil); code != 200 {
		t.Fatalf("delete: %d", code)
	}
	if code, _ := e.do("DELETE", "/api/admin/nodes/aeza-fra", admin, nil); code != 404 {
		t.Fatalf("delete twice: %d", code)
	}
}

func TestEventsIngestDedupAndValidation(t *testing.T) {
	e := newEnv(t, nil)
	tokA := e.createNode("node-a")
	e.createNode("node-b")
	ev := func(id, sev string) map[string]any {
		return map[string]any{"id": id, "ts": "2026-12-05T10:00:00.123Z", "severity": sev, "type": "vm_pause",
			"title": "Пауза VM 1.8 с", "details": map[string]any{"pause_ms": map[string]any{"was": 0, "now": 1800}}, "raw": map[string]any{"gap": 1.8}, "host": "vps1"}
	}
	// wrong node for this token
	if code, _ := e.do("POST", "/api/nodes/node-b/events", tokA, map[string]any{"events": []any{ev("x", "warn")}}); code != 403 {
		t.Fatalf("cross-node: %d", code)
	}
	code, out := e.do("POST", "/api/nodes/node-a/events", tokA, map[string]any{"events": []any{ev("a1", "warn"), ev("a2", "critical")}})
	if code != 200 || out["accepted"].(float64) != 2 {
		t.Fatalf("batch: %d %v", code, out)
	}
	// resend from spool: duplicates are acknowledged, not stored twice
	code, out = e.do("POST", "/api/nodes/node-a/events", tokA, map[string]any{"events": []any{ev("a1", "warn"), ev("a3", "info")}})
	if code != 200 || out["accepted"].(float64) != 1 || out["duplicates"].(float64) != 1 {
		t.Fatalf("dedup: %d %v", code, out)
	}
	// single object + unix ts
	single := ev("a4", "info")
	single["ts"] = 1796400000.5
	if code, out := e.do("POST", "/api/nodes/node-a/events", tokA, single); code != 200 || out["accepted"].(float64) != 1 {
		t.Fatalf("single: %d %v", code, out)
	}
	// invalid
	bad := ev("b1", "fatal")
	if code, _ := e.do("POST", "/api/nodes/node-a/events", tokA, map[string]any{"events": []any{bad}}); code != 400 {
		t.Fatalf("bad severity: %d", code)
	}
	bad = ev("../../etc", "warn")
	if code, _ := e.do("POST", "/api/nodes/node-a/events", tokA, bad); code != 400 {
		t.Fatalf("bad id: %d", code)
	}

	_, list := e.do("GET", "/api/nodes/node-a/events", "", nil)
	if n := len(list["events"].([]any)); n != 4 {
		t.Fatalf("stored %d events, want 4", n)
	}
	_, list = e.do("GET", "/api/nodes/node-a/events?severity=critical", "", nil)
	evs := list["events"].([]any)
	if len(evs) != 1 || evs[0].(map[string]any)["details"].(map[string]any)["pause_ms"] == nil {
		t.Fatalf("filter/details: %v", evs)
	}
	_, pub := e.do("GET", "/api/nodes", "", nil)
	n := pub["nodes"].([]any)[0].(map[string]any)
	cnt := n["events"].(map[string]any)
	if cnt["critical"].(float64) != 1 || cnt["warn"].(float64) != 1 || n["hostwatch"] != true {
		t.Fatalf("counts/hostwatch flag: %v", n)
	}
}

func TestMetricsIngestFromHostwatch(t *testing.T) {
	e := newEnv(t, nil)
	tok := e.createNode("hw")
	m := map[string]any{"ts": float64(time.Now().Unix()), "source": "spoofed", "cpu_pct": 12.5, "cpu_steal": 7.5, "mem_total": 1 << 30, "mem_used": 1 << 29, "load1": 0.3}
	if code, _ := e.do("POST", "/api/nodes/hw/metrics", tok, m); code != 200 {
		t.Fatalf("metrics: %d", code)
	}
	if code, _ := e.do("POST", "/api/nodes/hw/metrics", "", m); code != 401 {
		t.Fatalf("no auth: %d", code)
	}
	_, pub := e.do("GET", "/api/nodes", "", nil)
	n := pub["nodes"].([]any)[0].(map[string]any)
	met := n["metrics"].(map[string]any)
	if n["online"] != true || met["cpu_steal"].(float64) != 7.5 || met["source"] != "hostwatch" {
		t.Fatalf("live: %v", n)
	}
	_, h := e.do("GET", "/api/nodes/hw/metrics?minutes=5", "", nil)
	if len(h["metrics"].([]any)) != 1 {
		t.Fatalf("history: %v", h)
	}
}

// sseRead collects SSE events until "done".
func sseRead(t *testing.T, url string) (lines []string, done map[string]any) {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("content-type %q", ct)
	}
	sc := bufio.NewScanner(resp.Body)
	var ev string
	for sc.Scan() {
		l := sc.Text()
		switch {
		case strings.HasPrefix(l, "event: "):
			ev = l[7:]
		case strings.HasPrefix(l, "data: "):
			var d map[string]any
			json.Unmarshal([]byte(l[6:]), &d)
			if ev == "line" {
				lines = append(lines, d["line"].(string))
			}
			if ev == "done" {
				return lines, d
			}
		}
	}
	t.Fatal("stream ended without done")
	return
}

func TestLGValidationAndRateLimit(t *testing.T) {
	e := newEnv(t, func(c *Config) { c.LGBurst = 3; c.LGRate = 0.001 })
	e.createNode("n1")
	for _, tc := range []struct{ target, want string }{
		{"10.0.0.1", "приватные"},
		{"127.0.0.1", "приватные"},
		{"::1", "приватные"},
		{"1.1.1.1;rm -rf /", "IPv4/IPv6"},
	} {
		_, d := sseRead(t, e.ts.URL+"/api/lg?node=n1&tool=ping&target="+urlq(tc.target))
		if !strings.Contains(d["error"].(string), tc.want) {
			t.Fatalf("%s: %v", tc.target, d)
		}
	}
	// 4th request from the same IP within the burst window is limited
	_, d := sseRead(t, e.ts.URL+"/api/lg?node=n1&tool=ping&target=1.1.1.1")
	if !strings.Contains(d["error"].(string), "слишком много") {
		t.Fatalf("rate limit: %v", d)
	}
}

func urlq(s string) string { return strings.NewReplacer(";", "%3B", " ", "%20", "/", "%2F").Replace(s) }

// TestAgentEndToEnd: real lg-agent code dials the hub over WebSocket, sends
// specs + metrics, and executes a Looking Glass request streamed via SSE.
func TestAgentEndToEnd(t *testing.T) {
	e := newEnv(t, nil)
	tok := e.createNode("e2e")

	root := t.TempDir()
	for p, c := range map[string]string{
		"proc/stat":    "cpu  100 0 100 700 50 0 0 50 0 0\n",
		"proc/meminfo": "MemTotal: 1000 kB\nMemAvailable: 500 kB\n",
		"proc/loadavg": "0.10 0.20 0.30 1/1 1\n",
		"proc/cpuinfo": "model name\t: Test CPU\n",
	} {
		os.MkdirAll(filepath.Dir(filepath.Join(root, p)), 0o755)
		os.WriteFile(filepath.Join(root, p), []byte(c), 0o644)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go agent.Run(ctx, agent.Config{
		HubURL: e.ts.URL, Token: tok, Version: "test", MetricsEvery: 100 * time.Millisecond,
		Collector:      &agent.Collector{Root: root},
		PublicIPv4:     "198.51.100.7", // TEST-NET: not public → hub must drop it
		PublicIPv6:     "2a01:4f8::1",
		DisableIPProbe: true,
		Runner: &agent.Runner{Timeout: 3 * time.Second, Build: func(tool string, ip netip.Addr) ([]string, string, error) {
			return []string{"printf", "PING %s\\n64 bytes from %s: time=1.0 ms\\n", ip.String(), ip.String()}, "fake " + tool, nil
		}},
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})

	var n map[string]any
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		_, pub := e.do("GET", "/api/nodes", "", nil)
		n = pub["nodes"].([]any)[0].(map[string]any)
		if n["agent_connected"] == true && n["metrics"] != nil {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if n["agent_connected"] != true || n["metrics"] == nil {
		t.Fatalf("agent did not connect / report: %v", n)
	}
	if n["specs"].(map[string]any)["cpu_model"] != "Test CPU" || n["ipv6"] != "2a01:4f8::1" || n["ipv4"] != nil {
		t.Fatalf("specs/ip sanitising: %v", n)
	}

	lines, done := sseRead(t, e.ts.URL+"/api/lg?node=e2e&tool=ping&target=1.1.1.1")
	joined := strings.Join(lines, "\n")
	if done["exit"].(float64) != 0 || !strings.Contains(joined, "64 bytes from 1.1.1.1") || !strings.Contains(joined, "fake ping") {
		t.Fatalf("lg output: %q done=%v", joined, done)
	}
	// unknown node
	_, done = sseRead(t, e.ts.URL+"/api/lg?node=nope&tool=ping&target=1.1.1.1")
	if !strings.Contains(done["error"].(string), "не в сети") {
		t.Fatalf("offline node: %v", done)
	}
}

func TestBGPViaRIPEstat(t *testing.T) {
	ripe := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var data any
		switch {
		case strings.Contains(r.URL.Path, "prefix-overview"):
			data = map[string]any{"resource": "1.1.1.0/24", "announced": true, "asns": []any{map[string]any{"asn": 13335, "holder": "CLOUDFLARENET"}}}
		case strings.Contains(r.URL.Path, "rpki-validation"):
			data = map[string]any{"status": "valid"}
		case strings.Contains(r.URL.Path, "whois"):
			data = map[string]any{"records": []any{[]any{map[string]any{"key": "netname", "value": "APNIC-LABS"}}}}
		default:
			data = map[string]any{}
		}
		json.NewEncoder(w).Encode(map[string]any{"data": data})
	}))
	defer ripe.Close()
	e := newEnv(t, func(c *Config) { c.RIPEstatURL = ripe.URL })
	lines, done := sseRead(t, e.ts.URL+"/api/lg?tool=bgp&target=1.1.1.1")
	j := strings.Join(lines, "\n")
	if done["error"] != "" || !strings.Contains(j, "AS13335") || !strings.Contains(j, "valid") || !strings.Contains(j, "APNIC-LABS") {
		t.Fatalf("bgp: %q %v", j, done)
	}
}

func TestLimiter(t *testing.T) {
	l := NewLimiter(1, 2)
	now := time.Unix(1000, 0)
	l.now = func() time.Time { return now }
	for i := 0; i < 2; i++ {
		if ok, _ := l.Allow("a"); !ok {
			t.Fatal("burst")
		}
	}
	if ok, retry := l.Allow("a"); ok || retry <= 0 {
		t.Fatal("should limit")
	}
	if ok, _ := l.Allow("b"); !ok {
		t.Fatal("other key")
	}
	now = now.Add(1100 * time.Millisecond)
	if ok, _ := l.Allow("a"); !ok {
		t.Fatal("refill")
	}
}

func TestClientIPTrustProxy(t *testing.T) {
	s := &Server{cfg: Config{TrustProxy: true}}
	r := httptest.NewRequest("GET", "/", nil)
	r.RemoteAddr = "127.0.0.1:5555"
	r.Header.Set("X-Real-IP", "203.0.113.9")
	if ip := s.clientIP(r); ip != "203.0.113.9" {
		t.Fatal(ip)
	}
	r.RemoteAddr = "198.51.100.1:5555" // not loopback: header must be ignored
	if ip := s.clientIP(r); ip != "198.51.100.1" {
		t.Fatal(ip)
	}
	s.cfg.TrustProxy = false
	r.RemoteAddr = "127.0.0.1:1"
	if ip := s.clientIP(r); ip != "127.0.0.1" {
		t.Fatal(ip)
	}
}
