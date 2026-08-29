package agent

import "testing"

func TestEstimateCost(t *testing.T) {
	tests := []struct {
		name    string
		costUSD float64
		in, out int
		want    float64
	}{
		{"recorded cost wins over tokens", 4.2, 1_000_000, 1_000_000, 4.2},
		{"flat-rate estimate when no cost", 0, 1_000_000, 0, CostInputPerMillionUSD},
		{"output tokens priced higher", 0, 0, 1_000_000, CostOutputPerMillionUSD},
		{"input and output combine", 0, 2_000_000, 1_000_000, 2*CostInputPerMillionUSD + CostOutputPerMillionUSD},
		{"zero cost and zero tokens", 0, 0, 0, 0},
		// A negative recorded cost never happens in practice, but the > 0 guard
		// means it falls through to the token estimate rather than being trusted.
		{"non-positive cost falls back to tokens", -1, 1_000_000, 0, CostInputPerMillionUSD},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := EstimateCost(tc.costUSD, tc.in, tc.out); got != tc.want {
				t.Errorf("EstimateCost(%g, %d, %d) = %g, want %g", tc.costUSD, tc.in, tc.out, got, tc.want)
			}
		})
	}
}

func TestEstimateCostUSD(t *testing.T) {
	// The Result wrapper must agree with the primitive: acpx's recorded cost
	// when present, else the flat-rate token estimate.
	if got := EstimateCostUSD(Result{CostUSD: 9.48}); got != 9.48 {
		t.Errorf("EstimateCostUSD(CostUSD=9.48) = %g, want 9.48", got)
	}
	res := Result{InputTokens: 3_000_000, OutputTokens: 1_000_000}
	want := 3*CostInputPerMillionUSD + CostOutputPerMillionUSD
	if got := EstimateCostUSD(res); got != want {
		t.Errorf("EstimateCostUSD(tokens) = %g, want %g", got, want)
	}
}
