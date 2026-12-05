package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"
)

// KeepTestReports is how many tested-cli reports are kept per node.
const KeepTestReports = 20

// TestReport is one stored tested-cli run. Raw is only filled by
// GetTestReport / GetLatestTestReport.
type TestReport struct {
	ID         string          `json:"id"`
	NodeID     string          `json:"-"`
	SHA256     string          `json:"sha256,omitempty"`
	Mode       string          `json:"mode"`
	Score      float64         `json:"score"`
	Grade      string          `json:"grade"`
	Verdict    string          `json:"verdict"`
	Version    string          `json:"version,omitempty"`
	FinishedAt int64           `json:"finished_at"` // unix seconds
	ReceivedAt int64           `json:"received_at"` // unix seconds
	Raw        json.RawMessage `json:"-"`
}

// TestSummary is the short "is this node tested" info shown in node lists.
type TestSummary struct {
	ID         string  `json:"id"`
	Mode       string  `json:"mode"`
	Score      float64 `json:"score"`
	Grade      string  `json:"grade"`
	Verdict    string  `json:"verdict"`
	FinishedAt int64   `json:"finished_at"`
	ReceivedAt int64   `json:"received_at"`
	Count      int     `json:"count"`
}

const trCols = `id,node_id,sha256,COALESCE(mode,''),COALESCE(score,0),COALESCE(grade,''),COALESCE(verdict,''),COALESCE(version,''),COALESCE(finished_at,0),COALESCE(received_at,0)`

// newest first: by run time, then by arrival
const trOrder = ` ORDER BY finished_at DESC, received_at DESC, rowid DESC`

func scanTR(sc interface{ Scan(...any) error }, raw bool) (*TestReport, error) {
	var t TestReport
	dst := []any{&t.ID, &t.NodeID, &t.SHA256, &t.Mode, &t.Score, &t.Grade, &t.Verdict, &t.Version, &t.FinishedAt, &t.ReceivedAt}
	var r string
	if raw {
		dst = append(dst, &r)
	}
	if err := sc.Scan(dst...); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	if raw {
		t.Raw = json.RawMessage(r)
	}
	return &t, nil
}

func newReportID() string {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return "tr_" + hex.EncodeToString(b)
}

// SaveTestReport stores t (NodeID, SHA256, Raw and the metadata must be set).
// If the node already has a report with the same sha256, nothing is written
// and the existing record is returned with duplicate=true. Only the newest
// KeepTestReports reports per node are kept.
func (s *Store) SaveTestReport(ctx context.Context, t *TestReport) (saved *TestReport, duplicate bool, err error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, false, err
	}
	defer tx.Rollback()
	old, err := scanTR(tx.QueryRowContext(ctx, `SELECT `+trCols+` FROM test_reports WHERE node_id=? AND sha256=?`, t.NodeID, t.SHA256), false)
	if err == nil {
		return old, true, nil
	}
	if !errors.Is(err, ErrNotFound) {
		return nil, false, err
	}
	c := *t
	c.Raw = nil
	if c.ID == "" {
		c.ID = newReportID()
	}
	if c.ReceivedAt == 0 {
		c.ReceivedAt = time.Now().Unix()
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO test_reports(id,node_id,sha256,mode,score,grade,verdict,version,finished_at,received_at,raw_json)
		VALUES(?,?,?,?,?,?,?,?,?,?,?)`, c.ID, c.NodeID, c.SHA256, c.Mode, c.Score, c.Grade, c.Verdict, c.Version, c.FinishedAt, c.ReceivedAt, string(t.Raw)); err != nil {
		return nil, false, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM test_reports WHERE node_id=? AND id NOT IN
		(SELECT id FROM test_reports WHERE node_id=?`+trOrder+` LIMIT ?)`, c.NodeID, c.NodeID, KeepTestReports); err != nil {
		return nil, false, err
	}
	return &c, false, tx.Commit()
}

// ListTestReports returns metadata (no raw JSON) of a node's reports, newest first.
func (s *Store) ListTestReports(ctx context.Context, nodeID string) ([]*TestReport, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+trCols+` FROM test_reports WHERE node_id=?`+trOrder, nodeID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*TestReport{}
	for rows.Next() {
		t, err := scanTR(rows, false)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// GetTestReport returns one report with its raw JSON.
func (s *Store) GetTestReport(ctx context.Context, nodeID, reportID string) (*TestReport, error) {
	return scanTR(s.db.QueryRowContext(ctx, `SELECT `+trCols+`,raw_json FROM test_reports WHERE node_id=? AND id=?`, nodeID, reportID), true)
}

// GetLatestTestReport returns the newest report of a node with its raw JSON.
func (s *Store) GetLatestTestReport(ctx context.Context, nodeID string) (*TestReport, error) {
	return scanTR(s.db.QueryRowContext(ctx, `SELECT `+trCols+`,raw_json FROM test_reports WHERE node_id=?`+trOrder+` LIMIT 1`, nodeID), true)
}

// TestSummaries returns the newest report summary of every tested node.
func (s *Store) TestSummaries(ctx context.Context) (map[string]*TestSummary, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+trCols+` FROM test_reports`+trOrder)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]*TestSummary{}
	for rows.Next() {
		t, err := scanTR(rows, false)
		if err != nil {
			return nil, err
		}
		if sm := out[t.NodeID]; sm != nil {
			sm.Count++
			continue
		}
		out[t.NodeID] = &TestSummary{ID: t.ID, Mode: t.Mode, Score: t.Score, Grade: t.Grade, Verdict: t.Verdict,
			FinishedAt: t.FinishedAt, ReceivedAt: t.ReceivedAt, Count: 1}
	}
	return out, rows.Err()
}

// DeleteTestReport removes one report of a node.
func (s *Store) DeleteTestReport(ctx context.Context, nodeID, reportID string) error {
	r, err := s.db.ExecContext(ctx, `DELETE FROM test_reports WHERE node_id=? AND id=?`, nodeID, reportID)
	return affected(r, err)
}
