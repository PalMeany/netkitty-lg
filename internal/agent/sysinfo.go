package agent

import (
	"bufio"
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/PalMeany/netkitty-lg/internal/proto"
)

// Collector samples /proc. Root is "/" in production and a temp dir in tests.
type Collector struct {
	Root     string
	DiskPath string // filesystem to report, default "/"

	prevCPU []uint64
	prevNet [2]uint64
	prevAt  time.Time
}

func (c *Collector) p(rel string) string { return filepath.Join(c.Root, rel) }

func readFile(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// Specs collects the static hardware passport.
func (c *Collector) Specs() *proto.Specs {
	s := &proto.Specs{Arch: runtime.GOARCH, CPUCores: runtime.NumCPU()}
	s.Hostname, _ = os.Hostname()
	cpuinfo := readFile(c.p("proc/cpuinfo"))
	for _, line := range strings.Split(cpuinfo, "\n") {
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		k, v = strings.TrimSpace(k), strings.TrimSpace(v)
		if s.CPUModel == "" && (k == "model name" || k == "Model" || k == "cpu model") {
			s.CPUModel = v
		}
	}
	if s.CPUModel == "" && runtime.GOOS == "linux" && (c.Root == "/" || c.Root == "") {
		// arm64 /proc/cpuinfo has no "model name"; lscpu decodes the part number.
		if out, err := exec.Command("lscpu").Output(); err == nil {
			for _, line := range strings.Split(string(out), "\n") {
				k, v, ok := strings.Cut(line, ":")
				if v = strings.TrimSpace(v); !ok || v == "" || v == "-" {
					continue
				}
				switch strings.TrimSpace(k) {
				case "Model name":
					s.CPUModel = v
				case "Vendor ID":
					if s.CPUModel == "" {
						s.CPUModel = v
					}
				}
			}
		}
	}
	if s.CPUModel == "" && runtime.GOOS == "darwin" {
		if out, err := exec.Command("sysctl", "-n", "machdep.cpu.brand_string").Output(); err == nil {
			s.CPUModel = strings.TrimSpace(string(out))
		}
	}
	if mi := parseMeminfo(readFile(c.p("proc/meminfo"))); mi["MemTotal"] > 0 {
		s.MemTotal = mi["MemTotal"]
	}
	if t, _ := c.disk(); t > 0 {
		s.DiskTotal = t
	}
	s.OS = osName(readFile(c.p("etc/os-release")))
	s.Kernel = kernelRelease(readFile(c.p("proc/sys/kernel/osrelease")))
	s.Virt = detectVirt(c)
	_, err := exec.LookPath("mtr")
	s.HasMTR = err == nil
	_, err = exec.LookPath("traceroute")
	_, err2 := exec.LookPath("tracepath")
	s.HasTrace = err == nil || err2 == nil
	return s
}

func osName(osRelease string) string {
	for _, line := range strings.Split(osRelease, "\n") {
		if v, ok := strings.CutPrefix(line, "PRETTY_NAME="); ok {
			return strings.Trim(v, `"'`)
		}
	}
	if runtime.GOOS == "darwin" {
		if out, err := exec.Command("sw_vers", "-productVersion").Output(); err == nil {
			return "macOS " + strings.TrimSpace(string(out))
		}
	}
	return runtime.GOOS
}

func kernelRelease(fromProc string) string {
	if fromProc != "" {
		return fromProc
	}
	if out, err := exec.Command("uname", "-r").Output(); err == nil {
		return strings.TrimSpace(string(out))
	}
	return ""
}

func detectVirt(c *Collector) string {
	if c.Root == "/" || c.Root == "" {
		if out, err := exec.Command("systemd-detect-virt").Output(); err == nil {
			if v := strings.TrimSpace(string(out)); v != "" {
				return v
			}
		}
	}
	if v := readFile(c.p("sys/hypervisor/type")); v != "" {
		return v
	}
	if _, err := os.Stat(c.p("proc/vz")); err == nil {
		return "openvz"
	}
	vendor := strings.ToLower(readFile(c.p("sys/class/dmi/id/sys_vendor")) + " " + readFile(c.p("sys/class/dmi/id/product_name")))
	for _, kv := range [][2]string{{"qemu", "kvm"}, {"kvm", "kvm"}, {"vmware", "vmware"}, {"virtualbox", "oracle"},
		{"microsoft", "microsoft"}, {"xen", "xen"}, {"amazon ec2", "amazon"}, {"google", "google"}, {"hetzner", "kvm"}} {
		if strings.Contains(vendor, kv[0]) {
			return kv[1]
		}
	}
	if strings.Contains(readFile(c.p("proc/cpuinfo")), " hypervisor") {
		return "vm"
	}
	if runtime.GOOS == "linux" {
		return "none"
	}
	return ""
}

// parseMeminfo returns /proc/meminfo values in bytes.
func parseMeminfo(s string) map[string]uint64 {
	out := map[string]uint64{}
	for _, line := range strings.Split(s, "\n") {
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		f := strings.Fields(v)
		if len(f) == 0 {
			continue
		}
		n, err := strconv.ParseUint(f[0], 10, 64)
		if err != nil {
			continue
		}
		if len(f) > 1 && f[1] == "kB" {
			n *= 1024
		}
		out[k] = n
	}
	return out
}

// parseCPU returns the aggregate "cpu" counters from /proc/stat:
// user nice system idle iowait irq softirq steal.
func parseCPU(stat string) []uint64 {
	sc := bufio.NewScanner(strings.NewReader(stat))
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) < 9 || f[0] != "cpu" {
			continue
		}
		out := make([]uint64, 8)
		for i := 0; i < 8; i++ {
			out[i], _ = strconv.ParseUint(f[i+1], 10, 64)
		}
		return out
	}
	return nil
}

