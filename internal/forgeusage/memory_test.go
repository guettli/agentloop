package forgeusage

import (
	"context"
	"fmt"
	"sort"
	"sync"
	"time"
)

// Memory is the in-memory fake this package's tests use in place of a live
// ClickHouse. It is test-only: production always builds a ClickHouse store
// (CLICKHOUSE_DSN is required, with no fallback), so nothing outside _test.go
// files constructs a Memory.
//
// The zero value is ready to use and reports "not configured" until Write is
// called, which lets a test exercise both the "no data yet" branch the webui
// handler translates to 503 and the populated read path.
type Memory struct {
	mu     sync.Mutex
	rows   []Sample
	active bool
}

// Sample is one seeded fixture row for Memory. Tests use Write to load a set
// of (op, route, repo, loop, calls) samples that stand in for what the daemon's
// OTLP metric push would have landed in ClickHouse via the otelhouse gateway.
type Sample struct {
	Op    string
	Route string
	Repo  string
	Loop  string
	Calls int64
}

// Write seeds a fixture set of forge-API call samples so tests can exercise
// the ForgeAPIUsage read path without a live ClickHouse. Calling this flips
// Memory into "forge-api-usage capable" mode: before the first write
// ForgeAPIUsage reports a "not configured" style error.
func (m *Memory) Write(samples []Sample) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.rows = append(m.rows, samples...)
	m.active = true
}

// ForgeAPIUsage implements Store for Memory. The window argument is only used
// to gate the "no data yet" branch; the fixture set is treated as if every
// sample landed inside the window. That is enough for unit tests to exercise
// the group-by / ranking logic without having to seed per-minute time series.
func (m *Memory) ForgeAPIUsage(_ context.Context, _ time.Duration, groupBy GroupBy, limit int) ([]Row, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.active {
		return nil, fmt.Errorf("forgeusage: forge api usage not configured")
	}
	if limit <= 0 {
		limit = 20
	}
	sums := map[string]int64{}
	for _, s := range m.rows {
		var key string
		switch groupBy {
		case GroupByOp:
			key = s.Op
		case GroupByRoute:
			key = s.Route
		case GroupByRepo:
			key = s.Repo
		case GroupByLoop:
			key = s.Loop
		default:
			return nil, fmt.Errorf("forgeusage: unknown group-by %q", groupBy)
		}
		if key == "" {
			continue
		}
		sums[key] += s.Calls
	}
	out := make([]Row, 0, len(sums))
	for k, v := range sums {
		if v <= 0 {
			continue
		}
		out = append(out, Row{Key: k, Calls: v})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Calls != out[j].Calls {
			return out[i].Calls > out[j].Calls
		}
		return out[i].Key < out[j].Key
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// Compile-time check that Memory satisfies Store.
var _ Store = (*Memory)(nil)
