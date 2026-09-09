package loop

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/guettli/agentloop/internal/agent"
	"github.com/guettli/agentloop/internal/lock"
)

// adoptTestDispatcher mocks Dispatcher.Adopt: callers stage the live workers
// they want the runner to inherit, and inspect calls afterwards. Start / Live /
// Classify are unreachable in adoption tests (they exercise adoptWorkers
// directly) so they return errors that flag a misconfigured test.
type adoptTestDispatcher struct {
	live  map[int]lock.Info
	err   error
	calls int
}

func (a *adoptTestDispatcher) Start(context.Context, agent.Issue, agent.StartSpec) (lock.Info, error) {
	return lock.Info{}, fmt.Errorf("adoptTestDispatcher.Start should not be called")
}

func (a *adoptTestDispatcher) Live(lock.Info) bool { return false }

func (a *adoptTestDispatcher) Classify(context.Context, lock.Info) (agent.StartFailure, bool, error) {
	return agent.StartFailure{}, false, nil
}

func (*adoptTestDispatcher) WatchdogGrace() time.Duration { return 0 }

func (a *adoptTestDispatcher) Adopt(context.Context) (map[int]lock.Info, error) {
	a.calls++
	if a.err != nil {
		return nil, a.err
	}
	// Copy so the runner cannot mutate the test fixture's map.
	out := make(map[int]lock.Info, len(a.live))
	for k, v := range a.live {
		out[k] = v
	}
	return out, nil
}

func (a *adoptTestDispatcher) Cleanup(context.Context, lock.Info) error { return nil }

func (a *adoptTestDispatcher) Diagnostics(context.Context, lock.Info) (agent.WorkerDiagnostics, error) {
	return agent.WorkerDiagnostics{}, nil
}

func TestAdoptWorkersWritesMissingLockfile(t *testing.T) {
	// Scenario: the leader rolled mid-tick. The new leader has no lockfile
	// for issue 5 even though its worker Job is still running. adoptWorkers
	// must reconstruct the lockfile so the subsequent finish() pass sees the
	// worker as live and waits for it instead of escalating the issue.
	f := newFake()
	r := newRunner(t, f, "")
	d := &adoptTestDispatcher{live: map[int]lock.Info{5: {Match: "worker-5"}}}
	r.Dispatcher = d

	if err := r.adoptWorkers(context.Background()); err != nil {
		t.Fatalf("adoptWorkers: %v", err)
	}
	got, ok, err := lock.Read(r.lockPath(5))
	if err != nil || !ok {
		t.Fatalf("lock for issue 5 should exist after adoption (ok=%v, err=%v)", ok, err)
	}
	if got.Match != "worker-5" {
		t.Errorf("Match = %q, want %q", got.Match, "worker-5")
	}
	if d.calls != 1 {
		t.Errorf("Adopt should be called exactly once per tick; got %d", d.calls)
	}
}

func TestAdoptWorkersRewritesStaleLockfile(t *testing.T) {
	// Scenario: the new leader's lockfile is left over from a previous
	// worker Job (different name) — for instance because start() ran twice
	// across the rollover. adoptWorkers must overwrite it so isHeldLive
	// routes liveness checks at the live Job, not the dead one.
	f := newFake()
	r := newRunner(t, f, "")
	d := &adoptTestDispatcher{live: map[int]lock.Info{5: {Match: "new-worker"}}}
	r.Dispatcher = d

	if err := lock.Write(r.lockPath(5), lock.Info{Match: "old-worker"}); err != nil {
		t.Fatalf("seed lock: %v", err)
	}
	if err := r.adoptWorkers(context.Background()); err != nil {
		t.Fatalf("adoptWorkers: %v", err)
	}
	got, ok, err := lock.Read(r.lockPath(5))
	if err != nil || !ok {
		t.Fatalf("lock for issue 5 should still exist (ok=%v, err=%v)", ok, err)
	}
	if got.Match != "new-worker" {
		t.Errorf("Match = %q, want %q (stale lock not overwritten)", got.Match, "new-worker")
	}
}

func TestAdoptWorkersLeavesMatchingLockfileAlone(t *testing.T) {
	// Steady-state scenario: the lockfile already matches the dispatcher's
	// view. adoptWorkers must not rewrite it (cheap-and-idempotent is the
	// contract), since rewriting would discard any extra fields a future
	// lockfile carries (e.g. an owner PID).
	f := newFake()
	r := newRunner(t, f, "")
	d := &adoptTestDispatcher{live: map[int]lock.Info{5: {Match: "worker-5"}}}
	r.Dispatcher = d

	original := lock.Info{Match: "worker-5", PID: 4242, Start: 9999}
	if err := lock.Write(r.lockPath(5), original); err != nil {
		t.Fatalf("seed lock: %v", err)
	}
	if err := r.adoptWorkers(context.Background()); err != nil {
		t.Fatalf("adoptWorkers: %v", err)
	}
	got, ok, err := lock.Read(r.lockPath(5))
	if err != nil || !ok {
		t.Fatalf("lock for issue 5 should still exist (ok=%v, err=%v)", ok, err)
	}
	if got.PID != original.PID || got.Start != original.Start {
		t.Errorf("matching lockfile was rewritten and lost extra fields: %+v", got)
	}
}

