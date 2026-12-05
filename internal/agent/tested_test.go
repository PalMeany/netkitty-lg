package agent

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type fakeHub struct {
	mu     sync.Mutex
	bodies [][]byte
	fail   atomic.Int32 // respond 503 this many times first
}

func (h *fakeHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/api/node/tested" || r.Header.Get("Authorization") != "Bearer nk_t" || r.Header.Get("Content-Type") != "application/json" {
		http.Error(w, `{"error":"bad"}`, 401)
		return
	}
	if h.fail.Load() > 0 {
		h.fail.Add(-1)
		http.Error(w, `{"error":"down"}`, 503)
		return
	}
	b, _ := io.ReadAll(r.Body)
	h.mu.Lock()
	h.bodies = append(h.bodies, b)
	h.mu.Unlock()
	w.Write([]byte(`{"id":"tr_0123456789abcdef","duplicate":false}`))
}

func (h *fakeHub) count() int { h.mu.Lock(); defer h.mu.Unlock(); return len(h.bodies) }

func readFixture(t *testing.T, name string) []byte {
	b, err := os.ReadFile(filepath.Join("..", "tested", "testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func newWatcher(path, hub, state string) *TestedWatcher {
	return &TestedWatcher{Path: path, HubURL: hub, Token: "nk_t", StateDir: state,
		Interval: time.Millisecond, Settle: 30 * time.Millisecond,
		Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
}

// pollFor runs Poll until cond or timeout.
func pollFor(t *testing.T, w *TestedWatcher, d time.Duration, cond func() bool) bool {
	t.Helper()
	end := time.Now().Add(d)
	for time.Now().Before(end) {
		w.Poll(context.Background())
		if cond() {
			return true
		}
		time.Sleep(5 * time.Millisecond)
	}
	return false
}

func TestTestedWatcherSettleDedupInvalid(t *testing.T) {
	h := &fakeHub{}
	ts := httptest.NewServer(h)
	defer ts.Close()
	dir := t.TempDir()
	path := filepath.Join(dir, "tested.json")
	w := newWatcher(path, ts.URL, dir)

	// no file: nothing happens
	w.Poll(context.Background())

	// a half-written file that keeps growing is never sent
	full := readFixture(t, "quick.json")
	os.WriteFile(path, full[:100], 0o644)
	w.Poll(context.Background())
	for i := 1; i < 5; i++ {
		f, _ := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
		f.Write(full[100*i : 100*(i+1)])
		f.Close()
		os.Chtimes(path, time.Now(), time.Now().Add(time.Duration(i)*time.Second))
		w.Poll(context.Background())
	}
	if h.count() != 0 {
		t.Fatal("sent a file that was still changing")
	}
	// truncated JSON that settles: invalid → skipped, not retried
	if pollFor(t, w, 150*time.Millisecond, func() bool { return h.count() > 0 }) {
		t.Fatal("sent invalid JSON")
	}
	// complete report → sent once
	os.WriteFile(path, full, 0o644)
	if !pollFor(t, w, 2*time.Second, func() bool { return h.count() == 1 }) {
		t.Fatal("report not sent")
	}
	// touching the file with the same content does not resend
	os.Chtimes(path, time.Now(), time.Now().Add(time.Hour))
	pollFor(t, w, 150*time.Millisecond, func() bool { return false })
	if h.count() != 1 {
		t.Fatalf("resent same content: %d", h.count())
	}
	// a fresh watcher (agent restart) remembers it from the state file
	w2 := newWatcher(path, ts.URL, dir)
	w2.loadSent()
	pollFor(t, w2, 150*time.Millisecond, func() bool { return false })
	if h.count() != 1 {
		t.Fatalf("resent after restart: %d", h.count())
	}
}

func TestTestedWatcherRetryAndDir(t *testing.T) {
	h := &fakeHub{}
	h.fail.Store(1)
	ts := httptest.NewServer(h)
	defer ts.Close()
	dir := t.TempDir()
	w := newWatcher(dir, ts.URL, "")
	os.WriteFile(filepath.Join(dir, "a.json"), readFixture(t, "quick.json"), 0o644)
	os.WriteFile(filepath.Join(dir, "notes.txt"), []byte("x"), 0o644)
	// first attempt fails with 503, the retry (after backoff) succeeds
	w.Poll(context.Background())
	if !pollFor(t, w, time.Second, func() bool { return h.fail.Load() == 0 }) {
		t.Fatal("no first attempt")
	}
	for _, f := range w.files {
		f.retryAt = time.Time{} // skip the 5 s backoff in the test
	}
	if !pollFor(t, w, time.Second, func() bool { return h.count() == 1 }) {
		t.Fatal("no retry after 503")
	}
	os.WriteFile(filepath.Join(dir, "b.json"), readFixture(t, "long.json"), 0o644)
	if !pollFor(t, w, 2*time.Second, func() bool { return h.count() == 2 }) {
		t.Fatal("second file in dir not sent")
	}
}
