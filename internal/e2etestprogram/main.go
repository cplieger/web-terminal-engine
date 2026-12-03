//go:build linux || darwin || dragonfly || freebsd || netbsd || openbsd || solaris

// Command e2etestprogram is the program the Playwright touch tests run under
// e2etestserver: it prints numbered history lines, turns on the requested
// screen and mouse modes, appends every byte it reads to a log file, and after
// each read repaints every visible row, full width, with the count of complete
// mouse reports read so far. The repaint replaces the row span under a finger
// mid-gesture, as a full-screen program does on each wheel report, and its
// count is what the round-trip measurement times.
package main

import (
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"strings"
	"sync"

	"golang.org/x/sys/unix"
)

func main() {
	logPath := flag.String("log", "", "file that receives every byte read from stdin (required)")
	alt := flag.Bool("alt", false, "switch to the alternate screen (DEC 1049)")
	mouse := flag.Int("mouse", 0, "mouse tracking mode to enable with SGR 1006: 1000, 1002 or 1003 (0: none)")
	lines := flag.Int("lines", 0, "numbered history lines printed before the modes are set")
	flag.Parse()
	if err := run(*logPath, *alt, *mouse, *lines); err != nil {
		log.Fatal(err)
	}
}

func run(logPath string, alt bool, mouse, lines int) error {
	if logPath == "" {
		return errors.New("-log is required")
	}
	if mouse != 0 && mouse != 1000 && mouse != 1002 && mouse != 1003 {
		return fmt.Errorf("-mouse %d: want 0, 1000, 1002 or 1003", mouse)
	}
	sink, err := os.OpenFile(logPath, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
	if err != nil {
		return fmt.Errorf("open log: %w", err)
	}
	defer func() { _ = sink.Close() }()
	if err := makeRaw(int(os.Stdin.Fd())); err != nil {
		return fmt.Errorf("raw mode: %w", err)
	}

	if err := writeStart(alt, mouse, lines); err != nil {
		return err
	}
	return serve(sink)
}

// writeStart prints the numbered history lines, then turns on the requested
// screen and mouse modes.
func writeStart(alt bool, mouse, lines int) error {
	var out strings.Builder
	for i := range lines {
		fmt.Fprintf(&out, "line %d\r\n", i)
	}
	if alt {
		out.WriteString("\x1b[?1049h")
	}
	if mouse != 0 {
		fmt.Fprintf(&out, "\x1b[?%dh\x1b[?1006h", mouse)
	}
	if _, err := os.Stdout.WriteString(out.String()); err != nil {
		return fmt.Errorf("write: %w", err)
	}
	return nil
}

// serve logs every byte read from stdin and repaints after each read until
// stdin ends.
func serve(sink *os.File) error {
	// It paints at start and on each resize too, so the rows are full-width
	// spans before the first touch whenever the server sizes the PTY.
	var mu sync.Mutex
	var counter reportCounter
	reports := 0
	winch := make(chan os.Signal, 1)
	signal.Notify(winch, unix.SIGWINCH)
	if err := repaint(0); err != nil {
		return err
	}
	go func() {
		for range winch {
			mu.Lock()
			_ = repaint(reports)
			mu.Unlock()
		}
	}()
	buf := make([]byte, 4096)
	for {
		n, rerr := os.Stdin.Read(buf)
		if n > 0 {
			if _, err := sink.Write(buf[:n]); err != nil {
				return fmt.Errorf("write log: %w", err)
			}
			mu.Lock()
			reports += counter.feed(buf[:n])
			err := repaint(reports)
			mu.Unlock()
			if err != nil {
				return err
			}
		}
		if rerr != nil {
			return nil
		}
	}
}

// makeRaw is cfmakeraw(3): no echo, no line buffering, no signal keys and no
// output processing, so every byte the terminal sends reaches the log as sent.
func makeRaw(fd int) error {
	t, err := unix.IoctlGetTermios(fd, ioctlGetTermios)
	if err != nil {
		return err
	}
	t.Iflag &^= unix.IGNBRK | unix.BRKINT | unix.PARMRK | unix.ISTRIP | unix.INLCR | unix.IGNCR | unix.ICRNL | unix.IXON
	t.Oflag &^= unix.OPOST
	t.Lflag &^= unix.ECHO | unix.ECHONL | unix.ICANON | unix.ISIG | unix.IEXTEN
	t.Cflag &^= unix.CSIZE | unix.PARENB
	t.Cflag |= unix.CS8
	t.Cc[unix.VMIN] = 1
	t.Cc[unix.VTIME] = 0
	return unix.IoctlSetTermios(fd, ioctlSetTermios, t)
}

// reportCounter counts complete SGR mouse reports (ESC [ < digits and
// semicolons, then M or m) across reads, so a report a read splits in two is
// counted once, by the read that ends it.
type reportCounter struct{ matched int }

func (c *reportCounter) feed(b []byte) int {
	n := 0
	for _, x := range b {
		switch {
		case x == 0x1b:
			c.matched = 1
		case c.matched == 1 && x == '[', c.matched == 2 && x == '<':
			c.matched++
		case c.matched == 3 && (x == 'M' || x == 'm'):
			n++
			c.matched = 0
		case c.matched == 3 && (x == ';' || x >= '0' && x <= '9'):
		default:
			c.matched = 0
		}
	}
	return n
}

func repaint(reports int) error {
	ws, err := unix.IoctlGetWinsize(int(os.Stdout.Fd()), unix.TIOCGWINSZ)
	if err != nil || ws.Row == 0 {
		return nil
	}
	var out strings.Builder
	out.WriteString("\x1b[H")
	for row := range int(ws.Row) {
		if row > 0 {
			out.WriteString("\r\n")
		}
		fmt.Fprintf(&out, "%-*s", int(ws.Col), fmt.Sprintf("row %d reports %d", row, reports))
	}
	if _, err := os.Stdout.WriteString(out.String()); err != nil {
		return fmt.Errorf("repaint: %w", err)
	}
	return nil
}
