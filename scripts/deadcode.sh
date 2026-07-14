#!/usr/bin/env bash
# Fail if any Go function is unreachable from the agentloop binary's main().
#
# agentloop is a binary, not a library: nothing imports it, so there is no
# "exported API for downstream consumers" to excuse an uncalled function. If
# main() cannot reach it, it is dead — even if a test calls it. A test that
# exercises a function nothing ships is not coverage, it is dead code with a
# test stapled to it.
#
# That is why this runs with -test=false: tests are NOT roots. Test-only helpers
# therefore belong in _test.go files, where this gate does not look (with
# -test=false, deadcode does not load test files at all). Putting them there is
# the fix, not an exemption — it is also simply where they belong.
#
# This catches a class golangci-lint's `unused` linter cannot see: `unused` only
# flags unexported symbols unused within their own package, so an
# exported-but-never-called API, a dead method, or an entirely orphaned package
# all sail straight past it.
#
# deadcode's version is pinned here rather than in go.mod so this gate does not
# drag its dependency graph into the main module. Mirror the bump policy used
# for golangciVersion in .dagger/main.go.
set -euo pipefail

DEADCODE_VERSION="v0.48.0"

# TEMPORARY EXCLUSION — internal/chat is work in progress (#745). The Store is
# complete and tested, but the chat-server runner that drives it from main() has
# not landed yet, so the whole package reads as unreachable. Delete this
# exclusion (and the grep below) the moment #745 wires the runner up; the gate
# will then hold chat to the same standard as everything else.
EXCLUDE='^internal/chat/'

dead="$(go run "golang.org/x/tools/cmd/deadcode@${DEADCODE_VERSION}" -test=false ./... \
  | grep -vE "${EXCLUDE}" || true)"

if [ -n "${dead}" ]; then
  echo "::error::dead code — functions unreachable from main():" >&2
  printf '%s\n' "${dead}" | sed 's/^/  /' >&2
  cat >&2 <<'MSG'

Fix it one of these ways:
  * Nothing uses it            -> delete it (and any test that only propped it up).
  * Only tests use it          -> move it into a _test.go file, where it belongs.
  * A test in ANOTHER package  -> give that package its own local fake/stub in its
    needs it as a fake/helper     own _test.go, rather than shipping one.
  * It is genuinely called     -> deadcode cannot trace calls made through an
    only via an interface         interface value; wire it so main() reaches it.
MSG
  exit 1
fi

echo "deadcode: no unreachable functions."
