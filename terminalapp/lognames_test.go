package terminalapp

import (
	"testing"

	"github.com/cplieger/go/core/slogx/lognames"
)

func TestLogNames(t *testing.T) { lognames.Check(t, ".", "../docs/logs.md") }
