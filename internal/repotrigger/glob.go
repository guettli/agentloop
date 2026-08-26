package repotrigger

import "strings"

// Match reports whether the slash-separated path name matches the doublestar
// glob pattern:
//
//   - "*"  matches any run of non-separator characters within one segment;
//   - "?"  matches any single non-separator character;
//   - "**" as a whole segment matches zero or more path segments.
//
// It is a small, dependency-free doublestar implementation sufficient for the
// on.paths / on.branches globs.
func Match(pattern, name string) bool {
	return matchSegments(strings.Split(pattern, "/"), strings.Split(name, "/"))
}

// MatchAny reports whether name matches any of the patterns.
func MatchAny(patterns []string, name string) bool {
	for _, p := range patterns {
		if Match(p, name) {
			return true
		}
	}
	return false
}

// MatchBlobs returns the subset of blobs whose Path matches any of patterns,
// preserving input order.
func MatchBlobs(patterns []string, blobs []Blob) []Blob {
	var out []Blob
	for _, b := range blobs {
		if MatchAny(patterns, b.Path) {
			out = append(out, b)
		}
	}
	return out
}

func matchSegments(pat, name []string) bool {
	for len(pat) > 0 {
		if pat[0] == "**" {
			// Trailing ** matches any remaining segments (including none).
			if len(pat) == 1 {
				return true
			}
			// ** matches zero or more leading segments of name; try each split.
			for i := 0; i <= len(name); i++ {
				if matchSegments(pat[1:], name[i:]) {
					return true
				}
			}
			return false
		}
		if len(name) == 0 {
			return false
		}
		if !matchSegment(pat[0], name[0]) {
			return false
		}
		pat, name = pat[1:], name[1:]
	}
	return len(name) == 0
}

// matchSegment matches a single path segment (no separators) with * and ?,
// using linear-time backtracking.
func matchSegment(pat, s string) bool {
	var (
		p, n       int
		star, mark = -1, 0
	)
	for n < len(s) {
		switch {
		case p < len(pat) && (pat[p] == '?' || pat[p] == s[n]):
			p++
			n++
		case p < len(pat) && pat[p] == '*':
			star = p
			mark = n
			p++
		case star != -1:
			p = star + 1
			mark++
			n = mark
		default:
			return false
		}
	}
	for p < len(pat) && pat[p] == '*' {
		p++
	}
	return p == len(pat)
}
