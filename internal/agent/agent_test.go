package agent

import (
	"context"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/PalMeany/netkitty-lg/internal/proto"
)

func writeTree(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for p, c := range files {
		full := filepath.Join(root, p)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(c), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

const meminfo = `MemTotal:        2000000 kB
MemFree:          500000 kB
MemAvailable:    1500000 kB
Buffers:           10000 kB
Cached:           300000 kB
SReclaimable:      20000 kB
SwapTotal:       1000000 kB
SwapFree:         900000 kB
`

func TestCollectorSample(t *testing.T) {
	root := t.TempDir()
	writeTree(t, root, map[string]string{
		"proc/stat":                   "cpu  100 0 100 700 50 0 0 50 0 0\ncpu0 1 2 3 4 5 6 7 8\n",
		"proc/meminfo":                meminfo,
		"proc/loadavg":                "0.50 0.40 0.30 1/100 1234\n",
		"proc/net/dev":                "Inter-|\n face |\n    lo: 999 0 0 0 0 0 0 0 999 0\n  eth0: 1000 0 0 0 0 0 0 0 2000 0\n veth1: 5 0 0 0 0 0 0 0 5 0\n",
		"proc/uptime":                 "12345.67 100.00\n",
		"proc/cpuinfo":                "processor\t: 0\nmodel name\t: AMD EPYC 7763 64-Core Processor\nflags\t\t: fpu hypervisor\n",
		"etc/os-release":              "NAME=Debian\nPRETTY_NAME=\"Debian GNU/Linux 12 (bookworm)\"\n",
		"proc/sys/kernel/osrelease":   "6.1.0-28-amd64\n",
		"sys/class/dmi/id/sys_vendor": "QEMU\n",
	})
	c := &Collector{Root: root}
	sp := c.Specs()
	if sp.CPUModel != "AMD EPYC 7763 64-Core Processor" || sp.MemTotal != 2000000*1024 ||
		sp.OS != "Debian GNU/Linux 12 (bookworm)" || sp.Kernel != "6.1.0-28-amd64" {
		t.Fatalf("specs: %+v", sp)
	}
	if sp.Virt != "kvm" {
		t.Fatalf("virt = %q", sp.Virt)
	}

	m1 := c.Sample()
	if m1.CPUPct != nil {
		t.Fatal("first sample must have no CPU% (needs a delta)")
	}
	if *m1.MemUsed != 500000*1024 || *m1.SwapUsed != 100000*1024 || *m1.Load5 != 0.40 || *m1.Uptime != 12345.67 {
		t.Fatalf("mem/load/uptime: %+v", m1)
	}
	// second snapshot: +100 user, +0 sys, +600 idle, +100 iowait, +200 steal → total 1000
	writeTree(t, root, map[string]string{
		"proc/stat":    "cpu  200 0 100 1300 150 0 0 250 0 0\n",
		"proc/net/dev": "    lo: 999 0 0 0 0 0 0 0 999 0\n  eth0: 3000 0 0 0 0 0 0 0 6000 0\n",
	})
	c.prevAt = time.Now().Add(-2 * time.Second)
	m2 := c.Sample()
	if m2.CPUSteal == nil || *m2.CPUSteal != 20 || *m2.CPUIOWait != 10 || *m2.CPUUser != 10 || *m2.CPUPct != 30 {
		t.Fatalf("cpu: steal=%v iowait=%v user=%v total=%v", deref(m2.CPUSteal), deref(m2.CPUIOWait), deref(m2.CPUUser), deref(m2.CPUPct))
	}
	if m2.NetRXBps == nil || *m2.NetRXBps < 900 || *m2.NetRXBps > 1100 || *m2.NetTXBps < 1900 {
		t.Fatalf("net: rx=%v tx=%v", deref(m2.NetRXBps), deref(m2.NetTXBps))
	}
}

func deref(p *float64) float64 {
	if p == nil {
		return -1
	}
	return *p
}

func TestBuildCommandNoShell(t *testing.T) {
	Lookup = func(string) (string, error) { return "/usr/bin/x", nil }
	defer func(orig func(string) (string, error)) { Lookup = orig }(exec.LookPath)
	argv, _, err := BuildCommand(proto.ToolTraceroute, netip.MustParseAddr("2606:4700:4700::1111"))
	if err != nil {
		t.Fatal(err)
	}
	if argv[0] != "traceroute" || argv[1] != "-6" || argv[len(argv)-1] != "2606:4700:4700::1111" {
		t.Fatalf("argv %v", argv)
	}
	for _, a := range argv {
		if a == "sh" || a == "-c" || strings.ContainsAny(a, ";|&$`") {
			t.Fatalf("shell-ish argv: %v", argv)
		}
	}
	if _, _, err := BuildCommand("rm", netip.MustParseAddr("1.1.1.1")); err == nil {
		t.Fatal("unknown tool accepted")
	}
}

type collect struct {
	mu  sync.Mutex
	got []proto.Envelope
	ch  chan struct{}
}

func (c *collect) emit(e proto.Envelope) {
	c.mu.Lock()
	c.got = append(c.got, e)
	c.mu.Unlock()
	if e.Type == proto.TypeDone {
		close(c.ch)
	}
}

func TestRunnerRejectsPrivateAndTimesOut(t *testing.T) {
	r := &Runner{Timeout: 300 * time.Millisecond, Build: func(tool string, ip netip.Addr) ([]string, string, error) {
		return []string{"sleep", "5"}, "", nil
	}}
	c := &collect{ch: make(chan struct{})}
	r.Start(context.Background(), proto.Envelope{Task: "t1", Tool: "ping", Target: "10.0.0.1"}, c.emit)
	<-c.ch
	if last := c.got[len(c.got)-1]; last.Error == "" || last.Exit != -1 {
		t.Fatalf("private target must be refused on the agent: %+v", last)
	}

	c = &collect{ch: make(chan struct{})}
	start := time.Now()
	r.Start(context.Background(), proto.Envelope{Task: "t2", Tool: "ping", Target: "1.1.1.1"}, c.emit)
	select {
	case <-c.ch:
	case <-time.After(5 * time.Second):
		t.Fatal("timeout not enforced")
	}
	if time.Since(start) > 4*time.Second || !strings.Contains(c.got[len(c.got)-1].Error, "лимит") {
		t.Fatalf("expected timeout error, got %+v", c.got[len(c.got)-1])
	}
}
