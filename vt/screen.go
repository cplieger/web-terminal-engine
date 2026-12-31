// Package vt is the VT screen emulator behind the terminal package. A [Screen]
// is a rows by cols cell grid that the program's output updates one byte at a
// time, and lines that scroll off the top are captured as scrollback.
//
// [New] builds a Screen and [Screen.Write] feeds it PTY output; its accessors
// read the grid, cursor, modes, title and per-row style runs ([WireRun]).
//
// Supported OSC sequences: titles (0, 1, 2), palette and special colors (4, 5,
// 104, 105), hyperlinks (8), notifications and progress (9), theme colors (10
// to 19, 110 to 119), the clipboard (52) and program status (7501). Of OSC 133
// only mark A acts, ending unfinished OSC 7501 records; others are ignored.
// [Screen.AllowScreenReport] and [Screen.ProgramReads] name the queries that are
// not always answered, title and color queries among them. docs/non-goals.md lists
// what is left out on purpose.
//
// The screen buffer derives from github.com/tonistiigi/vt100 (MIT license).
package vt

import (
	"math"
	"slices"
	"strings"
	"time"
)

// Screen is a minimal VT100 screen buffer with SGR support. Construction
// through New is mandatory: the zero Screen has no cell grid and its methods
// index out of range.
type Screen struct {
	// ProgramReads says whether the program in front takes every key for itself, so that
	// an answer cannot stand at a shell's prompt. It is asked at the first query in a
	// Write that depends on it. While it says so, colors, the secondary device attributes,
	// the macro space and every query with an answer in DCS form are answered also with
	// AllowScreenReport off. Titles, the clipboard and checksums never are. nil never says
	// so.
	ProgramReads    func() bool
	FlushHoldUntil  time.Time
	ansiModeState   map[int]bool
	paletteOverride map[uint8]int32
	dynColors       map[int]int32
	specialColors   map[int]int32
	// program belongs to the terminal, not to a screen buffer: of the resets,
	// only RIS reaches it.
	program         programStatus
	decModeState    map[int]bool
	savedModeValues map[int]bool
	// Title is the window title a program set with OSC 0 or 2, without any
	// rune textsafe.IsUnsafeSingleLine refuses.
	Title     string
	iconTitle string
	hyperlink string
	// Notification holds the last OSC 9 desktop-notification message (ESC ] 9 ;
	// <text>), without any rune textsafe.IsUnsafeSingleLine refuses, and
	// length-clamped. The engine stays generic and does not interpret the
	// text; a consumer's status classifier maps it (see NotificationSeq for
	// edge detection).
	Notification string
	tabStops     []bool
	// Drained holds the main-screen lines scrolled off since the last
	// DrainScrollback, all of them main-screen history: alternate-screen rows
	// never enter it. A scrollback erase (ED 3, RIS) drops it, and
	// ResizeHistory moves its rows into HistoryLayout.Rows.
	Drained []HistoryRow
	Cells   [][]Cell
	// wrapped[y] marks row y as a soft-wrap continuation of row y-1. A width
	// change joins rows on it (reflow.go) and the autolinker chains them, so a
	// stale true merges unrelated lines: every site that moves whole rows moves
	// it, and an erase that cuts the chain clears it (unlinkReplaced).
	wrapped []bool
	// drainTail retains the text of the most recently drained (scrolled-off)
	// rows while the row now at the top of the screen still continues them,
	// so a URL chain that straddles the scrollback boundary can still be
	// joined when stamping live rows and later drains. nil when the top row
	// starts its own chain. Bounded to maxAutolinkRows-1 entries. Main screen
	// only, like Drained.
	drainTail []string
	// pendingClipboard holds an OSC 52 copy payload queued for the consumer;
	// drained atomically via TakeClipboard.
	pendingClipboard []byte
	selectionData    []byte
	// response holds bytes the emulator queued for the APPLICATION (query
	// replies: DA, DSR, DECRQSS, XTGETTCAP, kitty progressive-enhancement
	// queries, …); drained atomically via TakeResponse and written back to
	// the PTY by the consumer.
	response []byte
	// resumeReports holds OSC 7577 report bodies queued for the consumer;
	// drained via TakeProgramResumeReports.
	resumeReports []string
	// resumeHeld is an OSC 7577 body ended by ESC, held until the next byte
	// shows whether the ESC began ST; nil when none is held.
	resumeHeld *string
	// sound holds the DECPS notes queued for the consumer, at most
	// maxQueuedNotes; drained via TakeSound.
	sound      []SoundNote
	titleStack []titleEntry
	// mainKbd/altKbd hold the kitty keyboard-protocol flags and push/pop stack
	// for the main and alternate screens respectively (see kitty.go). They are
	// independent per the spec; activeKbd() selects by InAltScreen.
	mainKbd kbdProtocol
	altKbd  kbdProtocol
	altScreenState
	ParserState
	CursorState
	linesPerScreen   int
	scrollTop        int
	conformanceLevel int
	linesPerPage     int
	scrollBottom     int
	leftMargin       int
	rightMargin      int
	Height           int
	Width            int
	// resumeQueued is the OSC payload bytes resumeReports holds.
	resumeQueued int
	// Progress holds the last ConEmu OSC 9;4 progress state: -1 when none has
	// been seen, else the state (0 off, 1 value, 2 error, 3 indeterminate,
	// 4 paused). Set only by an OSC 9;4 sequence; a program that never emits
	// one leaves it at -1.
	Progress int
	// ProgressValue is the last OSC 9;4 percentage, clamped to 0-100, or -1
	// when the state carried none: no percentage is not 0%.
	ProgressValue int
	// NotificationSeq rises each time a new OSC 9 notification is captured,
	// so a reader (the status layer) detects a fresh notification even when the
	// message text repeats. Starts at 0 (no notification seen). It shares its
	// counter with ProgramReportSeq.
	NotificationSeq uint64
	// FocusEnableSeq counts DEC 1004 off-to-on transitions, so a reader that
	// samples FocusReporting once per Write still sees a disable and re-enable
	// inside it.
	FocusEnableSeq uint64
	// minContrast is the minimum WCAG contrast ratio enforced between a run's
	// text and its background (contrast.go). 1 disables the floor and is the
	// default; WithMinimumContrast raises it. Sits between two 8-byte-aligned
	// fields on purpose: theme's 12 bytes pack against lastPrintedRune below it,
	// so placing this float64 after theme would cost 8 bytes of padding.
	minContrast float64
	// theme holds the default fg/bg/cursor colors reported by OSC 10/11/12 and
	// restored by OSC 110/111/112. Configurable via WithTheme; DefaultTheme()
	// otherwise.
	theme            Theme
	lastPrintedRune  rune
	lastPrintedX     int
	leftOut          bool // the last character found no room (takeWrap)
	MouseMode        uint16
	lastPrintedStyle Style
	charsetState
	OriginMode      bool
	wrapScroll      bool
	noClearOnColumn bool
	titleSetHex     bool
	titleQueryHex   bool
	CursorBlink     bool
	AutoWrap        bool
	CursorStyle     uint8
	// bellRing / scrollbackCleared / paletteChanged are one-shot events
	// (BEL received, ED3 erased the scrollback, OSC 4/104 recolored the
	// palette) drained atomically via their Take* methods.
	bellRing          bool
	scrollbackCleared bool
	// clipboardRefused is set by an OSC 52 over MaxOSC52Len; it and
	// pendingClipboard are never both set. A later copy or refusal replaces
	// the one still waiting; an empty or non-base64 payload (a clear) changes
	// neither.
	clipboardRefused bool
	MouseSGR         bool
	FocusReporting   bool
	AppKeypad        bool
	ReverseVideo     bool
	pendingWrap      bool
	AppCursorKeys    bool
	InsertMode       bool
	LRMarginMode     bool
	MousePixels      bool
	LineFeedNewLine  bool
	ReverseWrap      bool
	curIsoProtected  bool
	CursorHidden     bool
	BracketedPaste   bool
	allow80To132     bool
	curProtected     bool
	moreFix          bool
	// AllowScreenReport turns on the replies that put a title, an icon label, a
	// color, the OSC 52 selection, the secondary device attributes, the macro
	// space or an answer in DCS form into the program's input. Set it only when
	// all output comes from a trusted program: any shown text can ask for them,
	// and a shell can act on them (docs/security-model.md). ProgramReads turns on a
	// part of them where no shell can.
	AllowScreenReport bool
	readsAsked        bool
	reads             bool
	paletteChanged    bool
	programResume     bool
}

