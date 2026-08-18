package forgeusage

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"
)

func TestVictoriaMetricsForgeAPIUsage(t *testing.T) {
	var gotQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotQuery = r.URL.Query().Get("query")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": "success",
			"data": map[string]any{
				"resultType": "vector",
				"result": []map[string]any{
					{"metric": map[string]string{"op": "tracker.CreatePR"}, "value": []any{1.0, "42"}},
					{"metric": map[string]string{"op": "tracker.Merge"}, "value": []any{1.0, "7.9"}},
					{"metric": map[string]string{"op": ""}, "value": []any{1.0, "5"}},             // empty key dropped
					{"metric": map[string]string{"op": "tracker.Noop"}, "value": []any{1.0, "0"}}, // zero dropped
				},
			},
		})
	}))
	defer srv.Close()

	rows, err := OpenVictoriaMetrics(srv.URL).ForgeAPIUsage(context.Background(), time.Hour, GroupByOp, 10)
	if err != nil {
		t.Fatalf("ForgeAPIUsage: %v", err)
	}

	// query shape
	wantQ := `topk(10, sum by (op) (increase(agentloop_forge_api_requests_total{op!=""}[3600s])))`
	if got, _ := url.QueryUnescape(url.QueryEscape(gotQuery)); got != wantQ {
		t.Errorf("query = %q, want %q", gotQuery, wantQ)
	}

	// empty-key and zero rows dropped; sorted desc; float truncated to int64
	want := []Row{{Key: "tracker.CreatePR", Calls: 42}, {Key: "tracker.Merge", Calls: 7}}
	if len(rows) != len(want) {
		t.Fatalf("rows = %v, want %v", rows, want)
	}
	for i := range want {
		if rows[i] != want[i] {
			t.Errorf("row[%d] = %+v, want %+v", i, rows[i], want[i])
		}
	}
}

func TestVictoriaMetricsUnknownGroupBy(t *testing.T) {
	_, err := OpenVictoriaMetrics("http://x").ForgeAPIUsage(context.Background(), time.Hour, GroupBy("bogus"), 10)
	if err == nil {
		t.Fatal("expected error for unknown group-by")
	}
}
