package terminalwire

import (
	"errors"
	"time"

	"github.com/cplieger/web-terminal-engine/v6/terminal"
)

// ID names a terminal for its whole life: 16 characters of a to z and 2 to 7, made by
// whoever opens it.
type ID string

// Bytes bounds an ID.
func (ID) Bytes() (lo, hi int) { return 16, 16 }

// UnmarshalText refuses any other text.
func (id *ID) UnmarshalText(b []byte) error {
	if !terminal.TerminalID(b).Valid() {
		return errors.New("terminalwire: not a terminal's id")
	}
	*id = ID(b)
	return nil
}

// TerminalParams is a row's terminal.
type TerminalParams struct {
	ID ID `json:"id"`
}

// TerminalClosing says how a terminal is closed.
type TerminalClosing struct {
	// IfIdle closes it only when nothing would be cut off by that.
	IfIdle bool `json:"if_idle,omitempty"`
}

func (p TerminalParams) id() terminal.TerminalID { return terminal.TerminalID(p.ID) }

// Count is a number that only rises.
type Count int64

// maxCount is the highest number that a browser holds exactly.
const maxCount = 1<<53 - 1

// Range bounds a Count.
func (Count) Range() (lo, hi int64) { return 0, maxCount }

func countOf(n uint64) Count {
	if n > maxCount {
		return maxCount
	}
	return Count(n)
}

// Title is a name or a title.
type Title string

// Bytes bounds a Title: the engine keeps 128 characters of a name.
func (Title) Bytes() (lo, hi int) { return 0, 512 }

// Guess is a page's guess at a title.
type Guess string

// Bytes bounds a Guess: the engine keeps 512 characters.
func (Guess) Bytes() (lo, hi int) { return 0, 2048 }

// Program names one run of a terminal's program.
type Program string

// Bytes bounds a Program.
func (Program) Bytes() (lo, hi int) { return 0, 20 }

// TerminalStatus is what a terminal's program is doing.
type TerminalStatus string

// Values are the engine's statuses. One of the server's own is shown as idle.
func (TerminalStatus) Values() []string {
	return []string{
		terminal.StatusIdle, terminal.StatusWorking, terminal.StatusInput, terminal.StatusDone, terminal.StatusWarning,
		terminal.StatusFailed, terminal.StatusExited, terminal.StatusCrashed, terminal.StatusEnded,
	}
}

// TerminalEndReason is why a terminal ended before its program ran.
type TerminalEndReason string

// Values are the reasons.
func (TerminalEndReason) Values() []string {
	return []string{terminal.EndReasonStartFailed, terminal.EndReasonInputOverflow}
}

// TerminalActivity is what goes on beside the status.
type TerminalActivity string

// Values are the engine's activities.
func (TerminalActivity) Values() []string {
	return []string{terminal.ActivityWorking, terminal.ActivityWaiting, terminal.ActivityInput}
}

// Terminal is one terminal of the list.
type Terminal struct {
	CreatedAt time.Time `json:"created_at"`
	ID        ID        `json:"id"`
	// Alias is a short name for a page's address. It can change and pass to another
	// terminal.
	Alias string `json:"alias"`
	// Program names the run that StatusSeq and SeenSeq count for.
	Program   Program           `json:"program"`
	Title     Title             `json:"title"` // what to show
	Name      Title             `json:"name"`  // what a person called it, "" for none
	Status    TerminalStatus    `json:"status"`
	EndReason TerminalEndReason `json:"end_reason,omitempty"`
	Activity  TerminalActivity  `json:"activity,omitempty"`
	// Progress is a percentage.
	Progress *Percent `json:"progress,omitempty"`
	// ActivityCount is how many things go on beside the status.
	ActivityCount Count `json:"activity_count"`
	// StatusSeq rises with each occurrence of a status, and SeenSeq is the highest one
	// somebody has seen.
	StatusSeq Count `json:"status_seq"`
	SeenSeq   Count `json:"seen_seq"`
	// Busy is whether closing the terminal now would cut something off, and Running the
	// name of the program that runs in it then, where there is one that can be named. A
	// page asks before it closes a busy one. A job in the background is not seen.
	Busy    bool  `json:"busy"`
	Running Title `json:"running,omitempty"`
	// ReportsActivity is whether the program has ever reported its state.
	ReportsActivity bool `json:"reports_activity"`
}

// Percent is a progress bar's value.
type Percent int

// Range bounds a Percent.
func (Percent) Range() (lo, hi int64) { return 0, 100 }

func terminalOf(t *terminal.Terminal) Terminal {
	out := Terminal{
		CreatedAt: t.CreatedAt, ID: ID(t.ID), Alias: t.Alias, Program: Program(t.Program), Title: Title(t.Title), Name: Title(t.Name),
		Status: oneOf(t.Status, TerminalStatus(terminal.StatusIdle)), EndReason: oneOf(t.EndReason, TerminalEndReason("")),
		Activity: oneOf(t.Activity, TerminalActivity("")), ActivityCount: countOf(uint64(max(t.ActivityCount, 0))),
		StatusSeq: countOf(t.StatusSeq), SeenSeq: countOf(t.SeenSeq), ReportsActivity: t.ReportsActivity,
		Busy: t.Busy, Running: Title(t.Running),
	}
	if t.Progress >= 0 {
		out.Progress = new(Percent(min(t.Progress, 100)))
	}
	return out
}

