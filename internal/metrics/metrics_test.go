package metrics

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestSnapshotCarriesEveryCounter(t *testing.T) {
	// Use 1, 2, 3, ... so we can detect any field that gets accidentally
	// mapped to another field's getter.
	snap := Snapshot{
		Started:                 1,
		FinishedOK:              2,
		FinishedFail:            3,
		Orphans:                 4,
		Hung:                    5,
		Quarantined:             6,
		AutoCleaned:             7,
		CIHeld:                  8,
		CIPassed:                9,
		CIFailed:                10,
		CIRelaunched:            11,
		CIPendingTimedOut:       12,
		CodePRClosed:            32,
		SupervisorNotified:      13,
		IssueUpdated:            14,
		PRFeedbackRelaunched:    15,
		CIWorkflowIssuesCreated: 16,
		RateLimited:             17,
		Waiting:                 18,
		Skipped:                 19,
		IdleAlerted:             20,
		Merged:                  21,
		MergeConflictFixes:      22,
		WaitingForReview:        23,
		InfraRetried:            24,
		InfraEscalated:          25,
		TimedOut:                26,
		CodePRsReaped:           30,
		StackRetargeted:         28,
		ForgeRateLimited:        29,
		StuckAlerted:            31,
		AuthHold:                33,
	}
	r := NewRegistry()
	r.RecordTick("alpha", snap, 500*time.Millisecond, time.Unix(1700000000, 0), nil)
	got := r.Snapshot()
	if len(got) != 1 {
		t.Fatalf("want 1 loop snapshot, got %d", len(got))
	}
	ls := got[0]
	want := map[string]uint64{
		"agentloop_tick_started_total":                    1,
		"agentloop_tick_finished_ok_total":                2,
		"agentloop_tick_finished_fail_total":              3,
		"agentloop_tick_orphans_total":                    4,
		"agentloop_tick_hung_total":                       5,
		"agentloop_tick_quarantined_total":                6,
		"agentloop_tick_auto_cleaned_total":               7,
		"agentloop_tick_ci_held_total":                    8,
		"agentloop_tick_ci_passed_total":                  9,
		"agentloop_tick_ci_failed_total":                  10,
		"agentloop_tick_ci_relaunched_total":              11,
		"agentloop_tick_ci_pending_timed_out_total":       12,
		"agentloop_tick_code_pr_closed_total":             32,
		"agentloop_tick_supervisor_notified_total":        13,
		"agentloop_tick_issue_updated_total":              14,
		"agentloop_tick_pr_feedback_total":                15,
		"agentloop_tick_ci_workflow_issues_created_total": 16,
		"agentloop_tick_rate_limited_total":               17,
		"agentloop_tick_waiting_total":                    18,
		"agentloop_tick_skipped_total":                    19,
		"agentloop_tick_idle_alerted_total":               20,
		"agentloop_tick_stuck_alerted_total":              31,
		"agentloop_tick_merged_total":                     21,
		"agentloop_tick_merge_conflict_fixes_total":       22,
		"agentloop_tick_waiting_for_review_total":         23,
		"agentloop_tick_infra_retried_total":              24,
		"agentloop_tick_infra_escalated_total":            25,
		"agentloop_tick_timed_out_total":                  26,
		"agentloop_tick_stack_retargeted_total":           28,
		"agentloop_tick_forge_rate_limited_total":         29,
		"agentloop_tick_code_prs_reaped_total":            30,
		"agentloop_tick_auth_hold_total":                  33,
	}
	if len(want) != len(counters) {
		t.Fatalf("registry has %d counters but test maps %d — keep them in sync", len(counters), len(want))
	}
	for name, v := range want {
		if got := ls.Counters[name]; got != v {
			t.Errorf("counter %s: want %d, got %d", name, v, got)
		}
	}
}

