package terminal

import (
	"testing"

	"github.com/cplieger/go/core/slogx/lognames"
)

func TestLogNames(t *testing.T) {
	const page = "../docs/logs.md"
	lognames.Check(t, ".", page)
	lognames.Check(t, "../vt", page)
}
