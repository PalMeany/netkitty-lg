// Package proto describes the JSON messages exchanged between lg-agent and
// lg-hub over the agent's outbound WebSocket, plus the shared metric/spec
// shapes that the hub also accepts from hostwatch over plain HTTPS.
package proto

// Message types on the agent WebSocket.
const (
	// agent → hub
	TypeHello   = "hello"   // first message: static specs + agent version
	TypeMetrics = "metrics" // periodic live metrics
	TypeOutput  = "out"     // one line of command output
	TypeDone    = "done"    // command finished
	// hub → agent
	TypeRun    = "run"    // start a Looking Glass command
	TypeCancel = "cancel" // abort a running command (browser went away)
)

// Tools that the agent is allowed to run. Anything else is rejected.
const (
	ToolPing       = "ping"
	ToolMTR        = "mtr"
	ToolTraceroute = "traceroute"
	ToolBGP        = "bgp" // executed on the hub via RIPEstat, never on the agent
)

// Envelope is the single wire format; unused fields are omitted.
type Envelope struct {
	Type    string   `json:"type"`
	Task    string   `json:"task,omitempty"`
	Tool    string   `json:"tool,omitempty"`
	Target  string   `json:"target,omitempty"`
	Family  int      `json:"family,omitempty"` // 0 = auto, 4, 6
	Line    string   `json:"line,omitempty"`
	Exit    int      `json:"exit,omitempty"`
	Error   string   `json:"error,omitempty"`
	Version string   `json:"version,omitempty"`
	Specs   *Specs   `json:"specs,omitempty"`
	Metrics *Metrics `json:"metrics,omitempty"`
}

// Specs is the static "hardware passport" of a node.
type Specs struct {
	CPUModel  string   `json:"cpu_model,omitempty"`
	CPUCores  int      `json:"cpu_cores,omitempty"`
	Virt      string   `json:"virt,omitempty"`
	MemTotal  uint64   `json:"mem_total,omitempty"`
	DiskTotal uint64   `json:"disk_total,omitempty"`
	OS        string   `json:"os,omitempty"`
	Kernel    string   `json:"kernel,omitempty"`
	Arch      string   `json:"arch,omitempty"`
	Hostname  string   `json:"hostname,omitempty"`
	IPv4      string   `json:"ipv4,omitempty"` // public address, shown openly on the site
	IPv6      string   `json:"ipv6,omitempty"`
	HasMTR    bool     `json:"has_mtr"`
	HasTrace  bool     `json:"has_traceroute"`
	PublicURL string   `json:"public_url,omitempty"` // direct test page / download base URL on the VPS
	TestFiles []string `json:"test_files,omitempty"` // available download sizes, e.g. ["10M","100M","1G"]
}

// Metrics is a flat snapshot. Pointers are used so that "absent" differs
// from zero: hostwatch, for example, may send only a subset.
// Percentages are 0..100, sizes in bytes, rates in bytes/s.
type Metrics struct {
	TS        float64  `json:"ts"` // unix seconds
	Source    string   `json:"source,omitempty"`
	CPUPct    *float64 `json:"cpu_pct,omitempty"`
	CPUUser   *float64 `json:"cpu_user,omitempty"`
	CPUSys    *float64 `json:"cpu_sys,omitempty"`
	CPUIOWait *float64 `json:"cpu_iowait,omitempty"`
	CPUSteal  *float64 `json:"cpu_steal,omitempty"`
	MemTotal  *uint64  `json:"mem_total,omitempty"`
	MemUsed   *uint64  `json:"mem_used,omitempty"`
	MemCached *uint64  `json:"mem_cached,omitempty"`
	SwapTotal *uint64  `json:"swap_total,omitempty"`
	SwapUsed  *uint64  `json:"swap_used,omitempty"`
	Load1     *float64 `json:"load1,omitempty"`
	Load5     *float64 `json:"load5,omitempty"`
	Load15    *float64 `json:"load15,omitempty"`
	DiskTotal *uint64  `json:"disk_total,omitempty"`
	DiskUsed  *uint64  `json:"disk_used,omitempty"`
	NetRXBps  *float64 `json:"net_rx_bps,omitempty"`
	NetTXBps  *float64 `json:"net_tx_bps,omitempty"`
	Uptime    *float64 `json:"uptime,omitempty"`
}

// Event is a hostwatch report. The hub deduplicates by (node, ID), so
// hostwatch may safely resend events from its on-disk spool.
type Event struct {
	ID       string         `json:"id"`
	TS       string         `json:"ts"` // RFC3339 (UTC); unix seconds are also accepted by the hub
	Severity string         `json:"severity"`
	Type     string         `json:"type"`
	Title    string         `json:"title"`
	Details  map[string]any `json:"details,omitempty"`
	Raw      map[string]any `json:"raw,omitempty"`
	Host     string         `json:"host,omitempty"`
	Version  string         `json:"version,omitempty"`
}

// F and U are tiny helpers for building Metrics literals.
func F(v float64) *float64 { return &v }
func U(v uint64) *uint64   { return &v }