func TestRecordTickAccumulates(t *testing.T) {
	r := NewRegistry()
	t0 := time.Unix(1700000000, 0)
	r.RecordTick("alpha", Snapshot{Started: 2, FinishedOK: 1}, 100*time.Millisecond, t0, nil)
	r.RecordTick("alpha", Snapshot{Started: 3, FinishedFail: 1}, 200*time.Millisecond, t0.Add(time.Minute), errors.New("boom"))
	got := r.Snapshot()
	if len(got) != 1 {
		t.Fatalf("want 1 loop, got %d", len(got))
	}
	ls := got[0]
	if ls.Counters["agentloop_tick_started_total"] != 5 {
		t.Errorf("started_total: want 5, got %d", ls.Counters["agentloop_tick_started_total"])
	}
	if ls.Counters["agentloop_tick_finished_ok_total"] != 1 {
		t.Errorf("finished_ok_total: want 1, got %d", ls.Counters["agentloop_tick_finished_ok_total"])
	}
	if ls.Counters["agentloop_tick_finished_fail_total"] != 1 {
		t.Errorf("finished_fail_total: want 1, got %d", ls.Counters["agentloop_tick_finished_fail_total"])
	}
	if ls.Ticks != 2 {
		t.Errorf("ticks: want 2, got %d", ls.Ticks)
	}
	if ls.Errors != 1 {
		t.Errorf("errors: want 1, got %d", ls.Errors)
	}
	if !ls.LastTickEnd.Equal(t0.Add(time.Minute)) {
		t.Errorf("LastTickEnd: want %v, got %v", t0.Add(time.Minute), ls.LastTickEnd)
	}
	if ls.LastTickDuration != 200*time.Millisecond {
		t.Errorf("LastTickDuration: want 200ms, got %v", ls.LastTickDuration)
	}
}

func TestRenderEmitsExpectedSeries(t *testing.T) {
	r := NewRegistry()
	t0 := time.Unix(1700000000, 0)
	r.RecordTick("alpha", Snapshot{
		Started:      2,
		FinishedFail: 1,
		Inputs:       map[string]int{"loop/code": 4, "loop/plan": 1},
	}, 250*time.Millisecond, t0, nil)
	r.RecordTick("bravo", Snapshot{Started: 1}, 100*time.Millisecond, t0, errors.New("boom"))

	var buf bytes.Buffer
	if err := r.Render(&buf); err != nil {
		t.Fatalf("Render: %v", err)
	}
	out := buf.String()

	mustContain := []string{
		`# TYPE agentloop_tick_started_total counter`,
		`agentloop_tick_started_total{loop="alpha"} 2`,
		`agentloop_tick_started_total{loop="bravo"} 1`,
		`agentloop_tick_finished_fail_total{loop="alpha"} 1`,
		`# TYPE agentloop_tick_input_total counter`,
		`agentloop_tick_input_total{loop="alpha",label="loop/code"} 4`,
		`agentloop_tick_input_total{loop="alpha",label="loop/plan"} 1`,
		`# TYPE agentloop_tick_runs_total counter`,
		`agentloop_tick_runs_total{loop="alpha"} 1`,
		`# TYPE agentloop_tick_errors_total counter`,
		`agentloop_tick_errors_total{loop="alpha"} 0`,
		`agentloop_tick_errors_total{loop="bravo"} 1`,
		`# TYPE agentloop_tick_duration_seconds gauge`,
		`agentloop_tick_duration_seconds{loop="alpha"} 0.25`,
		`# TYPE agentloop_tick_last_finish_timestamp_seconds gauge`,
		`agentloop_tick_last_finish_timestamp_seconds{loop="alpha"} 1700000000`,
		`# TYPE agentloop_build_info gauge`,
		`agentloop_build_info{version=`,
	}
	for _, s := range mustContain {
		if !strings.Contains(out, s) {
			t.Errorf("rendered output missing %q\n--- output ---\n%s", s, out)
		}
	}
}

func TestHandlerSetsContentTypeAndBody(t *testing.T) {
	r := NewRegistry()
	r.RecordTick("alpha", Snapshot{Started: 1}, time.Second, time.Unix(1700000000, 0), nil)

	srv := httptest.NewServer(r.Handler())
	defer srv.Close()
	resp, err := http.Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status: want 200, got %d", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "text/plain; version=0.0.4; charset=utf-8" {
		t.Errorf("Content-Type: got %q", ct)
	}
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	body := string(raw)
	if !strings.Contains(body, `agentloop_tick_started_total{loop="alpha"} 1`) {
		t.Errorf("body missing started_total line:\n%s", body)
	}
}

func TestQuoteLabelEscapesSpecialChars(t *testing.T) {
	for _, tc := range []struct {
		in, want string
	}{
		{`plain`, `"plain"`},
		{`with "quote"`, `"with \"quote\""`},
		{`back\slash`, `"back\\slash"`},
		{"new\nline", `"new\nline"`},
	} {
		if got := quoteLabel(tc.in); got != tc.want {
			t.Errorf("quoteLabel(%q): want %q, got %q", tc.in, tc.want, got)
		}
	}
}
