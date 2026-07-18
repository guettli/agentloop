package buildinfo

import (
	"bufio"
	"bytes"
	_ "embed"
	"encoding/json"
	"regexp"
	"strconv"
	"sync"
)

// RepoURL is the canonical GitHub URL for this project. Used by the Web UI's
// changelog to build per-commit diff links and PR links; hardcoded here because
// there is only one upstream repo and the alternative — plumbing it through
// configuration for something that never varies — is pure ceremony.
const RepoURL = "https://github.com/guettli/agentloop"

// changelogRaw is the newline-delimited JSON dump produced by
// scripts/dump-changelog.sh in the Dockerfile's build stage. Kept as bytes so
// callers can parse it lazily on first Changelog() call. A plain `go build`
// outside the Docker image ships the tracked empty placeholder, in which case
// Changelog() returns an empty slice.
//
//go:embed changelog.jsonl
var changelogRaw []byte

// ChangelogEntry is one entry in the embedded changelog. PR is populated
// when the subject ends with `(#N)` — the shape of a squash-merged pull
// request commit — so the UI can render a direct PR link alongside the
// commit diff.
type ChangelogEntry struct {
	SHA     string `json:"sha"`
	Subject string `json:"subject"`
	Body    string `json:"body"`
	Author  string `json:"author"`
	Date    string `json:"date"`
	PR      int    `json:"pr,omitempty"`
}

// prTrailerRE matches the trailing `(#N)` that git records for squash-merged
// pull requests. The Web UI treats it as the merged PR number.
var prTrailerRE = regexp.MustCompile(`\(#(\d+)\)\s*$`)

var (
	changelogOnce sync.Once
	changelog     []ChangelogEntry
)

// Changelog returns the parsed changelog embedded at build time (up to 100
// commits, newest first). An empty return value means either the build ran
// outside a git checkout or the dump script failed — both are treated as
// "no changelog available" rather than as errors.
func Changelog() []ChangelogEntry {
	changelogOnce.Do(func() {
		changelog = parseChangelog(changelogRaw)
	})
	return changelog
}

// parseChangelog is the pure parser, exposed to the test suite so it can feed
// fixture bytes without touching the //go:embed.
//
// The input is JSONL (one JSON object per line) as produced by
// scripts/dump-changelog.sh. Line-oriented parsing means a single malformed
// line drops one entry rather than skipping the rest of the feed, and a
// bufio.Scanner terminates cleanly on decode errors (json.Decoder does not
// advance on a decode failure, so it would loop forever on bad input).
func parseChangelog(raw []byte) []ChangelogEntry {
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}
	scanner := bufio.NewScanner(bytes.NewReader(raw))
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	out := make([]ChangelogEntry, 0, 100)
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		var c ChangelogEntry
		if err := json.Unmarshal(line, &c); err != nil {
			continue
		}
		if c.SHA == "" {
			continue
		}
		if m := prTrailerRE.FindStringSubmatch(c.Subject); m != nil {
			if n, err := strconv.Atoi(m[1]); err == nil {
				c.PR = n
			}
		}
		out = append(out, c)
	}
	return out
}
