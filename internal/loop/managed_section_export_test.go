package loop

import "testing"

// TestPlanSectionMarkerNamesUnique confirms the exported wrapper names the
// same marker planSectionMarker builds internally: the Web UI plan-diff
// endpoint locates a prompt's managed block through PlanSectionMarker, so a
// drift here would silently orphan every existing plan block.
func TestPlanSectionMarkerNamesUnique(t *testing.T) {
	if got := PlanSectionMarker("plan"); got != "agentloop:plan" {
		t.Errorf("PlanSectionMarker(\"plan\") = %q, want %q", got, "agentloop:plan")
	}
	if PlanSectionMarker("plan") == PlanSectionMarker("code") {
		t.Errorf("two prompt names produced the same marker")
	}
	if got, want := PlanSectionMarker("plan"), planSectionMarker("plan"); got != want {
		t.Errorf("PlanSectionMarker drift: %q vs %q", got, want)
	}
}

// TestExtractManagedSectionExport confirms the exported wrapper reads back
// the same content the internal extractManagedSection does. The Web UI
// depends on this wrapper — a drift would break the plan-diff view.
func TestExtractManagedSectionExport(t *testing.T) {
	marker := PlanSectionMarker("plan")
	body := prependManagedSection("Issue text.\n", marker, ensureTrailingNewline("hello plan"))
	if got := ExtractManagedSection(body, marker); got != "hello plan" {
		t.Errorf("ExtractManagedSection = %q, want %q", got, "hello plan")
	}
	if got := ExtractManagedSection("no markers here", marker); got != "" {
		t.Errorf("missing marker should yield empty, got %q", got)
	}
}
