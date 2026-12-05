package hub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/netip"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/PalMeany/netkitty-lg/internal/proto"
	"github.com/PalMeany/netkitty-lg/internal/store"
)

// ---- public read API ----

type publicNode struct {
	ID             string             `json:"id"`
	Name           string             `json:"name"`
	Provider       string             `json:"provider"`
	Location       string             `json:"location"`
	Tariff         string             `json:"tariff,omitempty"`
	Note           string             `json:"note,omitempty"`
	Online         bool               `json:"online"`
	AgentConnected bool               `json:"agent_connected"`
	AgentVersion   string             `json:"agent_version,omitempty"`
	Hostwatch      bool               `json:"hostwatch"` // hostwatch reported within the last 15 min
	HWSeen         int64              `json:"hw_seen,omitempty"`
	LastSeen       int64              `json:"last_seen,omitempty"`
	IPv4           string             `json:"ipv4,omitempty"`
	IPv6           string             `json:"ipv6,omitempty"`
	PublicURL      string             `json:"public_url,omitempty"`
	TestFiles      []string           `json:"test_files,omitempty"`
	Specs          *proto.Specs       `json:"specs,omitempty"`
	Metrics        *proto.Metrics     `json:"metrics,omitempty"`
	Events         map[string]int     `json:"events"` // last 30 days, by severity
	Tools          map[string]bool    `json:"tools"`
	Tested         *store.TestSummary `json:"tested,omitempty"` // newest tested-cli report, if any
}

const eventWindow = 30 * 24 * time.Hour

func (s *Server) publicView(ctx context.Context, n *store.Node) publicNode {
	now := time.Now()
	p := publicNode{
		ID: n.ID, Name: n.Name, Provider: n.Provider, Location: n.Location, Tariff: n.Tariff, Note: n.Note,
		LastSeen: n.LastSeen, HWSeen: n.HWSeen, Specs: n.Specs, IPv4: n.IPv4, IPv6: n.IPv6,
		Hostwatch: n.HWSeen > 0 && now.Unix()-n.HWSeen < 15*60,
	}
	if p.Specs != nil {
		if p.IPv4 == "" {
			p.IPv4 = p.Specs.IPv4
		}
		if p.IPv6 == "" {
			p.IPv6 = p.Specs.IPv6
		}
		p.PublicURL = p.Specs.PublicURL
		p.TestFiles = p.Specs.TestFiles
	}
	if a := s.agent(n.ID); a != nil {
		p.AgentConnected, p.AgentVersion = true, a.version
	}
	s.mu.RLock()
	if src := s.latest[n.ID]; src != nil {
		if m := src["agent"]; m != nil && now.Unix()-int64(m.TS) < 60 {
			p.Metrics = m
		} else if m := src["hostwatch"]; m != nil {
			p.Metrics = m
		}
	}
	s.mu.RUnlock()
	p.Online = p.AgentConnected || (p.Metrics != nil && now.Unix()-int64(p.Metrics.TS) < 90)
	p.Events, _ = s.st.EventCounts(ctx, n.ID, now.Add(-eventWindow).UnixMilli())
	if p.Events == nil {
		p.Events = map[string]int{}
	}
	p.Tools = map[string]bool{
		proto.ToolPing:       p.AgentConnected,
		proto.ToolMTR:        p.AgentConnected,
		proto.ToolTraceroute: p.AgentConnected,
		proto.ToolBGP:        true,
	}
	return p
}

// publicViews renders nodes for the API with their tested-cli summaries.
func (s *Server) publicViews(ctx context.Context, nodes []*store.Node) []publicNode {
	sums, err := s.st.TestSummaries(ctx)
	if err != nil {
		s.log.Error("test summaries", "err", err)
	}
	out := make([]publicNode, 0, len(nodes))
	for _, n := range nodes {
		p := s.publicView(ctx, n)
		p.Tested = sums[n.ID]
		out = append(out, p)
	}
	return out
}

