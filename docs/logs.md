# Log lines

This page lists the lines that the engine writes to the logger of your app, for whoever searches that log or alerts on it. Each line has a fixed name as its message, and where the name does not say it all, a sentence for a person in `detail`. The names stay the same whatever happens, and the rest of a line can change. A test holds this list against the code.

`session` and `session_id` are the short form of an id, from which nobody can open the terminal.

| Line | Level | What it says |
| --- | --- | --- |
| `terminal.callback.panicked` | `ERROR` | A function of the app ended in a panic. The terminal goes on. `callback` says which. |
| `terminal.program.start_failed` | `ERROR` | The program could not be started, so the terminal closes. |
| `terminal.connection.refused` | `WARN` | A connection of a page was not taken. |
| `terminal.containment.kill_failed` | `WARN` | The kernel could not end the programs of this terminal, so they are looked for another way. |
| `terminal.containment.not_used` | `WARN` | The programs of this terminal are found another way when it ends. |
| `terminal.create.limit_reached` | `WARN` | As many terminals are open as may be. |
| `terminal.ephemeral_input.throttled` | `WARN` | A page sends more reports of the mouse than are taken in this time. |
| `terminal.history.throttled` | `WARN` | A page asks for more than is given in this time. |
| `terminal.input.overflowed` | `WARN` | Too much was typed before the program started, so the terminal was closed. |
| `terminal.leftovers.ended` | `WARN` | Programs that had left their terminal were ended with it. |
| `terminal.leftovers.not_searched` | `WARN` | A program that leaves this terminal goes on running after it. |
| `terminal.leftovers.remain` | `WARN` | Programs that had left this terminal go on running. |
| `terminal.leftovers.search_incomplete` | `WARN` | A program that had left this terminal can go on running. |
| `terminal.list.last_save_failed` | `WARN` | The list of the open terminals could not be saved at the stop. The next start brings back what was saved before. |
| `terminal.list.save_failed` | `WARN`, and `ERROR` once it goes on for long | The list of the open terminals could not be saved. It is tried again. |
| `terminal.message.not_utf8` | `WARN` | A page sent something that is no UTF-8 text. The connection is closed. |
| `terminal.message.unexpected` | `WARN` | A page sent text where none belongs. The connection is closed. |
| `terminal.message.unknown` | `WARN` | A page sent something that this server does not know. The connection is closed. |
| `terminal.message.unreadable` | `WARN` | A page sent something that cannot be read. The connection is closed. |
| `terminal.page.newer` | `WARN` | The page is newer than this server. |
| `terminal.page.too_old` | `WARN` | The page is older than this server can speak to. |
| `terminal.ping.failed` | `WARN` | The page does not answer, so the connection is closed. |
| `terminal.ping.missed` | `WARN` | The page has not answered in time. The next answer gets longer. |
| `terminal.ping.wait_capped` | `WARN` | The connection is slow, and the server waits no longer than this for an answer. |
| `terminal.restore.create_failed` | `WARN` | This terminal does not come back. |
| `terminal.resume.throttled` | `WARN` | A page asks for more than is given in this time. |
| `terminal.session.record_not_saved` | `WARN` | The program of a terminal still wrote at the stop, so it does not go on after the start. |
| `terminal.size.not_applied` | `WARN` | The program keeps the size it had. |
| `terminal.status_stream.dropped` | `WARN` | A page does not read the stream fast enough. It connects again. |
| `terminal.status_stream.refused` | `WARN` | As many pages read the stream as may. |
| `terminal.access.ended` | `INFO` | The sign-in behind a connection has ended, so the connection is closed. |
| `terminal.attach.asked` | `INFO` | Somebody asked to open a terminal, let in or not. `AttachLog` writes it. |
| `terminal.containment.enabled` | `INFO` | The programs of each terminal get a group of their own in the kernel. |
| `terminal.containment.leftovers_removed` | `INFO` | Groups of terminals from before the start were removed. |
| `terminal.cost.measured` | `INFO` | What a terminal uses now: memory, programs and tasks. |
| `terminal.list.save_recovered` | `INFO` | The list of the open terminals is saved again. |
| `terminal.page.forgotten` | `INFO` | A page that has been away for long is forgotten. When it comes back it cannot tell which of its last input has arrived. |
| `terminal.page.too_slow` | `INFO` | A page does not keep up with what the program writes. It connects again. |
| `terminal.program.ended` | `INFO` | The program of a terminal has ended. `error` says how. |
| `terminal.program.started` | `INFO` | The program of a terminal runs. `command` is its command line, or what `WithCommandLogValue` says. |
| `terminal.restore.done` | `INFO` | The terminals from before the start are back. The numbers say how many. |
| `terminal.restore.other_user` | `INFO` | The list was saved by another user of the system, so no program goes on. |
| `terminal.resume.input_unknown` | `INFO` | The page is told that its last input may not have arrived. |
| `terminal.resume.taken_over` | `INFO` | The page has a new connection, so its old one is closed. |
| `terminal.session.closed` | `INFO` | A terminal was closed. |
| `terminal.session.created` | `INFO` | A terminal was opened. |
| `terminal.session.expired` | `INFO` | A terminal was closed, since no page was connected for as long as is allowed. |
| `terminal.size.changed` | `INFO` | The terminal has another size. `asked_by` says why. |
| `vt.sequence.unhandled` | `INFO` | A program sent a command that the terminal does not know. It has no effect. |
| `terminal.containment.group_not_removed` | `DEBUG` | The group of a terminal that has ended stays in the kernel until the next start. |
| `terminal.containment.restore_failed` | `DEBUG` | The kernel did not take the settings of the groups back. |
| `terminal.containment.root_cleared` | `DEBUG` | The server's own programs were moved into a group beside those of the terminals. |
| `terminal.control.malformed` | `DEBUG` | A message of a page could not be read. It is passed over. |
| `terminal.control.unknown` | `DEBUG` | A page sent a message that this server does not know. It is passed over. |
| `terminal.ephemeral_input.not_read` | `DEBUG` | A report of the mouse or the focus was dropped, since the program reads no input. |
| `terminal.ephemeral_input.not_taken` | `DEBUG` | A report of the mouse or the focus came too late for the program. |
| `terminal.ephemeral_input.out_of_range` | `DEBUG` | A report of the mouse or the focus was empty or too long. |
| `terminal.ephemeral_input.too_early` | `DEBUG` | A report of the mouse or the focus was dropped, since the program had not started. |
| `terminal.frame.sent` | `DEBUG` | A change of the screen went out to the pages. |
| `terminal.history.not_declared` | `DEBUG` | A page asked for earlier lines without having said that it can. |
| `terminal.history.out_of_range` | `DEBUG` | A page asked for lines that cannot be. |
| `terminal.history.too_early` | `DEBUG` | A page asked for earlier lines before it had said which terminal it shows. |
| `terminal.program.start_too_late` | `DEBUG` | The terminal was closed before its program started. |
| `terminal.program.write_failed` | `DEBUG` | What was typed did not reach the program. |
| `terminal.program_resume.refused` | `DEBUG` | A program's report on how it goes on was not taken. `reason` says why. |
| `terminal.redraw.released` | `DEBUG` | The screen was sent after a change of its size. |
| `terminal.title.unavailable` | `DEBUG` | The terminal is named after its command. |