// TakeResponse returns the bytes the emulator queued for the application
// (query replies such as DA, DSR, DECRQSS, XTGETTCAP) and clears the queue.
// One-shot drain: the caller owns the returned slice and writes it back to
// the PTY. Callers must serialize access to the Screen (one mutex-guarded
// owner), as with every other Screen method.
func (s *Screen) TakeResponse() []byte {
	r := s.response
	s.response = nil
	return r
}

// TakeClipboard returns an OSC 52 copy payload queued since the last take
// (nil when none) and clears it. The consumer forwards it to the system
// clipboard (the terminal package emits it as a clipboard wire frame).
func (s *Screen) TakeClipboard() []byte {
	c := s.pendingClipboard
	s.pendingClipboard = nil
	return c
}

// TakeClipboardRefused reports whether an OSC 52 copy over MaxOSC52Len arrived
// since the last take, with no later copy replacing it, and clears the flag.
// The consumer tells the user the copy did not reach the clipboard (the
// terminal package emits it as a clipboardRefused wire frame).
func (s *Screen) TakeClipboardRefused() bool {
	r := s.clipboardRefused
	s.clipboardRefused = false
	return r
}

// TakeBell reports whether BEL was received since the last take, clearing
// the flag. The consumer typically forwards it as a one-frame bell signal.
func (s *Screen) TakeBell() bool {
	b := s.bellRing
	s.bellRing = false
	return b
}

// TakeScrollbackCleared reports whether the application erased the
// scrollback (ED3 / RIS) since the last take, clearing the flag. The
// consumer discards its retained history to match a real terminal.
func (s *Screen) TakeScrollbackCleared() bool {
	c := s.scrollbackCleared
	s.scrollbackCleared = false
	return c
}

// TakePaletteChanged reports whether OSC 4/104 (or a special-color set/reset)
// changed the palette since the last take, clearing the flag. The consumer
// schedules a full repaint so already-drawn cells re-resolve through the new
// palette.
func (s *Screen) TakePaletteChanged() bool {
	p := s.paletteChanged
	s.paletteChanged = false
	return p
}

// savedCursor is the full state DECSC/DECRC (and DEC mode 1048) preserve:
// position, SGR, charsets, origin/autowrap modes, the deferred-wrap flag, and
// the DECSCA protection attribute. xterm keeps a separate slot for the main and
// alternate screens (see savedSlot).
type savedCursor struct {
	style       Style
	charsets    [4]charset
	x           int
	y           int
	gl          uint8
	origin      bool
	pendingWrap bool
	protected   bool
	valid       bool
}

// CursorState holds the cursor position, the per-screen saved cursors
// (DECSC/DECRC), and the current SGR style. Embedded in Screen.
type CursorState struct {
	style     Style
	mainSaved savedCursor
	altSaved  savedCursor
	curY      int
	curX      int
}

// altScreenState holds alt-screen save/restore state. Embedded in Screen.
type altScreenState struct {
	savedMainCells [][]Cell
	// savedMainWrapped mirrors savedMainCells for the per-row soft-wrap
	// flags, so main-screen wrap chains survive an alt-screen session.
	savedMainWrapped []bool
	// altCells is the persistent alternate-screen buffer. It survives across
	// switches so re-entering via mode 47 shows the prior contents; modes 1047
	// and 1049 clear it (on exit / on enter respectively). While InAltScreen is
	// true it aliases s.Cells. nil until the alt screen is first entered.
	altCells              [][]Cell
	savedMainCurX         int
	savedMainCurY         int
	savedMainScrollTop    int
	savedMainScrollBottom int
	savedMainStyle        Style
	// InAltScreen indicates the alternate screen buffer is active.
	InAltScreen          bool
	savedMainPendingWrap bool
}

