package repotrigger

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"sort"
)

// HashLen is the number of hex characters kept from a truncated SHA-256 (128
// bits) — enough to make accidental collision negligible while keeping labels
// and DB rows compact.
const HashLen = 32

// Blob is one file at a git tree: its repo-relative path and blob SHA. Using
// blob SHAs (git plumbing) rather than file bytes is canonical, cheap, and
// handles binary files.
type Blob struct {
	Path string
	SHA  string
}

// TriggerHash is the dedup key the repo-watcher supplies: a hash over the
// sorted (path, blob-SHA) set of matched files PLUS the raw config bytes.
//
//   - Sorting makes it order-independent.
//   - Length-prefixing each field makes it collision-safe across path/SHA
//     boundaries (e.g. {"ab",""} vs {"a","b"}).
//   - Folding in specRaw means changing the job command (not just watched
//     files) also produces a new key and re-runs.
//
// A change to any matched file, or to the config, yields a new key; identical
// content yields the same key, so unchanged content never re-runs.
func TriggerHash(matched []Blob, specRaw []byte) string {
	sorted := make([]Blob, len(matched))
	copy(sorted, matched)
	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i].Path != sorted[j].Path {
			return sorted[i].Path < sorted[j].Path
		}
		return sorted[i].SHA < sorted[j].SHA
	})
	h := sha256.New()
	var lenbuf [8]byte
	write := func(b []byte) {
		binary.BigEndian.PutUint64(lenbuf[:], uint64(len(b)))
		h.Write(lenbuf[:])
		h.Write(b)
	}
	for _, b := range sorted {
		write([]byte(b.Path))
		write([]byte(b.SHA))
	}
	write([]byte("spec"))
	write(specRaw)
	sum := h.Sum(nil)
	return hex.EncodeToString(sum)[:HashLen]
}

// ApprovalHash is the operator-pin key: a hash over the exact committed config
// bytes. The operator pins this value to allow the config to run; any edit
// changes it and requires re-approval.
func ApprovalHash(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])[:HashLen]
}
