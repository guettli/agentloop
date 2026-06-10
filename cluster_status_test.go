package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/guettli/agentloop/internal/k8s"
	"github.com/guettli/agentloop/internal/webui"
)

// TestWriteSummaryTableShape exercises the CLI's human renderer: an operator
// should see the leader identity, the global-lock line, a header row, one
// row per loop, and a TOTAL row with the same column widths.
func TestWriteSummaryTableShape(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	leader := k8s.LeaderRef{Namespace: "agentloop", Pod: "agentloop-leader", Source: "lease"}
	summary := webui.SummaryAPI{
		Now:    now,
		Leader: webui.LeaderInfo{Identity: "agentloop-leader", Namespace: "agentloop"},
		Totals: webui.SummaryView{Total: 5, Running: 1, AwaitingCI: 1, Done: 3},
		Loops: []webui.LoopSummary{
			{
				Name:    "demo",
				Summary: webui.SummaryView{Total: 5, Running: 1, AwaitingCI: 1, Done: 3, LatestRunStart: now.Add(-time.Minute)},
				Badge:   webui.LoopBadge{Kind: "active", Count: 1},
				Cooldown: webui.CooldownView{
					Held:  true,
					Until: now.Add(30 * time.Minute),
				},
			},
		},
	}

	var buf bytes.Buffer
	if err := writeSummaryTable(&buf, leader, summary); err != nil {
		t.Fatalf("writeSummaryTable: %v", err)
	}
	out := buf.String()

	for _, want := range []string{
		"Leader: agentloop-leader",
		"via lease",
		"Global lock: free",
		"LOOP",
		"COOLDOWN",
		"demo",
		"active (1)",
		"until 2026-06-01T12:30:00Z",
		"TOTAL",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in table:\n%s", want, out)
		}
	}
}

// TestWriteSummaryTableNoLoops keeps the "(no loops)" affordance present —
// rendering an empty cluster should not crash and should give the operator a
// clear signal there is nothing to see.
func TestWriteSummaryTableNoLoops(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	leader := k8s.LeaderRef{Namespace: "agentloop", Pod: "agentloop-only", Source: "selector"}
	summary := webui.SummaryAPI{
		Now:    now,
		Leader: webui.LeaderInfo{Identity: "agentloop-only"},
	}
	var buf bytes.Buffer
	if err := writeSummaryTable(&buf, leader, summary); err != nil {
		t.Fatalf("writeSummaryTable: %v", err)
	}
	out := buf.String()
	if !strings.Contains(out, "(no loops)") {
		t.Errorf("missing '(no loops)' affordance:\n%s", out)
	}
	if !strings.Contains(out, "via selector") {
		t.Errorf("missing 'via selector' tag for fallback path:\n%s", out)
	}
}

// TestFormatCooldown covers the three buckets the CLI renders.
func TestFormatCooldown(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	if got := formatCooldown(webui.CooldownView{}, now); got != "—" {
		t.Errorf("absent cooldown = %q, want —", got)
	}
	got := formatCooldown(webui.CooldownView{Held: true, Until: now.Add(2 * time.Hour)}, now)
	if !strings.Contains(got, "until 2026-06-01T14:00:00Z") || !strings.Contains(got, "in 2h") {
		t.Errorf("future cooldown = %q, want 'until ... (in 2h0m0s)'", got)
	}
	got = formatCooldown(webui.CooldownView{Held: true, Until: now.Add(-time.Hour)}, now)
	if !strings.HasPrefix(got, "expired at ") {
		t.Errorf("expired cooldown = %q, want 'expired at ...'", got)
	}
}

// TestFormatBadge collapses the LoopBadge into the one-cell representation
// used by the human table — including the special-case for "stale", which
// has no meaningful count.
func TestFormatBadge(t *testing.T) {
	if got := formatBadge(webui.LoopBadge{}); got != "—" {
		t.Errorf("empty badge = %q, want —", got)
	}
	if got := formatBadge(webui.LoopBadge{Kind: "stale"}); got != "stale" {
		t.Errorf("stale badge = %q, want stale (no count)", got)
	}
	if got := formatBadge(webui.LoopBadge{Kind: "active", Count: 3}); got != "active (3)" {
		t.Errorf("active badge = %q, want active (3)", got)
	}
}