// answers reports whether a query is answered whose answer a shell could act on.
// ProgramReads is asked once in a Write, since shown text can hold thousands of queries.
func (s *Screen) answers() bool {
	if s.AllowScreenReport {
		return true
	}
	if !s.readsAsked {
		s.readsAsked, s.reads = true, s.ProgramReads != nil && s.ProgramReads()
	}
	return s.reads
}

// Option configures a Screen at construction time. Pass options to New.
type Option func(*Screen)

// WithTheme sets the default foreground, background, and cursor colors, which
// OSC 110/111/112 restore and which OSC 10/11/12 queries report. Consumers should
// pass their real rendering colors. Defaults to DefaultTheme.
func WithTheme(t Theme) Option {
	return func(s *Screen) { s.theme = t }
}

// DefaultTheme is the built-in dark color scheme (light-grey text on a black
// background), used when no WithTheme option is given.
func DefaultTheme() Theme {
	return Theme{
		Foreground: RGB(0xdd, 0xde, 0xe1),
		Background: RGB(0x00, 0x00, 0x00),
		Cursor:     RGB(0xdd, 0xde, 0xe1),
	}
}

// MinimumContrastOff disables the minimum-contrast floor. It is the default, so
// the engine renders exactly the palette entry an application selected.
const MinimumContrastOff = 1.0

// WithMinimumContrast sets a floor on the WCAG contrast ratio between a run's
// text and its background. A foreground below the floor blends toward white or
// black until it reaches it (contrast.go); backgrounds and a DEFAULT foreground
// (owned by the client's CSS) are never changed.
//
// Clamped to 1..21; 1, the default, is off, as in xterm.js. 4.5 is the WCAG
// AA floor for body text. It complements a suitable palette, covering OSC 4
// overrides, the 256-color cube's dark corners and truecolor.
func WithMinimumContrast(ratio float64) Option {
	return func(s *Screen) {
		if math.IsNaN(ratio) {
			s.minContrast = MinimumContrastOff
			return
		}
		s.minContrast = math.Min(21, math.Max(MinimumContrastOff, ratio))
	}
}

// maxDimension caps the rows and the cols of every Screen. The grid is
// allocated eagerly (rows*cols Cells, again for the saved main buffer while the
// alt screen is up), so a caller-supplied size is a memory bound: 65535x65535
// is ~4.3e9 Cells. 1000 sits far above any real display.
const maxDimension = 1000

// capDimension bounds n to maxDimension. It is a comparison rather than min()
// because CodeQL's go/uncontrolled-allocation-size only accepts a relational
// guard as a bound (AllocationSizeCheckBarrier in
// https://github.com/github/codeql/blob/main/go/ql/lib/semmle/go/security/AllocationSizeOverflowCustomizations.qll).
func capDimension(n int) int {
	if n <= maxDimension {
		return n
	}
	return maxDimension
}

// New creates a screen buffer of the given dimensions, each capped at 1000.
// Optional behavior (e.g. the reported color theme) is configured via
// functional Option values.
func New(rows, cols int, opts ...Option) *Screen {
	rows, cols = capDimension(rows), capDimension(cols)
	s := &Screen{Height: rows, Width: cols, Cells: make([][]Cell, rows), wrapped: make([]bool, rows), scrollTop: 0, scrollBottom: rows - 1, rightMargin: cols - 1, conformanceLevel: 65, AutoWrap: true, CursorBlink: true, theme: DefaultTheme(), minContrast: MinimumContrastOff}
	s.singleShft = -1
	s.Progress = progressAbsent      // no OSC 9;4 progress seen yet
	s.ProgressValue = progressAbsent // no OSC 9;4 percentage seen yet (absent/unknown)
	for i := range s.Cells {
		s.Cells[i] = makeRow(cols, Color{})
	}
	for _, o := range opts {
		if o != nil {
			o(s)
		}
	}
	return s
}

// Write processes raw PTY output one byte at a time, updating the screen buffer.
func (s *Screen) Write(dt []byte) (int, error) {
	s.readsAsked = false
	for _, b := range dt {
		s.feed(b)
	}
	return len(dt), nil
}

// DrainScrollback returns and clears accumulated scrolled-off lines.
func (s *Screen) DrainScrollback() []HistoryRow {
	d := s.Drained
	s.dropDrained()
	return d
}

func (s *Screen) dropDrained() {
	s.Drained = nil
}

// MainScreenText returns the main screen as plain text, one string per row,
// with wrapped[y] reporting whether row y soft-wraps from row y-1. While the
// alternate screen is active it reads the saved main screen beneath it.
// Wide-character spacer cells are dropped, and trailing blanks are trimmed
// except on a row the next row wraps from, where they are part of the line.
func (s *Screen) MainScreenText() (rows []string, wrapped []bool) {
	cells, flags := s.Cells, s.wrapped
	if s.InAltScreen && s.savedMainCells != nil {
		cells, flags = s.savedMainCells, s.savedMainWrapped
	}
	rows = make([]string, len(cells))
	wrapped = make([]bool, len(cells))
	copy(wrapped, flags)
	var buf strings.Builder
	for y, row := range cells {
		buf.Reset()
		for _, cell := range row {
			if cell.Ch != 0 {
				buf.WriteRune(cell.Ch)
				cell.writeCombining(&buf)
			}
		}
		text := buf.String()
		if y+1 >= len(wrapped) || !wrapped[y+1] {
			text = strings.TrimRight(text, " ")
		}
		rows[y] = text
	}
	return rows, wrapped
}

// HoldFlush asks the flush loop to skip flushing until the given time, for
// DEC 2026 synchronized output. A later call extends the hold, never shortens it.
func (s *Screen) HoldFlush(until time.Time) {
	if until.After(s.FlushHoldUntil) {
		s.FlushHoldUntil = until
	}
}

// ReleaseFlush clears any pending flush hold (called on CSI ?2026l).
func (s *Screen) ReleaseFlush() {
	s.FlushHoldUntil = time.Time{}
}

