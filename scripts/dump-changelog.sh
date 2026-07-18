#!/usr/bin/env bash
# Emit the last 100 commits as newline-delimited JSON on stdout, one commit
# per line. Consumed by internal/buildinfo/changelog.go via //go:embed.
#
# The container image has no .git tree at runtime (only the vcs.revision the
# Go build stamps into runtime/debug.BuildInfo), so the changelog list has to
# be captured at build time. This runs in the Dockerfile's `build` stage,
# right before `go build`, and writes to internal/buildinfo/changelog.jsonl.
#
# git log -z emits NUL-separated commit records so subject/body content that
# contains newlines, tabs or JSON metacharacters is passed through byte-for-
# byte. jq then reads the whole blob and produces one JSON object per record,
# escaping the strings properly. This avoids the classic --pretty=format
# shell-escaping pitfalls (backslashes in commit bodies, quotes in subjects,
# and so on).
#
# On any failure — shallow checkout without full history, no jq installed,
# no .git at all — write an empty file so the //go:embed line still compiles
# and the UI just shows an empty list.
set -euo pipefail

out="${1:-internal/buildinfo/changelog.jsonl}"

if ! command -v git >/dev/null 2>&1 || ! command -v jq >/dev/null 2>&1; then
    : > "$out"
    exit 0
fi

if ! git rev-parse --git-dir >/dev/null 2>&1; then
    : > "$out"
    exit 0
fi

# Field separator inside one commit record is the ASCII record-separator
# (0x1E). Records themselves are NUL-separated by `git log -z`, so subject or
# body content that happens to contain other control bytes stays unambiguous.
RS=$(printf '\x1e')
fmt="%H${RS}%s${RS}%b${RS}%an${RS}%aI"

# Emit NUL-separated records to a tmp file, then let jq parse the whole
# blob. `git log -100 -z` is safe on shallow clones — it just returns fewer
# commits.
tmp="$(mktemp)"
trap 'rm -f "$tmp"' EXIT
if ! git log -100 -z --pretty=format:"$fmt" > "$tmp" 2>/dev/null; then
    : > "$out"
    exit 0
fi
if [ ! -s "$tmp" ]; then
    : > "$out"
    exit 0
fi

# --raw-input --slurp reads stdin as one JSON string, then we split it on
# NUL to recover the per-commit records and on RS to recover the fields.
# --compact-output emits one JSON object per line (JSONL) so the Go side can
# stream it.
# shellcheck disable=SC2016  # $rs is a jq variable, bound via --arg above
jq --raw-input --slurp --compact-output --arg rs "$RS" '
    split("\u0000")
    | map(select(length > 0))
    | .[]
    | split($rs)
    | select(length >= 5)
    | {sha: .[0], subject: .[1], body: .[2], author: .[3], date: .[4]}
' < "$tmp" > "$out"
