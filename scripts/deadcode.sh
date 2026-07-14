#!/usr/bin/env bash
# Fail if any Go function is completely unreachable — not called from main(),
# and not called from any test either. This is whole-program dead code, which
# golangci-lint's `unused` linter cannot see: `unused` only flags unexported
# symbols unused within their own package, so an exported-but-never-called API,
# a dead method, or an orphaned package all slip straight past it.
#
# Reachability comes from golang.org/x/tools/cmd/deadcode. We run it with
# -test=true so *tests count as callers*: a function that only a test reaches is
# treated as live, not dead. That is deliberate — this gate targets the
# unambiguous case (nothing references it at all). Functions reachable only from
# tests are a separate, judgement-heavy category (relocate to _test.go? delete?
# wire up?) that a blocking gate should not litigate; audit them out-of-band with
#     deadcode -test=false ./...   # everything reachable only from tests
#
# We ignore findings inside _test.go files: unreachable test code is lower-stakes
# and is dominated by interface-satisfaction stubs (a test's fake must implement
# every method of an interface even when a given test calls only a few).
#
# deadcode's version is pinned here rather than in go.mod so this gate does not
# drag its dependency graph into the main module. Mirror the bump policy used for
# golangciVersion in .dagger/main.go.
set -euo pipefail

DEADCODE_VERSION="v0.48.0"

dead="$(go run "golang.org/x/tools/cmd/deadcode@${DEADCODE_VERSION}" -test=true ./... \
  | grep -v '_test\.go:' || true)"

if [ -n "${dead}" ]; then
  echo "::error::dead code — functions unreachable from main() and from every test:" >&2
  printf '%s\n' "${dead}" | sed 's/^/  /' >&2
  echo >&2
  echo "Delete it. If it is genuinely reached (e.g. only ever through an interface" >&2
  echo "value, which deadcode cannot trace), add a test that exercises it — that" >&2
  echo "both documents the call path and clears this gate." >&2
  exit 1
fi

echo "deadcode: no unreachable functions."
