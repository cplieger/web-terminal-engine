# Program resume (OSC 7577)

This page covers how a session can remember the command a program asked to be resumed with, so a host can bring that program back after a restart. It is for a developer whose host saves and restores sessions, as [Restoring sessions](session-restore.md) describes.

The engine implements the terminal side of the [Program Resume Protocol](https://www.superlogical.com/rex/docs/build/program-resume), revision 0.5. A program reports its resume command with an `OSC 7577` sequence. The engine checks each report and keeps the result as a record. The engine never runs a record. Your host reads it, saves it and decides what to start at the next boot.

## Turning it on

Pass `WithProgramResume(true)` to `NewHandler`, or to every handler your session factory builds. It is off by default. A resumed command runs later with the server's rights, without anyone typing it, and the protocol asks a terminal running as root not to accept reports without an explicit opt-in.

With the option on, the engine creates a new random token for each session. The token is 26 characters from a cryptographic random source, and the first process of the session receives it as `OSC7577_TOKEN`. A program that finds the variable knows it can report. A program that does not find it has no token, so it never reports.

Whether the option is on or off, the engine removes `OSC7577_TOKEN` from the server's own environment and from `WithEnv` before it starts a process. A server started inside another terminal therefore never passes that terminal's token on, as the protocol requires.

The option needs `/proc` to check who owns a report, so it works on Linux only. On other systems it sets no token and the session keeps no record.

## What a report must pass

A report is ignored when it has no effect at all, and rejected when the engine verified it and refuses it. A rejected report removes the records of the process it names. A rejected report with no usable `pid` names no process, so it removes nothing. The engine checks each report in the order the protocol sets:

1. The body ends with `:mac=` and 64 lowercase hexadecimal characters. The `mac` must equal the SHA-256 hash of the body before `:mac=`, then one `:`, then the session's token. Otherwise the report is ignored.
2. The first `time` value is a whole number of seconds since the Unix epoch, within 60 seconds of the server's clock. Otherwise the report is ignored.
3. Every pair before the `mac` is `key=value`, with a lowercase key and a value from `A-Z`, `a-z`, `0-9` and `_.,+/=-`. No key repeats. Otherwise the report is rejected.
4. The report has a `pid`, and exactly one of `argv` and `clear`. `clear` is `1`. A `need` value names only keys the engine knows. Otherwise the report is rejected.
5. Each `argv` element and the `cwd` are standard base64 of UTF-8 text with no control character. Padding is optional, and correct when present. The first element is an absolute path, or a bare name that does not start with `-`. The `cwd` is an absolute path. Otherwise the report is rejected.

Unknown keys are skipped. A body of `?` is ignored. A report whose `time` is earlier than the last accepted report for the same `pid` is ignored and changes nothing. A report with the same `time` is applied, so the check stops a replay only once a later second has been accepted. The engine keeps that time for up to 64 `pid`s and forgets a time once it is more than 60 seconds old. It then ignores a report from any `pid` whose `time` is earlier than the latest time it forgot, so a clock set back cannot make a forgotten `pid`'s earlier report count again. A report from a new `pid` while 64 recent times are kept is rejected.

| Report | Result |
| --- | --- |
| A `mac` that does not match, or no `mac` | Ignored |
| `mac` not the last key | Ignored |
| `time` more than 60 seconds from the server's clock, missing, or too large | Ignored |
| An OSC payload (`7577;` and the body) over 4096 bytes, or a sequence cut short, such as an ESC followed by anything but `\` | Ignored |
| A first element such as `./run.sh` | Rejected |
| Both `argv` and `clear` | Rejected |
| A relative `cwd` | Rejected |
| A `need` naming a key the engine does not implement | Rejected |
| More than 256 `argv` elements | Rejected |
| A `pid` that is missing, malformed, repeated or above 2147483647 | Rejected |
| A command whose `pid` is not running, is not the session's first process and holds no record in the session, or is not the session's first process or one of its descendants | Rejected |

The engine accepts an OSC payload of up to 4096 bytes (a full sequence of up to 4100 bytes) and up to 256 `argv` elements, above the protocol's floors of 2048 bytes for the full sequence and 64 elements.

## Which process owns a record

The `pid` names the program the command brings back. For a command report, the engine reads `/proc` and checks that this process is running and is the session's first process or descends from it, within 64 parent steps. It also stores the process start time, so a reused pid reads as a different process. A report from the session's first process, or from an owner that holds a record, still counts as that owner when the engine reads it just after the process exited, since a program often reports as it quits; a command it reports then ends one second after the engine sees the exit, which for the first process is the exit itself. A `clear` report is accepted from any `pid`, because it can only remove a record.

The engine keeps one record per owner, up to 16 per session. A report for a 17th owner is rejected, so a program that floods reports cannot push out its parent's record.

`(*Handler).ProgramResume()` returns one record. Among the records, it skips any whose owner has an ancestor that also holds a record, then returns the most recently accepted. A program that reported and started a child with the token therefore keeps its own command, and the child's command stands only once the parent sends `clear`. The second result is `false` when the session holds no record.

## How long a record lasts

A record ends when its owner sends `clear`, or when a later report for that owner is rejected. It also ends when its owner exits on its own. The engine checks running owners every 250 milliseconds and keeps a record for one second after its owner was seen gone, including a record the owner reported as it exited. A `/proc` read that fails for any reason other than the process being gone proves nothing: the owner is checked again at the next poll, a first process the session could not read when it started is read again at the next report, and a command whose owner cannot be read is rejected. Any report from the session's first process still ends the restored record when its `/proc` entry cannot be read, a rejected command included, until that process exits. A report from any other process whose entry cannot be read removes only that process's own record. A report never lengthens that second. When the session's first process exits on its own, every record of the session ends one second later.

`Close`, `Shutdown`, the idle reaper and a manager shutdown keep the records. A record whose owner had already been gone for more than one second is dropped then, and the rest stay, whatever exits afterwards. The one-second grace covers a host shutdown that reaches the program a moment before the server, which is the case the protocol asks a terminal to keep. A longer grace would bring back a program the user had just quit. Reports read from the terminal after the session was closed are ignored. Reports read before it still apply, and `ProgramResume` on a closed session waits for them.

No other sequence changes a record, because any displayed text can send one. A hard reset (RIS) and a soft reset (DECSTR) leave every record as it was. So do a switch to or from the alternate screen, erasing the display or the scrollback, and `OSC 133` prompt marks.

## Reading and saving records

`SessionInfo.ProgramResume` carries the session's record in `List` and in the result of `CreateWith`, with the owner's pid. It is never sent to a client. The REST list and the status stream leave it out, because a record is a command line that can hold a secret.

A host that saves the records passes `WithProgramResumeChange(fn)`. The engine calls `fn` after the reports from one read of the terminal store or remove a record, and just after a record's one-second grace has passed, so the host can save the change at once instead of on its next poll. `fn` must not block, and it can be called when nothing changed.

`CaptureSessionSet` stores each session's record in `SessionSetEntry.ProgramResume`, without the pid. A session whose program exited normally is still captured while its record lasts, so a program that quits cleanly on the host's shutdown signal keeps its tab. `ParseSessionSet` refuses a set whose stored record breaks the `argv` and `cwd` rules above. A stored record is as sensitive as a shell startup file, so write the set where only the server's user can read and change it.

## Resuming a record

`RestoreSessionSet` hands each entry, record included, to your `RestorePlan`, when the set was saved under this process's effective user id; otherwise the entries arrive without records. To resume it, build the session's handler with `WithRestoredProgram(record)` beside `WithProgramResume(true)`, and start the command you derive from the record. The new session holds the record from its first moment, owned by its first process, so a set saved before the program reports again still holds it. The restored record ends when the session accepts or rejects a report whose `pid` is the first process or one of its descendants, or when the first process exits. A report from any other `pid` leaves it in place. A record that breaks the `argv` and `cwd` rules is ignored.

A host that runs a record owes the protocol these rules:

- Pass each `argv` element to the program as one argument. Never build shell text from an element.
- Look up a bare first element on the `PATH` of the environment the command starts in.
- Resume a record only as the user the server ran as when it saved the record. `RestoreSessionSet` checks the set's `uid`, and a host that reads the file also checks that its own user owns it and that no other account can write it.
- Skip a record whose `cwd` no longer exists.
- Do not retry a resume that failed. A session whose restored command exits on its own drops the record, so the next saved set no longer holds it.

The engine does not show a record to anyone. A host that does must escape it first, because characters the protocol allows, such as a right-to-left override, can still mislead.
