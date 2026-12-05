package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/PalMeany/netkitty-lg/internal/tested"
)

// DefaultTestedPath is where `tested --json FILE` should write so the agent
// uploads the report to the hub automatically.
const DefaultTestedPath = "/var/lib/lg-agent/tested.json"

// TestedWatcher polls a tested-cli JSON report (a file, or *.json in a
// directory) and uploads every new, complete, valid report to the hub
// (POST /api/node/tested). Plain polling: no inotify, works on any FS.
type TestedWatcher struct {
	Path     string        // file or directory
	HubURL   string        // https://lg.netkitty.dev
	Token    string        // node token
	Version  string        // agent version for User-Agent
	StateDir string        // where the list of uploaded sha256 is kept ("" = memory only)
	Interval time.Duration // poll period (default 2.5 s)
	Settle   time.Duration // the file must stay unchanged this long before it is read (default 1.5 s)
	Client   *http.Client
	Log      *slog.Logger

	mu    sync.Mutex
	files map[string]*watched
	sent  []string // sha256 already accepted by the hub, oldest first
}

type watched struct {
	mtime   time.Time
	size    int64
	changed time.Time // when (mtime,size) was last seen to change
	done    bool      // this (mtime,size) is handled: uploaded, duplicate or invalid
	retryAt time.Time
	backoff time.Duration
}

const sentStateFile = ".tested-sent"
const maxSentKept = 200

func (w *TestedWatcher) defaults() {
	if w.Interval <= 0 {
		w.Interval = 2500 * time.Millisecond
	}
	if w.Settle <= 0 {
		w.Settle = 1500 * time.Millisecond
	}
	if w.Client == nil {
		w.Client = &http.Client{Timeout: 60 * time.Second}
	}
	if w.Log == nil {
		w.Log = slog.Default()
	}
	if w.files == nil {
		w.files = map[string]*watched{}
	}
}

