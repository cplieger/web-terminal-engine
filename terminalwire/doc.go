// Package terminalwire serves the terminals of a [terminal.SessionManager] as rows of a
// [httpwire.Table]: the list, what programs said, the calls that open, close, name and
// move a terminal, and the WebSocket. A server without a table of its own uses the
// manager's handlers instead.
package terminalwire
