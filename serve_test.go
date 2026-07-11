package main

import (
	"bytes"
	"log"
	"strings"
	"testing"
)

// TestResolveSPAReturnsBundleWhenEmbedded pins the post-#477 behaviour: when
// the Vite bundle is embedded (the committed state), resolveSPA serves it
// unconditionally — no env var, no flag.
func TestResolveSPAReturnsBundleWhenEmbedded(t *testing.T) {
	// AGENTLOOP_SPA was the original soak-gate env var. Setting it to a
	// "disabled" value here would have suppressed the bundle before #477;
	// after #477 the variable is ignored entirely.
	t.Setenv("AGENTLOOP_SPA", "")

	var buf bytes.Buffer
	prevOut := log.Writer()
	prevFlags := log.Flags()
	log.SetOutput(&buf)
	log.SetFlags(0)
	t.Cleanup(func() {
		log.SetOutput(prevOut)
		log.SetFlags(prevFlags)
	})

	got := resolveSPA("test")
	if got == nil {
		t.Fatalf("expected a non-nil fs.FS when the SPA bundle is embedded; got nil. Log:\n%s", buf.String())
	}
	for _, want := range []string{"serving embedded Web UI at /", "component=test"} {
		if !strings.Contains(buf.String(), want) {
			t.Errorf("expected startup log to contain %q, got %q", want, buf.String())
		}
	}
	if strings.Contains(buf.String(), "AGENTLOOP_SPA") {
		t.Errorf("startup log must not reference the removed AGENTLOOP_SPA env var, got %q", buf.String())
	}
}
