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

// The security log takes one line of 256 bytes that can be seen, and the name of a folder can be
// anything: a restore or a move must not fail for that.
func TestALineOfTheSecurityLog(t *testing.T) {
	long := strings.Repeat("é", 200)
	for given, want := range map[string]string{
		"/backups/nas": "/backups/nas", "sauvegardes été": "sauvegardes été", "a\nb": `"a\nb"`, "a\xffb": `"a\xffb"`,
		long: strings.Repeat("é", 126) + "…",
	} {
		if got := oneLine(given); got != want || len(got) > 256 {
			t.Errorf("%q is %q with %d bytes, want %q", given, got, len(got), want)
		}
	}
}
