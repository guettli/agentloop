package webui

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestQuotaHeldLoopsOnlyQuota: only a cooldown without a reason is an
// Anthropic quota pause. A Claude auth hold or a model-proxy hold (#1591)
// must not show up in the quota banner.
func TestQuotaHeldLoopsOnlyQuota(t *testing.T) {
	s, _ := newTestServer(t)
	d := s.cfg.Data
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	until := now.Add(time.Hour).Format(time.RFC3339)
	for reason, want := range map[string]int{"": 1, "auth": 0, "model-proxy": 0} {
		body := `{"until":"` + until + `","reason":"` + reason + `"}`
		if err := os.MkdirAll(filepath.Join(d.DataDir, "demo"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d.DataDir, "demo", "cooldown.json"), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		if got := len(d.QuotaHeldLoops(now)); got != want {
			t.Errorf("reason %q: %d quota-held loops, want %d", reason, got, want)
		}
	}
}
