package terminal

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/cplieger/web-terminal-engine/v6/vt"
)

// The theme is reported by the screen, so this checks NewHandler's plumbing
// through the OSC 11 reply, which the test turns on and a session never sends.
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

	t.Run("default reports the built-in dark background", func(t *testing.T) {
		t.Parallel()
		const want = "\x1b]11;rgb:0000/0000/0000\x1b\\"
		got := queryBG(t, NewHandler([]string{"/bin/true"}))
		if got != want {
			t.Errorf("OSC 11 query reply = %q, want vt.DefaultTheme's background %q", got, want)
		}
	})

	t.Run("the option reaches the screen", func(t *testing.T) {
		t.Parallel()
		const want = "\x1b]11;rgb:4444/5555/6666\x1b\\"
		h := NewHandler([]string{"/bin/true"}, WithTheme(vt.Theme{
			Foreground: vt.RGB(0x11, 0x22, 0x33),
			Background: vt.RGB(0x44, 0x55, 0x66),
			Cursor:     vt.RGB(0x77, 0x88, 0x99),
		}))
		if got := queryBG(t, h); got != want {
			t.Errorf("OSC 11 query reply = %q, want the configured background %q; the option never reached the screen", got, want)
		}
	})

	// The theme background is also what resolves a DEFAULT background for the
	// minimum-contrast floor, so a consumer that passes both options gets the
	// lift computed against the color it actually paints. Both real consumers
	// pass WithMinimumContrast(4.5) today, so this is the composition that
	// matters and the one a dropped plumb-through would mis-render.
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
		onBlack := firstFG(t, NewHandler([]string{"/bin/true"}, WithMinimumContrast(4.5)))
		onWhite := firstFG(t, NewHandler([]string{"/bin/true"},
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

// Sessions answer no color query, so the environment tells a program whether
// the background is light or dark. The value the server inherited belongs to
// another terminal, and WithEnv is the consumer's own word.
func TestChildLearnsLightOrDarkFromCOLORFGBG(t *testing.T) {
	t.Setenv("COLORFGBG", "7;4")
	light := WithTheme(vt.Theme{Background: vt.RGB(0xfd, 0xf6, 0xe3)})
	for _, c := range []struct {
		name string
		opts []Option
		want string
	}{
		{"no theme", nil, "15;0"},
		{"a dark background", []Option{WithTheme(vt.Theme{Background: vt.RGB(0x28, 0x2c, 0x34)})}, "15;0"},
		{"saturated blue counts as dark", []Option{WithTheme(vt.Theme{Background: vt.RGB(0x00, 0x00, 0xff)})}, "15;0"},
		{"a light background", []Option{light}, "0;15"},
		{"WithEnv wins", []Option{light, WithEnv([]string{"COLORFGBG=1;2"})}, "1;2"},
	} {
		t.Run(c.name, func(t *testing.T) {
			seen := filepath.Join(t.TempDir(), "seen")
			done := make(chan error, 1)
			h := NewHandler([]string{"/bin/sh", "-c", `printf %s "$COLORFGBG" >"$0"`, seen}, append(c.opts,
				WithWorkDir("/"), WithLogger(nil), WithOnProcessExit(func(err error) { done <- err }))...)
			t.Cleanup(h.Close)
			if err := h.ensureStarted(80, 24); err != nil {
				t.Fatalf("ensureStarted: %v", err)
			}
			select {
			case err := <-done:
				if err != nil {
					t.Fatalf("the child ended with %v", err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("the child did not end")
			}
			got, err := os.ReadFile(seen)
			if err != nil {
				t.Fatalf("read what the child saw: %v", err)
			}
			if string(got) != c.want {
				t.Errorf("COLORFGBG in the child = %q, want %q", got, c.want)
			}
		})
	}
}
