package agent

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/PalMeany/netkitty-lg/internal/proto"
)

func TestPublicLandingAndDownloads(t *testing.T) {
	ps := NewPublicServer(PublicConfig{
		Host:        "alterra.lg.netkitty.dev",
		RedirectURL: "https://lg.netkitty.dev",
		RedirectSec: 15,
	})
	ps.SetSpecs(&proto.Specs{
		IPv4:     "81.90.20.19",
		CPUCores: 4,
		MemTotal: 8 << 30,
		Virt:     "kvm",
	})
	h := ps.Handler()

	// Landing page
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /: status=%d", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{
		"alterra.lg.netkitty.dev",
		"81.90.20.19",
		"4 vCPU",
		`const DEST = "https://lg.netkitty.dev";`,
		`const TOTAL =`,
		`/dl/10M`, `/dl/100M`, `/dl/1G`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("landing missing %q", want)
		}
	}

	// HEAD on /dl/100M and /10MB.bin alias
	for _, tc := range []struct {
		path string
		want string
	}{
		{"/dl/10M", "10485760"},
		{"/dl/100m", "104857600"},
		{"/dl/1G", "1073741824"},
		{"/10MB.bin", "10485760"},
		{"/100m.bin", "104857600"},
	} {
		r := httptest.NewRecorder()
		h.ServeHTTP(r, httptest.NewRequest("HEAD", tc.path, nil))
		if r.Code != http.StatusOK {
			t.Fatalf("HEAD %s: status=%d", tc.path, r.Code)
		}
		if got := r.Header().Get("Content-Length"); got != tc.want {
			t.Errorf("HEAD %s: Content-Length=%q want %q", tc.path, got, tc.want)
		}
		if r.Body.Len() != 0 {
			t.Errorf("HEAD %s: expected empty body, got %d", tc.path, r.Body.Len())
		}
	}

	// Streamed GET /dl/10M
	r := httptest.NewRecorder()
	h.ServeHTTP(r, httptest.NewRequest("GET", "/dl/10M", nil))
	if r.Code != http.StatusOK {
		t.Fatalf("GET /dl/10M: status=%d", r.Code)
	}
	n, _ := io.Copy(io.Discard, r.Body)
	if n != 10<<20 {
		t.Fatalf("GET /dl/10M: got %d bytes, want %d", n, 10<<20)
	}

	// Unknown size → 404
	r404 := httptest.NewRecorder()
	h.ServeHTTP(r404, httptest.NewRequest("GET", "/dl/50G", nil))
	if r404.Code != http.StatusNotFound {
		t.Fatalf("GET /dl/50G: status=%d want 404", r404.Code)
	}

	// Health
	rh := httptest.NewRecorder()
	h.ServeHTTP(rh, httptest.NewRequest("GET", "/healthz", nil))
	if rh.Code != http.StatusOK || strings.TrimSpace(rh.Body.String()) != "ok" {
		t.Fatalf("GET /healthz: %d %q", rh.Code, rh.Body.String())
	}
}

func TestPublicConcurrencyLimit(t *testing.T) {
	ps := NewPublicServer(PublicConfig{HTTPAddr: ":8080", MaxConcurrent: 1})
	// Occupy the single slot.
	ps.slots <- struct{}{}
	defer func() { <-ps.slots }()

	r := httptest.NewRecorder()
	ps.Handler().ServeHTTP(r, httptest.NewRequest("GET", "/dl/10M", nil))
	if r.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 when saturated, got %d", r.Code)
	}
}

func TestPublicURL(t *testing.T) {
	cases := []struct {
		cfg  PublicConfig
		v4   string
		v6   string
		want string
	}{
		{PublicConfig{Host: "alterra.lg.netkitty.dev"}, "1.2.3.4", "", "https://alterra.lg.netkitty.dev"},
		{PublicConfig{Host: "alterra.lg.netkitty.dev", HTTPSAddr: ":8443"}, "1.2.3.4", "", "https://alterra.lg.netkitty.dev:8443"},
		{PublicConfig{HTTPAddr: ":8080"}, "1.2.3.4", "", "http://1.2.3.4:8080"},
		{PublicConfig{HTTPAddr: ":80"}, "1.2.3.4", "", "http://1.2.3.4"},
		{PublicConfig{HTTPAddr: ":8080"}, "", "2001:db8::1", "http://[2001:db8::1]:8080"},
		{PublicConfig{}, "1.2.3.4", "", ""},
	}
	for _, tc := range cases {
		ps := NewPublicServer(tc.cfg)
		if got := ps.PublicURL(tc.v4, tc.v6); got != tc.want {
			t.Errorf("PublicURL(%+v) = %q, want %q", tc.cfg, got, tc.want)
		}
	}
}
