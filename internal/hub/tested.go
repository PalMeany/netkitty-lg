package hub

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"

	"github.com/PalMeany/netkitty-lg/internal/store"
	"github.com/PalMeany/netkitty-lg/internal/tested"
)

// ---- tested-cli reports ----

var reReportID = regexp.MustCompile(`^tr_[0-9a-f]{16}$`)

// handleTestedIngest: POST /api/node/tested, Bearer <node token>.
// Body: the raw `tested --json` report. Idempotent per sha256 of the body.
func (s *Server) handleTestedIngest(w http.ResponseWriter, r *http.Request) {
	n, ok := s.authNode(w, r)
	if !ok {
		return
	}
	if ok, _ := s.apRL.Allow("t:" + n.ID); !ok {
		writeErr(w, http.StatusTooManyRequests, "slow down")
		return
	}
	s.saveTested(w, r, n.ID, "agent")
}

// handleAdminTested: POST /api/admin/nodes/{id}/tested — manual upload.
func (s *Server) handleAdminTested(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, err := s.st.Node(r.Context(), id); err != nil {
		writeErr(w, 404, "no such node")
		return
	}
	s.saveTested(w, r, id, "admin")
}

func (s *Server) saveTested(w http.ResponseWriter, r *http.Request, nodeID, via string) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, tested.MaxBytes))
	if err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			writeErr(w, http.StatusRequestEntityTooLarge, "report larger than 4 MB")
			return
		}
		writeErr(w, 400, "read error")
		return
	}
	meta, err := tested.Parse(body)
	if err != nil {
		writeErr(w, 400, "not a tested-cli report: "+err.Error())
		return
	}
	var compact bytes.Buffer
	if err := json.Compact(&compact, body); err != nil {
		writeErr(w, 400, "invalid JSON")
		return
	}
	saved, dup, err := s.st.SaveTestReport(r.Context(), &store.TestReport{
		NodeID: nodeID, SHA256: tested.Sum(body), Mode: meta.Mode, Score: meta.Score, Grade: meta.Grade,
		Verdict: meta.Verdict, Version: meta.Version, FinishedAt: meta.Finished.Unix(), Raw: compact.Bytes(),
	})
	if err != nil {
		s.log.Error("store tested report", "err", err)
		writeErr(w, 500, "db error") // 5xx → the agent retries
		return
	}
	if !dup {
		s.log.Info("tested report", "node", nodeID, "via", via, "id", saved.ID, "mode", meta.Mode, "grade", meta.Grade, "bytes", compact.Len())
	}
	writeJSON(w, 200, map[string]any{"id": saved.ID, "duplicate": dup, "score": saved.Score, "grade": saved.Grade, "mode": saved.Mode})
}

// handleTestedGet: GET /api/nodes/{id}/tested[?id=<report id>]
// → {node, id, latest: <raw report of the selected run or null>, reports: [...]}.
func (s *Server) handleTestedGet(w http.ResponseWriter, r *http.Request) {
	node := r.PathValue("id")
	list, err := s.st.ListTestReports(r.Context(), node)
	if err != nil {
		writeErr(w, 500, "db error")
		return
	}
	var sel *store.TestReport
	if rid := r.URL.Query().Get("id"); rid != "" {
		if !reReportID.MatchString(rid) {
			writeErr(w, 400, "bad report id")
			return
		}
		sel, err = s.st.GetTestReport(r.Context(), node, rid)
		if errors.Is(err, store.ErrNotFound) {
			writeErr(w, 404, "no such report")
			return
		}
	} else if len(list) > 0 {
		sel, err = s.st.GetLatestTestReport(r.Context(), node)
	}
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		writeErr(w, 500, "db error")
		return
	}
	out := map[string]any{"node": node, "id": "", "latest": nil, "reports": list}
	if sel != nil {
		out["id"], out["latest"] = sel.ID, sel.Raw
	}
	writeJSON(w, 200, out)
}

// handleTestedRaw: GET /api/nodes/{id}/tested/{rid}/raw — download as a file.
func (s *Server) handleTestedRaw(w http.ResponseWriter, r *http.Request) {
	node, rid := r.PathValue("id"), r.PathValue("rid")
	if !reReportID.MatchString(rid) {
		http.NotFound(w, r)
		return
	}
	t, err := s.st.GetTestReport(r.Context(), node, rid)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	var pretty bytes.Buffer
	if json.Indent(&pretty, t.Raw, "", "  ") != nil {
		pretty.Reset()
		pretty.Write(t.Raw)
	}
	pretty.WriteByte('\n')
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="tested-`+node+`-`+rid[3:]+`.json"`)
	w.Header().Set("Cache-Control", "public, max-age=3600")
	w.Write(pretty.Bytes())
}

// handleAdminTestedDelete: DELETE /api/admin/nodes/{id}/tested/{rid}.
func (s *Server) handleAdminTestedDelete(w http.ResponseWriter, r *http.Request) {
	node, rid := r.PathValue("id"), r.PathValue("rid")
	if !reReportID.MatchString(rid) {
		writeErr(w, 400, "bad report id")
		return
	}
	if err := s.st.DeleteTestReport(r.Context(), node, rid); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeErr(w, 404, "no such report")
			return
		}
		writeErr(w, 500, "db error")
		return
	}
	s.log.Info("tested report deleted", "node", node, "id", rid)
	writeJSON(w, 200, map[string]any{"deleted": rid})
}
