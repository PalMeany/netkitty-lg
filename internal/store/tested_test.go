package store

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"testing"
)

func TestTestReports(t *testing.T) {
	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	for _, id := range []string{"a", "b"} {
		if _, err := st.CreateNode(ctx, &Node{ID: id, Name: id}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := st.GetLatestTestReport(ctx, "a"); err != ErrNotFound {
		t.Fatalf("empty latest: %v", err)
	}
	mk := func(node string, i int) *TestReport {
		return &TestReport{NodeID: node, SHA256: fmt.Sprintf("sha%d", i), Mode: "quick", Score: 4, Grade: "B", Verdict: "Good",
			FinishedAt: int64(1000 + i), Raw: json.RawMessage(fmt.Sprintf(`{"n":%d}`, i))}
	}
	first, dup, err := st.SaveTestReport(ctx, mk("a", 0))
	if err != nil || dup || first.ID == "" {
		t.Fatalf("save: %v %v %+v", err, dup, first)
	}
	again, dup, err := st.SaveTestReport(ctx, mk("a", 0))
	if err != nil || !dup || again.ID != first.ID {
		t.Fatalf("dedup: %v %v %+v", err, dup, again)
	}
	// same sha on another node is not a duplicate
	if _, dup, _ := st.SaveTestReport(ctx, mk("b", 0)); dup {
		t.Fatal("cross-node dedup")
	}
	for i := 1; i <= KeepTestReports+5; i++ {
		if _, _, err := st.SaveTestReport(ctx, mk("a", i)); err != nil {
			t.Fatal(err)
		}
	}
	list, err := st.ListTestReports(ctx, "a")
	if err != nil || len(list) != KeepTestReports {
		t.Fatalf("retention: %d %v", len(list), err)
	}
	if list[0].FinishedAt != 1000+KeepTestReports+5 || list[0].Raw != nil {
		t.Fatalf("order/raw: %+v", list[0])
	}
	lat, err := st.GetLatestTestReport(ctx, "a")
	if err != nil || string(lat.Raw) != fmt.Sprintf(`{"n":%d}`, KeepTestReports+5) {
		t.Fatalf("latest: %v %s", err, lat.Raw)
	}
	one, err := st.GetTestReport(ctx, "a", list[3].ID)
	if err != nil || one.ID != list[3].ID || len(one.Raw) == 0 {
		t.Fatalf("get: %v", err)
	}
	if _, err := st.GetTestReport(ctx, "b", list[3].ID); err != ErrNotFound {
		t.Fatal("report leaked across nodes")
	}
	sum, err := st.TestSummaries(ctx)
	if err != nil || sum["a"].Count != KeepTestReports || sum["a"].ID != lat.ID || sum["b"].Count != 1 {
		t.Fatalf("summaries: %v %+v", err, sum)
	}
	if err := st.DeleteNode(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	if l, _ := st.ListTestReports(ctx, "a"); len(l) != 0 {
		t.Fatal("reports survived node deletion")
	}
}
