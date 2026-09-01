package loop

import (
	"context"
	"strings"
	"testing"

	"github.com/guettli/agentloop/internal/agent"
)

// TestRecordRunCostAccumulates: recordRunCost folds each finished run's
// estimated cost into the per-issue running total, using acpx's CostUSD when
// present and the flat-rate token estimate otherwise. A zero-cost run is a
// no-op (issue #976).
func TestRecordRunCostAccumulates(t *testing.T) {
	r := newRunner(t, newFake(), "")

	r.recordRunCost(1, agent.Result{CostUSD: 3.0})
	// 1M input tokens estimate = CostInputPerMillionUSD ($3.00).
	r.recordRunCost(1, agent.Result{InputTokens: 1_000_000})
	// A run with neither a cost nor tokens must not move the total.
	r.recordRunCost(1, agent.Result{})

	spent, err := readCostSpent(r.store(1))
	if err != nil {
		t.Fatalf("readCostSpent: %v", err)
	}
	want := 3.0 + agent.CostInputPerMillionUSD
	if spent != want {
		t.Fatalf("cumulative spent = %g, want %g", spent, want)
	}
}

// TestCostCapReached: the predicate compares the accumulator against the cap
// and reports disabled (false) whenever MaxIssueCostUSD <= 0 (issue #976).
func TestCostCapReached(t *testing.T) {
	r := newRunner(t, newFake(), "")
	if err := r.store(1).Set(costSpentKey, "9.99"); err != nil {
		t.Fatal(err)
	}

	r.Repo.Config.MaxIssueCostUSD = 10
	if reached, spent, err := r.costCapReached(1); err != nil || reached || spent != 9.99 {
		t.Fatalf("under cap: reached=%v spent=%g err=%v, want (false, 9.99, nil)", reached, spent, err)
	}

	if err := r.store(1).Set(costSpentKey, "10"); err != nil {
		t.Fatal(err)
	}
	if reached, _, err := r.costCapReached(1); err != nil || !reached {
		t.Fatalf("at cap: reached=%v err=%v, want (true, nil)", reached, err)
	}

	// A disabled cap never reports reached, however large the accumulator.
	r.Repo.Config.MaxIssueCostUSD = 0
	if reached, _, err := r.costCapReached(1); err != nil || reached {
		t.Fatalf("disabled cap: reached=%v err=%v, want (false, nil)", reached, err)
	}
}

// TestCostCapEscalatesAtStart: an input issue whose cumulative spend has
// reached the cap is escalated to NeedSupervisor with an explanatory comment
// instead of starting another run, and the accumulator is reset so clearing
// the label re-authorises a fresh budget (issue #976).
func TestCostCapEscalatesAtStart(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan")
	r := newRunner(t, f, stub(t, "sleep 0.5\ntrue"))
	r.Repo.Config.MaxIssueCostUSD = 10
	if err := r.store(1).Set(costSpentKey, "12.5"); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}

	if got := labelsOf(f, 1); !contains(got, SupervisorLabel) {
		t.Fatalf("over-budget issue should escalate, labels = %v", got)
	}
	if len(f.comments[1]) == 0 || !strings.Contains(f.comments[1][0], "budget cap") {
		t.Fatalf("expected cost-cap comment, got %v", f.comments[1])
	}
	if !strings.Contains(f.comments[1][0], "$12.50") || !strings.Contains(f.comments[1][0], "$10.00") {
		t.Errorf("cost-cap comment should quote spend and cap, got %q", f.comments[1][0])
	}
	// The accumulator is reset at escalation so a human clearing NeedSupervisor
	// starts from a fresh budget rather than re-escalating immediately.
	if v, ok, _ := r.store(1).Get(costSpentKey); ok && v != "" {
		t.Errorf("cost accumulator should be reset on escalation, got %q", v)
	}
}

// TestCostCapDisabledDoesNotEscalate: with the cap disabled (zero, the
// default) a large accumulated spend never blocks a fresh run, so existing
// loops keep today's behaviour (issue #976).
func TestCostCapDisabledDoesNotEscalate(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan")
	r := newRunner(t, f, stub(t, "sleep 0.5\ntrue"))
	// Cap left at its zero default (disabled) even though spend is high.
	if err := r.store(1).Set(costSpentKey, "999"); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}

	if got := labelsOf(f, 1); contains(got, SupervisorLabel) {
		t.Fatalf("disabled cap must not escalate, labels = %v", got)
	}
	if got := labelsOf(f, 1); !contains(got, "loop/plan-in-process") {
		t.Fatalf("disabled cap should let the run start, labels = %v", got)
	}
}
