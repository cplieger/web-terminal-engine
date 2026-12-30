package terminal

import (
	"cmp"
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
	const query = `printf '\033]11;?\033\\\033[>c\033[>q\033[21t'; `
	const ask = query + `sleep 0.3; stty -icanon min 0 time 5; cat >"$0.part"; mv "$0.part" "$0"`
	// Asks and waits as a prompt does, with no other program running.
	const prompt = `stty min 0 time 10; ` + query + `IFS= read -r got; printf %s "$got" >"$0.part"; mv "$0.part" "$0"`
	const carried = `"$1" -c "$2" "$0"; :`
	const beside = `sleep 60 </dev/null & eval "$2"`
	const recorded = `GOT=$0 ASK=$2; export GOT ASK; exec "$1" -qec 'sh -c "$ASK" "$GOT"' /dev/null`
	const edited = `GOT=$0 ASK=$2; export GOT ASK; exec "$1" -qec 'exec "${GOT%/*}/editor" -c "$ASK" "$GOT"' /dev/null`
	const helped = `sleep 60 | "$1" -c "read line" & sleep 0.2; eval "$2"`
	for name, tc := range map[string]struct {
		tty, comm, ask, around, child string
		answered                      bool
	}{
		"an editor or an agent":            {tty: "stty raw -echo", comm: "editor", answered: true},
		"the prompt of bash, zsh, fish":    {tty: "stty -icanon -echo", comm: "bash"},
		"a prompt that echoes":             {tty: "stty -icanon -isig", comm: "shell"},
		"an editor that keeps signals on":  {tty: "stty -icanon -echo intr ^G", comm: "editor", answered: true},
		"a prompt of BusyBox":              {tty: "stty raw -echo", comm: "ash", ask: prompt},
		"BusyBox beside a job of its own":  {tty: "stty raw -echo", comm: "ash", ask: prompt, around: beside, child: "tail"},
		"a program in line mode":           {tty: "stty -echo -isig", comm: "cat"},
		"a shell on another machine":       {tty: "stty raw -echo", comm: "ssh"},
		"a shell that reads as an editor":  {tty: "stty raw -echo", comm: "ksh"},
		"a script that runs ssh":           {tty: "stty raw -echo", comm: "connect", around: carried, child: "ssh"},
		"a script that runs an editor":     {tty: "stty raw -echo", comm: "edit", around: carried, child: "editor", answered: true},
		"a plain shell's script":           {tty: "stty raw -echo", comm: "ash", around: carried, child: "editor", answered: true},
		"a program that records a shell":   {tty: "stty raw -echo", comm: "sh", around: recorded, child: "recorder"},
		"a program that records an editor": {tty: "stty raw -echo", comm: "sh", around: edited, child: "recorder", answered: true},
		"an agent with a helper":           {tty: "stty raw -echo", comm: "agent", around: helped, child: "docker", answered: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			program, got := filepath.Join(dir, tc.comm), filepath.Join(dir, "got")
			script := tc.tty + "; " + cmp.Or(tc.ask, ask)
			command := []string{program, "-c", script, got}
			programs := map[string]string{program: "/bin/sh", filepath.Join(dir, "editor"): "/bin/sh"}
			if tc.child != "" {
				child := filepath.Join(dir, tc.child)
				programs[child] = "/bin/sh"
				if tc.child == "recorder" {
					programs[child] = "/usr/bin/script"
				}
				command = []string{program, "-c", tc.around, got, child, script}
			}
			for name, of := range programs {
				if err := os.Symlink(of, name); err != nil {
					t.Fatal(err)
				}
			}
			h := NewHandler(command, WithLogger(nil))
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
