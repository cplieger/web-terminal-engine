package terminalapp

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/cplieger/go/sqlitestore"
)

// Whoever forgot the data folder reads which line to add.
func TestNobodyHasMountedTheDataFolder(t *testing.T) {
	err := error(&notMountedError{fmt.Errorf("%w: /data/live is a part of the container", sqlitestore.ErrNotMounted), "example-terminal", "/data"})
	if !errors.Is(err, sqlitestore.ErrNotMounted) || !strings.Contains(err.Error(), `- "./data:/data"`) {
		t.Errorf("the start ends with %v", err)
	}
}

// A terminal that inherited the version of the image would give it to what is built there.
func TestBuildVersionStaysInTheServer(t *testing.T) {
	for given, want := range map[string]string{"v0.0.1-made-up": "v0.0.1-made-up", "": "dev"} {
		t.Setenv(buildVersion, given)
		got := BuildVersion()
		if left, is := os.LookupEnv(buildVersion); got != want || is {
			t.Errorf("with %q the version is %q, want %q, and %q is left for the terminals: %t", given, got, want, left, is)
		}
	}
}
