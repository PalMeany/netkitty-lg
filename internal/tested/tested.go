// Package tested validates JSON reports produced by tested-cli
// (github.com/PalMeany/tested-cli, `tested --json FILE`, schema_version 1) and
// extracts the few fields the hub indexes. The rest of the report is kept
// verbatim and rendered by the web UI.
package tested

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"time"
)

// MaxBytes is the largest report the hub accepts (the agent trims heavy
// sample arrays of long runs to fit).
const MaxBytes = 4 << 20

// Meta is what the hub stores next to the raw report.
type Meta struct {
	SchemaVersion int       `json:"schema_version"`
	Tool          string    `json:"tool"`
	Version       string    `json:"version"`
	Mode          string    `json:"mode"`  // profile: quick | full | long
	Grade         string    `json:"grade"` // overall grade A+ … F, "?" if unknown
	Verdict       string    `json:"verdict"`
	Score         float64   `json:"score"` // mean of area grades on tested's scale A+=6 … F=1, 0 if none
	Started       time.Time `json:"started_at"`
	Finished      time.Time `json:"finished_at"`
}

type badge struct {
	Area  string `json:"area"`
	Grade string `json:"grade"`
}

type report struct {
	SchemaVersion *int      `json:"schema_version"`
	Tool          string    `json:"tool"`
	Version       string    `json:"version"`
	Profile       string    `json:"profile"`
	Started       time.Time `json:"started_at"`
	Finished      time.Time `json:"finished_at"`
	Verdict       *[]badge  `json:"verdict"`
	Overall       *struct {
		Grade   string `json:"grade"`
		Verdict string `json:"verdict"`
	} `json:"overall"`
	System json.RawMessage `json:"system"`
}

var gradeVal = map[string]int{"A+": 6, "A": 5, "B": 4, "C": 3, "D": 2, "F": 1}
var valGrade = map[int]string{6: "A+", 5: "A", 4: "B", 3: "C", 2: "D", 1: "F"}

// Parse checks that b is a tested-cli report and returns its metadata.
func Parse(b []byte) (*Meta, error) {
	b = bytes.TrimSpace(b)
	if len(b) == 0 || b[0] != '{' {
		return nil, errors.New("not a JSON object")
	}
	if len(b) > MaxBytes {
		return nil, fmt.Errorf("report too large (%d > %d bytes)", len(b), MaxBytes)
	}
	var r report
	if err := json.Unmarshal(b, &r); err != nil {
		return nil, fmt.Errorf("invalid JSON: %v", err)
	}
	if r.Tool != "tested" {
		return nil, fmt.Errorf(`tool: want "tested", got %q`, r.Tool)
	}
	if r.SchemaVersion == nil || *r.SchemaVersion < 1 {
		return nil, errors.New("schema_version missing")
	}
	// a newer schema_version is accepted: the UI renders the fields it knows
	switch r.Profile {
	case "quick", "full", "long":
	default:
		return nil, fmt.Errorf("profile: want quick|full|long, got %q", r.Profile)
	}
	if r.Finished.IsZero() {
		return nil, errors.New("finished_at missing")
	}
	if r.Verdict == nil {
		return nil, errors.New("verdict missing")
	}
	m := &Meta{
		SchemaVersion: *r.SchemaVersion, Tool: r.Tool, Version: clip(r.Version, 32), Mode: r.Profile,
		Started: r.Started, Finished: r.Finished,
	}
	sum, n := 0, 0
	for _, bd := range *r.Verdict {
		if v, ok := gradeVal[bd.Grade]; ok {
			sum += v
			n++
		}
	}
	if n > 0 {
		m.Score = math.Round(float64(sum)/float64(n)*100) / 100
	}
	if r.Overall != nil {
		m.Grade, m.Verdict = r.Overall.Grade, clip(r.Overall.Verdict, 200)
	}
	if _, ok := gradeVal[m.Grade]; !ok {
		m.Grade = "?"
		if n > 0 {
			m.Grade = valGrade[int(math.Round(m.Score))]
		}
	}
	return m, nil
}

// Sum is the hex sha256 used for deduplication on both agent and hub.
func Sum(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

// Slim drops the bulky per-sample arrays (long.cpu_samples, long.ping_samples,
// cpu.sustained.samples, per-run samples) so a multi-day --long report fits
// under MaxBytes. Summaries, intervals and events stay.
func Slim(b []byte) ([]byte, error) {
	var r map[string]json.RawMessage
	if err := json.Unmarshal(b, &r); err != nil {
		return nil, err
	}
	drop := func(key string, fields ...string) {
		raw, ok := r[key]
		if !ok {
			return
		}
		var sec map[string]json.RawMessage
		if json.Unmarshal(raw, &sec) != nil {
			return
		}
		for _, f := range fields {
			delete(sec, f)
		}
		if out, err := json.Marshal(sec); err == nil {
			r[key] = out
		}
	}
	drop("long", "cpu_samples", "ping_samples")
	if raw, ok := r["cpu"]; ok {
		var cpu map[string]json.RawMessage
		if json.Unmarshal(raw, &cpu) == nil {
			for _, k := range []string{"single", "multi"} {
				var runs []map[string]json.RawMessage
				if json.Unmarshal(cpu[k], &runs) == nil {
					for _, x := range runs {
						delete(x, "samples")
					}
					cpu[k], _ = json.Marshal(runs)
				}
			}
			var sus map[string]json.RawMessage
			if json.Unmarshal(cpu["sustained"], &sus) == nil {
				delete(sus, "samples")
				cpu["sustained"], _ = json.Marshal(sus)
			}
			r["cpu"], _ = json.Marshal(cpu)
		}
	}
	if raw, ok := r["long"]; ok { // last resort: thin out intervals
		var l map[string]json.RawMessage
		if json.Unmarshal(raw, &l) == nil {
			var iv []json.RawMessage
			if json.Unmarshal(l["intervals"], &iv) == nil && len(iv) > 500 {
				step := (len(iv) + 499) / 500
				thin := make([]json.RawMessage, 0, 500)
				for i := 0; i < len(iv); i += step {
					thin = append(thin, iv[i])
				}
				l["intervals"], _ = json.Marshal(thin)
				r["long"], _ = json.Marshal(l)
			}
		}
	}
	return json.Marshal(r)
}

func clip(s string, n int) string {
	r := []rune(s)
	if len(r) > n {
		return string(r[:n])
	}
	return s
}
