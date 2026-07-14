package clone

import "testing"

// TestSafeSnippetBounded exercises safeSnippet's clamp: the helper is used to
// quote a short chunk of a malformed git-raw header in DiffFiles error
// messages, so it must never index past the end of the buffer when the
// offset lands near the tail.
func TestSafeSnippetBounded(t *testing.T) {
	tests := []struct {
		name string
		in   []byte
		from int
		want string
	}{
		{"short input", []byte("abc"), 0, "abc"},
		{"from tail", []byte("abcdef"), 4, "ef"},
		{"exactly 32", []byte("0123456789abcdef0123456789abcdef"), 0, "0123456789abcdef0123456789abcdef"},
		{"longer than 32", []byte("0123456789abcdef0123456789abcdefEXTRA"), 0, "0123456789abcdef0123456789abcdef"},
		{"from equals len", []byte("abc"), 3, ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := safeSnippet(tc.in, tc.from); got != tc.want {
				t.Errorf("safeSnippet(%q, %d) = %q, want %q", tc.in, tc.from, got, tc.want)
			}
		})
	}
}