// IsFlushHeld reports whether the flush gate is currently held.
func (s *Screen) IsFlushHeld() bool {
	return time.Now().Before(s.FlushHoldUntil)
}

// CursorPos returns the current cursor row and column (0-indexed).
func (s *Screen) CursorPos() (row, col int) {
	return s.curY, s.curX
}

// Resize adjusts the screen dimensions, keeping its content and leaving
// history as it is (ResizeHistory re-wraps both). A width change re-wraps the
// main screen's soft-wrapped lines, beneath the alternate screen too, with the
// cursor and the main DECSC slot. A main screen taller than the new height
// gives up blank rows below the cursor, then sends top rows to Drained, the
// cursor's too when it and the rows below do not fit; the saved main screen
// keeps every row until the alternate screen, never reflowed nor drained,
// exits. Each dimension is clamped to 1..1000.
func (s *Screen) Resize(rows, cols int) {
	cols = capDimension(max(cols, 1))
	rows = capDimension(max(rows, 1))
	widthChanged := cols != s.Width
	switch {
	case s.InAltScreen:
		s.resizeHeight(rows)
		s.resizeAltWidth(cols)
	case widthChanged || rows != s.Height:
		g := s.mainGrid()
		g.relayout(cols)
		s.reflowMain(&g, rows, cols)
	}
	s.settleResize(widthChanged, cols)
	s.resizeSavedMain(rows, cols)
}

// settleResize fits the tab stops, the cursor, the scroll region and the
// margins to a screen just resized to s.Height by s.Width.
func (s *Screen) settleResize(widthChanged bool, cols int) {
	if widthChanged {
		s.resizeTabStops(cols)
	}
	if s.curY >= s.Height {
		s.curY = s.Height - 1
	}
	if s.curX >= s.Width {
		s.curX = s.Width - 1
	}
	// Reset scroll region to full screen on resize.
	s.scrollTop = 0
	s.scrollBottom = s.Height - 1
	// Reset the left/right margins to the full width; a dimension change
	// invalidates any DECSLRM box (xterm does the same on DECCOLM).
	s.leftMargin = 0
	s.rightMargin = s.Width - 1
	// Deliberately not clearing cells or resetting the cursor here: the host
	// application's SIGWINCH redraw overwrites cells in place, while clearing
	// causes a visible "blank screen + cursor at top-left" flash on every
	// keyboard transition.
}

// resizeHeight adjusts the alternate screen to the new row count. Growth adds
// rows on top and moves the cursor with the content until the program's
// SIGWINCH repaint; shrinking drops rows from the bottom.
func (s *Screen) resizeHeight(rows int) {
	if rows > s.Height {
		grow := rows - s.Height
		newRows := make([][]Cell, grow, grow+s.Height)
		for i := range newRows {
			newRows[i] = makeRow(s.Width, Color{})
		}
		s.Cells = append(newRows, s.Cells...)
		s.wrapped = append(make([]bool, grow), s.wrapped...)
		s.curY += grow
		s.Height = rows
	}
	if rows < s.Height {
		s.Cells = s.Cells[:rows]
		s.wrapped = s.wrapped[:rows]
		s.Height = rows
	}
}

// resizeAltWidth cuts or pads each alternate-screen row, since a full-screen
// program repaints its own rows on SIGWINCH. A wide character the cut leaves
// in the last column is marked cut off, as one written there is, and a
// widening gives a cut-off one its right half back.
func (s *Screen) resizeAltWidth(cols int) {
	if cols == s.Width {
		return
	}
	for i := range s.Cells {
		old := s.Cells[i]
		s.Cells[i] = makeRow(cols, Color{})
		copy(s.Cells[i], old)
		last := len(old) - 1
		switch row := s.Cells[i]; {
		case cols < len(old) && old[cols].Ch == 0 && old[cols-1].Ch != 0:
			row[cols-1].wideCut = true
		case cols > len(old) && old[last].wideCut:
			half := old[last]
			half.Ch, half.combining, half.wideCut = 0, [maxCombining]rune{}, false
			row[last].wideCut = false
			row[len(old)] = half
		}
	}
	s.Width = cols
}

// resizeTabStops keeps the tab stops set and extends them with the default
// every-8 pattern for newly exposed columns.
func (s *Screen) resizeTabStops(cols int) {
	// nil-as-lazy, NOT len==0: nil means "default stops, computed on demand",
	// while an EMPTY non-nil array is an explicit all-cleared configuration
	// that must still be rebuilt to len == Width for nextTabStop's scan to
	// index safely (TestResizeTabStopsGrow pins this boundary).
	if s.tabStops == nil {
		return
	}
	newStops := make([]bool, cols)
	copy(newStops, s.tabStops)
	for i := len(s.tabStops); i < cols; i++ {
		if i > 0 && i%8 == 0 {
			newStops[i] = true
		}
	}
	s.tabStops = newStops
}

func (s *Screen) mainGrid() reflowGrid {
	g := reflowGrid{cells: s.Cells, wrapped: s.wrapped, cursor: gridPoint{y: s.curY, x: s.curX, pendingWrap: s.pendingWrap}}
	s.addMainSaved(&g)
	return g
}

// addMainSaved adds the main screen's DECSC slot to g, the main screen or the
// one saved beneath the alternate screen.
func (s *Screen) addMainSaved(g *reflowGrid) {
	m := s.mainSaved
	g.saved, g.hasSaved = gridPoint{y: m.y, x: m.x, pendingWrap: m.pendingWrap}, m.valid
}

// takeMainSaved moves the main screen's DECSC slot to its place in g. It is
// not moved with rows that later leave for scrollback, as a save point stays
// put while output scrolls.
func (s *Screen) takeMainSaved(g *reflowGrid) {
	if g.hasSaved {
		s.mainSaved.y, s.mainSaved.x, s.mainSaved.pendingWrap = g.saved.y, g.saved.x, g.saved.pendingWrap
	}
}

