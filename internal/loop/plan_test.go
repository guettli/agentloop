package loop

import (
	"testing"

	"github.com/guettli/agentloop/internal/meta"
)

// TestRecordCodePR verifies the code-pr-* meta keys are persisted so the
// Web UI can link to the work product (issue #135). Re-running with the
// same values is a no-op; the keys must reflect any later update.
func TestRecordCodePR(t *testing.T) {
	st := meta.New(t.TempDir())

	if err := recordCodePR(st, 222, "https://example.com/x/y/pull/222"); err != nil {
		t.Fatalf("recordCodePR: %v", err)
	}
	if got, ok, _ := st.Get(codePRNumberKey); !ok || got != "222" {
		t.Errorf("codePRNumberKey = %q ok=%v, want %q true", got, ok, "222")
	}
	if got, ok, _ := st.Get(codePRURLKey); !ok || got != "https://example.com/x/y/pull/222" {
		t.Errorf("codePRURLKey = %q ok=%v, want URL true", got, ok)
	}

	// Number=0 is a no-op (no PR discovered yet).
	if err := recordCodePR(meta.New(t.TempDir()), 0, "ignored"); err != nil {
		t.Fatalf("recordCodePR with number=0: %v", err)
	}

	// Updating an existing record overwrites both keys.
	if err := recordCodePR(st, 333, "https://example.com/x/y/pull/333"); err != nil {
		t.Fatalf("recordCodePR overwrite: %v", err)
	}
	if got, _, _ := st.Get(codePRNumberKey); got != "333" {
		t.Errorf("codePRNumberKey after update = %q, want %q", got, "333")
	}
	if got, _, _ := st.Get(codePRURLKey); got != "https://example.com/x/y/pull/333" {
		t.Errorf("codePRURLKey after update = %q, want updated URL", got)
	}
}
