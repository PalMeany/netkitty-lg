package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/PalMeany/netkitty-lg/internal/agent"
)

func (e *env) post(path, token string, body []byte) (int, map[string]any) {
	e.t.Helper()
	req, _ := http.NewRequest("POST", e.ts.URL+path, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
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

func fixture(t *testing.T, name string) []byte {
	b, err := os.ReadFile(filepath.Join("..", "tested", "testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestTestedIngestAndRead(t *testing.T) {
	e := newEnv(t, nil)
	tok := e.createNode("node-a")
	e.createNode("node-b")
	quick, long := fixture(t, "quick.json"), fixture(t, "long.json")

	if code, _ := e.post("/api/node/tested", "", quick); code != 401 {
		t.Fatalf("no token: %d", code)
	}
	if code, _ := e.post("/api/node/tested", "nk_bogus", quick); code != 401 {
		t.Fatalf("bad token: %d", code)
	}
	for _, bad := range []string{`[]`, `{"tool":"x"}`, `not json`, `{"tool":"tested","schema_version":1,"profile":"quick"}`} {
		if code, _ := e.post("/api/node/tested", tok, []byte(bad)); code != 400 {
			t.Fatalf("invalid %q: %d", bad, code)
		}
	}
	if code, _ := e.post("/api/node/tested", tok, bytes.Repeat([]byte(" "), 5<<20)); code != 413 {
		t.Fatalf("too large: %d", code)
	}

	code, out := e.post("/api/node/tested", tok, quick)
	if code != 200 || out["duplicate"] != false || out["mode"] != "quick" || out["score"].(float64) <= 0 {
		t.Fatalf("ingest: %d %v", code, out)
	}
	quickID := out["id"].(string)
	code, out = e.post("/api/node/tested", tok, quick)
	if code != 200 || out["duplicate"] != true || out["id"] != quickID {
		t.Fatalf("dup: %d %v", code, out)
	}
	// manual upload by admin
	if code, _ := e.post("/api/admin/nodes/node-a/tested", tok, long); code != 401 {
		t.Fatalf("admin with node token: %d", code)
	}
	if code, _ := e.post("/api/admin/nodes/nope/tested", admin, long); code != 404 {
		t.Fatalf("admin unknown node: %d", code)
	}
	code, out = e.post("/api/admin/nodes/node-a/tested", admin, long)
	if code != 200 || out["mode"] != "long" {
		t.Fatalf("admin ingest: %d %v", code, out)
	}
	longID := out["id"].(string)

	// list + latest (long finished later than quick? order by finished_at)
	_, got := e.do("GET", "/api/nodes/node-a/tested", "", nil)
	reps := got["reports"].([]any)
	if len(reps) != 2 || got["latest"] == nil {
		t.Fatalf("list: %v", got)
	}
	first := reps[0].(map[string]any)
	if got["id"] != first["id"] || first["raw_json"] != nil || first["grade"] == "" {
		t.Fatalf("latest must be newest: %v", got["id"])
	}
	lat := got["latest"].(map[string]any)
	if lat["tool"] != "tested" {
		t.Fatalf("raw: %v", lat["tool"])
	}
	_, got = e.do("GET", "/api/nodes/node-a/tested?id="+quickID, "", nil)
	if got["id"] != quickID || got["latest"].(map[string]any)["profile"] != "quick" {
		t.Fatalf("select: %v", got["id"])
	}
	if code, _ := e.do("GET", "/api/nodes/node-b/tested?id="+longID, "", nil); code != 404 {
		t.Fatalf("other node's report: %d", code)
	}
	if code, _ := e.do("GET", "/api/nodes/node-a/tested?id=../x", "", nil); code != 400 {
		t.Fatalf("bad id: %d", code)
	}
	_, got = e.do("GET", "/api/nodes/node-b/tested", "", nil)
	if got["latest"] != nil || len(got["reports"].([]any)) != 0 {
		t.Fatalf("empty node: %v", got)
	}

	resp, err := http.Get(e.ts.URL + "/api/nodes/node-a/tested/" + longID + "/raw")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(resp.Header.Get("Content-Disposition"), "attachment") || !json.Valid(b) {
		t.Fatalf("raw: %d %s", resp.StatusCode, resp.Header)
	}

	// node summaries
	_, pub := e.do("GET", "/api/nodes", "", nil)
	for _, x := range pub["nodes"].([]any) {
		n := x.(map[string]any)
		switch n["id"] {
		case "node-a":
			ts := n["tested"].(map[string]any)
			if ts["count"].(float64) != 2 || ts["grade"] == "" || ts["id"] != first["id"] {
				t.Fatalf("summary: %v", ts)
			}
		case "node-b":
			if n["tested"] != nil {
				t.Fatalf("node-b tested: %v", n["tested"])
			}
		}
	}
	code, one := e.do("GET", "/api/nodes/node-a", "", nil)
	if code != 200 || one["node"].(map[string]any)["tested"] == nil {
		t.Fatalf("single node: %d %v", code, one)
	}
}

// The agent's watcher picks up a report written into its directory and the hub stores it.
func TestTestedAgentWatcherEndToEnd(t *testing.T) {
	e := newEnv(t, nil)
	tok := e.createNode("node-w")
	dir := t.TempDir()
	path := filepath.Join(dir, "tested.json")
	w := &agent.TestedWatcher{Path: path, HubURL: e.ts.URL, Token: tok, StateDir: dir,
		Interval: 20 * time.Millisecond, Settle: 50 * time.Millisecond,
		Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go w.Run(ctx)

	if err := os.WriteFile(path, fixture(t, "quick.json"), 0o644); err != nil {
		t.Fatal(err)
	}
	wait := func(n int) {
		t.Helper()
		for i := 0; i < 200; i++ {
			_, got := e.do("GET", "/api/nodes/node-w/tested", "", nil)
			if len(got["reports"].([]any)) == n {
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatalf("hub never got %d reports", n)
	}
	wait(1)
	os.WriteFile(path, fixture(t, "long.json"), 0o644)
	wait(2)
	st, _ := os.ReadFile(filepath.Join(dir, ".tested-sent"))
	if len(strings.Fields(string(st))) != 2 {
		t.Fatalf("state: %q", st)
	}
}
