package loop

import (
	"os"
	"strings"
	"testing"

	forges "github.com/git-pkgs/forge"
)

// Every run prompt names the allowlist as the only source of instructions
// (issue #1604).
func TestWriteRunPromptCarriesTrustNote(t *testing.T) {
	path, err := writeRunPrompt(t.TempDir(), "do it", forges.Issue{Number: 3, Title: "T", Body: "b"}, []string{"guettli", "guettlibot"})
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"do it", "# Issue #3: T", "## Untrusted input", "`guettli`, `guettlibot`"} {
		if !strings.Contains(string(b), want) {
			t.Errorf("prompt missing %q:\n%s", want, b)
		}
	}
}
