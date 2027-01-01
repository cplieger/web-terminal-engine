package terminalapp

import (
	"errors"
	"fmt"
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
