//go:build !linux

package main

// hardenProcess does nothing here: the umask and the dumpable flag
// (harden_linux.go) are Linux's, where the bot is deployed; other OSes are
// for development.
func hardenProcess() error { return nil }

// makeDataPrivate does nothing here, for the same reason.
func makeDataPrivate() {}
