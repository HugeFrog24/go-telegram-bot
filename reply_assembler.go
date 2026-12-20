package main

import (
	"strings"
	"unicode/utf8"

	"github.com/anthropics/anthropic-sdk-go/v2"
)

const (
	// maxTextNoteRunes is the longest run of text (replyAssembler.run) that
	// can still be a progress note: one immediately followed by a tool call
	// and no longer than this, after trimming, counted over the whole run.
	// Anything longer is the answer.
	maxTextNoteRunes = 280
	// interruptedNotePlaceholder is what the API writes into a progress-update
	// block when the response stopped before the model finished it. It says
	// nothing the user needs, so it is never shown.
	interruptedNotePlaceholder = "This part of the response was interrupted before it finished."
	// maxNoteLogRunes caps how much of a note the [note] log line prints,
	// with debug_screening on (emitNote).
	maxNoteLogRunes = 500
)

// replySinks is where one turn's reply goes while the model produces it.
// Every field may be nil.
type replySinks struct {
	onSegment  func(string) error // a run of answer text is final
	onProgress func(string)       // the answer so far, for in-place redraws
	onNote     func(string)       // a progress note; nil turns notes off for the turn
	// onLookups gets the call's record of its frame lookups as the call
	// ends, "" for none (getAnthropicResponse): for the turn's reply's row
	// (lookupSink), never for a user.
	onLookups func(string)
}

// replyAssembler decides, block by block, what in the model's stream is answer
// text and what is a progress note, and sends each to its sink. One assembler
// serves one turn, across every request the turn makes (pause_turn
// continuations, file self-heal retries). It is used from the single goroutine
// that reads the stream and is not safe for concurrent use.
//
// Text is taken a run at a time: the text blocks of one response that follow
// one another with no other block between them. The API splits an answer
// that cites its sources into several text blocks, each cited passage a block
// of its own, so a run is one text, its blocks joined as they came, with
// nothing added between them and nothing trimmed but at the run's two ends.
// A run ends where any block other than text starts (blockStart) and where
// its request's stream ends, whether its response ended (responseEnd) or not
// (streamCut), so no run spans two requests.
//
// With onNote nil it behaves as the code did before notes existed: every
// non-empty run is an answer segment the moment it ends.
//
// With onNote set a thinking block with text is a note, and so is a short run
// that a tool call follows at once. The model's next block is the only way to
// tell the two apart, so a short run is held until then.
type replyAssembler struct {
	sinks  replySinks
	answer string // committed answer text, joined with joinNonEmpty
	// run is the raw text of the finished text blocks of the run being read,
	// joined as they came; runBlocks is how many text blocks of it started.
	run       string
	runBlocks int
	held      string // a short run that may yet turn out to be a note
	// logNotes: the [note] log line prints a note's text, the bot's
	// debug_screening on; otherwise only its size (HC2-3).
	logNotes bool
	// botID heads the line of a segment whose send failed: the bot's
	// identifier.
	botID string
}

func newReplyAssembler(s replySinks) *replyAssembler {
	return &replyAssembler{sinks: s}
}

func (a *replyAssembler) notesOn() bool { return a.sinks.onNote != nil }

// blockStart is called when a content block of the given type opens, before
// anything else is done with that block. A text block is one more of the run
// (runBlocks); any other block ends the run (endRun). Then it settles the held
// text: a tool call right after it makes it a note, any other block makes it
// part of the answer.
func (a *replyAssembler) blockStart(kind string) {
	if kind == "text" {
		a.runBlocks++
	} else {
		a.endRun()
	}
	if a.held == "" {
		return
	}
	switch kind {
	case "tool_use", "server_tool_use", "mcp_tool_use":
		note := a.held
		a.held = ""
		a.emitNote(note)
		// The draft was showing the text as it streamed in; redraw without it.
		if a.sinks.onProgress != nil {
			a.sinks.onProgress(a.answer)
		}
	default:
		a.flushHeld()
	}
}

// progress reports the text block being streamed: onProgress gets the whole
// answer so far, held text included, followed by the run so far, which ends
// with the block's text so far (currentText).
func (a *replyAssembler) progress(currentText string) {
	if a.sinks.onProgress != nil {
		a.sinks.onProgress(joinNonEmpty(joinNonEmpty(a.answer, a.held), a.run+currentText))
	}
}

// textDone is called with the raw text of a finished text block, which joins
// the run as it is. With notes on, a block that is the API's placeholder is
// left out of it.
func (a *replyAssembler) textDone(text string) {
	if a.notesOn() && strings.TrimSpace(text) == interruptedNotePlaceholder {
		return
	}
	a.run += text
}

// endRun ends the run. Its text, trimmed at its two ends, goes as a lone text
// block's does: nothing when it is empty; with notes on, held when it is no
// longer than maxTextNoteRunes, for the next block to decide; otherwise
// committed, as one segment and one part of the answer.
func (a *replyAssembler) endRun() {
	text := strings.TrimSpace(a.run)
	a.run, a.runBlocks = "", 0
	if text == "" {
		return
	}
	if a.notesOn() {
		a.flushHeld() // blockStart settles this first; keep order if it was skipped
		if utf8.RuneCountInString(text) <= maxTextNoteRunes {
			a.held = text
			return
		}
	}
	a.commit(text)
}

// streamCut is called when one request's stream ended before its response
// did: an error, the API's or the connection's, or the turn's cancel. The run
// ends there with its finished blocks, which go as they would have at the
// response's end; a text block still streaming never finished, and is no part
// of it. But no block follows the run to tell a note from answer, so a run
// in which a text block started after the first (runBlocks, the one
// streaming counted) is answer whatever its length: a block other than a
// tool call after a text makes it answer (blockStart), and the run is one
// text.
func (a *replyAssembler) streamCut() {
	answer := a.runBlocks > 1
	a.endRun()
	if answer {
		a.flushHeld()
	}
}

// thinkingDone is called with the raw text of a finished thinking block. Under
// display "updates" a thinking block carries text only when it is a progress
// note; reasoning blocks stay empty.
func (a *replyAssembler) thinkingDone(text string) {
	if !a.notesOn() {
		return
	}
	text = strings.TrimSpace(text)
	if text == "" || text == interruptedNotePlaceholder {
		return
	}
	a.emitNote(text)
}

// responseEnd is called when one request's stream has ended cleanly. It ends
// the run, as the next request starts one of its own. After a pause_turn the
// model carries on in the next request, whose first block still decides what
// the held text was; any other stop ends the turn.
func (a *replyAssembler) responseEnd(stop anthropic.BetaStopReason) {
	a.endRun()
	if stop == anthropic.BetaStopReasonPauseTurn {
		return
	}
	a.flushHeld()
}

// reply is the answer text committed so far.
func (a *replyAssembler) reply() string { return a.answer }

// flushHeld commits the held text as part of the answer.
func (a *replyAssembler) flushHeld() {
	if a.held == "" {
		return
	}
	text := a.held
	a.held = ""
	a.commit(text)
}

func (a *replyAssembler) commit(text string) {
	a.answer = joinNonEmpty(a.answer, text)
	if a.sinks.onSegment == nil {
		return
	}
	if err := a.sinks.onSegment(text); err != nil {
		ErrorLogger.Printf("[%s] [stream] onSegment failed: %s", a.botID, loggedError(err))
	}
}

// emitNote logs a progress note, its text only with logNotes, and hands it
// to the note sink.
func (a *replyAssembler) emitNote(text string) {
	InfoLogger.Printf("[note] %s", shown(a.logNotes, text, maxNoteLogRunes))
	a.sinks.onNote(text)
}