// Run polls until ctx is done.
func (w *TestedWatcher) Run(ctx context.Context) {
	w.defaults()
	w.loadSent()
	w.Log.Info("watching for tested-cli reports", "path", w.Path)
	t := time.NewTicker(w.Interval)
	defer t.Stop()
	for {
		w.Poll(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// candidates lists the report files to look at right now.
func (w *TestedWatcher) candidates() []string {
	st, err := os.Stat(w.Path)
	if err != nil {
		return nil
	}
	if !st.IsDir() {
		return []string{w.Path}
	}
	ents, err := os.ReadDir(w.Path)
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range ents {
		n := e.Name()
		if e.Type().IsRegular() && strings.HasSuffix(strings.ToLower(n), ".json") && !strings.HasPrefix(n, ".") {
			out = append(out, filepath.Join(w.Path, n))
		}
	}
	sort.Strings(out)
	return out
}

// Poll does one scan; exported for tests.
func (w *TestedWatcher) Poll(ctx context.Context) {
	w.defaults()
	now := time.Now()
	seen := map[string]bool{}
	for _, p := range w.candidates() {
		seen[p] = true
		st, err := os.Stat(p)
		if err != nil || !st.Mode().IsRegular() {
			continue
		}
		f := w.files[p]
		if f == nil || !f.mtime.Equal(st.ModTime()) || f.size != st.Size() {
			// new or still being written: wait until it settles
			w.files[p] = &watched{mtime: st.ModTime(), size: st.Size(), changed: now}
			continue
		}
		if f.done || now.Sub(f.changed) < w.Settle || now.Before(f.retryAt) || f.size == 0 {
			continue
		}
		w.handle(ctx, p, f)
	}
	for p := range w.files {
		if !seen[p] {
			delete(w.files, p)
		}
	}
}

func (w *TestedWatcher) handle(ctx context.Context, path string, f *watched) {
	b, err := os.ReadFile(path)
	if err != nil {
		w.Log.Warn("tested report: read", "path", path, "err", err)
		w.retry(f)
		return
	}
	if st, err := os.Stat(path); err != nil || !st.ModTime().Equal(f.mtime) || st.Size() != f.size {
		return // changed under us; next poll restarts the settle timer
	}
	sum := tested.Sum(b)
	if w.wasSent(sum) {
		f.done = true
		return
	}
	body := bytes.TrimSpace(b)
	if len(body) > tested.MaxBytes {
		slim, err := tested.Slim(body)
		if err != nil {
			w.Log.Warn("tested report: not valid JSON, skipped", "path", path, "err", err)
			f.done = true
			return
		}
		w.Log.Info("tested report: trimmed sample arrays to fit the hub limit", "path", path, "from", len(body), "to", len(slim))
		body = slim
	}
	meta, err := tested.Parse(body)
	if err != nil {
		w.Log.Warn("tested report: not a valid tested-cli JSON, skipped", "path", path, "err", err)
		f.done = true // a rewrite of the file changes mtime/size and is looked at again
		return
	}
	res, code, err := w.upload(ctx, body)
	switch {
	case err == nil:
		w.Log.Info("tested report uploaded", "path", path, "id", res.ID, "duplicate", res.Duplicate, "mode", meta.Mode, "grade", meta.Grade)
		w.markSent(sum)
		f.done = true
	case code == http.StatusBadRequest || code == http.StatusRequestEntityTooLarge:
		w.Log.Warn("tested report rejected by hub", "path", path, "status", code, "err", err)
		f.done = true
	default:
		w.retry(f)
		w.Log.Warn("tested report upload failed, will retry", "path", path, "status", code, "err", err, "retry_in", f.backoff)
	}
}

func (w *TestedWatcher) retry(f *watched) time.Duration {
	switch {
	case f.backoff <= 0:
		f.backoff = 5 * time.Second
	case f.backoff < 5*time.Minute:
		f.backoff *= 2
		if f.backoff > 5*time.Minute {
			f.backoff = 5 * time.Minute
		}
	}
	f.retryAt = time.Now().Add(f.backoff)
	return f.backoff
}

type uploadResult struct {
	ID        string `json:"id"`
	Duplicate bool   `json:"duplicate"`
}

func (w *TestedWatcher) upload(ctx context.Context, body []byte) (*uploadResult, int, error) {
	req, err := http.NewRequestWithContext(ctx, "POST", strings.TrimRight(w.HubURL, "/")+"/api/node/tested", bytes.NewReader(body))
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Authorization", "Bearer "+w.Token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "lg-agent/"+w.Version)
	resp, err := w.Client.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	rb, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode != http.StatusOK {
		var e struct {
			Error string `json:"error"`
		}
		json.Unmarshal(rb, &e)
		if e.Error == "" {
			e.Error = strings.TrimSpace(string(rb))
		}
		return nil, resp.StatusCode, fmt.Errorf("hub: %s", e.Error)
	}
	var r uploadResult
	if err := json.Unmarshal(rb, &r); err != nil {
		return nil, resp.StatusCode, errors.New("hub: bad response")
	}
	return &r, resp.StatusCode, nil
}

// ---- persisted "already uploaded" set ----

func (w *TestedWatcher) statePath() string {
	if w.StateDir == "" {
		return ""
	}
	return filepath.Join(w.StateDir, sentStateFile)
}

func (w *TestedWatcher) loadSent() {
	w.mu.Lock()
	defer w.mu.Unlock()
	p := w.statePath()
	if p == "" {
		return
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return
	}
	for _, l := range strings.Fields(string(b)) {
		if len(l) == 64 {
			w.sent = append(w.sent, l)
		}
	}
}

func (w *TestedWatcher) wasSent(sum string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, s := range w.sent {
		if s == sum {
			return true
		}
	}
	return false
}

func (w *TestedWatcher) markSent(sum string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.sent = append(w.sent, sum)
	if len(w.sent) > maxSentKept {
		w.sent = w.sent[len(w.sent)-maxSentKept:]
	}
	p := w.statePath()
	if p == "" {
		return
	}
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, []byte(strings.Join(w.sent, "\n")+"\n"), 0o644); err != nil {
		w.Log.Debug("tested state not saved", "err", err)
		return
	}
	if err := os.Rename(tmp, p); err != nil {
		w.Log.Debug("tested state not saved", "err", err)
	}
}
