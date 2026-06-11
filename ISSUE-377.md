## Recommendation: Forgejo

Self-host **Forgejo** as the agentloop-provided forge for users without a GitHub/Codeberg project.

## Rationale

### License
- **Forgejo**: GPLv3+ since v1.20 (Nov 2023). Copyleft prevents the "ship a proprietary fork" risk that motivated the soft-fork from Gitea.
- **Gitea**: MIT, but governed by the for-profit Gitea Ltd. (Lunny Xiao / Commsifter). License grant and CLA history (2022) is why Forgejo exists.
- **Decision**: GPLv3+ aligns better with agentloop's positioning as a tool for users who don't want to depend on a proprietary platform.

### Project health
- **Forgejo**: Stewarded by Codeberg e.V. (non-profit, German association). Federated dev under a DCO, no corporate CLA. Stable release cadence (monthly minor, quarterly LTS). Public roadmap centered on ActivityPub federation.
- **Gitea**: Larger contributor count but concentrated under Gitea Ltd. employees; community/company friction is the structural risk.
- **Decision**: Forgejo's governance better matches a "hosted by me, for users who want out of Big Forge" pitch.

### Integration with agentloop
Codebase already speaks both. README.md:7 references `git-pkgs/forge`; README.md:176 lists Forgejo and Gitea as supported; tracker, webhook, gitcred, and auth packages all branch on forge type (`internal/tracker/tracker.go`, `internal/webhook/webhook.go`, `internal/gitcred/gitcred.go`). Forgejo's API is wire-compatible with Gitea today, so choosing Forgejo costs nothing in integration work — `forgejo-actions` and `gitea-actions` bot IDs are already in the bot allowlist (`internal/config/config.go:43-44`).

### Federation (forward-looking)
Forgejo is investing in ActivityPub federation, which would eventually let agentloop-hosted users open PRs against repos on Codeberg or other Forgejo instances without an account on the agentloop instance. Gitea has no comparable roadmap item.

### Ruled out
- **GitLab CE**: Heavy (Ruby/Rails + Postgres + Redis + Sidekiq + multiple workers), high operational cost for a side-service.
- **Gogs**: Original upstream; small team, slow security response, EOL risk.
- **sr.ht**: Email-driven workflow doesn't match agentloop's PR/label-based loop model (`internal/loop/automerge.go`, `internal/tracker/label_events.go`).
- **OneDev / Pagure / cgit**: Too niche; would require a new forge driver in `git-pkgs/forge`.

## Implementation plan

1. **Decide hosting shape** (one-time):
   - Domain: e.g. `forge.agentloop.example` (TBD by maintainer).
   - Deployment: Forgejo official container, Postgres, persistent volume for `/var/lib/forgejo`. Reuse the existing k8s manifest patterns in `contrib/k8s/agentloop.yaml`.
   - Backups: nightly Postgres dump + repo volume snapshot.

2. **Add docs only — no code changes required** since the forge driver already handles Forgejo:
   - New section in `README.md` after the existing forge-support list (~line 176) titled "Hosted Forgejo instance for users without a forge account", with: signup URL, supported features (issues, PRs, webhooks, agentloop labels), and a pointer to the existing webhook setup steps at `README.md:1225` ("Gitea / Forgejo: Settings → Webhooks → Add webhook → Gitea").
   - Note that the existing `GITEA_TOKEN` env var (`README.md:677`, `README.md:1098`) works against Forgejo — confirm by reading `internal/gitcred/gitcred.go` and update token-precedence docs if Forgejo deserves its own env var.

3. **Verify the existing forge driver against a real Forgejo instance**:
   - Stand up a throwaway Forgejo, run the tracker + webhook + automerge happy paths against it.
   - If anything Gitea-specific breaks on Forgejo (unlikely today, possible as APIs diverge), file follow-up issues against `git-pkgs/forge` rather than forking logic into agentloop.

4. **Operational scope cap for the hosted instance** (to keep the offer sustainable):
   - Invite-only or rate-limited signup.
   - Per-user repo and storage quotas.
   - Document a clear "this is a convenience instance, not a production-grade SaaS" expectation.

## Out of scope for this issue
- Building a new forge driver.
- Migrating any agentloop self-hosting away from GitHub.
- Federation features — track separately once Forgejo's ActivityPub work stabilizes.

## Open questions for reviewer
- Is invite-only acceptable, or do you want open signup with abuse controls?
- Should the hosted instance live under the `agentloop.*` brand or a neutral name (to leave room for swapping the backing software later)?
- Do you want a dedicated `FORGEJO_TOKEN` env var added to the forge driver, or is reusing `GITEA_TOKEN` fine for now?
