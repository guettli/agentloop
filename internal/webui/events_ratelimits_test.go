package webui

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/guettli/agentloop/internal/ratelimits"
	"github.com/guettli/agentloop/internal/webui/apiv1"
)

// TestPollerEmitsRateLimitsEventOnChange: the Poller publishes a
// `rate-limits` SSE event whenever the daemon's set of active forge
// cooldowns changes, so the SPA banner appears (and clears) without
// re-polling (issue #511).
func TestPollerEmitsRateLimitsEventOnChange(t *testing.T) {
	s, _ := newTestServer(t)
	rl := ratelimits.New()
	s.cfg.RateLimits = rl

	sub := s.broker.Subscribe()
	defer s.broker.Unsubscribe(sub)

	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	p := &Poller{
		Data:       s.cfg.Data,
		Broker:     s.broker,
		Now:        func() time.Time { return now },
		RateLimits: rateLimitsAdapter{tracker: rl, mapper: s.rateLimitsView},
	}
	// First tick: snapshot is empty. The event still fires because the
	// previous snapshot is the zero []byte — clients need a baseline.
	p.tick()
	drainSubscriber(sub)

	// Note a fresh cooldown and re-tick. The new snapshot differs from the
	// last, so a rate-limits event must fire with the entry inside.
	rl.Note(ratelimits.State{
		Loop:         "demo",
		Repo:         "https://example.com/x/y",
		Kind:         ratelimits.KindPrimary,
		LimitedUntil: now.Add(5 * time.Minute),
		ObservedAt:   now,
	})
	p.tick()

	deadline := time.After(2 * time.Second)
	for {
		select {
		case ev := <-sub.C:
			if ev.Name != EventRateLimits {
				continue
			}
			var v apiv1.RateLimitsView
			if err := json.Unmarshal(ev.Data, &v); err != nil {
				t.Fatalf("decode rate-limits event: %v", err)
			}
			if len(v.Active) != 1 || v.Active[0].Loop != "demo" {
				t.Errorf("unexpected payload: %+v", v)
			}
			return
		case <-deadline:
			t.Fatal("did not receive a rate-limits event after the tracker changed")
		}
	}
}

// TestPollerSuppressesDuplicateRateLimitsEvents: two ticks against the same
// active set must not flood subscribers with duplicate events.
func TestPollerSuppressesDuplicateRateLimitsEvents(t *testing.T) {
	s, _ := newTestServer(t)
	rl := ratelimits.New()
	s.cfg.RateLimits = rl

	sub := s.broker.Subscribe()
	defer s.broker.Unsubscribe(sub)

	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	p := &Poller{
		Data:       s.cfg.Data,
		Broker:     s.broker,
		Now:        func() time.Time { return now },
		RateLimits: rateLimitsAdapter{tracker: rl, mapper: s.rateLimitsView},
	}
	rl.Note(ratelimits.State{
		Loop: "demo", Repo: "https://example.com/x/y",
		Kind: ratelimits.KindPrimary, LimitedUntil: now.Add(time.Minute), ObservedAt: now,
	})
	p.tick()
	drainSubscriber(sub)

	p.tick() // unchanged
	select {
	case ev := <-sub.C:
		if ev.Name == EventRateLimits {
			t.Errorf("unexpected duplicate rate-limits event: %s", ev.Data)
		}
	case <-time.After(150 * time.Millisecond):
	}
}