// TestResolveClusterStatusNamespace covers kubectl-style precedence: explicit
// --namespace > kubeconfig context's namespace > agentloop default.
func TestResolveClusterStatusNamespace(t *testing.T) {
	if got := resolveClusterStatusNamespace("explicit", "ctx"); got != "explicit" {
		t.Errorf("flag wins, got %q", got)
	}
	if got := resolveClusterStatusNamespace("", "ctx"); got != "ctx" {
		t.Errorf("kubeconfig wins when flag empty, got %q", got)
	}
	if got := resolveClusterStatusNamespace("", ""); got != defaultClusterStatusNamespace {
		t.Errorf("default fallback = %q, want %q", got, defaultClusterStatusNamespace)
	}
}

// TestWriteSummaryJSONIsParseable round-trips the payload so the --json mode
// stays a stable contract for scripts piping into jq.
func TestWriteSummaryJSONIsParseable(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	in := webui.SummaryAPI{
		Now: now,
		Loops: []webui.LoopSummary{
			{Name: "demo", Summary: webui.SummaryView{Total: 2, Done: 2}},
		},
	}
	var buf bytes.Buffer
	if err := writeSummaryJSON(&buf, in); err != nil {
		t.Fatalf("writeSummaryJSON: %v", err)
	}
	var got webui.SummaryAPI
	if err := json.Unmarshal(buf.Bytes(), &got); err != nil {
		t.Fatalf("round-trip: %v\n%s", err, buf.String())
	}
	if got.Loops[0].Summary.Done != 2 || got.Loops[0].Summary.Total != 2 {
		t.Errorf("decoded = %+v", got.Loops[0])
	}
}

// fakeAPIServerForCLI wires the routes the CLI's RunE actually exercises:
// the coordination Lease GET and the pod-proxy subresource.
func fakeAPIServerForCLI(t *testing.T, leaderName string, summary webui.SummaryAPI) *httptest.Server {
	t.Helper()
	now := time.Now().UTC().Format(time.RFC3339Nano)
	dur := int32(30)
	mux := http.NewServeMux()
	mux.HandleFunc("/apis/coordination.k8s.io/v1/namespaces/", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(&k8s.Lease{
			Metadata: k8s.ObjectMeta{Name: "agentloop", Namespace: "agentloop"},
			Spec: k8s.LeaseSpec{
				HolderIdentity:       leaderName,
				LeaseDurationSeconds: &dur,
				RenewTime:            now,
			},
		})
	})
	mux.HandleFunc("/api/v1/namespaces/agentloop/pods/", func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.URL.Path, "/proxy") {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(summary)
	})
	return httptest.NewServer(mux)
}

// TestClusterStatusEndToEnd drives the cluster-status command through its
// real pod-proxy code path. It builds a fake API server, points the k8s
// client at it directly (bypassing kubeconfig parsing, which has its own
// dedicated tests), resolves the leader, fetches the summary, and renders
// the table — the same shape an operator's laptop produces.
func TestClusterStatusEndToEnd(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	summary := webui.SummaryAPI{
		Now:    now,
		Leader: webui.LeaderInfo{Identity: "agentloop-leader", Namespace: "agentloop"},
		Totals: webui.SummaryView{Total: 3, Done: 3},
		Loops: []webui.LoopSummary{
			{Name: "demo", Summary: webui.SummaryView{Total: 3, Done: 3}, Badge: webui.LoopBadge{Kind: "idle", Count: 3}},
		},
	}
	srv := fakeAPIServerForCLI(t, "agentloop-leader", summary)
	defer srv.Close()

	client := &k8s.Client{
		BaseURL:    srv.URL,
		Namespace:  "agentloop",
		HTTPClient: srv.Client(),
	}
	leader, err := client.FindLeaderPod(t.Context(), "agentloop", "agentloop", "app=agentloop")
	if err != nil {
		t.Fatalf("FindLeaderPod: %v", err)
	}
	if leader.Pod != "agentloop-leader" || leader.Source != "lease" {
		t.Fatalf("leader = %+v", leader)
	}
	var got webui.SummaryAPI
	if err := client.PodProxyGet(t.Context(), leader, 8080, "/api/v1/summary", &got); err != nil {
		t.Fatalf("PodProxyGet: %v", err)
	}
	if got.Totals.Total != 3 {
		t.Errorf("got.Totals.Total = %d, want 3", got.Totals.Total)
	}
	var buf bytes.Buffer
	if err := writeSummaryTable(&buf, leader, got); err != nil {
		t.Fatalf("writeSummaryTable: %v", err)
	}
	if !strings.Contains(buf.String(), "demo") {
		t.Errorf("table did not name the loop:\n%s", buf.String())
	}
}
