// Package store keeps nodes, metric history and hostwatch events in SQLite
// (pure-Go driver modernc.org/sqlite, so the hub builds with CGO_ENABLED=0).
package store

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/PalMeany/netkitty-lg/internal/proto"

	_ "modernc.org/sqlite"
)

// Node is a tested server.
type Node struct {
	ID        string       `json:"id"`
	Name      string       `json:"name"`     // e.g. "Aeza"
	Provider  string       `json:"provider"` // hoster name
	Location  string       `json:"location"` // "Франкфурт, DE"
	Tariff    string       `json:"tariff,omitempty"`
	Note      string       `json:"note,omitempty"`
	Sort      int          `json:"sort"`
	IPv4      string       `json:"ipv4,omitempty"` // manual override; else agent-reported
	IPv6      string       `json:"ipv6,omitempty"`
	Specs     *proto.Specs `json:"specs,omitempty"`
	LastSeen  int64        `json:"last_seen,omitempty"` // unix seconds, any source
	HWSeen    int64        `json:"hw_seen,omitempty"`   // last contact from hostwatch
	CreatedAt int64        `json:"created_at"`
	tokenHash string
}

// Event is a stored hostwatch event.
type Event struct {
	ID       string          `json:"id"`
	NodeID   string          `json:"node_id"`
	TS       int64           `json:"ts"` // unix ms
	Severity string          `json:"severity"`
	Type     string          `json:"type"`
	Title    string          `json:"title"`
	Details  json.RawMessage `json:"details,omitempty"`
	Raw      json.RawMessage `json:"raw,omitempty"`
	Host     string          `json:"host,omitempty"`
	Received int64           `json:"received"` // unix ms
}

var ErrNotFound = errors.New("not found")

// Store wraps the DB handle.
type Store struct{ db *sql.DB }

const schema = `
PRAGMA journal_mode=WAL;
PRAGMA busy_timeout=5000;
CREATE TABLE IF NOT EXISTS nodes(
  id TEXT PRIMARY KEY,
  name TEXT NOT NULL,
  provider TEXT NOT NULL DEFAULT '',
  location TEXT NOT NULL DEFAULT '',
  tariff TEXT NOT NULL DEFAULT '',
  note TEXT NOT NULL DEFAULT '',
  sort INTEGER NOT NULL DEFAULT 0,
  ipv4 TEXT NOT NULL DEFAULT '',
  ipv6 TEXT NOT NULL DEFAULT '',
  specs TEXT NOT NULL DEFAULT '',
  last_seen INTEGER NOT NULL DEFAULT 0,
  hw_seen INTEGER NOT NULL DEFAULT 0,
  token_hash TEXT NOT NULL UNIQUE,
  created_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS metrics(
  node_id TEXT NOT NULL,
  ts REAL NOT NULL,
  source TEXT NOT NULL,
  data TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS metrics_node_ts ON metrics(node_id, ts);
CREATE TABLE IF NOT EXISTS events(
  node_id TEXT NOT NULL,
  id TEXT NOT NULL,
  ts INTEGER NOT NULL,
  severity TEXT NOT NULL,
  type TEXT NOT NULL,
  title TEXT NOT NULL,
  details TEXT NOT NULL DEFAULT '',
  raw TEXT NOT NULL DEFAULT '',
  host TEXT NOT NULL DEFAULT '',
  received INTEGER NOT NULL,
  PRIMARY KEY(node_id, id)
);
CREATE INDEX IF NOT EXISTS events_node_ts ON events(node_id, ts);
CREATE TABLE IF NOT EXISTS test_reports(
  id TEXT PRIMARY KEY,
  node_id TEXT NOT NULL,
  sha256 TEXT NOT NULL,
  mode TEXT,
  score REAL,
  grade TEXT,
  verdict TEXT,
  version TEXT,
  finished_at INTEGER,
  received_at INTEGER,
  raw_json TEXT NOT NULL,
  UNIQUE(node_id, sha256)
);
CREATE INDEX IF NOT EXISTS test_reports_node ON test_reports(node_id, finished_at);
`

// Open opens (and migrates) the database at path.
func Open(path string) (*Store, error) {
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1) // SQLite: one writer; keeps things simple and race-free
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("schema: %w", err)
	}
	return &Store{db: db}, nil
}

func (s *Store) Close() error { return s.db.Close() }

