package k8s

import (
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestNoHeavyClientGoImports keeps the package opted out of the heavy
// client-go tiers: pulling in the typed clientset (k8s.io/client-go/kubernetes)
// or the streaming/exec helpers (remotecommand, transport/spdy) would roughly
// double the binary and lock us to a single Kubernetes release at a time. The
// in-cluster client deliberately stays hand-rolled JSON-over-HTTPS, and
// NewClientFromKubeconfig is restricted to client-go's tools/clientcmd + rest
// solely so exec-plugin/OIDC auth refresh works.
//
// If a future change legitimately needs one of these packages, lift the rule
// here on purpose with a comment — accidentally importing them should fail
// CI.
func TestNoHeavyClientGoImports(t *testing.T) {
	banned := []string{
		"k8s.io/client-go/kubernetes",
		"k8s.io/client-go/tools/remotecommand",
		"k8s.io/client-go/transport/spdy",
	}

	pkgDir := "."
	entries, err := os.ReadDir(pkgDir)
	if err != nil {
		t.Fatalf("read package dir: %v", err)
	}
	fset := token.NewFileSet()
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".go") {
			continue
		}
		// Allow test files to mention these strings (e.g. this very file).
		if strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}
		path := filepath.Join(pkgDir, e.Name())
		f, err := parser.ParseFile(fset, path, nil, parser.ImportsOnly)
		if err != nil {
			t.Fatalf("parse %s: %v", path, err)
		}
		for _, imp := range f.Imports {
			p := strings.Trim(imp.Path.Value, `"`)
			for _, b := range banned {
				if p == b || strings.HasPrefix(p, b+"/") {
					t.Errorf("%s imports banned client-go package %q — see TestNoHeavyClientGoImports for the rationale", path, p)
				}
			}
		}
	}
}
