package hub

import (
	"io"
	"io/fs"
	"net/http"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/PalMeany/netkitty-lg/web"
)

func TestAdminPage(t *testing.T) {
	e := newEnv(t, nil)
	e.srv.web = fstest.MapFS{
		"index.html": {Data: []byte("<!doctype html><title>lg</title>")},
		"admin.html": {Data: []byte(`<!doctype html><meta name="robots" content="noindex,nofollow"><title>admin</title>`)},
		"admin.js":   {Data: []byte("'use strict';")},
	}
	ts := e.ts
	ts.Config.Handler = e.srv.Handler()
	for _, p := range []string{"/admin", "/admin/"} {
		resp, err := http.Get(ts.URL + p)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 200 || !strings.Contains(string(b), "noindex") {
			t.Fatalf("%s: %d %q", p, resp.StatusCode, b)
		}
		if cc := resp.Header.Get("Cache-Control"); cc != "no-store" {
			t.Fatalf("%s: Cache-Control %q", p, cc)
		}
		if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
			t.Fatalf("%s: Content-Type %q", p, ct)
		}
		if resp.Header.Get("Content-Security-Policy") == "" {
			t.Fatalf("%s: no CSP", p)
		}
	}
	resp, _ := http.Get(ts.URL + "/admin/nope")
	resp.Body.Close()
	if resp.StatusCode != 404 {
		t.Fatalf("/admin/nope: %d", resp.StatusCode)
	}
	resp, _ = http.Get(ts.URL + "/admin.js")
	resp.Body.Close()
	if resp.StatusCode != 200 || resp.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("/admin.js: %d %q", resp.StatusCode, resp.Header.Get("Cache-Control"))
	}
	resp, _ = http.Get(ts.URL + "/")
	resp.Body.Close()
	if resp.StatusCode != 200 || resp.Header.Get("Cache-Control") == "no-store" {
		t.Fatalf("/: %d %q", resp.StatusCode, resp.Header.Get("Cache-Control"))
	}
}

// The embedded UI really ships the admin page, wired to its own script, and
// the public page does not link to it.
func TestEmbeddedAdminAssets(t *testing.T) {
	fsys := web.FS()
	for _, f := range []string{"admin.html", "admin.js", "style.css"} {
		if _, err := fsys.Open(f); err != nil {
			t.Fatalf("missing %s: %v", f, err)
		}
	}
	html := readFS(t, fsys, "admin.html")
	for _, want := range []string{`name="robots" content="noindex,nofollow"`, `src="/admin.js"`, `href="/style.css"`, `type="password"`} {
		if !strings.Contains(html, want) {
			t.Fatalf("admin.html lacks %s", want)
		}
	}
	if strings.Contains(html, "<script>") || strings.Contains(html, "style=") {
		t.Fatal("admin.html must not use inline script/style (CSP)")
	}
	idx := readFS(t, fsys, "index.html")
	if strings.Contains(idx, "/admin") {
		t.Fatal("index.html must not link to /admin")
	}
}

func TestAdminListInstallAndReportDelete(t *testing.T) {
	e := newEnv(t, nil)
	if code, _ := e.do("POST", "/api/admin/nodes", admin, map[string]any{"id": "aeza-fra", "name": "Aeza", "sort": 5, "ipv4": "203.0.113.5"}); code != 201 {
		t.Fatalf("create: %d", code)
	}
	code, out := e.do("GET", "/api/admin/nodes", admin, nil)
	if code != 200 {
		t.Fatalf("list: %d", code)
	}
	n := out["nodes"].([]any)[0].(map[string]any)
	if n["id"] != "aeza-fra" || n["sort"].(float64) != 5 || n["created_at"].(float64) <= 0 || n["manual_ipv4"] != "203.0.113.5" || n["online"] != false {
		t.Fatalf("admin node: %v", n)
	}
	// the public list keeps its shape
	_, pub := e.do("GET", "/api/nodes", "", nil)
	if p := pub["nodes"].([]any)[0].(map[string]any); p["manual_ipv4"] != nil || p["sort"] != nil {
		t.Fatalf("public node leaks admin fields: %v", p)
	}

	_, inst := e.do("GET", "/api/admin/nodes/aeza-fra/install", admin, nil)
	in := inst["install"].(map[string]any)
	for _, k := range []string{"agent", "hostwatch", "tested", "tested_full", "tested_long", "uninstall"} {
		if s, _ := in[k].(string); s == "" {
			t.Fatalf("install.%s empty: %v", k, in)
		}
	}
	if !strings.Contains(in["agent"].(string), "<TOKEN>") || !strings.Contains(in["tested"].(string), "/var/lib/lg-agent/tested.json") {
		t.Fatalf("install: %v", in)
	}

	code, up := e.post("/api/admin/nodes/aeza-fra/tested", admin, fixture(t, "quick.json"))
	if code != 200 {
		t.Fatalf("upload: %d %v", code, up)
	}
	rid := up["id"].(string)
	if code, _ := e.do("DELETE", "/api/admin/nodes/aeza-fra/tested/"+rid, "", nil); code != 401 {
		t.Fatalf("delete report without token: %d", code)
	}
	if code, _ := e.do("DELETE", "/api/admin/nodes/aeza-fra/tested/bogus", admin, nil); code != 400 {
		t.Fatalf("delete bad id: %d", code)
	}
	if code, _ := e.do("DELETE", "/api/admin/nodes/other/tested/"+rid, admin, nil); code != 404 {
		t.Fatalf("delete other node's report: %d", code)
	}
	if code, _ := e.do("DELETE", "/api/admin/nodes/aeza-fra/tested/"+rid, admin, nil); code != 200 {
		t.Fatalf("delete report: %d", code)
	}
	if code, _ := e.do("DELETE", "/api/admin/nodes/aeza-fra/tested/"+rid, admin, nil); code != 404 {
		t.Fatalf("delete twice: %d", code)
	}
	_, got := e.do("GET", "/api/nodes/aeza-fra/tested", "", nil)
	if reps := got["reports"].([]any); len(reps) != 0 {
		t.Fatalf("report still listed: %v", reps)
	}
}

func readFS(t *testing.T, fsys fs.FS, name string) string {
	t.Helper()
	b, err := fs.ReadFile(fsys, name)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