// NotReadyReason is what the server waits for before it can open a terminal. Two do not end
// by waiting: with settings somebody has to look at the settings first, and with failed
// somebody has to repair the server.
type NotReadyReason string

// Values is what the document lists.
func (NotReadyReason) Values() []string {
	return []string{
		string(terminal.NotReadyStarting), string(terminal.NotReadyInstalling),
		string(terminal.NotReadyRetrying), string(terminal.NotReadySettings), string(terminal.NotReadyFailed),
	}
}

// Open says that the list may grow: a page takes a word it does not know for starting.
func (NotReadyReason) Open() bool { return true }

// Bytes bounds such a word.
func (NotReadyReason) Bytes() (lo, hi int) { return 1, 64 }

// TerminalList is every terminal in the order each page shows.
type TerminalList struct {
	// NotReady says why no terminal can be opened yet, "" when one can.
	NotReady string `json:"not_ready"`
	// NotReadyReason is what the server waits for. Without one, and while Restoring, the
	// saved terminals are all it waits for.
	NotReadyReason NotReadyReason `json:"not_ready_reason,omitempty"`
	Terminals      []Terminal     `json:"terminals"`
	// Limit is how many terminals the server keeps at once, 0 for no limit. While as many
	// are in the list, terminals.create opens no new one. It says nothing while Restoring.
	Limit Count `json:"limit"`
	// KeptInBrowser says whether a page may keep the last lines of a terminal in the
	// browser. It says nothing while Restoring.
	KeptInBrowser bool `json:"kept_in_browser"`
	// Restoring says that saved terminals come back, so the list is not there yet.
	Restoring bool `json:"restoring"`
}

// TerminalMessage is what a program said once: a text or a sound.
type TerminalMessage struct {
	At     time.Time   `json:"at"`
	ID     ID          `json:"id"`
	Text   string      `json:"text,omitempty"`
	Notes  []SoundNote `json:"notes,omitempty"`
	Number Count       `json:"number"`
	// StatusSeq is the terminal's at that moment: once somebody has seen that, they know
	// what the message was about.
	StatusSeq Count `json:"status_seq"`
}

// SoundNote is one note of a sound, as DECPS gives it.
type SoundNote struct {
	Volume   Volume `json:"volume"`
	Duration Beats  `json:"duration"`
	Note     Pitch  `json:"note"`
}

// Volume is how loud a note is, 0 to 7.
type Volume int

// Range bounds a Volume.
func (Volume) Range() (lo, hi int64) { return 0, 7 }

// Beats is how long a note lasts, in 1/32 of a second.
type Beats int

// Range bounds Beats.
func (Beats) Range() (lo, hi int64) { return 0, 255 }

// Pitch is which note it is: 0 is a rest, 1 to 25 are C5 to C7.
type Pitch int

// Range bounds a Pitch.
func (Pitch) Range() (lo, hi int64) { return 0, 25 }

func messageOf(m *terminal.TerminalMessage) TerminalMessage {
	out := TerminalMessage{At: m.At, ID: ID(m.ID), Text: m.Text, Number: countOf(m.Number), StatusSeq: countOf(m.StatusSeq)}
	for _, n := range m.Notes {
		out.Notes = append(out.Notes, SoundNote{Volume: Volume(n.Volume), Duration: Beats(n.Duration), Note: Pitch(n.Note)})
	}
	return out
}

// TerminalMessages is what the programs said in the last minute, oldest first.
type TerminalMessages struct {
	// Run changes when the server starts, and the numbers begin again with it.
	Run      string            `json:"run"`
	Messages []TerminalMessage `json:"messages"`
	// Last is the newest number, also when its message is no longer kept.
	Last Count `json:"last"`
}

// NewTerminal asks for a terminal.
type NewTerminal struct {
	ID ID `json:"id"`
	// IfNone opens one only when none lives.
	IfNone bool `json:"if_none,omitempty"`
}

// CreatedTerminal is the terminal that a NewTerminal got: what a page needs to open it and
// to name it in its address. The rest is in the list, which may take another right.
type CreatedTerminal struct {
	ID    ID     `json:"id"`
	Alias string `json:"alias"`
}

// TerminalName is what a person calls a terminal, "" for its automatic name.
type TerminalName struct {
	Name Title `json:"name"`
}

// TerminalHint is a guess at a title.
type TerminalHint struct {
	Title Guess `json:"title"`
}

// TerminalMove is a new place in the row: before another terminal, or at the end.
type TerminalMove struct {
	Before *ID `json:"before,omitempty"`
}

// TerminalSeen is how far somebody has seen a program's state.
type TerminalSeen struct {
	Program   Program `json:"program"`
	StatusSeq Count   `json:"status_seq"`
}