func (s *Server) handleNodes(w http.ResponseWriter, r *http.Request) {
	nodes, err := s.st.Nodes(r.Context())
	if err != nil {
		writeErr(w, 500, "db error")
		return
	}
	writeJSON(w, 200, map[string]any{"nodes": s.publicViews(r.Context(), nodes), "now": time.Now().Unix()})
}

func (s *Server) handleNode(w http.ResponseWriter, r *http.Request) {
	n, err := s.st.Node(r.Context(), r.PathValue("id"))
	if err != nil {
		writeErr(w, 404, "no such node")
		return
	}
	writeJSON(w, 200, map[string]any{"node": s.publicViews(r.Context(), []*store.Node{n})[0], "now": time.Now().Unix()})
}

func (s *Server) handleMetricsHistory(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	mins, _ := strconv.Atoi(r.URL.Query().Get("minutes"))
	if mins <= 0 || mins > 24*60 {
		mins = 30
	}
	since := float64(time.Now().Add(-time.Duration(mins) * time.Minute).Unix())
	ms, err := s.st.Metrics(r.Context(), id, since)
	if err != nil {
		writeErr(w, 500, "db error")
		return
	}
	if ms == nil {
		ms = []*proto.Metrics{}
	}
	writeJSON(w, 200, map[string]any{"node": id, "metrics": downsample(ms, 600)})
}

// downsample keeps at most n points (evenly spaced) so a long window stays light.
func downsample(ms []*proto.Metrics, n int) []*proto.Metrics {
	if len(ms) <= n {
		return ms
	}
	out := make([]*proto.Metrics, 0, n)
	step := float64(len(ms)) / float64(n)
	for i := 0; i < n; i++ {
		out = append(out, ms[int(float64(i)*step)])
	}
	return out
}

