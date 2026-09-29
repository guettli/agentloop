package runstore

import "testing"

// TestFreshnessAgentIsTheOnlyFileAuthedAgent is a tripwire, not a behaviour
// test, and it asserts the invariant CredentialFreshness actually rests on:
// exactly one agent in agentCredentials.
//
// CredentialFreshness orders credential pushes by the CLAUDE accessToken's
// expiry alone. Add a second file-authenticated agent and the archive carries
// two independent credentials, while HasCredential passes if ANY agent's marker
// exists — so a run that refreshed only the new agent pushes an archive whose
// claude expiry is unchanged, PutCredential judges it "not newer", and that
// agent's refresh is silently discarded with a log line that says "stale".
//
// The external test on CredentialEntries catches the realistic case, but only
// because a new agent's paths differ from claude's; one whose entries overlapped
// would slip past it. This checks the real thing.
//
// If this fails, revisit CredentialFreshness and PutCredential together — make
// the ordering per-agent, or promote per-agent. Do not just update the count.
func TestFreshnessAgentIsTheOnlyFileAuthedAgent(t *testing.T) {
	if len(agentCredentials) != 1 {
		t.Fatalf("agentCredentials has %d agents %v; CredentialFreshness orders pushes by %q alone, "+
			"so a second file-authenticated agent's refresh would be silently discarded "+
			"(see this test's doc comment)", len(agentCredentials), keysOf(agentCredentials), freshnessAgent)
	}
	if _, ok := agentCredentials[freshnessAgent]; !ok {
		t.Fatalf("freshnessAgent %q is not in agentCredentials %v; CredentialFreshness would "+
			"report every credential unreadable and no push could ever be promoted",
			freshnessAgent, keysOf(agentCredentials))
	}
}

func keysOf(m map[string]agentCredential) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}
