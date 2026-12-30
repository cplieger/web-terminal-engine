package terminal

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A program asks for a color, the terminal's name, a setting and the title. It gets the
// first three only where no prompt can stand: once it has every key for itself.
func TestAnswers_onlyForAProgramThatReadsKeys(t *testing.T) {
	t.Parallel()
	const ask = `printf '\033]11;?\033\\\033[>c\033[>q\033[21t'; sleep 0.3; stty -icanon min 0 time 5; cat >"$0.part"; mv "$0.part" "$0"`
	for name, tc := range map[string]struct {
		tty, comm string
		answered  bool
	}{
		"an editor or an agent":           {tty: "stty raw -echo", comm: "editor", answered: true},
		"the prompt of bash, zsh, fish":   {tty: "stty -icanon -echo", comm: "bash"},
		"a prompt that echoes":            {tty: "stty -icanon -isig", comm: "shell"},
		"a program in line mode":          {tty: "stty -echo -isig", comm: "cat"},
		"a shell on another machine":      {tty: "stty raw -echo", comm: "ssh"},
		"a shell that reads as an editor": {tty: "stty raw -echo", comm: "ksh"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			program, got := filepath.Join(dir, tc.comm), filepath.Join(dir, "got")
			if err := os.Symlink("/bin/sh", program); err != nil {
				t.Fatal(err)
			}
			h := NewHandler([]string{program, "-c", tc.tty + "; " + ask, got}, WithLogger(nil))
			shutdownOnCleanup(t, h)
			if err := h.StartEager(); err != nil {
				t.Fatal(err)
			}
			var answer []byte
			for deadline := time.Now().Add(waitPatience); ; time.Sleep(10 * time.Millisecond) {
				var err error
				if answer, err = os.ReadFile(got); err == nil {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("the program does not end: %v", err)
				}
			}
			for what, sign := range map[string]string{"the color": "\x1b]11;rgb:", "the model": "\x1b[>64;", "the name": "\x1bP>|"} {
				if strings.Contains(string(answer), sign) != tc.answered {
					t.Errorf("%s: the program got %q, want an answer: %v", what, answer, tc.answered)
				}
			}
			if strings.Contains(string(answer), "\x1b]l") {
				t.Errorf("the title stands in %q: shown text can set all of it", answer)
			}
		})
	}
}
