package vt

import (
	"strings"
	"testing"
)

// benchHistory is depth rows of 80-column history, half of them the second
// row of a wrapped line: a full row, then the 40 cells its line ends with.
func benchHistory(depth int) []HistoryRow {
	full := []WireRun{{T: strings.Repeat("x", 80), F: wireDefaultColor, B: wireDefaultColor, Uc: wireDefaultColor}}
	rest := []WireRun{{T: strings.Repeat("y", 40), F: wireDefaultColor, B: wireDefaultColor, Uc: wireDefaultColor}}
	rows := make([]HistoryRow, depth)
	for i := range rows {
		if i%2 == 0 {
			rows[i] = HistoryRow{Runs: full, Text: 80}
		} else {
			rows[i] = HistoryRow{Runs: rest, Text: 40, Wrapped: true}
		}
	}
	return rows
}

// BenchmarkResizeHistory re-wraps a history at the terminal package's default
// scrollback depth.
func BenchmarkResizeHistory(b *testing.B) {
	const depth = 100000
	history := benchHistory(depth)
	for _, bc := range []struct {
		name string
		cols int
	}{{"widen", 120}, {"narrow", 60}} {
		b.Run(bc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				s := New(24, 80)
				s.ResizeHistory(24, bc.cols, func() []HistoryRow { return history })
			}
		})
	}
}
