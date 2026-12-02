//go:build unix

package terminal

import (
	"bufio"
	"go/build/constraint"
	"os"
	"path/filepath"
	"testing"
)

// Every test file here excludes Windows (CONTRIBUTING.md): Windows CI compiles
// each file without a constraint, and one Unix-only file fails the package.
func TestTestFilesExcludeWindows(t *testing.T) {
	files, err := filepath.Glob("*_test.go")
	if err != nil || len(files) == 0 {
		t.Fatalf("glob = %v, %v", files, err)
	}
	onWindows := func(tag string) bool { return tag == "windows" }
	for _, name := range files {
		f, err := os.Open(name)
		if err != nil {
			t.Fatal(err)
		}
		sc := bufio.NewScanner(f)
		sc.Scan()
		_ = f.Close()
		expr, err := constraint.Parse(sc.Text())
		if err != nil || expr.Eval(onWindows) {
			t.Errorf("%s does not start with a //go:build line that excludes windows", name)
		}
	}
}
