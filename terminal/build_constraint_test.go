//go:build unix

package terminal

import (
	"go/build"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// windowsContexts are the Windows ports a CI leg can compile the package for.
var windowsContexts = []string{"386", "amd64", "arm64"}

// buildsOnWindows reports the Windows architectures the go command would
// compile dir/name for, with cgo enabled or disabled.
func buildsOnWindows(t *testing.T, dir, name string) []string {
	t.Helper()
	var archs []string
	for _, arch := range windowsContexts {
		for _, cgo := range []bool{true, false} {
			ctx := build.Default
			ctx.GOOS, ctx.GOARCH, ctx.CgoEnabled = "windows", arch, cgo
			ok, err := ctx.MatchFile(dir, name)
			if err != nil {
				t.Fatalf("MatchFile(%s): %v", name, err)
			}
			if ok {
				archs = append(archs, arch)
				break
			}
		}
	}
	return archs
}

// Every test file here excludes Windows (CONTRIBUTING.md): Windows CI compiles
// each file its constraint admits, and one Unix-only file fails the package.
func TestTestFilesExcludeWindows(t *testing.T) {
	files, err := filepath.Glob("*_test.go")
	if err != nil || len(files) == 0 {
		t.Fatalf("glob = %v, %v", files, err)
	}
	for _, name := range files {
		if archs := buildsOnWindows(t, ".", name); len(archs) > 0 {
			t.Errorf("%s builds for windows/%s", name, strings.Join(archs, ", windows/"))
		}
	}
}

// TestBuildsOnWindows_matchesTheGoCommand: the checker admits a file the go
// command would compile for any Windows port.
func TestBuildsOnWindows_matchesTheGoCommand(t *testing.T) {
	for _, tc := range []struct {
		desc, name, header string
		want               int
	}{
		{"unix", "x_test.go", "//go:build unix\n", 0},
		{"linux and amd64", "x_test.go", "//go:build linux && amd64\n", 0},
		{"windows and amd64", "x_test.go", "//go:build windows && amd64\n", 1},
		{"windows without cgo", "x_test.go", "//go:build windows && !cgo\n", 3},
		{"not linux", "x_test.go", "//go:build !linux\n", 3},
		{"no constraint", "x_test.go", "", 3},
		{"windows file name", "x_windows_test.go", "", 3},
		{"linux file name", "x_linux_test.go", "", 0},
	} {
		t.Run(tc.desc, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, tc.name), []byte(tc.header+"\npackage terminal\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if got := buildsOnWindows(t, dir, tc.name); len(got) != tc.want {
				t.Errorf("builds for windows/%v, want %d ports", got, tc.want)
			}
		})
	}
}