// parseNetDev sums rx/tx bytes over physical-ish interfaces (no lo, no
// docker/veth bridges, which would double count).
func parseNetDev(s string) (rx, tx uint64, ok bool) {
	for _, line := range strings.Split(s, "\n") {
		name, rest, found := strings.Cut(line, ":")
		if !found {
			continue
		}
		name = strings.TrimSpace(name)
		if name == "lo" || strings.HasPrefix(name, "veth") || strings.HasPrefix(name, "docker") ||
			strings.HasPrefix(name, "br-") || strings.HasPrefix(name, "virbr") {
			continue
		}
		f := strings.Fields(rest)
		if len(f) < 9 {
			continue
		}
		r, _ := strconv.ParseUint(f[0], 10, 64)
		t, _ := strconv.ParseUint(f[8], 10, 64)
		rx += r
		tx += t
		ok = true
	}
	return
}

func (c *Collector) disk() (total, used uint64) {
	path := c.DiskPath
	if path == "" {
		path = "/"
	}
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, 0
	}
	bs := uint64(st.Bsize)
	total = st.Blocks * bs
	used = (st.Blocks - st.Bfree) * bs
	return
}

// Sample takes a metrics snapshot. CPU and network rates need two samples, so
// the first call returns them empty.
func (c *Collector) Sample() *proto.Metrics {
	now := time.Now()
	m := &proto.Metrics{TS: float64(now.UnixMilli()) / 1000, Source: "agent"}

	if cur := parseCPU(readFile(c.p("proc/stat"))); cur != nil {
		if c.prevCPU != nil {
			var d [8]float64
			var total float64
			for i := range cur {
				if cur[i] >= c.prevCPU[i] {
					d[i] = float64(cur[i] - c.prevCPU[i])
				}
				total += d[i]
			}
			if total > 0 {
				pct := func(v float64) *float64 { return proto.F(round1(v / total * 100)) }
				m.CPUUser = pct(d[0] + d[1])
				m.CPUSys = pct(d[2] + d[5] + d[6])
				m.CPUIOWait = pct(d[4])
				m.CPUSteal = pct(d[7])
				m.CPUPct = pct(total - d[3] - d[4])
			}
		}
		c.prevCPU = cur
	}

	if mi := parseMeminfo(readFile(c.p("proc/meminfo"))); mi["MemTotal"] > 0 {
		total := mi["MemTotal"]
		avail, hasAvail := mi["MemAvailable"]
		cached := mi["Cached"] + mi["Buffers"] + mi["SReclaimable"]
		if !hasAvail {
			avail = mi["MemFree"] + cached
		}
		used := uint64(0)
		if total > avail {
			used = total - avail
		}
		m.MemTotal, m.MemUsed, m.MemCached = proto.U(total), proto.U(used), proto.U(cached)
		m.SwapTotal = proto.U(mi["SwapTotal"])
		if mi["SwapTotal"] >= mi["SwapFree"] {
			m.SwapUsed = proto.U(mi["SwapTotal"] - mi["SwapFree"])
		}
	}

	if f := strings.Fields(readFile(c.p("proc/loadavg"))); len(f) >= 3 {
		l1, e1 := strconv.ParseFloat(f[0], 64)
		l5, e2 := strconv.ParseFloat(f[1], 64)
		l15, e3 := strconv.ParseFloat(f[2], 64)
		if e1 == nil && e2 == nil && e3 == nil {
			m.Load1, m.Load5, m.Load15 = proto.F(l1), proto.F(l5), proto.F(l15)
		}
	} else if runtime.GOOS == "darwin" {
		darwinLoad(m)
	}

	if t, u := c.disk(); t > 0 {
		m.DiskTotal, m.DiskUsed = proto.U(t), proto.U(u)
	}

	if rx, tx, ok := parseNetDev(readFile(c.p("proc/net/dev"))); ok {
		if !c.prevAt.IsZero() {
			dt := now.Sub(c.prevAt).Seconds()
			if dt > 0 && rx >= c.prevNet[0] && tx >= c.prevNet[1] {
				m.NetRXBps = proto.F(round1(float64(rx-c.prevNet[0]) / dt))
				m.NetTXBps = proto.F(round1(float64(tx-c.prevNet[1]) / dt))
			}
		}
		c.prevNet = [2]uint64{rx, tx}
	}
	c.prevAt = now

	if f := strings.Fields(readFile(c.p("proc/uptime"))); len(f) > 0 {
		if v, err := strconv.ParseFloat(f[0], 64); err == nil {
			m.Uptime = proto.F(v)
		}
	}
	return m
}

// darwinLoad is only for running the agent on a Mac during development.
func darwinLoad(m *proto.Metrics) {
	out, err := exec.Command("sysctl", "-n", "vm.loadavg").Output()
	if err != nil {
		return
	}
	f := strings.Fields(string(bytes.Trim(out, "{} \n")))
	if len(f) >= 3 {
		l1, _ := strconv.ParseFloat(f[0], 64)
		l5, _ := strconv.ParseFloat(f[1], 64)
		l15, _ := strconv.ParseFloat(f[2], 64)
		m.Load1, m.Load5, m.Load15 = proto.F(l1), proto.F(l5), proto.F(l15)
	}
}

func round1(v float64) float64 { return float64(int64(v*10+0.5)) / 10 }