func TestAdoptWorkersNoLiveWorkersIsNoop(t *testing.T) {
	// Empty Adopt result is the steady-state at idle — and a leftover
	// lockfile for an issue with no live worker must NOT be touched: the
	// existing finish() pass owns it and uses its presence to drive the
	// "no agent run found" escalation when appropriate.
	f := newFake()
	r := newRunner(t, f, "")
	d := &adoptTestDispatcher{live: map[int]lock.Info{}}
	r.Dispatcher = d

	if err := lock.Write(r.lockPath(7), lock.Info{Match: "dead-worker"}); err != nil {
		t.Fatalf("seed lock: %v", err)
	}
	if err := r.adoptWorkers(context.Background()); err != nil {
		t.Fatalf("adoptWorkers: %v", err)
	}
	got, ok, err := lock.Read(r.lockPath(7))
	if err != nil || !ok {
		t.Fatalf("leftover lock should be preserved (ok=%v, err=%v)", ok, err)
	}
	if got.Match != "dead-worker" {
		t.Errorf("leftover lock was modified: %q", got.Match)
	}
}

// TestAdoptWorkersLeavesAgentLockAloneWhenOnlyAnswerLockLives: an issue with
// a live mention-answer Job (answer.lock present) and no label-lane run
// must not gain an agent.lock via adoption. The real filter lives in
// JobDispatcher.Adopt (see the k8s package tests); this test locks in the
// runner-side contract that if Adopt hides answer-lane Jobs, adoptWorkers
// preserves the two-lane invariant asserted at internal/loop/locks.go:296
// (issue #852). Without the filter, adoption would write the answer Job's
// name into agent.lock and block the label lane until the answer finished.
func TestAdoptWorkersLeavesAgentLockAloneWhenOnlyAnswerLockLives(t *testing.T) {
	f := newFake()
	r := newRunner(t, f, "")
	// The dispatcher hides answer-lane Jobs (the real k8s Adopt filters on
	// agentloop.io/kind), so from adoptWorkers' point of view there is no
	// live worker for issue 5 even though an answer.lock exists on disk.
	r.Dispatcher = &adoptTestDispatcher{live: map[int]lock.Info{}}

	if err := lock.Write(r.answerLockPath(5), lock.Info{Match: "answer-worker-5"}); err != nil {
		t.Fatalf("seed answer.lock: %v", err)
	}
	if err := r.adoptWorkers(context.Background()); err != nil {
		t.Fatalf("adoptWorkers: %v", err)
	}
	if _, ok, err := lock.Read(r.lockPath(5)); err != nil {
		t.Fatalf("read agent.lock: %v", err)
	} else if ok {
		t.Fatal("adoptWorkers must not create agent.lock when only answer.lock is live")
	}
	got, ok, err := lock.Read(r.answerLockPath(5))
	if err != nil || !ok {
		t.Fatalf("answer.lock should still exist (ok=%v, err=%v)", ok, err)
	}
	if got.Match != "answer-worker-5" {
		t.Errorf("answer.lock was clobbered: Match = %q", got.Match)
	}
}

func TestAdoptWorkersDispatcherErrorPropagates(t *testing.T) {
	// A transient list error must be returned up so Run() can collect it.
	// Run() then logs/returns the joined error but continues with the rest
	// of the tick — adoptWorkers itself is not the place to swallow it.
	f := newFake()
	r := newRunner(t, f, "")
	want := errors.New("boom")
	d := &adoptTestDispatcher{err: want}
	r.Dispatcher = d

	if err := r.adoptWorkers(context.Background()); err == nil || !errors.Is(err, want) {
		t.Fatalf("adoptWorkers err = %v, want wrapping %v", err, want)
	}
}

func TestRunAdoptionErrorDoesNotAbortTick(t *testing.T) {
	// adoptWorkers' error is collected into the tick's joined error rather
	// than aborting Run early — issue #222: a transient API hiccup must not
	// block scheduling, the rest of Run's passes still need to fire.
	f := newFake()
	r := newRunner(t, f, "")
	r.Dispatcher = &adoptTestDispatcher{err: errors.New("transient")}

	err := r.Run(context.Background())
	if err == nil {
		t.Fatal("Run should report the adoption error in its joined result")
	}
	if !strings.Contains(err.Error(), "adopt workers") {
		t.Errorf("error %q should mention the failing pass", err)
	}
}