// NewToken returns a fresh random node token and its hash.
func NewToken() (token, hash string) {
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	token = "nk_" + hex.EncodeToString(b)
	return token, HashToken(token)
}

// HashToken is how tokens are stored: we never keep them in plain text.
func HashToken(t string) string {
	h := sha256.Sum256([]byte(t))
	return hex.EncodeToString(h[:])
}

const nodeCols = `id,name,provider,location,tariff,note,sort,ipv4,ipv6,specs,last_seen,hw_seen,token_hash,created_at`

func scanNode(sc interface{ Scan(...any) error }) (*Node, error) {
	var n Node
	var specs string
	if err := sc.Scan(&n.ID, &n.Name, &n.Provider, &n.Location, &n.Tariff, &n.Note, &n.Sort,
		&n.IPv4, &n.IPv6, &specs, &n.LastSeen, &n.HWSeen, &n.tokenHash, &n.CreatedAt); err != nil {
		return nil, err
	}
	if specs != "" {
		var sp proto.Specs
		if json.Unmarshal([]byte(specs), &sp) == nil {
			n.Specs = &sp
		}
	}
	return &n, nil
}

// Nodes lists all nodes ordered for display.
func (s *Store) Nodes(ctx context.Context) ([]*Node, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+nodeCols+` FROM nodes ORDER BY sort, created_at`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Node
	for rows.Next() {
		n, err := scanNode(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// Node returns one node.
func (s *Store) Node(ctx context.Context, id string) (*Node, error) {
	n, err := scanNode(s.db.QueryRowContext(ctx, `SELECT `+nodeCols+` FROM nodes WHERE id=?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return n, err
}

// NodeByToken authenticates a node token.
func (s *Store) NodeByToken(ctx context.Context, token string) (*Node, error) {
	if token == "" {
		return nil, ErrNotFound
	}
	n, err := scanNode(s.db.QueryRowContext(ctx, `SELECT `+nodeCols+` FROM nodes WHERE token_hash=?`, HashToken(token)))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return n, err
}

// CreateNode inserts n and returns its plain-text token (shown once).
func (s *Store) CreateNode(ctx context.Context, n *Node) (string, error) {
	tok, h := NewToken()
	n.CreatedAt = time.Now().Unix()
	_, err := s.db.ExecContext(ctx, `INSERT INTO nodes(id,name,provider,location,tariff,note,sort,ipv4,ipv6,token_hash,created_at)
		VALUES(?,?,?,?,?,?,?,?,?,?,?)`, n.ID, n.Name, n.Provider, n.Location, n.Tariff, n.Note, n.Sort, n.IPv4, n.IPv6, h, n.CreatedAt)
	if err != nil && strings.Contains(err.Error(), "UNIQUE") {
		return "", fmt.Errorf("узел %q уже существует", n.ID)
	}
	return tok, err
}

// UpdateNode saves editable fields.
func (s *Store) UpdateNode(ctx context.Context, n *Node) error {
	r, err := s.db.ExecContext(ctx, `UPDATE nodes SET name=?,provider=?,location=?,tariff=?,note=?,sort=?,ipv4=?,ipv6=? WHERE id=?`,
		n.Name, n.Provider, n.Location, n.Tariff, n.Note, n.Sort, n.IPv4, n.IPv6, n.ID)
	return affected(r, err)
}

// RotateToken issues a new token; the old one stops working immediately.
func (s *Store) RotateToken(ctx context.Context, id string) (string, error) {
	tok, h := NewToken()
	r, err := s.db.ExecContext(ctx, `UPDATE nodes SET token_hash=? WHERE id=?`, h, id)
	return tok, affected(r, err)
}

// DeleteNode removes a node with its history.
func (s *Store) DeleteNode(ctx context.Context, id string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	r, err := tx.ExecContext(ctx, `DELETE FROM nodes WHERE id=?`, id)
	if err := affected(r, err); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM metrics WHERE node_id=?`, id); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM events WHERE node_id=?`, id); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM test_reports WHERE node_id=?`, id); err != nil {
		return err
	}
	return tx.Commit()
}

func affected(r sql.Result, err error) error {
	if err != nil {
		return err
	}
	if n, _ := r.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// SetSpecs stores the hardware passport reported by the agent.
func (s *Store) SetSpecs(ctx context.Context, id string, sp *proto.Specs) error {
	b, _ := json.Marshal(sp)
	_, err := s.db.ExecContext(ctx, `UPDATE nodes SET specs=?, last_seen=? WHERE id=?`, string(b), time.Now().Unix(), id)
	return err
}

// Touch marks the node as seen now.
func (s *Store) Touch(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE nodes SET last_seen=? WHERE id=?`, time.Now().Unix(), id)
	return err
}

// TouchHostwatch marks the node as seen now by hostwatch.
func (s *Store) TouchHostwatch(ctx context.Context, id string) error {
	now := time.Now().Unix()
	_, err := s.db.ExecContext(ctx, `UPDATE nodes SET last_seen=?, hw_seen=? WHERE id=?`, now, now, id)
	return err
}

// AddMetrics appends one sample.
func (s *Store) AddMetrics(ctx context.Context, id string, m *proto.Metrics) error {
	b, _ := json.Marshal(m)
	_, err := s.db.ExecContext(ctx, `INSERT INTO metrics(node_id,ts,source,data) VALUES(?,?,?,?)`, id, m.TS, m.Source, string(b))
	return err
}

// Metrics returns samples newer than since (unix seconds), oldest first.
// If both the agent and hostwatch report, only the agent's (denser) series is
// returned so the charts don't zig-zag between two samplers.
func (s *Store) Metrics(ctx context.Context, id string, since float64) ([]*proto.Metrics, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT source,data FROM metrics WHERE node_id=? AND ts>? ORDER BY ts`, id, since)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	bySrc := map[string][]*proto.Metrics{}
	for rows.Next() {
		var src, data string
		if err := rows.Scan(&src, &data); err != nil {
			return nil, err
		}
		var m proto.Metrics
		if json.Unmarshal([]byte(data), &m) == nil {
			bySrc[src] = append(bySrc[src], &m)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if a := bySrc["agent"]; len(a) > 0 {
		return a, nil
	}
	var best []*proto.Metrics
	for _, v := range bySrc {
		if len(v) > len(best) {
			best = v
		}
	}
	return best, nil
}

// AddEvent stores e; returns false if (node, id) was already stored.
func (s *Store) AddEvent(ctx context.Context, e *Event) (bool, error) {
	r, err := s.db.ExecContext(ctx, `INSERT OR IGNORE INTO events(node_id,id,ts,severity,type,title,details,raw,host,received)
		VALUES(?,?,?,?,?,?,?,?,?,?)`, e.NodeID, e.ID, e.TS, e.Severity, e.Type, e.Title, string(e.Details), string(e.Raw), e.Host, e.Received)
	if err != nil {
		return false, err
	}
	n, _ := r.RowsAffected()
	return n == 1, nil
}

// Events returns the newest events for a node (optionally filtered by severity).
func (s *Store) Events(ctx context.Context, id, severity string, limit int) ([]*Event, error) {
	q := `SELECT node_id,id,ts,severity,type,title,details,raw,host,received FROM events WHERE node_id=?`
	args := []any{id}
	if severity != "" {
		q += ` AND severity=?`
		args = append(args, severity)
	}
	q += ` ORDER BY ts DESC LIMIT ?`
	args = append(args, limit)
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*Event{}
	for rows.Next() {
		var e Event
		var det, raw string
		if err := rows.Scan(&e.NodeID, &e.ID, &e.TS, &e.Severity, &e.Type, &e.Title, &det, &raw, &e.Host, &e.Received); err != nil {
			return nil, err
		}
		if det != "" {
			e.Details = json.RawMessage(det)
		}
		if raw != "" {
			e.Raw = json.RawMessage(raw)
		}
		out = append(out, &e)
	}
	return out, rows.Err()
}

// EventCounts returns per-severity counts for events newer than sinceMs.
func (s *Store) EventCounts(ctx context.Context, id string, sinceMs int64) (map[string]int, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT severity, COUNT(*) FROM events WHERE node_id=? AND ts>? GROUP BY severity`, id, sinceMs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var sev string
		var n int
		if err := rows.Scan(&sev, &n); err != nil {
			return nil, err
		}
		out[sev] = n
	}
	return out, rows.Err()
}

// Prune drops metric samples older than keep. Events are kept forever: they
// are the evidence.
func (s *Store) Prune(ctx context.Context, keep time.Duration) (int64, error) {
	r, err := s.db.ExecContext(ctx, `DELETE FROM metrics WHERE ts<?`, float64(time.Now().Add(-keep).Unix()))
	if err != nil {
		return 0, err
	}
	return r.RowsAffected()
}
