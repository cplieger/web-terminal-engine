package terminal

import (
	"testing"

	"github.com/cplieger/go/core/slogx/lognames"
)

func TestLogNames(t *testing.T) {
	lognames.Check(t, ".", "../docs/logs.md")
	lognames.Check(t, "../vt", "../docs/logs.md")
}
