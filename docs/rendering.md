# Colors, links and input

This page covers how the engine picks colors, decides how many cells a character takes, links URLs in a program's output, and turns keys, taps and mouse gestures into terminal input. It is for a developer who themes the terminal or wires input by hand.

## Colors

The 256-color cube and the grayscale ramp follow the xterm formula, and a truecolor run is the RGB value the program sent. The 16 base colors, SGR 30 to 37 and 90 to 97 plus their background forms 40 to 47 and 100 to 107, are different. No standard assigns them RGB values, so every terminal chooses its own.

This engine uses [kitty's published default palette](https://github.com/kovidgoyal/kitty/blob/master/kitty/options/definition.py), because kitty's default background is pure black, which is what the reference UI renders on. Colors resolve on the server, so a run reaches the browser as a resolved `0xRRGGBB` value. A program can override any slot at runtime with OSC 4. `WithTheme` sets your own palette.

### Minimum contrast

Because colors resolve on the server, a program picks a palette slot without knowing the RGB value you gave it. It cannot tell whether its choice is readable on your background, so the terminal has to handle legibility:

```go
h := terminal.NewHandler(cmd, terminal.WithMinimumContrast(4.5))
```

A foreground below the floor blends toward white or black until it reaches that WCAG contrast ratio against its own run's background. The ratio is clamped to 1 to 21, and 1 turns the floor off. It is off by default, so an engine upgrade never recolors an existing setup. 4.5 is the WCAG AA floor for body text. It is also the default of VS Code's integrated terminal, which sets it through xterm.js's `minimumContrastRatio`. iTerm2's Minimum Contrast setting does the same job.

The floor never does four things:

- It never changes a background.
- It never changes the default foreground, which your CSS owns and swaps under DECSCNM reverse video.
- It never reveals concealed text, SGR 8.
- It never changes what an OSC 4 query reports. A program reads back the entry it set, not the value painted over it.

Use the floor together with a palette that suits your background. The palette keeps the adjustment rare. The floor covers three cases no palette can, which are a program's own OSC 4 overrides, the dark corners of the 256-color cube, and truecolor a program chose blind.

## Character width

The `vt` screen follows Unicode's East Asian Width rules, [UAX #11](https://www.unicode.org/reports/tr11/). Wide and fullwidth characters, such as Chinese, Japanese and Korean text, take two cells. A single emoji shown in emoji style also takes two cells. Ambiguous-width characters take one cell, and combining marks take none. Joined emoji sequences are the exception, as [Unsupported VT features](non-goals.md) describes.

## Links

A bare `http://` or `https://` URL in a program's output reaches the browser already linked. The `vt` package finds it on the server while it renders a row, and marks the covered runs with the full URL and the `AttrAutolink` bit, 1024. A URL the terminal wrapped across rows, or one the program wrapped itself with its own indent, is one link with one target rather than a fragment per row.

A link the program set itself with OSC 8 wins and is never overwritten. The server alone decides what is a link: the client anchors only runs that carry a URI and never scans text itself, so a row the server sends without link marks (a row over the size ceiling) renders as plain text, and a server older than wire revision 4 sends bare URLs unlinked. The client underlines the two kinds differently. An automatic link covers exactly the matched text, so it is underlined all the time. An OSC 8 link is underlined on hover.

The scan looks at the four rows of a wrap chain nearest the row it renders, which keeps the work per row constant. Four rows cover any real URL down to about 40 columns.

A longer URL links imperfectly rather than not at all. Rows near its start link to a URL cut at the edge of the window, and rows far enough past the start carry no link, because the scheme has left the window. At 20 columns, a 100-character URL wraps to five rows. The first three link to its first 80 characters, and the last two are not clickable. Widening the window would cost time on every row of every render, so the limit stays.

## Keyboard

The `keyboard` namespace turns a `KeyboardEvent` into the bytes a PTY expects. `mapKeyboardEvent(ev, modes)` returns either bytes to send or a local action, such as a scroll, and `keyActionBeforeModes(ev)` gives the action for a caller that must decide at keydown before the modes are known. It reads no modes: a key every mode state treats alike gets that action, an unmodified key some state sends is the terminal's, and a Ctrl, Alt or Meta chord some state leaves unsent stays the browser's. `bracketPaste(text, modes)` and `prepareTextForTerminal` do the same for pasted text: `bracketPaste` answers a body and a closing tail, so a sender that cancels the rest of a long paste still closes the bracket (`bracketTextForPaste` joins the two). `isInterruptInput(text)` says whether bytes from a sink with no `KeyboardEvent`, such as the toolbar, are an Escape or a Ctrl+C. Every function that depends on a mode takes the mode state as an argument, and an engine's `modes` satisfies it. The module touches no DOM and sends nothing.

It honors application cursor keys, application keypad, bracketed paste, and the kitty keyboard protocol's disambiguate flag. When an application turns that protocol on, keys that type nothing arrive as kitty escape codes: Escape, the Ctrl and Alt combinations, function keys and the keypad's navigation keys. A key that types a character, an AltGr character included, still arrives as text. [Unsupported VT features](non-goals.md#the-kitty-keyboard-protocol) lists which kitty flags are honored.

A Ctrl or Alt combination reports the character the key types on the user's layout without Shift, as the protocol's key codes require. Ctrl+A on AZERTY arrives as Ctrl+A and Ctrl+C on Dvorak as Ctrl+C, as in legacy mode. The browser reports only what a key types under the modifiers held, so some combinations report where the key sits on a US keyboard instead:

- With Shift held on a layout other than US QWERTY. Dvorak Ctrl+Shift+C arrives as Ctrl+Shift+I, and AZERTY Ctrl+Shift+A as Ctrl+Shift+Q.
- With an Alt that composes a character: Option on macOS and iOS, Alt on Android, and AltGr. AZERTY Option+A arrives as Alt+Q. Android Alt composes on only some keys and the page cannot tell which, so on Android every Alt chord on a non-US layout reports the US position. Android Dvorak Alt+C arrives as Alt+I, while Ctrl+C without Alt arrives as Ctrl+C. An Android tablet in Chrome's desktop mode reports itself as Linux, so the engine treats Alt on any Linux browser with a touchscreen the same way, a touchscreen Linux laptop included.
- On a letter key that types a non-Latin letter or mark, which reports the key's Latin letter, so Russian Ctrl+С arrives as Ctrl+C. Programs bind the Latin letter, and the protocol's field for it is the report-alternate-keys flag, which the engine does not honor.

A non-Latin letter on another key arrives as itself, so Russian Ctrl+Ю reports `ю`. Punctuation on a letter key reports itself, so Greek Ctrl+Q arrives as Ctrl+;. A key that types two characters, such as the lam-alef ligature on Arabic 101's B key, sends nothing under Ctrl or Alt.

Without Shift or a composing Alt, two keys report the same code when they type the same lowercased character, such as `IntlBackslash` and `Backslash` on layouts where both type `\`. A key that reports its Latin letter or its US position can also share a code with a key that types that character. A layout that puts Cyrillic `с` on the C key and Latin `c` on the X key sends Ctrl+C from both.

Under Shift or a composing Alt, the keys outside the US letter, digit and punctuation keys, such as Space, `IntlBackslash`, `IntlRo` and `IntlYen`, report the character they type, lowercased. Option+Space reports the no-break space, Option+¥ on a Mac JIS keyboard reports `\`, and Ctrl+Shift on such a key typing `Ä` reports `ä`. A character whose lowercase is two characters reports itself, so such a key typing `İ` reports `İ`.

On Russian and several other layouts Shift+`IntlBackslash` types `/`, so Ctrl+Shift on `IntlBackslash` and on `Slash` both arrive as Ctrl+Shift+/, a known limitation.

A Windows layout that defines a printable character on a key's Ctrl level reports that character. Persian, Khmer, Sinhala Wij 9 and Thai Kedmanee do so on some digit and punctuation keys. A key level, base, Shift or Ctrl, that types a non-printable character reports the key's US position in a Ctrl or Alt chord. Hebrew's U+200E and U+200F on the two bracket keys' Ctrl level are such characters. Space types U+200B on its Lao Ctrl level and its Khmer base level, and U+200C on its Persian Shift level, so Space reports 32. On a key outside the US letter, digit, punctuation and Space keys, such a chord sends nothing.

Caps Lock changes no code where the capital it types lowercases back to the same letter. Where Caps Lock makes a key type another character, the code follows the character the key types with Caps Lock on:

- On Windows layouts whose Caps Lock acts as Shift on digit and punctuation keys, such a key reports its shifted character. French AZERTY Ctrl+& reports `1`, and Ctrl+ù reports `%`.
- Hebrew Caps Lock makes some punctuation keys type Latin letters, which report as those letters: Ctrl on the `/` key reports `q`.
- On Turkish and Azerbaijani layouts, the dotted and dotless i keys change. Caps Lock with `ı` types `I`, which lowercases to `i`, and with `i` types `İ`, which has no one-character lowercase and reports itself.

## Mobile key toolbar

The `toolbar` namespace is the engine's one DOM widget. `bindMobileToolbar({ toolbar, send, ids? })` wires an existing container's Ctrl, arrow, Tab, Enter and Esc buttons to a send function, which receives each press as an encoder to call, with the mode state, when it sends. Ctrl is sticky and is consumed when the next character is typed. The arrows follow the mode state they are encoded under, so a toolbar arrow sends the same bytes as the physical key. It returns a `MobileToolbarController`, and `DEFAULT_TOOLBAR_IDS` names the default button ids.

## Mouse

`createMouseController` encodes SGR 1006 mouse reports while the application has mouse tracking on. Two optional members of its `MouseInputHandler` set the coordinate frame. `gridElement` names the element whose box is the grid, and `gridSize` gives the grid's size on screen, `renderer.gridSize`. Every report is clamped into that grid.

Mouse input is best-effort, and `sendReport` returns whether a report reached a live socket. Wire it to `connection.sendEphemeral`, which sends only on a live socket and never queues a report for after a reconnect. A click made before a disconnect is therefore not replayed after the screen has been repainted. Four rules follow:

- A release is sent only for a press that was delivered.
- A drag reports a held button only while the application believes that button is down.
- After a reconnect, `resyncGesture()` releases a button left pressed. The connection calls it once the server has declared its capabilities. A gesture whose tracking mode has since been turned off is dropped instead, because a release nobody asked for reaches the program as typed input.
- Motion is coalesced to one report per animation frame, the latest one. Press, release and wheel are never coalesced, because a wheel report is a step count and dropping one loses scroll distance. A touch swipe's wheel reports of one move or frame go out as runs of identical reports, at most 64 bytes per `sendReportBatch` call, so each run costs the server's input limit one payload. Wire `sendReportBatch` to `connection.sendEphemeralOnly`, which never falls back to the reliable input queue: against a server that takes no best-effort input the swipe's reports are dropped, so they never reach the program as typed input after it stopped tracking, or replay after a reconnect. From 6.6 the server's limit is 500 payloads a second per socket after a burst of 240. A touch scroll spends at most half of it, 250 runs a second after a burst of 120, metered by when the controller sends rather than by the event's timestamp. Without `sendReportBatch` a one-finger swipe is the browser's, because `sendReport` may fall back to typed input. A payload that would leave more than 8 ms after the allowance charged it, because a callback stalled, goes back with its charge and is metered again when it leaves, so a stall never bunches payloads the allowance had not refilled for. Steps past the allowance stay owed, in the order the finger made them, and go out on later frames. A swipe owes at most 4096 rows in at most 64 runs of one direction; past that, the finger's further travel is left to the browser and a fling stops coasting, while the rows already owed still go out in order. Anything that ends the swipe or its fling (a new touch, the browser taking the touch, a mode change, a new grid or cell size, `disarmGesture()`, a mouse press or wheel, the page being hidden or its window losing focus, a `touchcancel`), including one a host callback causes inside a payload, drops the steps still owed. An older server allows 125 payloads a second, so against it a long fast swipe over rows under about 8 px can lose steps; upgrade the Go and TypeScript halves together.
- The server reserves none of its limit for any kind of report. A touch scroll leaves the other half to everything else the controller sends, but a host that also sends faster than that half, such as a physical wheel or trackpad firing more events a second than the frame rate beside a held drag, can find the limit empty. Then a report is refused like any other: a wheel step is lost, and a refused release leaves the program believing the button is still down until the next press or release of it.

`disarmGesture()` forgets a held gesture and stops a touch swipe or fling without reporting anything. `connection.setSession` and `forgetSession` of the active session call it before the socket moves, when the connection's `mouse` has it, so the incoming session is not sent a release for a press it never saw. They also call the optional `scroll` member's `dropPress()`, so a press on the outgoing session holds no bottom pin of the incoming one. `interruptGesture()` ends a touch swipe or fling and drops a queued hover; the host calls it whenever focus moves to another control in the same window, from the terminal or not (a capture `focusin` on the document); where focus already rests is no signal, because a swipe moves no focus. `setClientFocus` does not call it, because a host can let go of focus inside its own press and a fling must outlive that. A mode subscriber or host callback that switches session while a modes frame is applied leaves the incoming session's waiting input for that session's own modes. A press recorded under tracking is forgotten when tracking turns off, so a program that turns it on again gets no release for it.

### Touch

While the application has mouse tracking on, on the normal or the alternate screen, a one-finger vertical swipe sends wheel reports instead of scrolling the page. It sends one report per rendered row of finger travel: wheel down (button 65) while the finger moves up, wheel up (button 64) while it moves down. Every report of a swipe carries the cell where the touch started and no modifier. A fast move sends every row it crossed in the same event.

When the finger lifts while still moving, a fling keeps sending reports. Its velocity decays exponentially with a 325 ms time constant, the curve [Ariya Hidayat describes](https://ariya.io/2013/11/javascript-kinetic-scrolling-part-2) for iOS's normal deceleration. Its launch speed is the finger's vertical travel over the last 100 ms of moves. A sideways move or a pause adds no sample, and the lift's own position is not one, as in Android's velocity tracker. Android's limits decide when it starts: no fling after the finger rested 40 ms before lifting or below 50 px/s, and a launch speed of at most 8000 px/s. A lift that lands 8 px or more back against that motion launches none. A new touch, a mouse press or wheel, any change of the modes that decide what the reports say (tracking turning off, the tracking mode number changing, the modes becoming unknown, the encoding switching between cells and pixels), a new grid or cell size, `disarmGesture()`, `interruptGesture()`, `dispose()`, `pagehide`, `freeze`, a `pageshow` that restores the page from the back-forward cache, the page being hidden, its window losing focus, another control taking the touch's pointer capture and the browser cancelling the touch's pointer each stop it at once, so a fling never resumes into a program that turned tracking on again. A tap that stops a fling stops it without reaching the application: the controller cancels that touch's `touchend`, so the browser sends no mouse events or click for it, as a native scroller consumes the touch that stops its fling. The stopping touch is otherwise a new touch: it can go on to a swipe, and with a second finger it is a two-finger gesture. Held still, it stays the terminal's: its moves inside the slop and its cancelable `touchend` are cancelled, so a host that skips a cancelled `touchend` never takes it as a long press. Where the browser does not let the `touchend` be cancelled, or the controller never hears it, the controller reports none of the mouse events the browser derives from it at the lifted point within a second and stops their `click`, before a link handler on the terminal runs; a mouse's, trackpad's or pen's own click there is still reported, told apart by `sourceCapabilities`, by the `pointerType` a click carries, or, without either, by the mouse or pen pointer event a physical click fires first with no touch event after it; a keyboard activation's click is never a touch's. A pen counts as a touch where the browser delivers it as touch events, as Safari does.

`disarmGesture()`, any change of the modes that decide what the reports say, a new grid or cell size, and the page being hidden or its window losing focus each end the gesture. Each also drops a hover waiting for its frame and forgets the last hover delivered, so the next one in the same cell is sent. A finger still down then moves nothing until it lifts, and after `disarmGesture()` its `touchend` is cancelled. Each touch owns the mouse events the browser derives from it, from its `touchstart` until its `click` or a second after its lift; a finger held down while the page is hidden still owns them from its lift. Those of a touch that started before a session switch or mode change, even one already lifted, are not reported and their `click` is stopped, since they aim at what the terminal showed before; a child that stops the `mouseup` does not change that. A mode change from one untracked state to another, such as the modes becoming unknown and known again across a reconnect, and the page being hidden while tracking is off, take nothing from a touch: no application saw it, so its click and the host's tap handling go on as usual. Losing input focus or the touch's pointer capture takes nothing from a touch either, tracking on or off: the page under the finger is unchanged, so a tap whose own press moved focus off the terminal still reaches the program. The browser delivers those events in order, so the events at a point go to the oldest lifted touch there that has not had them; where touches from both sides of a session switch or mode change fit, the controller cannot tell whose they are and reports none of them. A press or click derived from a touch the controller never heard lift shows that it lifted, and ends it. Every controller on a document shares one listener for these events there, in the capture phase, which decides each event against every terminal's touches at once, so it stops one before any listener sees it, and before a child can dispatch another inside it. The event of a touch the terminal owns is stopped wherever it lands: on an element covering the terminal, on another terminal, or anywhere once the page hid or removed the terminal. A disposed controller keeps stopping its touches' events until a second after each one's lift, however long the finger stays down. `touchOwned(e)` answers the same question for a host's own handlers, and also answers true for a swipe the terminal took. The page being hidden also lets go of every finger's listeners, since its lifts may never arrive, and launches no fling from a lift that comes after it; a finger still down then is no part of a later gesture. A report callback that disarms, changes the modes or geometry, or disposes the controller ends the rest of that event's reports, and a press it reported is not recorded as held. A grid or cell size change is read through the handler's optional `layoutRevision`, the renderer's count of accepted changes, so a change and its reversal between two reads still end the gesture. The scroll controller lets go of each native touch's row when that touch ends, every row when the page hides, and its press hold when a view is restored. Its press ends when the last finger that began in the terminal lifts, or is missing from a later touch event's list; a finger elsewhere on the page holds nothing. A scroll call, quiet window or intent whose follow callback restores another view writes nothing into it.

The controller takes a swipe only after it has travelled 8 px, Android's touch slop, more vertically than horizontally, within 400 ms of the touch, Android's long-press timeout, and only when the browser still lets it cancel that move. A move it cannot cancel means the browser has started scrolling: the swipe stays the browser's, and a swipe already taken stops reporting and launches no fling. Until then it cancels nothing, so these keep their behaviour:

- A tap reaches the application through the browser's compatibility mouse events, as one press and one release.
- A long press still selects text or opens the host's menu, even when the finger drifts past the slop after 400 ms.
- A horizontal swipe stays the page's.

With tracking off the controller handles no touch, and a swipe scrolls the history natively. It then holds no `touchmove` listener that could cancel, so the browser starts that scroll without waiting for the page: it adds one when the application turns tracking on and removes it when tracking turns off. Its `touchend` listener stays, since a `touchend` listener delays no scroll, so the controller hears every lift and a tap made with tracking off is never treated as a finger still down at a later `disarmGesture()`.

While tracking is on, a two-finger vertical drag, and its fling, scroll the history. One test, run on every move from the positions where the second finger touched down, decides what the two fingers are doing:

- A change of their spread by more than 16 px is a pinch, at once. That is Android's scale-gesture span slop, twice the touch slop.
- Until each finger has moved 8 px the gesture stays open, so a finger that starts a frame late still joins the drag. The spread and the angle are checked on every move and at the lift without that wait, before the drag is taken and after, so a twist about one finger counts even when that finger drifts a few pixels or the twist later straightens. Once either is past its threshold the gesture is the host's until both fingers lift. After one finger lifts, the other's position against the lifted finger's endpoint is checked the same way on every move.
- A change of the angle between them by more than 15.3 degrees is a rotation, the rotate threshold of Mapbox's Android gesture detector.
- Otherwise it is a drag when both fingers move the same way, more vertically than horizontally, and their midpoint travels farther than their spread changed and than the arc the angle change sweeps.

A pinch, a rotation or anything else is the host's, zoom included, and a drag that turns into one stops there and coasts nothing. The fling waits until both fingers have lifted, and its speed counts from when the second finger touched down. Pass `scrollHistory`, which `createTerminalEngine` wires to the scroll controller's `scrollBy`; it returns the room the history has left that way, and a step that leaves none arms or ends no coast, so the next tap is a click. Without it the browser keeps the gesture, but Chromium treats any scroll with more than one finger as a pinch for `touch-action` and blocks it wherever pinch zoom is disallowed ([crbug.com/632525](https://crbug.com/632525)), so under `touch-action: pan-x pan-y` it scrolls nothing.

The controller counts only the fingers that touched down on the terminal, each until its own lift, even after a repaint removed the node it touched. A finger resting elsewhere on the page, such as on a toolbar, is not part of the gesture, so a one-finger swipe beside it still sends wheel reports.

Touch needs `modes.subscribe`. A controller given only the four mode readers handles the mouse and the wheel and leaves every touch to the browser.

The host's `touch-action` over the terminal must disallow double-tap zoom, as `pan-x pan-y` does. Otherwise the browser waits about 300 ms after each tap before it sends the tap's mouse events.

The view still differs from native scrolling. It moves in whole rows rather than pixels, each step waits for the application to repaint, and a fling cannot overscroll because the application owns the bounds.

## Focus

Focus is not mouse input. `connection.setClientFocus(focused)` reports whether the terminal widget has focus, and the server works out the DEC 1004 focus answer. It uses the attachment state, the report of every attached client, and its own `WithKeepUnfocused` setting. No client writes the focus bytes itself, because one client cannot answer for a session two devices share. A server too old to declare this capability gets no report.

## Scrolling

`createScrollController` follows the output while the reader is at the bottom and holds the view while they read scrollback. It owns the container's offset, so a page moves the view through it rather than by writing `scrollTop`:

- `scrollToBottom({ smooth })` follows the output again from the moment it is called. With `smooth: true` the browser animates the move, and the output that arrives during the animation is pinned when the animation ends.
- `scrollByPage(-1)` moves one viewport up and stops following. `scrollByPage(1)` moves one viewport down and follows again if it reaches the bottom.
- `scrollBy(deltaPx)` moves the view by that many pixels, positive toward the bottom, as the reader's own scroll: leaving the bottom stops following and reaching it follows again. The move is clamped to the content, a delta that is not a finite number is ignored, and it returns the pixels the view can still move in that direction, 0 at the end or for an ignored delta. It is on the `HistoryScrollController` that `createScrollController` returns, not on the `ScrollController` interface the renderer takes.

It also has two seams for the renderer:

- `noteContentShrink(scrollTopBefore)` says that a removed row, not a gesture, caused the scroll event about to arrive.
- `reconcileScrollRange()` moves the offset back inside the container's range when the browser did not do it after the content shrank.

The second exists because a browser is not required to clamp an offset the content shrank under. Blink and Gecko do it during layout, and WebKit does not. Without the correction, an iOS view stays past the end of the content after an application clears the screen, until the reader scrolls.
