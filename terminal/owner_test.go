package terminal_test

import (
	"testing"

	"github.com/cplieger/go/httpwire/httpwiretest"
	"github.com/cplieger/web-terminal-engine/v6/terminalwire"
)

// Every error of this package has a code in the rows of terminalwire, or a reason why
// no caller meets it.
func TestOwner_namesEveryError(t *testing.T) {
	t.Parallel()
	httpwiretest.Sentinels(t, terminalwire.Owner())
}