// reflowMain installs g as the main screen at rows by cols. When g is taller,
// blank rows below the cursor go first, then rows leave through the top into
// scrollback, as output scrolling off does, until g fits. That can take the
// cursor's own row, which leaves the cursor on the top row with no wrap
// pending. The screen's Height spans every row while they drain, because
// drainTopRow's autolink scan reads the rows below the one it drains.
func (s *Screen) reflowMain(g *reflowGrid, rows, cols int) {
	s.curY, s.curX, s.pendingWrap = g.cursor.y, g.cursor.x, g.cursor.pendingWrap
	s.takeMainSaved(g)
	n := len(g.cells)
	for n > rows && n-1 > s.curY && contentLen(g.cells[n-1]) == 0 {
		n--
	}
	s.Cells, s.wrapped, s.Height, s.Width = g.cells[:n], g.wrapped[:n], n, cols
	drain := max(n-rows, 0)
	for range drain {
		s.drainTopRow()
		s.Cells, s.wrapped = s.Cells[1:], s.wrapped[1:]
		s.Height--
		s.curY--
	}
	if s.curY < 0 {
		s.curY, s.pendingWrap = 0, false
	}
	if drain > 0 {
		// Drop the drained rows' references held by the shared backing array.
		s.Cells = append(make([][]Cell, 0, rows), s.Cells...)
		s.wrapped = append(make([]bool, 0, rows), s.wrapped...)
	}
	for len(s.Cells) < rows {
		s.Cells = append(s.Cells, makeRow(cols, Color{}))
		s.wrapped = append(s.wrapped, false)
	}
	s.Height = rows
}

// savedMainGrid is the main screen saved beneath the alternate screen.
func (s *Screen) savedMainGrid() reflowGrid {
	g := reflowGrid{cells: s.savedMainCells, wrapped: s.savedMainWrapped, cursor: gridPoint{y: s.savedMainCurY, x: s.savedMainCurX, pendingWrap: s.savedMainPendingWrap}}
	s.addMainSaved(&g)
	return g
}

// resizeSavedMain lays the saved main screen out at the new dimensions while
// the alternate screen is up, as the main screen would be. It keeps every
// row, even past rows: exitAltScreen fits them through reflowMain, since the
// alternate screen cannot reach scrollback. rows and cols are the
// already-clamped target dimensions.
//
// The same-size early return compares the saved buffer's own dimensions:
// s.Height and s.Width are already the new size.
func (s *Screen) resizeSavedMain(rows, cols int) {
	if s.savedMainCells == nil {
		return
	}
	if len(s.savedMainCells) == rows && (rows == 0 || len(s.savedMainCells[0]) == cols) {
		return
	}
	g := s.savedMainGrid()
	g.relayout(cols)
	s.installSavedMain(&g, rows, cols)
}

// installSavedMain makes g the main screen saved beneath the alternate screen,
// padded to rows by cols and keeping every row past them.
func (s *Screen) installSavedMain(g *reflowGrid, rows, cols int) {
	for len(g.cells) < rows {
		g.cells = append(g.cells, makeRow(cols, Color{}))
		g.wrapped = append(g.wrapped, false)
	}
	s.savedMainCells, s.savedMainWrapped = g.cells, g.wrapped
	s.savedMainCurY, s.savedMainCurX = min(g.cursor.y, len(g.cells)-1), g.cursor.x
	s.savedMainPendingWrap = g.cursor.pendingWrap
	s.takeMainSaved(g)
}

// RenderViewport returns the entire screen as ANSI-colored text. Used by
// tests and the legacy debug endpoint.
func (s *Screen) RenderViewport() string {
	var buf strings.Builder
	for y := range s.Cells {
		var prev Style
		for x, cell := range s.Cells[y] {
			if x == 0 || cell.Style != prev {
				buf.WriteString(sgrSequence(cell.Style))
			}
			prev = cell.Style
			ch := cell.Ch
			if ch == 0 { // wide-char spacer cell -> render as a space, matching RowString/reportRectChecksum
				ch = ' '
			}
			buf.WriteRune(ch)
			cell.writeCombining(&buf)
		}
		buf.WriteString("\x1b[0m")
		if y < len(s.Cells)-1 {
			buf.WriteString("\r\n")
		}
	}
	return buf.String()
}

// clearWrapState resets every soft-wrap continuation flag and drops the
// retained cross-boundary chain tail. Called where the screen's content and
// its relationship to history are severed wholesale (RIS).
func (s *Screen) clearWrapState() {
	for i := range s.wrapped {
		s.wrapped[i] = false
	}
	s.drainTail = nil
}

// unlinkReplaced clears the soft-wrap links that replacing columns x1 to x2
// of row y cuts: to the row above when the span starts at column 0, to the
// row below when it reaches the last column. Every erase reaches it through
// eraseRegionMode. A cut at the main screen's top row also cuts it from
// history; drainTail is the main screen's alone.
func (s *Screen) unlinkReplaced(y, x1, x2 int) {
	if y < 0 || y >= len(s.wrapped) {
		return
	}
	if x1 <= 0 {
		s.wrapped[y] = false
		if y == 0 && !s.InAltScreen {
			s.drainTail = nil
		}
	}
	if x2 >= s.Width-1 && y+1 < len(s.wrapped) {
		s.wrapped[y+1] = false
	}
}

// RowString returns the text content of a row (no styling).
func (s *Screen) RowString(y int) string {
	if y < 0 || y >= len(s.Cells) {
		return ""
	}
	var buf strings.Builder
	for _, cell := range s.Cells[y] {
		ch := cell.Ch
		if ch == 0 {
			ch = ' '
		}
		buf.WriteRune(ch)
		cell.writeCombining(&buf)
	}
	return strings.TrimRight(buf.String(), " ")
}

// --- Cell-level helpers used across files ---

// leftBound and rightBound return the active horizontal scrolling bounds: the
// DECSLRM left/right margins when DECLRMM is set, otherwise the full width.
// Every column-clamp, wrap, and scroll decision goes through these so the
// left/right-margin box and the normal full-width path share one code path.
func (s *Screen) leftBound() int {
	if s.LRMarginMode {
		return s.leftMargin
	}
	return 0
}

