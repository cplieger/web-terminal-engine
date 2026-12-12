package vt

// HistoryRow is one main-screen row that scrolled into history: its wire runs
// and what a width change needs to lay it out again.
type HistoryRow struct {
	Runs []WireRun
	// Text is how many leading cells of the row are line text. Cells past it
	// on a line's last row are paint, and a row the next row continues drops
	// the pad autowrap left before a wide character that did not fit. The runs
	// may hold fewer cells (a trimmed written blank); the missing ones are
	// default blanks.
	Text uint16
	// Wrapped reports that the row soft-wraps from the row before it, set only
	// by autowrap; a row without it starts a logical line.
	Wrapped bool
}

// historyTextLen is HistoryRow.Text for row: up to its last text cell, or, when
// the next row continues it, the whole row bar a trailing wide-character pad.
func historyTextLen(row []Cell, continuesBelow bool) uint16 {
	n := len(row)
	switch {
	case !continuesBelow:
		n = contentLen(row)
	case n > 0 && row[n-1].widePad:
		n--
	}
	return uint16(n) // #nosec G115 -- a row is at most maxDimension cells
}
