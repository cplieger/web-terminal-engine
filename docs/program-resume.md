# Program resume (OSC 7577)

This page covers how a session can remember the command a program asked to be resumed with, so a host can bring that program back after a restart. It is for a developer whose host saves and restores sessions, as [Restoring sessions](session-restore.md) describes.

The engine implements the terminal side of the [Program Resume Protocol](https://www.superlogical.com/rex/docs/build/program-resume), revision 0.5. A program reports its resume command with an `OSC 7577` sequence. The engine checks each report and keeps the result as a record. The engine never runs a record. Your host reads it, saves it and decides what to start at the next boot.

## Turning it on

Pass `WithProgramResume(true)` to `NewHandler`, or to every handler your session factory builds. It is off by default. A resumed command runs later with the server's rights, without anyone typing it, and the protocol asks a terminal running as root not to accept reports without an explicit opt-in.

With the option on, the engine creates a new random token for each session. The token is 26 characters from a cryptographic random source, and the first process of the session receives it as `OSC7577_TOKEN`. A program that finds the variable knows it can report. A program that does not find it has no token, so it never reports.

The engine assumes the server's process credential is fixed for the manager's life. It reads the real and effective user ids when it captures, parses or restores a session set, and does not follow a change made while sessions run. A process whose real and effective user ids differ owns no user id: it stores no record and resumes none.

Whether the option is on or off, the engine removes `OSC7577_TOKEN` from the server's own environment and from `WithEnv` before it starts a process. A server started inside another terminal therefore never passes that terminal's token on, as the protocol requires.

## What a report must pass

A report is ignored when it has no effect at all, and rejected when the engine verified it and refuses it. A rejected report removes the session's record. A rejected report with no usable `pid` names no process, so it removes nothing. The engine checks each report in the order the protocol sets:

1. The body ends with `:mac=` and 64 lowercase hexadecimal characters. The `mac` must equal the SHA-256 hash of the body before `:mac=`, then one `:`, then the session's token. Otherwise the report is ignored.
2. The first `time` value is a whole number of seconds since the Unix epoch, within 60 seconds of the server's clock. Otherwise the report is ignored.
3. Every pair before the `mac` is `key=value`, with a lowercase key and a value from `A-Z`, `a-z`, `0-9` and `_.,+/=-`. No key repeats. Otherwise the report is rejected.
4. The report has a `pid`, and exactly one of `argv` and `clear`. `clear` is `1`. A `need` value names only keys the engine knows. Otherwise the report is rejected.
5. Each `argv` element and the `cwd` are standard base64 of UTF-8 text with no control character. Bidirectional-text controls and the line and paragraph separators are accepted, unlike in a [title](sessions.md#titles), because a file name can hold them. Padding is optional, and correct when present. The first element is an absolute path, or a bare name that does not start with `-`. The `cwd` is an absolute path. Otherwise the report is rejected.

Unknown keys are skipped. A body of `?` is ignored. A report whose `time` is earlier than the last report the session accepted, from any `pid`, is ignored and changes nothing, because every `pid` names the session's one record. A report with the same `time` is applied, so the check stops a replay only once a later second has been accepted.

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
| A pair with no `=`, such as a bare `pid` beside `pid=7` | Rejected, and `pid=7` stays usable |

The engine accepts an OSC payload of up to 4096 bytes (a full sequence of up to 4100 bytes) and up to 256 `argv` elements, above the protocol's floors of 2048 bytes for the full sequence and 64 elements.

## One record per session

The session keeps one record: the command of the last report it accepted, from any `pid`. A `clear`, or a rejected report with a usable `pid`, removes it. The protocol allows this last-write-wins storage, and it lets a terminal that cannot look up processes skip checking the `pid`. A server in a container is such a terminal: `/proc` can hide other users' processes, belong to another pid namespace, or hand an exited process's pid to a new one. So the engine reads no `/proc` for a report. It checks the `pid` only as text, which the `mac` covers.

This depends on what the protocol asks of a program: to remove `OSC7577_TOKEN` from its children's environment and to send `clear` when the user ends it. A child that never got the token cannot report.

`(*Handler).ProgramResume()` returns the record. The second result is `false` when the session holds none.

## How long a record lasts

The record's lifetime is bound to the session's first process, which the engine started and waits on, so it knows that process's exit exactly. When the first process exits on its own, the record lasts one second from the exit and then ends. Inside that second the process still counts as running, so the last report of a program that reports as it quits still applies. A report read after that second stores nothing.

`Close`, `Shutdown`, the idle reaper and a manager shutdown keep the record, whatever exits afterwards, and a saved record kept this way carries no end. A record whose first process had already exited more than one second before is dropped then, and so is one whose first process had ended when the session was closed while the engine had not yet seen that exit, since no one knows how long before the close it ended. Where the engine cannot check the process at the close (outside Linux, or when Linux refused a pidfd), an exit it sees afterwards counts as following the close only when the engine reaped the process after the close began and the process died of the close's own kill, `SIGKILL` or the terminal's `SIGHUP`; any other end, and a process reaped before the close whatever killed it, drops the record and keeps the tab. A signal sent by someone else just after the close looks like the close's own kill, so it keeps the record. Once a record is dropped this way, no later report brings one back. The grace runs from when the engine reaped the process, however late it records that. While the grace runs, `ProgramResume.Expires` holds its end, and a saved set keeps it, so a restart after that moment resumes nothing, and `ProgramResume()` returns nothing past it either, even while the save removing the record keeps failing. The one-second grace covers a host shutdown that reaches the program a moment before the server, which is the case the protocol asks a terminal to keep. A longer grace would bring back a program the user had just quit. Reports in a read of the terminal that began before the session was closed still apply, even when the read returns after the close. Reports in a later read are ignored.

No other sequence changes a record, because any displayed text can send one. A hard reset (RIS) and a soft reset (DECSTR) leave every record as it was. So do a switch to or from the alternate screen, erasing the display or the scrollback, and `OSC 133` prompt marks.

## Reading and saving records

`SessionInfo.ProgramResume` carries the session's record in `List` and in the result of `CreateWith`. It is never sent to a client. The REST list and the status stream leave it out, because a record is a command line that can hold a secret.

A host that saves the records builds its manager with `WithSessionSetSave`, as [Restoring sessions](session-restore.md#saving-the-set) describes. The manager saves each record change on its own worker, and a record change is shown only once it is saved, so a crash can never bring back a record the host already reported cleared. The record is a resume hint, kept on a best-effort basis: a server that dies after a program exits but before it saves the set that holds the record's end leaves the record without one, and the next start resumes that program's command. The command then does again whatever it does when started: a chat program reopens the conversation it last reported and can retry a step the shutdown cut off, and a command with side effects repeats them. The engine makes no command safe to repeat. Which records to start is your host's decision in its `RestorePlan`.

`CaptureSessionSet` stores each session's record in `SessionSetEntry.ProgramResume`. A session whose first process exited normally is still captured while its record lasts, so a program that quits cleanly on the host's shutdown signal keeps its tab. `ParseSessionSet` refuses a set of this user whose stored record breaks the `argv` and `cwd` rules above, and drops the records of any other set unread. A stored record is as sensitive as a shell startup file, so write the set where only the server's user can read and change it.

## Resuming a record

`RestoreSessionSet` hands each entry, record included, to your `RestorePlan`, when the set was saved under the server's user id, which a process whose real and effective ids differ does not have; otherwise the entries arrive without records. To resume it, build the session's handler with `WithRestoredProgram(record)` beside `WithProgramResume(true)`, and start the command you derive from the record. The new session holds the record from its first moment, so a set saved before the program reports again still holds it. The restored record ends like any other: at the first report the session accepts or rejects with a usable `pid`, or one second after the first process exits on its own. A record that breaks the `argv` and `cwd` rules is ignored.

A host that runs a record owes the protocol these rules:

- Pass each `argv` element to the program as one argument. Never build shell text from an element.
- Look up a bare first element on the `PATH` of the environment the command starts in.
- Resume a record only as the user the server ran as when it saved the record. `RestoreSessionSet` checks the set's `uid` as a number, and a host that reads the file also checks that its own user owns it and that no other account can read or write it (mode 0600 or tighter). Read a set brought from another machine with `ParseUntrustedSessionSet`, as [Restoring sessions](session-restore.md#reading-it-back) explains.
- Skip a record whose `cwd` no longer exists.
- Start only a command that is safe to run again after its program ended, since a record left by a crash can start it once more.
- Do not retry a resume that failed. A session whose restored command exits on its own drops the record, so the next saved set no longer holds it.

The engine does not show a record to anyone. A host that does must escape it first, because characters the protocol allows, such as a right-to-left override, can still mislead.