func (s *Screen) rightBound() int {
	if s.LRMarginMode {
		return s.rightMargin
	}
	return s.Width - 1
}

// withinHMargins reports whether column x lies within [leftBound, rightBound].
func (s *Screen) withinHMargins(x int) bool {
	return x >= s.leftBound() && x <= s.rightBound()
}

// wrapEdge is the column at which autowrap triggers for the current cursor: the
// right margin when the cursor is inside the left/right margins, else the
// screen's last column (text outside the margins wraps at the screen edge).
func (s *Screen) wrapEdge() int {
	if s.withinHMargins(s.curX) {
		return s.rightBound()
	}
	return s.Width - 1
}

// wrapColumn is the column autowrap lands on after crossing wrapEdge: the left
// margin when wrapping inside the box, else column 0.
func (s *Screen) wrapColumn() int {
	if s.withinHMargins(s.curX) {
		return s.leftBound()
	}
	return 0
}

// wideWrapsFirst reports whether a wide character at the cursor wraps before
// it is written: only one cell remains before the wrap edge, and the wrap
// lands elsewhere. A one-column row never has room, so the glyph is cut there
// as reflow.go placeChar cuts it.
func (s *Screen) wideWrapsFirst() bool {
	return s.AutoWrap && s.curX >= s.wrapEdge() && s.curX > s.wrapColumn()
}

// putCombining adds the combining mark r to the character before the cursor. A
// mark at the start of a row, past maxCombining, or of a character that was left out, is
// dropped.
func (s *Screen) putCombining(r rune) {
	if s.leftOut {
		return
	}
	x := s.curX - 1
	// After a character in the last column the cursor stays on it.
	if s.pendingWrap || !s.AutoWrap && s.curX == s.lastPrintedX {
		x = s.curX
	}
	if x < 0 || x >= s.Width || s.curY >= s.Height {
		return
	}
	row := s.Cells[s.curY]
	if row[x].Ch == 0 && x > 0 {
		x-- // the right half of a wide character
	}
	c := &row[x]
	if i := slices.Index(c.combining[:], 0); i >= 0 {
		c.combining[i] = r
		c.drawn = true
	}
}

// takeWrap does a pending wrap before a character w columns wide and reports whether there
// is room for it. As in xterm, DECAWM is asked only now, for the program may have switched
// it since. With it off a narrow character replaces the last one of the full row. A wide
// one is left out, as xterm.js does it, and the row is as full as before, so the next one
// finds no room either. At a right margin inside the screen it is left out as well: half
// of it would stand outside.
func (s *Screen) takeWrap(w int) (room bool) {
	atMargin := s.curX == s.wrapEdge() && s.curX < s.Width-1
	if s.leftOut = w == 2 && !s.AutoWrap && (s.pendingWrap || atMargin); s.leftOut {
		return false
	}
	pending := s.pendingWrap
	s.pendingWrap = false
	if pending && s.AutoWrap {
		s.autowrap()
	}
	return true
}

func (s *Screen) put(r rune) {
	w := runeWidth(r)

	// Width-0: no column consumed.
	if w == 0 {
		if isCombining(r) {
			s.putCombining(r)
		}
		return
	}

	// Pending wrap: if the previous put landed the cursor on the wrap edge and
	// another char arrives, wrap to the next line first (to the left margin when
	// inside the box). xterm.js behavior.
	if !s.takeWrap(w) {
		return
	}

	if w == 2 && s.wideWrapsFirst() {
		s.splitWideSpan(s.curY, s.curX, s.curX)
		s.Cells[s.curY][s.curX] = Cell{Ch: ' ', Style: s.style, widePad: s.wrapsWholeRow()}
		s.autowrap()
	}

	// IRM (ANSI insert mode, CSI 4 h): shift the row right by the glyph width
	// at the cursor so the new character is inserted rather than overwriting;
	// cells pushed past the right margin are lost (xterm behavior).
	if s.InsertMode {
		s.insertChars(w)
	}

	if s.curY < s.Height && s.curX < s.Width {
		s.splitWideSpan(s.curY, s.curX, s.curX+w-1)
		s.Cells[s.curY][s.curX] = Cell{Ch: r, Style: s.style, Hyperlink: s.hyperlink, Protected: s.curProtected, IsoProtected: s.curIsoProtected, drawn: true, wideCut: w == 2 && s.curX == s.Width-1}
	}
	s.lastPrintedRune = r
	s.lastPrintedX = s.curX
	s.lastPrintedStyle = s.style

	if w == 2 {
		s.curX++
		if s.curX < s.Width && s.curY < s.Height {
			s.Cells[s.curY][s.curX] = Cell{Ch: 0, Style: s.style, Hyperlink: s.hyperlink, Protected: s.curProtected, IsoProtected: s.curIsoProtected, drawn: true}
		}
	}

	// Advance, arming a deferred wrap at the effective right edge. The edge is
	// the right margin inside the box and the screen edge outside it; on very
	// narrow screens a width-2 spacer can push curX past the last column, so the
	// >= Width case clamps defensively.
	edge := s.wrapEdge()
	switch {
	case s.curX >= s.Width:
		s.curX = s.Width - 1
		s.pendingWrap = true
	case s.curX >= edge:
		// Armed with DECAWM off too, as in xterm: takeWrap asks for it.
		s.curX = edge
		s.pendingWrap = true
	default:
		s.curX++
	}
}

func (s *Screen) scrollIfNeeded() {
	if s.curX >= s.Width {
		s.curX = 0
		s.curY++
	}
	if s.curY > s.scrollBottom {
		s.scrollUpOnce()
		s.curY = s.scrollBottom
	}
	if s.curY >= s.Height {
		drained := s.drainTopRow()
		s.shiftRows(0, s.Height-1, 1, drained)
		s.curY = s.Height - 1
	}
}

// wrapsWholeRow reports whether an autowrap continues the row, soft-wrapping
// it, rather than the content of a DECSLRM left/right margin box.
func (s *Screen) wrapsWholeRow() bool {
	return s.leftBound() == 0 && s.rightBound() == s.Width-1
}

