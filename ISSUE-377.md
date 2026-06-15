## Status: Issue and plan PR closed by maintainer

Both the originating issue (#377) and the prior plan PR (#383) were closed by @guettlibot as part of backlog cleanup ("stale or stuck … or deferred/'later' backlog"). No implementation work should proceed.

This file exists only because agentloop re-ran on the closed issue. If the maintainer reopens #377, the recommendation below stands; otherwise treat this plan as a no-op.

---

## Standing recommendation (if reopened): Forgejo

Self-host **Forgejo** for users who do not have a GitHub or Codeberg project.

### Why Forgejo over the alternatives

- **License** — GPLv3+ (since v1.20). Copyleft prevents the "proprietary fork" risk that triggered the Forgejo soft-fork. Gitea is MIT but governed by the for-profit Gitea Ltd. with a corporate CLA. Forgejo's license aligns better with agentloop's user-sovereignty positioning.
- **Governance / health** — Stewarded by the non-profit Codeberg e.V., DCO-based, no corporate CLA. Monthly minor + quarterly LTS cadence. Gitea has more contributors on paper but concentrated under one company; community/company friction is the structural risk.
- **Integration cost** — Zero new driver work. `git-pkgs/forge` already speaks the Gitea API, which Forgejo is wire-compatible with. `internal/config/config.go:43-44` already lists `forgejo-actions` and `gitea-actions` in the bot allowlist; `README.md:176` and `README.md:1225` already document Forgejo as supported. `GITEA_TOKEN` (README.md:677, README.md:1098) works against Forgejo.
- **Federation** — Forgejo is investing in ActivityPub federation, which would eventually let agentloop-hosted users open PRs against external Forgejo/Codeberg repos. Gitea has no comparable roadmap item.

### Ruled out

- **GitLab CE** — Heavy stack (Ruby/Rails + Postgres + Redis + Sidekiq), operationally expensive for a side-service.
- **Gogs** — Original upstream; small team, slow security response, EOL risk.
- **sr.ht** — Email-driven workflow doesn't match agentloop's PR/label-based loop model (`internal/loop/automerge.go`, `internal/tracker/label_events.go`).
- **OneDev / Pagure / cgit** — Would require a new forge driver in `git-pkgs/forge`.

### Implementation outline (only if reopened)

1. **Hosting shape** — Forgejo official container + Postgres + persistent volume, mirroring the patterns in `contrib/k8s/agentloop.yaml`. Nightly Postgres dump + repo volume snapshot.
2. **Docs only — no code changes** since the forge driver already handles Forgejo:
   - Add a section to `README.md` after the forge-support list (~line 176) titled "Hosted Forgejo instance for users without a forge account": signup URL, supported features, and a pointer to the existing webhook setup at `README.md:1225`.
   - Confirm `GITEA_TOKEN` precedence still applies (`internal/gitcred/gitcred.go`) and update token docs if Forgejo deserves its own env var.
3. **Verification** — Stand up a throwaway Forgejo, run tracker + webhook + automerge happy paths. File any Gitea-vs-Forgejo divergences against `git-pkgs/forge`, not into agentloop.
4. **Operational caps** — Invite-only or rate-limited signup; per-user repo/storage quotas; document this as a convenience instance, not production SaaS.

### Open questions (if reopened)

- Invite-only or open signup with abuse controls?
- Brand under `agentloop.*` or a neutral name (to leave room for swapping the backing software later)?
- Add a dedicated `FORGEJO_TOKEN` env var or keep reusing `GITEA_TOKEN`?
