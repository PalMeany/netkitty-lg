package hub

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/PalMeany/netkitty-lg/internal/proto"
	"github.com/PalMeany/netkitty-lg/internal/target"
)

// sse is a tiny Server-Sent Events writer.
type sse struct {
	w http.ResponseWriter
	f http.Flusher
}

func (s *sse) send(event string, v any) {
	b, _ := json.Marshal(v)
	fmt.Fprintf(s.w, "event: %s\ndata: %s\n\n", event, b)
	s.f.Flush()
}

func (s *sse) line(l string) { s.send("line", map[string]string{"line": l}) }

func (s *sse) done(exit int, errMsg string) {
	s.send("done", map[string]any{"exit": exit, "error": errMsg})
}

func newTaskID() string {
	b := make([]byte, 8)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// handleLG streams a Looking Glass command as SSE:
//
//	GET /api/lg?node=ID&tool=ping|mtr|traceroute|bgp&target=1.1.1.1&family=0|4|6
//
// Errors are delivered as an SSE "done" event with an error (EventSource can't
// read HTTP error bodies), so the browser always gets a readable reason.
func (s *Server) handleLG(w http.ResponseWriter, r *http.Request) {
	f, ok := w.(http.Flusher)
	if !ok {
		writeErr(w, 500, "streaming unsupported")
		return
	}
	q := r.URL.Query()
	tool := q.Get("tool")
	nodeID := q.Get("node")
	family, _ := strconv.Atoi(q.Get("family"))
	if family != 0 && family != 4 && family != 6 {
		family = 0
	}

	h := w.Header()
	h.Set("Content-Type", "text/event-stream; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Accel-Buffering", "no") // nginx: don't buffer the stream
	w.WriteHeader(200)
	out := &sse{w: w, f: f}

	switch tool {
	case proto.ToolPing, proto.ToolMTR, proto.ToolTraceroute, proto.ToolBGP:
	default:
		out.done(-1, "неизвестный инструмент")
		return
	}
	t, err := target.Parse(q.Get("target"), tool == proto.ToolBGP)
	if err != nil {
		out.done(-1, err.Error())
		return
	}
	ip := s.clientIP(r)
	if ok, retry := s.lgRL.Allow(ip); !ok {
		out.done(-1, fmt.Sprintf("слишком много запросов, подождите %d с", int(retry.Seconds())+1))
		return
	}
	// Resolve and check on the hub too: private targets never reach an agent.
	ctx, cancel := context.WithTimeout(r.Context(), s.cfg.CmdTimeout+15*time.Second)
	defer cancel()
	var addr string
	if t.Kind != target.KindASN {
		a, err := target.Resolve(ctx, nil, t, family)
		if err != nil {
			out.done(-1, err.Error())
			return
		}
		addr = a.String()
	}
	s.log.Info("lg", "client", ip, "node", nodeID, "tool", tool, "target", t.Raw)

	if tool == proto.ToolBGP {
		s.runBGP(ctx, out, t, addr)
		return
	}

	a := s.agent(nodeID)
	if a == nil {
		out.done(-1, "агент на этом сервере сейчас не в сети")
		return
	}
	select {
	case a.slots <- struct{}{}:
		defer func() { <-a.slots }()
	default:
		out.done(-1, "на этом сервере уже выполняются команды, попробуйте через несколько секунд")
		return
	}
	task := newTaskID()
	ch := a.addTask(task)
	defer a.dropTask(task)
	if !a.enqueue(proto.Envelope{Type: proto.TypeRun, Task: task, Tool: tool, Target: t.Raw, Family: family}) {
		out.done(-1, "агент не отвечает")
		return
	}
	out.send("start", map[string]any{"task": task, "node": nodeID, "tool": tool, "target": t.Raw, "addr": addr})
	keep := time.NewTicker(15 * time.Second)
	defer keep.Stop()
	for {
		select {
		case <-ctx.Done():
			a.enqueue(proto.Envelope{Type: proto.TypeCancel, Task: task})
			if r.Context().Err() == nil {
				out.done(-1, "превышен лимит времени")
			}
			return
		case <-keep.C:
			fmt.Fprint(w, ": keepalive\n\n")
			f.Flush()
		case m := <-ch:
			if m.Type == proto.TypeOutput {
				out.line(clean(m.Line, 400))
				continue
			}
			out.done(m.Exit, clean(m.Error, 300))
			return
		}
	}
}

// ---- BGP / ASN via RIPEstat (runs on the hub, nothing needed on VPSes) ----

func (s *Server) ripestat(ctx context.Context, endpoint string, params url.Values, v any) error {
	params.Set("sourceapp", "netkitty-lg")
	u := strings.TrimRight(s.cfg.RIPEstatURL, "/") + "/data/" + endpoint + "/data.json?" + params.Encode()
	req, err := http.NewRequestWithContext(ctx, "GET", u, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "netkitty-lg/"+s.cfg.Version)
	resp, err := s.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return fmt.Errorf("RIPEstat %s: HTTP %d", endpoint, resp.StatusCode)
	}
	var env struct {
		Data json.RawMessage `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&env); err != nil {
		return err
	}
	return json.Unmarshal(env.Data, v)
}

func (s *Server) runBGP(ctx context.Context, out *sse, t target.Target, addr string) {
	out.send("start", map[string]any{"tool": "bgp", "target": t.Raw, "addr": addr})
	if t.Kind == target.KindASN {
		s.bgpASN(ctx, out, t.Raw)
		return
	}
	if t.Kind == target.KindDomain {
		out.line(fmt.Sprintf("# %s → %s", t.Raw, addr))
	}
	var po struct {
		Resource  string `json:"resource"`
		Announced bool   `json:"announced"`
		ASNs      []struct {
			ASN    int    `json:"asn"`
			Holder string `json:"holder"`
		} `json:"asns"`
		Block struct {
			Resource string `json:"resource"`
			Desc     string `json:"desc"`
		} `json:"block"`
	}
	out.line("$ bgp " + addr)
	if err := s.ripestat(ctx, "prefix-overview", url.Values{"resource": {addr}}, &po); err != nil {
		out.done(-1, "не удалось получить данные RIPEstat: "+err.Error())
		return
	}
	out.line(fmt.Sprintf("%-12s %s", "IP", addr))
	out.line(fmt.Sprintf("%-12s %s", "Префикс", po.Resource))
	out.line(fmt.Sprintf("%-12s %v", "Анонсирован", yesno(po.Announced)))
	for _, a := range po.ASNs {
		out.line(fmt.Sprintf("%-12s AS%d  %s", "Origin AS", a.ASN, a.Holder))
	}
	if po.Block.Resource != "" {
		out.line(fmt.Sprintf("%-12s %s  (%s)", "Блок", po.Block.Resource, po.Block.Desc))
	}
	if po.Announced && len(po.ASNs) > 0 && po.Resource != "" {
		var rv struct {
			Status string `json:"status"`
		}
		err := s.ripestat(ctx, "rpki-validation", url.Values{"resource": {"AS" + strconv.Itoa(po.ASNs[0].ASN)}, "prefix": {po.Resource}}, &rv)
		if err == nil && rv.Status != "" {
			out.line(fmt.Sprintf("%-12s %s", "RPKI", rv.Status))
		}
	}
	// whois-ish details from the RIR database
	var wh struct {
		Records [][]struct {
			Key   string `json:"key"`
			Value string `json:"value"`
		} `json:"records"`
	}
	if err := s.ripestat(ctx, "whois", url.Values{"resource": {addr}}, &wh); err == nil && len(wh.Records) > 0 {
		out.line("")
		out.line("# whois")
		want := map[string]bool{"inetnum": true, "inet6num": true, "NetRange": true, "CIDR": true, "netname": true, "NetName": true,
			"descr": true, "country": true, "Country": true, "org": true, "OrgName": true, "Organization": true, "status": true, "abuse-mailbox": true, "OrgAbuseEmail": true}
		n := 0
		for _, rec := range wh.Records {
			for _, kv := range rec {
				if want[kv.Key] && n < 16 {
					out.line(fmt.Sprintf("%-14s %s", kv.Key+":", clean(kv.Value, 200)))
					n++
				}
			}
			if n >= 16 {
				break
			}
		}
	}
	out.done(0, "")
}

func (s *Server) bgpASN(ctx context.Context, out *sse, asn string) {
	var ov struct {
		Holder    string `json:"holder"`
		Announced bool   `json:"announced"`
		Block     struct {
			Resource string `json:"resource"`
			Desc     string `json:"desc"`
		} `json:"block"`
	}
	out.line("$ bgp " + asn)
	if err := s.ripestat(ctx, "as-overview", url.Values{"resource": {asn}}, &ov); err != nil {
		out.done(-1, "не удалось получить данные RIPEstat: "+err.Error())
		return
	}
	out.line(fmt.Sprintf("%-12s %s", "ASN", asn))
	out.line(fmt.Sprintf("%-12s %s", "Владелец", ov.Holder))
	out.line(fmt.Sprintf("%-12s %s", "Анонсирует", yesno(ov.Announced)))
	if ov.Block.Resource != "" {
		out.line(fmt.Sprintf("%-12s %s (%s)", "Блок", ov.Block.Resource, ov.Block.Desc))
	}
	var ap struct {
		Prefixes []struct {
			Prefix string `json:"prefix"`
		} `json:"prefixes"`
	}
	if err := s.ripestat(ctx, "announced-prefixes", url.Values{"resource": {asn}}, &ap); err == nil {
		v4, v6 := 0, 0
		for _, p := range ap.Prefixes {
			if strings.Contains(p.Prefix, ":") {
				v6++
			} else {
				v4++
			}
		}
		out.line(fmt.Sprintf("%-12s IPv4: %d, IPv6: %d", "Префиксы", v4, v6))
		for i, p := range ap.Prefixes {
			if i == 20 {
				out.line(fmt.Sprintf("  … и ещё %d", len(ap.Prefixes)-20))
				break
			}
			out.line("  " + p.Prefix)
		}
	}
	var nb struct {
		Neighbours []struct {
			ASN   int    `json:"asn"`
			Type  string `json:"type"`
			Power int    `json:"power"`
		} `json:"neighbours"`
	}
	if err := s.ripestat(ctx, "asn-neighbours", url.Values{"resource": {asn}}, &nb); err == nil && len(nb.Neighbours) > 0 {
		var ups []string
		for _, n := range nb.Neighbours {
			if n.Type == "left" && len(ups) < 10 {
				ups = append(ups, "AS"+strconv.Itoa(n.ASN))
			}
		}
		if len(ups) > 0 {
			out.line(fmt.Sprintf("%-12s %s", "Апстримы", strings.Join(ups, ", ")))
		}
	}
	out.done(0, "")
}

func yesno(b bool) string {
	if b {
		return "да"
	}
	return "нет"
}
