# Contributing

Thanks for helping. AgentLoop is MIT-licensed, and contributions are accepted
under the same license.

## Sign your commits (DCO)

There is no CLA. Instead, every commit needs a `Signed-off-by` line, which
certifies the [Developer Certificate of Origin](https://developercertificate.org/):
that you wrote the change, or otherwise have the right to submit it under
the project's license.

```sh
git commit -s
```

Use your real name and an email address you can be reached at.
AI-assisted changes are welcome. You sign off for them like for any other
change, so read and understand what you submit.

## Before you start

- For anything bigger than a small fix, open an issue first so we can agree
  on the approach.
- Security problems go through a private report, not an issue: see
  [SECURITY.md](SECURITY.md).

## Development

[AGENTS.md](AGENTS.md) holds the coding guidelines, for humans and agents
alike. In short: fail instead of guessing, explicit code over fallbacks,
early returns, small commits.

```sh
./scripts/ensure-env.sh   # once per clone: toolchain via mise, commit hook
task check                # gofmt, go vet, golangci-lint, go test, deadcode, ...
```

`task check` also fails on any function that `main()` cannot reach, so
test-only helpers belong in `_test.go` files.

Run `task check` before you push. CI runs the same gate.

## Pull requests

- Keep a PR to one topic, with a description of what changes and why.
- Add tests for behaviour changes. A test should fail without your change.
- Update the docs (`docs/`, `KUBERNETES.md`) when behaviour or configuration
  changes.
- CI on a PR from a fork runs only after a maintainer approves it.
