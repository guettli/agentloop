package loop

import "testing"

// TestSidecarsRegistryConsistency guards the invariants downstream consumers
// rely on: names are unique (used as raw-file allow-list keys and map keys),
// every entry carries a label (rendered in the UI), and the Kind is one of
// the two known constants (log or artifact).
func TestSidecarsRegistryConsistency(t *testing.T) {
	seen := make(map[string]bool, len(Sidecars))
	for _, s := range Sidecars {
		if s.Name == "" {
			t.Errorf("Sidecar with empty Name: %+v", s)
		}
		if seen[s.Name] {
			t.Errorf("duplicate sidecar name %q", s.Name)
		}
		seen[s.Name] = true
		if s.Label == "" {
			t.Errorf("sidecar %q has empty Label", s.Name)
		}
		switch s.Kind {
		case SidecarKindLog, SidecarKindArtifact:
			// ok
		default:
			t.Errorf("sidecar %q has unknown Kind %q", s.Name, s.Kind)
		}
	}
}
