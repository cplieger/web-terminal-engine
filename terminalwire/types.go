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

// Params is a row's terminal.
type Params struct {
	ID ID `json:"id"`
}

func (p Params) id() terminal.TerminalID { return terminal.TerminalID(p.ID) }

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

// maxWord bounds a Status, an EndReason and an Activity.
const maxWord = 32

// Status is what a terminal's program is doing.
type Status string

// Bytes bounds a Status.
func (Status) Bytes() (lo, hi int) { return 1, maxWord }

// Values are the engine's own. A server can add words of its own.
func (Status) Values() []string {
	return []string{
		terminal.StatusIdle, terminal.StatusWorking, terminal.StatusInput, terminal.StatusDone, terminal.StatusWarning,
		terminal.StatusFailed, terminal.StatusExited, terminal.StatusCrashed, terminal.StatusEnded,
	}
}

// Open says that an answer can hold another word.
func (Status) Open() bool { return true }

// EndReason is why a terminal ended before its program ran.
type EndReason string

// Bytes bounds an EndReason.
func (EndReason) Bytes() (lo, hi int) { return 1, maxWord }

// Values are the reasons.
func (EndReason) Values() []string {
	return []string{terminal.EndReasonStartFailed, terminal.EndReasonInputOverflow}
}

// Open says that an answer can hold another word.
func (EndReason) Open() bool { return true }

// Activity is what goes on beside the status.
type Activity string

// Bytes bounds an Activity.
func (Activity) Bytes() (lo, hi int) { return 1, maxWord }

// Values are the engine's own. A server can add words of its own.
func (Activity) Values() []string {
	return []string{terminal.ActivityWorking, terminal.ActivityWaiting, terminal.ActivityInput}
}

// Open says that an answer can hold another word.
func (Activity) Open() bool { return true }

// Terminal is one terminal of the list.
type Terminal struct {
	CreatedAt time.Time `json:"created_at"`
	ID        ID        `json:"id"`
	// Alias is a short name for a page's address. It can change and pass to another
	// terminal.
	Alias string `json:"alias"`
	// Program names the run that StatusSeq and SeenSeq count for.
	Program   Program   `json:"program"`
	Title     Title     `json:"title"` // what to show
	Name      Title     `json:"name"`  // what a person called it, "" for none
	Status    Status    `json:"status"`
	EndReason EndReason `json:"end_reason,omitempty"`
	Activity  Activity  `json:"activity,omitempty"`
	// Progress is a percentage.
	Progress *Percent `json:"progress,omitempty"`
	// ActivityCount is how many things go on beside the status.
	ActivityCount Count `json:"activity_count"`
	// StatusSeq rises with each occurrence of a status, and SeenSeq is the highest one
	// somebody has seen.
	StatusSeq Count `json:"status_seq"`
	SeenSeq   Count `json:"seen_seq"`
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
		Status: Status(codeWord(t.Status, terminal.StatusIdle)), EndReason: EndReason(codeWord(t.EndReason, "")),
		Activity: Activity(codeWord(t.Activity, "")), ActivityCount: countOf(uint64(max(t.ActivityCount, 0))),
		StatusSeq: countOf(t.StatusSeq), SeenSeq: countOf(t.SeenSeq), ReportsActivity: t.ReportsActivity,
	}
	if t.Progress >= 0 {
		out.Progress = new(Percent(min(t.Progress, 100)))
	}
	return out
}

// List is every terminal in the order each page shows.
type List struct {
	// NotReady says why no terminal can be opened yet, "" when one can.
	NotReady  string     `json:"not_ready"`
	Terminals []Terminal `json:"terminals"`
	// Restoring says that saved terminals come back, so the list is not there yet.
	Restoring bool `json:"restoring"`
}

// Message is what a program said once: a text or a sound.
type Message struct {
	At     time.Time `json:"at"`
	ID     ID        `json:"id"`
	Text   string    `json:"text,omitempty"`
	Notes  []Note    `json:"notes,omitempty"`
	Number Count     `json:"number"`
}

// Note is one note of a sound, as DECPS gives it.
type Note struct {
	Volume   int `json:"volume"`   // 0 to 7
	Duration int `json:"duration"` // in 1/32 of a second
	Note     int `json:"note"`     // 0 is a rest, 1 to 25 are C5 to C7
}

func messageOf(m *terminal.TerminalMessage) Message {
	out := Message{At: m.At, ID: ID(m.ID), Text: m.Text, Number: countOf(m.Number)}
	for _, n := range m.Notes {
		out.Notes = append(out.Notes, Note{Volume: int(n.Volume), Duration: int(n.Duration), Note: int(n.Note)})
	}
	return out
}

// Messages is what the programs said in the last minute, oldest first.
type Messages struct {
	// Run changes when the server starts, and the numbers begin again with it.
	Run      string    `json:"run"`
	Messages []Message `json:"messages"`
	// Last is the newest number, also when its message is no longer kept.
	Last Count `json:"last"`
}

// New asks for a terminal.
type New struct {
	ID ID `json:"id"`
	// IfNone opens one only when none lives.
	IfNone bool `json:"if_none,omitempty"`
}

// Created is the terminal a New got.
type Created struct {
	ID ID `json:"id"`
}

// Rename is a name.
type Rename struct {
	Name Title `json:"name"`
}

// Hint is a guess at a title.
type Hint struct {
	Title Guess `json:"title"`
}

// Move is a new place.
type Move struct {
	Before *ID `json:"before,omitempty"`
}

// Seen is how far somebody has seen a program's state.
type Seen struct {
	Program   Program `json:"program"`
	StatusSeq Count   `json:"status_seq"`
}
