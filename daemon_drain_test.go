package main

import (
	"context"
	"errors"
	"testing"
	"time"
)

// TestDrainLoopReturnsWhenWorkersFinish covers #1228's shutdown drain: the loop
// polls until no worker is in-flight, then lets the process exit.
func TestDrainLoopReturnsWhenWorkersFinish(t *testing.T) {
	counts := []int{3, 2, 0}
	i := 0
	countActive := func(context.Context) (int, error) {
		v := counts[i]
		if i < len(counts)-1 {
			i++
		}
		return v, nil
	}
	done := make(chan struct{})
	go func() {
		drainLoop(context.Background(), countActive, time.Minute, time.Millisecond)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("drainLoop did not return after workers reached zero")
	}
	if i < len(counts)-1 {
		t.Fatalf("drainLoop stopped polling early at index %d", i)
	}
}

// TestDrainLoopTimesOut: a run that never finishes must not block the rollout
// past the budget — the worker's reconnect is the backstop after that.
func TestDrainLoopTimesOut(t *testing.T) {
	countActive := func(context.Context) (int, error) { return 1, nil } // never drains
	start := time.Now()
	done := make(chan struct{})
	go func() {
		drainLoop(context.Background(), countActive, 40*time.Millisecond, time.Millisecond)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("drainLoop did not honour its timeout")
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("drainLoop overran its 40ms budget: %v", elapsed)
	}
}

// TestDrainLoopEndsOnError: a failing API poll ends the drain rather than
// spinning, so shutdown still proceeds.
func TestDrainLoopEndsOnError(t *testing.T) {
	countActive := func(context.Context) (int, error) { return 0, errors.New("api down") }
	done := make(chan struct{})
	go func() {
		drainLoop(context.Background(), countActive, time.Minute, time.Millisecond)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("drainLoop did not return on a count error")
	}
}