// autowrap moves the cursor to the start of the next row, scrolling when it
// is the last, and marks that row a continuation.
func (s *Screen) autowrap() {
	s.curX = s.wrapColumn()
	s.curY++
	s.wrapScroll = true
	s.scrollIfNeeded()
	s.wrapScroll = false
	s.markWrapContinuation()
}

// continuedBy reports whether an autowrap from row continues it: a row with
// no text in its last column continues nothing.
func (s *Screen) continuedBy(row []Cell) bool {
	last := row[s.Width-1]
	return s.wrapsWholeRow() && (last.widePad || contentLen([]Cell{last}) > 0)
}

// markWrapContinuation records that the row the cursor just wrapped ONTO is a
// soft continuation of the row above it. Called at the two autowrap sites in
// put(), after any scroll has settled the cursor row. A row above with no
// text in its last column continues nothing: SU and SD keep a pending wrap,
// as xterm does, while blanking the row it was armed on.
func (s *Screen) markWrapContinuation() {
	if !s.wrapsWholeRow() {
		return
	}
	if s.curY < 0 || s.curY >= len(s.wrapped) {
		return
	}
	if s.curY > 0 && !s.continuedBy(s.Cells[s.curY-1]) {
		return
	}
	s.wrapped[s.curY] = true
}

// drainTopRow commits main-screen row 0 to the pending scrollback drain
// (stamping any detected URLs first, chain-joined across the drain boundary)
// and maintains drainTail: when the row about to become the new top row
// soft-continues the drained one, the drained row's text is retained so the
// chain can still be joined; otherwise the retained tail is dropped. An
// alternate-screen row scrolls away with no history, as in xterm. Reports
// whether the row went to scrollback.
func (s *Screen) drainTopRow() bool {
	if s.InAltScreen {
		return false
	}
	// Row 0's trailing blanks are content, not padding, when row 1 soft-wraps
	// from it — the same flag that decides whether the drain tail is retained
	// for chain joining, read once for both. With a one-row scroll region the
	// row an autowrap scrolls off is the one it wraps from, drained before the
	// row below is marked (wrapScroll).
	continuesBelow := len(s.wrapped) > 1 && s.wrapped[1] ||
		s.wrapScroll && s.scrollBottom == 0 && s.continuedBy(s.Cells[0])
	runs := s.stampAutolinks(0, s.cellsToRuns(s.Cells[0], continuesBelow))
	s.Drained = append(s.Drained, HistoryRow{
		Runs:    runs,
		Text:    historyTextLen(s.Cells[0], continuesBelow),
		Wrapped: len(s.wrapped) > 0 && s.wrapped[0],
		marks:   cellMarks(s.Cells[0]),
	})
	if continuesBelow {
		s.drainTail = append(s.drainTail, rowMatchText(s.Cells[0]))
		if len(s.drainTail) > maxAutolinkRows-1 {
			s.drainTail = s.drainTail[len(s.drainTail)-(maxAutolinkRows-1):]
		}
	} else {
		s.drainTail = nil
	}
	return true
}

// eraseMode selects which per-cell protection attributes an erase spares.
type eraseMode uint8

const (
	eraseAll         eraseMode = iota // clear every cell (plain ED 2, DECERA, DECCOLM, RIS)
	eraseSpareISO                     // spare ISO (SPA/EPA) guarded cells — regular ED 0/1, EL, ECH
	eraseSpareDECSCA                  // spare DECSCA-protected cells — DECSERA
	eraseSpareBoth                    // spare DECSCA OR ISO — DECSED/DECSEL (xterm backward-compat)
)

// spares reports whether an erase in mode m leaves cell c as it is.
func (m eraseMode) spares(c Cell) bool {
	switch m {
	case eraseSpareISO:
		return c.IsoProtected
	case eraseSpareDECSCA:
		return c.Protected
	case eraseSpareBoth:
		return c.Protected || c.IsoProtected
	case eraseAll:
	}
	return false
}

// eraseRegionMode blanks the rectangle [y1,x1]..[y2,x2], honoring the given
// protection mode. Coordinates outside the screen are skipped.
func (s *Screen) eraseRegionMode(y1, x1, y2, x2 int, mode eraseMode) {
	blank := Cell{Ch: ' ', Style: Style{BG: s.style.BG}}
	x1, x2 = max(x1, 0), min(x2, s.Width-1)
	for y := max(y1, 0); y <= min(y2, s.Height-1); y++ {
		row := s.Cells[y]
		// A spared edge cell keeps its wide character whole. The links cut
		// are the replaced cells', the split halves included.
		from, to := x1, x2
		if x1 <= x2 && !mode.spares(row[x1]) && s.splitWide(y, x1) {
			from = x1 - 1
		}
		if x1 <= x2 && !mode.spares(row[x2]) && s.splitWide(y, x2+1) {
			to = x2 + 1
		}
		for x := x1; x <= x2; x++ {
			if !mode.spares(row[x]) {
				row[x] = blank
			}
		}
		s.unlinkReplaced(y, from, to)
	}
}

// splitWide blanks both halves of the wide character that column x cuts: one
// whose left half is at x-1 and whose right half is at x or, at x == Width,
// was cut off. Every edit that replaces or shifts a span of a row calls it at
// the span's edges first, as xterm (screen.c ClearCells) and xterm.js
// (BufferLine.replaceCells) do: a reflow reads a glyph followed by a right
// half as one character, so a lone half would merge with its neighbour.
// Reports whether it blanked.
func (s *Screen) splitWide(y, x int) bool {
	if y < 0 || y >= len(s.Cells) || x <= 0 || x > s.Width {
		return false
	}
	row := s.Cells[y]
	switch {
	case x == s.Width:
		if !row[x-1].wideCut {
			return false
		}
	case row[x-1].Ch == 0 || runeWidth(row[x-1].Ch) != 2 || row[x].Ch != 0:
		return false
	}
	blank := Cell{Ch: ' ', Style: Style{BG: s.style.BG}}
	row[x-1] = blank
	if x < s.Width {
		row[x] = blank
	}
	return true
}

