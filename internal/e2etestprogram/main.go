//go:build linux

// Command e2etestprogram is the program the Playwright touch tests run under
// e2etestserver: it prints numbered history lines, turns on the requested
// screen and mouse modes, appends every byte it reads to a log file, and after
// each read repaints every visible row with a read counter. The repaint replaces
// the row spans under a finger mid-gesture, as a full-screen program does on
// each wheel report, and its frame is the reply the round-trip measurement times.
package main

import (
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"strings"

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

	buf := make([]byte, 4096)
	for reads := 1; ; reads++ {
		n, rerr := os.Stdin.Read(buf)
		if n > 0 {
			if _, err := sink.Write(buf[:n]); err != nil {
				return fmt.Errorf("write log: %w", err)
			}
			if err := repaint(reads); err != nil {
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
	t, err := unix.IoctlGetTermios(fd, unix.TCGETS)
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
	return unix.IoctlSetTermios(fd, unix.TCSETS, t)
}

func repaint(reads int) error {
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
		fmt.Fprintf(&out, "row %d read %d\x1b[K", row, reads)
	}
	if _, err := os.Stdout.WriteString(out.String()); err != nil {
		return fmt.Errorf("repaint: %w", err)
	}
	return nil
}