func (s *Server) handleEventsList(w http.ResponseWriter, r *http.Request) {
	sev := r.URL.Query().Get("severity")
	if sev != "" && !validSeverity(sev) {
		writeErr(w, 400, "bad severity")
		return
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit <= 0 || limit > 500 {
		limit = 200
	}
	evs, err := s.st.Events(r.Context(), r.PathValue("id"), sev, limit)
	if err != nil {
		writeErr(w, 500, "db error")
		return
	}
	writeJSON(w, 200, map[string]any{"node": r.PathValue("id"), "events": evs})
}

// ---- ingest from hostwatch / agent ----

func (s *Server) ingestMetrics(ctx context.Context, nodeID string, m *proto.Metrics, source string) {
	m.Source = source
	now := float64(time.Now().UnixMilli()) / 1000
	if m.TS <= 0 || math.Abs(m.TS-now) > 300 { // don't trust a skewed clock for the X axis
		m.TS = now
	}
	s.mu.Lock()
	if s.latest[nodeID] == nil {
		s.latest[nodeID] = map[string]*proto.Metrics{}
	}
	s.latest[nodeID][source] = m
	s.mu.Unlock()
	if err := s.st.AddMetrics(ctx, nodeID, m); err != nil {
		s.log.Error("store metrics", "err", err)
	}
}

func (s *Server) handleMetricsIngest(w http.ResponseWriter, r *http.Request) {
	n, ok := s.authNode(w, r)
	if !ok {
		return
	}
	if ok, _ := s.apRL.Allow("m:" + n.ID); !ok {
		writeErr(w, http.StatusTooManyRequests, "slow down")
		return
	}
	var m proto.Metrics
	if err := decodeBody(w, r, &m, 64<<10); err != nil {
		writeErr(w, 400, "invalid JSON")
		return
	}
	s.ingestMetrics(r.Context(), n.ID, &m, "hostwatch")
	_ = s.st.TouchHostwatch(r.Context(), n.ID)
	writeJSON(w, 200, map[string]any{"ok": true})
}

// incomingEvent accepts ts as RFC3339 string or unix seconds.
type incomingEvent struct {
	ID       string          `json:"id"`
	TS       json.RawMessage `json:"ts"`
	Severity string          `json:"severity"`
	Type     string          `json:"type"`
	Title    string          `json:"title"`
	Details  json.RawMessage `json:"details"`
	Raw      json.RawMessage `json:"raw"`
	Host     string          `json:"host"`
}

var reID = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,64}$`)
var reType = regexp.MustCompile(`^[a-z0-9_]{1,48}$`)

func validSeverity(s string) bool { return s == "info" || s == "warn" || s == "critical" }

func parseTS(raw json.RawMessage) (time.Time, error) {
	var str string
	if json.Unmarshal(raw, &str) == nil {
		return time.Parse(time.RFC3339Nano, str)
	}
	var f float64
	if json.Unmarshal(raw, &f) == nil && f > 0 {
		return time.UnixMilli(int64(f * 1000)), nil
	}
	return time.Time{}, errors.New("bad ts")
}

// smallJSON keeps an object field only if it is a JSON object/array under max bytes.
func smallJSON(raw json.RawMessage, max int) (json.RawMessage, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}
	if len(raw) > max {
		return nil, fmt.Errorf("field too large (%d > %d bytes)", len(raw), max)
	}
	if c := raw[0]; c != '{' && c != '[' {
		return nil, errors.New("must be an object")
	}
	return raw, nil
}

func (e *incomingEvent) toStore(nodeID string) (*store.Event, error) {
	if !reID.MatchString(e.ID) {
		return nil, errors.New("id: 1..64 of [A-Za-z0-9._:-]")
	}
	if !validSeverity(e.Severity) {
		return nil, errors.New("severity: info|warn|critical")
	}
	if !reType.MatchString(e.Type) {
		return nil, errors.New("type: [a-z0-9_]{1,48}")
	}
	ts, err := parseTS(e.TS)
	if err != nil {
		return nil, errors.New("ts: RFC3339 or unix seconds")
	}
	now := time.Now()
	if ts.After(now.Add(10 * time.Minute)) { // a future timestamp would pin itself to the top
		ts = now
	}
	det, err := smallJSON(e.Details, 16<<10)
	if err != nil {
		return nil, fmt.Errorf("details: %v", err)
	}
	raw, err := smallJSON(e.Raw, 16<<10)
	if err != nil {
		return nil, fmt.Errorf("raw: %v", err)
	}
	title := clean(strings.TrimSpace(e.Title), 200)
	if title == "" {
		title = e.Type
	}
	return &store.Event{
		ID: e.ID, NodeID: nodeID, TS: ts.UnixMilli(), Severity: e.Severity, Type: e.Type,
		Title: title, Details: det, Raw: raw, Host: clean(e.Host, 128), Received: now.UnixMilli(),
	}, nil
}

// handleEventsIngest: POST /api/nodes/{id}/events
// Body: {"events":[…]} or a single event object. Idempotent per event id.
func (s *Server) handleEventsIngest(w http.ResponseWriter, r *http.Request) {
	n, ok := s.authNode(w, r)
	if !ok {
		return
	}
	if ok, _ := s.apRL.Allow("e:" + n.ID); !ok {
		writeErr(w, http.StatusTooManyRequests, "slow down")
		return
	}
	var body json.RawMessage
	if err := decodeBody(w, r, &body, 2<<20); err != nil {
		writeErr(w, 400, "invalid JSON")
		return
	}
	var batch struct {
		Events []incomingEvent `json:"events"`
	}
	var single incomingEvent
	isBatch := json.Unmarshal(body, &batch) == nil && batch.Events != nil
	if !isBatch {
		if json.Unmarshal(body, &single) != nil || single.ID == "" {
			writeErr(w, 400, `expected {"events":[...]} or an event object`)
			return
		}
		batch.Events = []incomingEvent{single}
	}
	if len(batch.Events) > 100 {
		writeErr(w, 413, "max 100 events per request")
		return
	}
	type rejected struct {
		ID    string `json:"id"`
		Error string `json:"error"`
	}
	var accepted, dups int
	rej := []rejected{}
	for i := range batch.Events {
		e, err := batch.Events[i].toStore(n.ID)
		if err != nil {
			rej = append(rej, rejected{ID: clean(batch.Events[i].ID, 64), Error: err.Error()})
			continue
		}
		added, err := s.st.AddEvent(r.Context(), e)
		if err != nil {
			s.log.Error("store event", "err", err)
			writeErr(w, 500, "db error") // 5xx → hostwatch keeps it in its spool and retries
			return
		}
		if added {
			accepted++
			s.log.Info("event", "node", n.ID, "severity", e.Severity, "type", e.Type, "title", e.Title)
		} else {
			dups++
		}
	}
	_ = s.st.TouchHostwatch(r.Context(), n.ID)
	code := 200
	if accepted+dups == 0 && len(rej) > 0 {
		code = 400
	}
	writeJSON(w, code, map[string]any{"accepted": accepted, "duplicates": dups, "rejected": rej})
}

// ---- admin ----

var reNodeID = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)

type nodeInput struct {
	ID       *string `json:"id"`
	Name     *string `json:"name"`
	Provider *string `json:"provider"`
	Location *string `json:"location"`
	Tariff   *string `json:"tariff"`
	Note     *string `json:"note"`
	Sort     *int    `json:"sort"`
	IPv4     *string `json:"ipv4"`
	IPv6     *string `json:"ipv6"`
}

func (in *nodeInput) apply(n *store.Node) error {
	set := func(dst *string, src *string, max int) {
		if src != nil {
			*dst = clean(strings.TrimSpace(*src), max)
		}
	}
	set(&n.Name, in.Name, 64)
	set(&n.Provider, in.Provider, 64)
	set(&n.Location, in.Location, 64)
	set(&n.Tariff, in.Tariff, 128)
	set(&n.Note, in.Note, 500)
	set(&n.IPv4, in.IPv4, 64)
	set(&n.IPv6, in.IPv6, 64)
	if in.Sort != nil {
		n.Sort = *in.Sort
	}
	if n.IPv4 != "" {
		if a, err := netip.ParseAddr(n.IPv4); err != nil || !a.Is4() {
			return errors.New("ipv4: invalid address")
		}
	}
	if n.IPv6 != "" {
		if a, err := netip.ParseAddr(n.IPv6); err != nil || !a.Is6() {
			return errors.New("ipv6: invalid address")
		}
	}
	if n.Name == "" {
		return errors.New("name is required")
	}
	return nil
}

type installInfo struct {
	Agent      string `json:"agent"`
	Hostwatch  string `json:"hostwatch"`
	Tested     string `json:"tested"`      // quick tested-cli run, picked up by lg-agent
	TestedFull string `json:"tested_full"` // --full
	TestedLong string `json:"tested_long"` // --long, 2 h
	Uninstall  string `json:"uninstall"`   // remove lg-agent
}

// testedPath is where lg-agent watches for tested-cli reports by default.
const testedPath = "/var/lib/lg-agent/tested.json"

func (s *Server) install(id, token string) installInfo {
	hub := s.cfg.PublicURL
	return installInfo{
		Agent: fmt.Sprintf("curl -fsSL %s/install-agent.sh | sudo sh -s -- --hub %s --token %s", hub, hub, token),
		Hostwatch: fmt.Sprintf("curl -fsSL %s | sudo sh -s -- --non-interactive --hub %s --node-id %s --node-token %s",
			s.cfg.HostwatchInstallURL, hub, id, token),
		Tested:     "curl -sL tested.netkitty.dev | sudo sh -s -- --json " + testedPath,
		TestedFull: "curl -sL full.tested.netkitty.dev | sudo sh -s -- --json " + testedPath,
		TestedLong: "curl -sL long.tested.netkitty.dev | sudo sh -s -- --duration 2h --json " + testedPath,
		Uninstall:  fmt.Sprintf("curl -fsSL %s/install-agent.sh | sudo sh -s -- --uninstall", hub),
	}
}

// adminNode is the public view plus the fields only the edit form needs.
type adminNode struct {
	publicNode
	Sort       int    `json:"sort"`
	CreatedAt  int64  `json:"created_at"`
	ManualIPv4 string `json:"manual_ipv4,omitempty"` // admin override; ipv4/ipv6 above may come from the agent
	ManualIPv6 string `json:"manual_ipv6,omitempty"`
}

func (s *Server) handleAdminList(w http.ResponseWriter, r *http.Request) {
	nodes, err := s.st.Nodes(r.Context())
	if err != nil {
		writeErr(w, 500, "db error")
		return
	}
	pub := s.publicViews(r.Context(), nodes)
	out := make([]adminNode, len(nodes))
	for i, n := range nodes {
		out[i] = adminNode{publicNode: pub[i], Sort: n.Sort, CreatedAt: n.CreatedAt, ManualIPv4: n.IPv4, ManualIPv6: n.IPv6}
	}
	writeJSON(w, 200, map[string]any{"nodes": out, "now": time.Now().Unix()})
}

func (s *Server) handleAdminCreate(w http.ResponseWriter, r *http.Request) {
	var in nodeInput
	if err := decodeBody(w, r, &in, 64<<10); err != nil {
		writeErr(w, 400, "invalid JSON")
		return
	}
	if in.ID == nil || !reNodeID.MatchString(*in.ID) {
		writeErr(w, 400, "id: [a-z0-9-], 1..32, e.g. aeza-fra")
		return
	}
	n := &store.Node{ID: *in.ID}
	if err := in.apply(n); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	tok, err := s.st.CreateNode(r.Context(), n)
	if err != nil {
		writeErr(w, 409, err.Error())
		return
	}
	s.log.Info("node created", "node", n.ID)
	writeJSON(w, 201, map[string]any{"node": n, "token": tok, "install": s.install(n.ID, tok)})
}

func (s *Server) handleAdminUpdate(w http.ResponseWriter, r *http.Request) {
	n, err := s.st.Node(r.Context(), r.PathValue("id"))
	if err != nil {
		writeErr(w, 404, "no such node")
		return
	}
	var in nodeInput
	if err := decodeBody(w, r, &in, 64<<10); err != nil {
		writeErr(w, 400, "invalid JSON")
		return
	}
	if in.ID != nil && *in.ID != n.ID {
		writeErr(w, 400, "id cannot be changed")
		return
	}
	if err := in.apply(n); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	if err := s.st.UpdateNode(r.Context(), n); err != nil {
		writeErr(w, 500, "db error")
		return
	}
	writeJSON(w, 200, map[string]any{"node": n})
}

func (s *Server) handleAdminDelete(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := s.st.DeleteNode(r.Context(), id); err != nil {
		writeErr(w, 404, "no such node")
		return
	}
	if a := s.agent(id); a != nil {
		a.cancel()
	}
	s.mu.Lock()
	delete(s.latest, id)
	s.mu.Unlock()
	s.log.Info("node deleted", "node", id)
	writeJSON(w, 200, map[string]any{"deleted": id})
}

func (s *Server) handleAdminToken(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	tok, err := s.st.RotateToken(r.Context(), id)
	if err != nil {
		writeErr(w, 404, "no such node")
		return
	}
	if a := s.agent(id); a != nil {
		a.cancel() // the old token is dead: drop its session
	}
	s.log.Info("token rotated", "node", id)
	writeJSON(w, 200, map[string]any{"node": id, "token": tok, "install": s.install(id, tok)})
}

// handleAdminInstall shows the one-liners with a placeholder: tokens are
// stored hashed, so the real one is only returned at creation/rotation.
func (s *Server) handleAdminInstall(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, err := s.st.Node(r.Context(), id); err != nil {
		writeErr(w, 404, "no such node")
		return
	}
	writeJSON(w, 200, map[string]any{"node": id, "install": s.install(id, "<TOKEN>"),
		"note": "токен хранится только в виде хеша; новый — POST /api/admin/nodes/{id}/token"})
}
