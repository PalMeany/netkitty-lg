package hub

import (
	"context"
	"errors"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"github.com/PalMeany/netkitty-lg/internal/proto"
	"github.com/PalMeany/netkitty-lg/internal/target"
)

// agentConn is one connected lg-agent.
type agentConn struct {
	nodeID      string
	version     string
	connectedAt time.Time
	send        chan proto.Envelope
	slots       chan struct{} // concurrent LG tasks on this node
	cancel      context.CancelFunc

	mu    sync.Mutex
	tasks map[string]chan proto.Envelope
}

func (a *agentConn) addTask(id string) chan proto.Envelope {
	ch := make(chan proto.Envelope, 512)
	a.mu.Lock()
	a.tasks[id] = ch
	a.mu.Unlock()
	return ch
}

func (a *agentConn) dropTask(id string) {
	a.mu.Lock()
	delete(a.tasks, id)
	a.mu.Unlock()
}

func (a *agentConn) route(m proto.Envelope) {
	a.mu.Lock()
	ch := a.tasks[m.Task]
	a.mu.Unlock()
	if ch == nil {
		return
	}
	select {
	case ch <- m:
	default: // browser too slow; output is capped anyway
	}
}

// enqueue sends to the agent without blocking forever.
func (a *agentConn) enqueue(m proto.Envelope) bool {
	select {
	case a.send <- m:
		return true
	case <-time.After(3 * time.Second):
		return false
	}
}

func (s *Server) agent(id string) *agentConn {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.agents[id]
}

// handleAgentWS: GET /api/agent/ws with "Authorization: Bearer <node token>".
func (s *Server) handleAgentWS(w http.ResponseWriter, r *http.Request) {
	node, ok := s.authNode(w, r)
	if !ok {
		return
	}
	c, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer c.CloseNow()
	c.SetReadLimit(1 << 20)

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	a := &agentConn{
		nodeID:      node.ID,
		connectedAt: time.Now(),
		send:        make(chan proto.Envelope, 64),
		slots:       make(chan struct{}, s.cfg.MaxTasksPerNode),
		cancel:      cancel,
		tasks:       map[string]chan proto.Envelope{},
	}
	s.mu.Lock()
	if old := s.agents[node.ID]; old != nil {
		old.cancel() // a reconnect replaces the stale session
	}
	s.agents[node.ID] = a
	s.mu.Unlock()
	s.log.Info("agent connected", "node", node.ID, "remote", s.clientIP(r))
	defer func() {
		s.mu.Lock()
		if s.agents[node.ID] == a {
			delete(s.agents, node.ID)
		}
		s.mu.Unlock()
		s.log.Info("agent disconnected", "node", node.ID)
	}()

	// writer + keepalive
	go func() {
		ping := time.NewTicker(20 * time.Second)
		defer ping.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case m := <-a.send:
				wctx, wc := context.WithTimeout(ctx, 10*time.Second)
				err := wsjson.Write(wctx, c, m)
				wc()
				if err != nil {
					cancel()
					return
				}
			case <-ping.C:
				pctx, pc := context.WithTimeout(ctx, 10*time.Second)
				err := c.Ping(pctx)
				pc()
				if err != nil {
					cancel()
					return
				}
			}
		}
	}()

	for {
		var m proto.Envelope
		if err := wsjson.Read(ctx, c, &m); err != nil {
			if !errors.Is(err, context.Canceled) && websocket.CloseStatus(err) == -1 {
				s.log.Debug("agent read", "node", node.ID, "err", err)
			}
			return
		}
		switch m.Type {
		case proto.TypeHello:
			a.version = clean(m.Version, 32)
			if m.Specs != nil {
				sanitizeSpecs(m.Specs)
				if err := s.st.SetSpecs(ctx, node.ID, m.Specs); err != nil {
					s.log.Error("set specs", "err", err)
				}
			}
		case proto.TypeMetrics:
			if m.Metrics != nil {
				s.ingestMetrics(ctx, node.ID, m.Metrics, "agent")
			}
		case proto.TypeOutput, proto.TypeDone:
			a.route(m)
		}
	}
}

var reTestFile = regexp.MustCompile(`^[1-9][0-9]{0,3}[MG]$`)

func sanitizeSpecs(sp *proto.Specs) {
	for _, p := range []*string{&sp.CPUModel, &sp.Virt, &sp.OS, &sp.Kernel, &sp.Arch, &sp.Hostname, &sp.IPv4, &sp.IPv6} {
		*p = clean(*p, 128)
	}
	// Only public addresses are shown on the site.
	for _, p := range []*string{&sp.IPv4, &sp.IPv6} {
		if a, err := netip.ParseAddr(*p); err != nil || !target.IsPublic(a) {
			*p = ""
		} else {
			*p = a.Unmap().String()
		}
	}
	// Validate optional direct test/download URL (http or https only).
	sp.PublicURL = strings.TrimRight(clean(strings.TrimSpace(sp.PublicURL), 256), "/")
	if sp.PublicURL != "" {
		u, err := url.Parse(sp.PublicURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil {
			sp.PublicURL = ""
		} else {
			sp.PublicURL = u.Scheme + "://" + u.Host
		}
	}
	if len(sp.TestFiles) > 0 {
		out := make([]string, 0, min(len(sp.TestFiles), 8))
		seen := map[string]bool{}
		for _, f := range sp.TestFiles {
			f = strings.ToUpper(strings.TrimSpace(f))
			if reTestFile.MatchString(f) && !seen[f] {
				seen[f] = true
				out = append(out, f)
				if len(out) == 8 {
					break
				}
			}
		}
		sp.TestFiles = out
	}
}
