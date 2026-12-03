package main

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
)

// shown is what a log line prints of s, text a user, the model or a tool
// wrote (a tool call's input, its result, a search's, a thinking block, a
// progress note): s itself, cut to limit runes (0 for no cut) with
// "...(truncated)" after a cut, only when debug, the bot's debug_screening,
// is on; otherwise its size alone, so the normal logs carry no content
// (HC2-3).
func shown(debug bool, s string, limit int) string {
	if !debug {
		return fmt.Sprintf("(%d bytes, shown with debug_screening)", len(s))
	}
	if limit > 0 {
		if cut := clampRunes(s, limit); len(cut) < len(s) {
			return cut + "...(truncated)"
		}
	}
	return s
}

// errorRef is the reference an error reply carries to a sender the raw
// error is not shown to, and its log line too (anthropicErrorReplyIn):
// eight hex digits from crypto/rand.
func errorRef() string {
	var r [4]byte
	_, _ = rand.Read(r[:]) // crypto/rand's Read never returns an error (Go 1.24 on)
	return hex.EncodeToString(r[:])
}
