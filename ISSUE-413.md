## Goal

Strip `user:token@` userinfo from every URL the daemon prints, so a credentialed `repoURL` cannot leak via daemon logs.

## Helper

The repo has no general util package, so add a focused one:

`internal/redact/redact.go`
```go
package redact

import "net/url"

// URLCredentials returns raw with any userinfo (user / user:password / token)
// replaced by "***". When raw does not parse as a URL it is returned unchanged.
// Use it at every log / format site that prints a repo, remote, clone or
// webhook-delivery URL — the operator-configured repoURL may carry a token
// (user:token@host).
func URLCredentials(raw string) string {
    u, err := url.Parse(raw)
    if err != nil || u.User == nil {
        if err != nil {
            return raw
        }
        return raw
    }
    u.User = url.User("***")
    return u.String()
}
```

Notes:
- `net/url.Parse` is lenient (it accepts non-URL strings without erroring); the `u.User == nil` short-circuit keeps non-credentialed URLs byte-identical (no normalisation churn in logs).
- `url.User("***")` renders as `***@host`, dropping the password entirely (verified: `url.User` writes only the username; no `:password`).

## Tests — `internal/redact/redact_test.go`

Table-driven, one `t.Run` per row:

| name | in | want |
|---|---|---|
| user_and_password | `https://alice:s3cret@github.com/org/repo` | `https://***@github.com/org/repo` |
| token_only_userinfo | `https://ghp_abc123@github.com/org/repo` | `https://***@github.com/org/repo` |
| no_userinfo | `https://github.com/org/repo` | `https://github.com/org/repo` (unchanged) |
| ssh_url | `git@github.com:org/repo.git` | unchanged (SCP-form is not a URL `net/url` recognises with userinfo) |
| non_url | `not a url at all` | unchanged |
| empty | `""` | `""` |
| path_with_at | `https://github.com/org/repo@v1.0` | unchanged (no userinfo) |

The SSH row pins behaviour (helper is a best-effort cleanup, not an SCP-form parser).

## Call-site updates

Wrap each printed URL with `redact.URLCredentials(...)`. Sites identified by grep:

1. **`mirrors.go:137`** — install-failure log
   `log.Printf("daemon: webhook install for loop %s (%s -> %s): %v", l.Name, redact.URLCredentials(l.Config.RepoURL), redact.URLCredentials(delivery), err)`

2. **`mirrors.go:140`** — install-success log
   `log.Printf("daemon: webhook installed for loop %s: %s -> %s", l.Name, redact.URLCredentials(l.Config.RepoURL), redact.URLCredentials(delivery))`

3. **`internal/tracker/webhook_install.go:45`** — `fmt.Errorf("ensure webhook: parse %q: %w", repoURL, err)`. This err is logged at `mirrors.go:137` via `%v`, so the parse failure path embeds the raw URL. Change to `redact.URLCredentials(repoURL)` (drop `%q` quoting; the redacted form is safe to print bare).

4. **`internal/clone/clone.go:158`** — `fmt.Errorf("git %s: %w\n%s", strings.Join(args, " "), err, ...)`. `freshClone` passes `repoURL` as a positional arg to `git clone … -- <repoURL> <dir>`, so a clone failure (auth error, DNS error) renders the credentialed URL inside the joined args. Walk `args` and apply `redact.URLCredentials` to each element before joining. (Keeps the error readable while sanitising any URL-shaped arg.)

5. **`webhook.go:53`** — CLI command `agentloop webhook info` prints `Repo URL: %s`. Not a daemon log, but the issue explicitly lists "URLs … in `webhook-install` logs … e.g. mirrors.go" — this is operator-visible output that may end up in a terminal recording or paste. Redact for consistency: `fmt.Fprintf(out, "Repo URL:     %s\n", redact.URLCredentials(c.RepoURL))`.

The webui surface (`internal/webui/data.go:400`, `internal/webui/apiv1.go:429`) also exposes `RepoURL` over JSON/HTML — **out of scope** for this issue (the issue is scoped to logs), but worth flagging in the PR description as a separate hardening follow-up.

## Verification

- `go test ./internal/redact/...` — new helper tests pass.
- `go test ./...` — no regressions; existing mirror/webhook tests still match log substrings (none of them assert on the URL portion, verified via the existing `mirrors_test.go` / `webhook_test.go`).
- Manual grep after the change: `grep -nE 'log\..*\b(RepoURL|repoURL|delivery|cloneURL|remoteURL)\b' --include='*.go' -r .` returns no unredacted hit.

## Acceptance mapping

- *No log statement prints a URL that can contain credentials without redaction.* — sites 1–4 above are the only ones grep finds; #5 covered for defence in depth.
- *`go test ./...` passes; new helper is covered by tests.* — table-driven tests above.

## Out of scope (call out in PR description)

- WebUI JSON/HTML exposure of `RepoURL` (`internal/webui/data.go:400`, `apiv1.go:429`, `summary.go:107`) — separate hardening; the UI is auth-gated, logs aren't.
- Redacting tokens that appear elsewhere (env vars, headers) — orthogonal.
- SCP-form SSH URLs (`git@host:org/repo`) — these don't carry tokens in practice.
