package agent

// CostInputPerMillionUSD / CostOutputPerMillionUSD are the assumed per-million
// token rates used to derive a run's estimated dollar cost when acpx recorded
// no CostUSD of its own (it emits a cost only on some runs — see
// Result.CostUSD). They live here, in the package both the loop runner and the
// retro tooling import, so the per-issue cost cap (internal/loop), the retro
// aggregator (internal/retro) and any future dashboard price a run the same
// way. The numbers are a flat-rate lower-bound estimate, not a billing figure.
const (
	CostInputPerMillionUSD  = 3.0
	CostOutputPerMillionUSD = 15.0
)

// EstimateCost returns costUSD when acpx recorded a non-zero one, otherwise the
// flat-rate estimate from the token counts. A run that recorded neither a cost
// nor any tokens (an in-flight or infra-failed run) contributes zero.
func EstimateCost(costUSD float64, inputTokens, outputTokens int) float64 {
	if costUSD > 0 {
		return costUSD
	}
	return float64(inputTokens)*CostInputPerMillionUSD/1_000_000 +
		float64(outputTokens)*CostOutputPerMillionUSD/1_000_000
}

// EstimateCostUSD prices a parsed agent Result: its recorded CostUSD when acpx
// reported one, else the flat-rate estimate from its input/output token counts.
func EstimateCostUSD(res Result) float64 {
	return EstimateCost(res.CostUSD, res.InputTokens, res.OutputTokens)
}
