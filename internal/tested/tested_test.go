package tested

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
)

func TestParseFixtures(t *testing.T) {
	for _, tc := range []struct{ file, mode, grade string }{
		{"testdata/quick.json", "quick", "C"},
		{"testdata/long.json", "long", "C"},
	} {
		b, err := os.ReadFile(tc.file)
		if err != nil {
			t.Fatal(err)
		}
		m, err := Parse(b)
		if err != nil {
			t.Fatalf("%s: %v", tc.file, err)
		}
		if m.Mode != tc.mode || m.Grade != tc.grade || m.Score <= 0 || m.Finished.IsZero() || m.Verdict == "" {
			t.Fatalf("%s: bad meta %+v", tc.file, m)
		}
	}
}

func TestParseRejects(t *testing.T) {
	for name, body := range map[string]string{
		"array":     `[1,2]`,
		"garbage":   `{"tool":`,
		"wrongtool": `{"tool":"other","schema_version":1,"profile":"quick","finished_at":"2026-01-01T00:00:00Z","verdict":[]}`,
		"noschema":  `{"tool":"tested","profile":"quick","finished_at":"2026-01-01T00:00:00Z","verdict":[]}`,
		"profile":   `{"tool":"tested","schema_version":1,"profile":"x","finished_at":"2026-01-01T00:00:00Z","verdict":[]}`,
		"nofinish":  `{"tool":"tested","schema_version":1,"profile":"quick","verdict":[]}`,
		"noverdict": `{"tool":"tested","schema_version":1,"profile":"quick","finished_at":"2026-01-01T00:00:00Z"}`,
	} {
		if _, err := Parse([]byte(body)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	m, err := Parse([]byte(`{"tool":"tested","schema_version":1,"profile":"full","finished_at":"2026-01-01T00:00:00Z","verdict":[{"area":"CPU","grade":"A"},{"area":"IP","grade":"B"}]}`))
	if err != nil || m.Grade != "A" || m.Score != 4.5 {
		t.Fatalf("minimal: %+v %v", m, err)
	}
}

func TestSlim(t *testing.T) {
	b, _ := os.ReadFile("testdata/long.json")
	s, err := Slim(b)
	if err != nil {
		t.Fatal(err)
	}
	if len(s) >= len(b)/2 || strings.Contains(string(s), "ping_samples") || strings.Contains(string(s), `"cpu_samples"`) {
		t.Fatalf("not slimmed: %d → %d", len(b), len(s))
	}
	if _, err := Parse(s); err != nil {
		t.Fatal(err)
	}
	var r map[string]json.RawMessage
	json.Unmarshal(s, &r)
	if !strings.Contains(string(r["long"]), "intervals") || !strings.Contains(string(r["cpu"]), "sustained") {
		t.Fatal("summaries lost")
	}
}
