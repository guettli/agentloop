package repotrigger

// Outcome is what the reconciler should do with one job config this tick.
type Outcome int

const (
	// Skip: this exact request was already processed (dedup) — do nothing.
	Skip Outcome = iota
	// PendingApproval: the config is not pinned at its current content hash —
	// file/refresh an approval request and wait; do not run.
	PendingApproval
	// Dispatch: the config is pinned and its content changed — run it.
	Dispatch
)

// State is the per-trigger reconcile input.
type State struct {
	// LastDedupKey is the dedup key most recently dispatched for this trigger
	// (empty if never). Set only after a successful dispatch.
	LastDedupKey string
	// ApprovedHash is the operator-pinned approval hash for this job name
	// (empty if the operator has pinned nothing).
	ApprovedHash string
}

// Decide is the pin-gate + dedup decision. triggerHash is the creator-supplied
// dedup key (the repo-watcher's content hash); approvalHash is the config's
// current content hash.
//
// Order matters: dedup wins first (already ran this exact request), then the
// pin gate (unapproved content never runs), then dispatch.
func Decide(triggerHash, approvalHash string, st State) Outcome {
	if st.LastDedupKey == triggerHash {
		return Skip
	}
	if st.ApprovedHash == "" || st.ApprovedHash != approvalHash {
		return PendingApproval
	}
	return Dispatch
}
