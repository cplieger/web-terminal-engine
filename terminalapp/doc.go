// Package terminalapp is the server around the terminals of an app: its ports and
// certificates, the store with its backups, the sign-in, the settings, and the calls that
// a page and a program with an API key make.
//
// Open reads the environment, opens the store and the accounts. The app then makes its
// terminal.SessionManager, and Run serves until it is told to stop. What only one app has
// stays with that app and is handed in: rows, settings, rights and parts of its own.
package terminalapp
