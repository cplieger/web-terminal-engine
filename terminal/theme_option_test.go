package terminal

import (
	"strings"
	"testing"

	"github.com/cplieger/web-terminal-engine/v6/vt"
)

// The theme is reported by the screen, so this checks NewHandler's plumbing
// through the OSC 11 reply a color-probing program reads.
func TestWithThemeReachesTheScreen(t *testing.T) {
	t.Parallel()

	// queryBG writes an OSC 11 background query and returns the screen's reply.
	queryBG := func(t *testing.T, h *Handler) string {
		t.Helper()
		h.screen.AllowScreenReport = true
		if _, err := h.screen.Write([]byte("\x1b]11;?\x1b\\")); err != nil {
			t.Fatalf("screen write: %v", err)
		}
		return string(h.screen.TakeResponse())
	}

	// A color answer is off by default, so programs learn light or dark from the
	// environment.
	for _, c := range []struct {
		name  string
		theme *vt.Theme
		want  string
	}{
		{"no theme", nil, "15;0"},
		{"a dark background", &vt.Theme{Background: vt.RGB(0x28, 0x2c, 0x34)}, "15;0"},
		{"a light background", &vt.Theme{Background: vt.RGB(0xfd, 0xf6, 0xe3)}, "0;15"},
		{"saturated blue counts as dark", &vt.Theme{Background: vt.RGB(0x00, 0x00, 0xff)}, "15;0"},
	} {
		t.Run("COLORFGBG for "+c.name, func(t *testing.T) {
			t.Parallel()
			h := NewHandler([]string{"true"})
			if c.theme != nil {
				h = NewHandler([]string{"true"}, WithTheme(*c.theme))
			}
			got := ""
			for _, kv := range h.childEnv(nil) {
				if v, ok := strings.CutPrefix(kv, "COLORFGBG="); ok {
					got = v // the last one counts, as in os/exec
				}
			}
			if got != c.want {
				t.Errorf("COLORFGBG = %q, want %q", got, c.want)
			}
		})
	}

	t.Run("default reports the built-in dark background", func(t *testing.T) {
		t.Parallel()
		const want = "\x1b]11;rgb:0000/0000/0000\x1b\\"
		got := queryBG(t, NewHandler([]string{"true"}))
		if got != want {
			t.Errorf("OSC 11 query reply = %q, want vt.DefaultTheme's background %q", got, want)
		}
	})

	t.Run("the option reaches the screen", func(t *testing.T) {
		t.Parallel()
		const want = "\x1b]11;rgb:4444/5555/6666\x1b\\"
		h := NewHandler([]string{"true"}, WithTheme(vt.Theme{
			Foreground: vt.RGB(0x11, 0x22, 0x33),
			Background: vt.RGB(0x44, 0x55, 0x66),
			Cursor:     vt.RGB(0x77, 0x88, 0x99),
		}))
		if got := queryBG(t, h); got != want {
			t.Errorf("OSC 11 query reply = %q, want the configured background %q; the option never reached the screen", got, want)
		}
	})

	// Minimum contrast uses the theme's default background, so test the lift
	// against the color the screen actually paints.
	t.Run("the theme background resolves the contrast floor", func(t *testing.T) {
		t.Parallel()
		firstFG := func(t *testing.T, h *Handler) int32 {
			t.Helper()
			if _, err := h.screen.Write([]byte("\x1b[34mlink")); err != nil {
				t.Fatalf("screen write: %v", err)
			}
			runs := h.screen.RenderRowWire(0)
			if len(runs) == 0 {
				t.Fatal("no wire runs")
			}
			return runs[0].F
		}
		onBlack := firstFG(t, NewHandler([]string{"true"}, WithMinimumContrast(4.5)))
		onWhite := firstFG(t, NewHandler([]string{"true"},
			WithMinimumContrast(4.5),
			WithTheme(vt.Theme{
				Foreground: vt.RGB(0x00, 0x00, 0x00),
				Background: vt.RGB(0xff, 0xff, 0xff),
				Cursor:     vt.RGB(0x00, 0x00, 0x00),
			})))
		if onWhite == onBlack {
			t.Errorf("SGR 34 lifted to %#06x against both a black and a white theme background; the theme never reached liftForContrast", onWhite)
		}
	})
}