## The server of the apps

The apps that are built on `terminalapp` write these lines too. The libraries below them have lists of their own: [httpserver](https://github.com/cplieger/go/blob/dev/httpserver/docs/logs.md), such as `httpserver.request.answered` for each call, [the store and its backups](https://github.com/cplieger/go/blob/dev/sqlitestore/docs/log-lines.md), and [the conditions](https://github.com/cplieger/go/blob/dev/health/docs/conditions.md#the-log), such as `condition.state.began` when something goes wrong. `memlimit.limit.near` says that the container needs more memory.

| Line | Level | What it says |
| --- | --- | --- |
| `backup.restore.failed` | `ERROR` | What somebody asked to bring back was not brought back. |
| `backup.settings.read_failed` | `ERROR` | The settings of the backups cannot be read, so the usual number is kept. |
| `store.files.open_failed` | `ERROR` | Nothing but the sign-in and the backups works until a backup has been brought back, on the page or by the command. The files stay as they are. Or: Nobody can sign in until this is repaired and the app has started again. The files stay as they are. |
| `store.key_file.away` | `ERROR` | The app runs without the secrets it has stored. Stop the app, put the key file back that this store was used with, and start it again. Where it is lost for good, the command new-key makes a new one. A file that lies there has to be moved away for that, before another start. |
| `store.outage.page_failed` | `ERROR` | No page says what is wrong, but /healthz does. |
| `api.lines.not_ended` | `WARN` | A connection was still open when the server ended. |
| `app.admin_socket.not_open` | `WARN` | The commands of `<program> admin` do not work, and everything else does. ADMIN_SOCKET can name a place on another disk. |
| `app.health.not_written` | `WARN` | An answer of `/healthz` did not reach the one who asked. |
| `app.names.not_applied` | `WARN` | The certificate does not have the app's new name yet. The next change of the address, or a restart, tries again. |
| `backup.restore.unknown` | `WARN` | Nobody can say whether what somebody asked to bring back was brought back. |
| `needs.first_seen.unread` | `WARN` | Nobody can tell since when a trouble stands, so each is said to stand since this start. |
| `store.files.lost` | `WARN` | There was a store here, and its files are gone. Open the app to bring a backup back, or to begin with nothing. `left` names what the lost store has left: its key file, and the folders with its backups. |
| `store.key_file.unchecked` | `WARN` | Nobody can tell whether the key file is the one that this store was used with. |
| `store.state.unread` | `WARN` | The list of what is wrong has only what is known without it. Or: Nobody can say whether somebody has come in without a second factor. Or: Nobody can say whether the settings of the sign-in count. Or: Nobody can say whether somebody has to look at the settings. Or: Nobody can tell. Or: No backup is made until the app knows that somebody has set it up. |
| `app.env.not_read` | `INFO` | A setting in the app has taken the place of each of these variables. Take them out of the compose file. |
| `settings.value.refused` | `WARN` | What the variable says does not count. `name` is the variable, and `counts` what is used in its place. |
| `app.start.cancelled` | `INFO` | Somebody has stopped the app before it served. |
| `app.start.failed` | `ERROR` | The app did not get to serve. `stage` is the step, and `error` says what to do. |
| `app.run.failed` | `ERROR` | The app ends by itself. `stage` is the part that ended it. |
| `app.service.restarting` | `INFO` | Somebody has asked to bring something back, which the next start tries. |
| `backup.change.asked` | `INFO` | Somebody asked to make, bring back, move or delete a backup. The line says what and who. |
| `backup.restore.stopped` | `INFO` | A stop has ended what somebody asked to bring back. |
| `store.files.created` | `INFO` | A new store was made in `folder`. |
| `store.key_file.created` | `INFO` | The key file was made at KEY_PATH. Whoever has it and the store can read the secrets in the store, so keep a copy of it apart from the backups. |