// splitWideSpan splits the wide characters at both edges of columns x1..x2.
func (s *Screen) splitWideSpan(y, x1, x2 int) {
	s.splitWide(y, x1)
	s.splitWide(y, x2+1)
}

// splitWideShift readies columns x1..x2 of row y for a shift that drops the
// cells on one side of column cut: no wide character straddles a span edge or
// the cut.
func (s *Screen) splitWideShift(y, x1, x2, cut int) {
	s.splitWideSpan(y, x1, x2)
	if cut > x1 && cut <= x2 {
		s.splitWide(y, cut)
	}
}

// splitWideBox splits the wide characters at both edges of columns x1..x2 in
// rows y1..y2.
func (s *Screen) splitWideBox(y1, y2, x1, x2 int) {
	for y := y1; y <= y2; y++ {
		s.splitWideSpan(y, x1, x2)
	}
}

// eraseRegion clears the rectangle unconditionally (no protection). Used by
// RIS and DECCOLM.
func (s *Screen) eraseRegion(y1, x1, y2, x2 int) {
	s.eraseRegionMode(y1, x1, y2, x2, eraseAll)
}

func makeRow(cols int, bg Color) []Cell {
	r := make([]Cell, cols)
	for i := range r {
		r[i] = Cell{Ch: ' ', Style: Style{BG: bg}}
	}
	return r
}

// blankCols clears columns [x1, x2] of row y to a blank cell with the current
// background. Used by the boxed (left/right-margin) scroll/insert/delete paths.
func (s *Screen) blankCols(y, x1, x2 int) {
	if y < 0 || y >= s.Height {
		return
	}
	row := s.Cells[y]
	for x := x1; x <= x2 && x < s.Width; x++ {
		if x >= 0 {
			row[x] = Cell{Ch: ' ', Style: Style{BG: s.style.BG}}
		}
	}
}

// enterAltScreen saves the main-screen state and switches to the alternate
// buffer, as xterm does: 47 and 1047 share the cursor and SGR and keep the alt
// buffer, while 1049 saves the cursor, clears the alt buffer and homes. A set
// while already in alt is a no-op.
func (s *Screen) enterAltScreen(mode int) {
	if s.InAltScreen {
		return
	}
	// An open hyperlink belongs to the screen it was drawn on, as in ghostty,
	// and is not restored with savedMainStyle: its close may land on the alt
	// screen.
	s.hyperlink = ""
	// Save main-screen cells (deep copy — the alt buffer mutates in place) and
	// the main cursor/scroll region for restore on exit.
	saved := make([][]Cell, len(s.Cells))
	for i, row := range s.Cells {
		saved[i] = append([]Cell(nil), row...)
	}
	s.savedMainCells = saved
	s.savedMainWrapped = append([]bool(nil), s.wrapped...)
	s.savedMainCurY = s.curY
	s.savedMainCurX = s.curX
	s.savedMainPendingWrap = s.pendingWrap
	s.savedMainStyle = s.style
	s.savedMainScrollTop = s.scrollTop
	s.savedMainScrollBottom = s.scrollBottom

	// Switch to the persistent alt buffer, creating it on first use. 1049 always
	// starts cleared; a dimension change since the last session (the stashed
	// buffer no longer matches the screen) also forces a fresh buffer.
	if mode == 1049 || !s.altCellsFit() {
		s.altCells = make([][]Cell, s.Height)
		for i := range s.altCells {
			s.altCells[i] = makeRow(s.Width, Color{})
		}
	}
	s.Cells = s.altCells
	// Re-entering the alternate screen drops its soft-wrap chains even when
	// mode 47 reuses the cells. Autolinks then lose those joins.
	s.wrapped = make([]bool, s.Height)
	s.scrollTop = 0
	s.scrollBottom = s.Height - 1
	if mode == 1049 {
		// 1049 homes the cursor and resets SGR in the cleared alt buffer; 47 and
		// 1047 leave both shared with the main screen.
		s.curY, s.curX = 0, 0
		s.pendingWrap = false
		s.style = Style{}
	}
	s.InAltScreen = true
}

// altCellsFit reports whether the stashed alt buffer matches the current screen
// dimensions, so it can be reused; a resize since the last alt session leaves
// it stale and forces a fresh buffer.
func (s *Screen) altCellsFit() bool {
	return len(s.altCells) == s.Height && s.Height > 0 && len(s.altCells[0]) == s.Width
}

// exitAltScreen restores the saved main-screen state. Mode governs the alt
// buffer's fate and whether the cursor and SGR pen are restored (see
// enterAltScreen): 1047 and 1049 clear the alt buffer on exit, 47 keeps it;
// only 1049 restores the saved cursor and pen (47/1047 leave both shared with
// the alt session).
func (s *Screen) exitAltScreen(mode int) {
	if !s.InAltScreen || s.savedMainCells == nil {
		return
	}
	// Same rule as the enter side: the link belongs to the screen being left.
	s.hyperlink = ""
	s.altCells = s.Cells
	if mode == 1047 || mode == 1049 {
		s.altCells = nil
	}
	altY, altX, altPending := s.curY, s.curX, s.pendingWrap
	g := s.savedMainGrid()
	g.relayout(s.Width)
	// drainTopRow commits only main-screen rows, so the switch comes first:
	// reflowMain sends the saved rows that do not fit to scrollback.
	s.InAltScreen = false
	s.reflowMain(&g, s.Height, s.Width)
	s.savedMainCells, s.savedMainWrapped = nil, nil
	s.scrollTop = s.savedMainScrollTop
	s.scrollBottom = s.savedMainScrollBottom
	if mode == 1049 {
		// Only 1049 restores as DECRC does, the SGR pen with the cursor
		// (restoreCursor); 47 and 1047 keep the alt session's cursor and pen.
		s.style = s.savedMainStyle
	} else {
		s.curY, s.curX, s.pendingWrap = altY, altX, altPending
	}
	if s.curY >= s.Height {
		s.curY = s.Height - 1
	}
	if s.curX >= s.Width {
		s.curX = s.Width - 1
	}
	if s.scrollBottom >= s.Height {
		s.scrollBottom = s.Height - 1
	}
}
