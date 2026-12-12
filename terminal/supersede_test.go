//go:build unix

package terminal

import (
	"encoding/json"
	"math/rand/v2"
	"os"
	"path/filepath"
	"testing"
)

// TestTranslateSuperseded pins translateSuperseded to
// wire-golden/supersede-translate.json, the hand-worked table
// web/src/supersede.test.ts also reads.
func TestTranslateSuperseded(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "wire-golden", "supersede-translate.json"))
	if err != nil {
		t.Fatalf("read supersede-translate.json: %v", err)
	}
	var cases []struct {
		Name   string      `json:"name"`
		Below  uint64      `json:"below"`
		Points [][2]uint64 `json:"points"`
		X      uint64      `json:"x"`
		Want   uint64      `json:"want"`
	}
	if err := json.Unmarshal(raw, &cases); err != nil {
		t.Fatalf("parse supersede-translate.json: %v", err)
	}
	if len(cases) == 0 {
		t.Fatal("supersede-translate.json holds no cases")
	}
	for _, c := range cases {
		t.Run(c.Name, func(t *testing.T) {
			points := make([]supersedePoint, len(c.Points))
			for i, p := range c.Points {
				points[i] = supersedePoint{p[0], p[1]}
			}
			if got := translateSuperseded(c.Below, points, c.X); got != c.Want {
				t.Errorf("translateSuperseded(below %d, %v, %d) = %d, want %d", c.Below, c.Points, c.X, got, c.Want)
			}
		})
	}
}

// TestUntranslateSuperseded checks the inverse against the cells each new row
// starts with: a line of 4 rows at width w re-joined into 2 rows at 2w, and a
// 10-cell line of 2 rows at width 5 split into 3 rows at width 4.
func TestUntranslateSuperseded(t *testing.T) {
	widen := []supersedePoint{{100, 1000}, {104, 1002}, {107, 1005}, {109, 1006}}
	narrow := []supersedePoint{{2000, 5000}, {2001, 5002}, {2005, 5006}, {2007, 5009}}
	cases := []struct {
		name   string
		points []supersedePoint
		y      uint64
		want   uint64
	}{
		{"a re-joined line's second row starts in its third old row", widen, 1001, 102},
		{"a line start maps back to its old start", widen, 1002, 104},
		{"between changed lines the inverse has slope 1", widen, 1003, 105},
		{"below the first point the inverse has slope 1", widen, 999, 99},
		{"far below the first point the inverse stops at 0", widen, 1, 0},
		{"a split line's second row starts in its first old row", narrow, 5007, 2005},
		{"a split line's third row starts in its second old row", narrow, 5008, 2006},
		{"past the last point the inverse has slope 1", narrow, 5012, 2010},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := untranslateSuperseded(c.points, c.y); got != c.want {
				t.Errorf("untranslateSuperseded(%v, %d) = %d, want %d", c.points, c.y, got, c.want)
			}
		})
	}
}

// lineModel is a buffer of logical lines laid out at three widths: rows[i]
// holds line i's row count at each width.
type lineModel struct {
	rows  [][3]uint64
	bases [3]uint64
}

// starts returns each line's first row index at width w.
func (m lineModel) starts(w int) []uint64 {
	out := make([]uint64, len(m.rows))
	at := m.bases[w]
	for i, r := range m.rows {
		out[i] = at
		at += r[w]
	}
	return out
}

// relayoutMap is the map a relayout from width from to width to sends: a point
// at the buffer's start and at the start and end of every line whose row count
// changed, as vt.HistoryLayout.Points defines them.
func (m lineModel) relayoutMap(from, to int) supersedeMap {
	olds, news := m.starts(from), m.starts(to)
	points := []supersedePoint{{m.bases[from], m.bases[to]}}
	for i, r := range m.rows {
		if r[from] == r[to] {
			continue
		}
		start := supersedePoint{olds[i], news[i]}
		if points[len(points)-1] != start {
			points = append(points, start)
		}
		points = append(points, supersedePoint{olds[i] + r[from], news[i] + r[to]})
	}
	return supersedeMap{below: m.bases[to], points: points}
}

func randomLineModel(rng *rand.Rand) lineModel {
	m := lineModel{rows: make([][3]uint64, 1+rng.IntN(30))}
	var depth [3]uint64
	for i := range m.rows {
		for w := range 3 {
			m.rows[i][w] = 1 + rng.Uint64N(4)
			depth[w] += m.rows[i][w]
		}
	}
	m.bases[0] = rng.Uint64N(50)
	m.bases[1] = m.bases[0] + depth[0] + rng.Uint64N(6)
	m.bases[2] = m.bases[1] + depth[1] + rng.Uint64N(6)
	return m
}

// TestComposeTranslation checks the composed map against the line model: every
// line start in the first space lands on that line's start in the third, as
// the two maps applied in turn do.
func TestComposeTranslation(t *testing.T) {
	for seed := range uint64(500) {
		m := randomLineModel(rand.New(rand.NewPCG(seed, 1)))
		a, b := m.relayoutMap(0, 1), m.relayoutMap(1, 2)
		c := composeTranslation(a, b)
		if c.below != m.bases[2] {
			t.Errorf("seed %d: composed below = %d, want %d", seed, c.below, m.bases[2])
		}
		from, to := m.starts(0), m.starts(2)
		for i, x := range from {
			if got := translateSuperseded(b.below, b.points, translateSuperseded(a.below, a.points, x)); got != to[i] {
				t.Errorf("seed %d line %d: the two maps in turn send %d to %d, want %d", seed, i, x, got, to[i])
			}
			if got := translateSuperseded(c.below, c.points, x); got != to[i] {
				t.Errorf("seed %d line %d: composed map sends %d to %d, want %d (a %v, b %v, composed %v)",
					seed, i, x, got, to[i], a.points, b.points, c.points)
			}
		}
	}
}

func TestCapSupersedePointsKeepsTheOldestAndTheNewest(t *testing.T) {
	points := make([]supersedePoint, maxSupersedePoints+500)
	for i := range points {
		points[i] = supersedePoint{uint64(i), uint64(2 * i)}
	}
	got := capSupersedePoints(points)
	if len(got) != maxSupersedePoints {
		t.Fatalf("kept %d points, want %d", len(got), maxSupersedePoints)
	}
	if got[0] != points[0] {
		t.Errorf("first kept point = %v, want the oldest %v", got[0], points[0])
	}
	if got[1] != points[501] {
		t.Errorf("second kept point = %v, want %v, the oldest of the newest %d", got[1], points[501], maxSupersedePoints-1)
	}
	if got[len(got)-1] != points[len(points)-1] {
		t.Errorf("last kept point = %v, want the newest %v", got[len(got)-1], points[len(points)-1])
	}
}

func TestEncodeSupersedeMsgCapsItsPoints(t *testing.T) {
	points := make([]supersedePoint, maxSupersedePoints+1)
	for i := range points {
		points[i] = supersedePoint{uint64(i), uint64(i)}
	}
	frame := encodeSupersedeMsg(0, supersedeMap{below: 1, points: points})
	if want := 19 + 16*maxSupersedePoints; len(frame) != want {
		t.Errorf("frame is %d bytes, want %d (header, below, count and %d points)", len(frame), want, maxSupersedePoints)
	}
	if n := int(frame[17]) | int(frame[18])<<8; n != maxSupersedePoints {
		t.Errorf("point count field = %d, want %d", n, maxSupersedePoints)
	}
}
