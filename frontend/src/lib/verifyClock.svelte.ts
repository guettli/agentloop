// The shared "Verifying…" clock for both code-submit cards.
//
// The daemon holds a submit open for up to claudeAuthCodeTimeout
// (internal/webui/claudeauth.go) while the CLI exchanges the code with
// Anthropic. A bare "Verifying…" reads as hung after ten seconds, which made a
// slow-but-working exchange indistinguishable from one that would never answer
// (#1449). Both cards therefore count the wait and name the budget — from one
// module, so the two cannot drift apart.
export const verifyBudgetSeconds = 90;

export function createVerifyClock() {
  let seconds = $state(0);
  let timer: ReturnType<typeof setInterval> | undefined;

  return {
    // Clamped: the real wall clock is the budget plus the submit itself, and
    // "91s of up to 90s" would read as a bug.
    get label(): string {
      const shown = Math.min(seconds, verifyBudgetSeconds);
      return `Verifying… ${shown}s of up to ${verifyBudgetSeconds}s`;
    },
    start() {
      seconds = 0;
      clearInterval(timer);
      timer = setInterval(() => (seconds += 1), 1000);
    },
    // Must be called from onDestroy too: the card can unmount mid-submit (it is
    // behind a store-driven {#if}, inside a route that navigates away on
    // success), and an interval nobody cleared runs for the life of the tab.
    stop() {
      clearInterval(timer);
      timer = undefined;
    },
  };
}
