package main

import (
	"bytes"
	"errors"
	"fmt"
	"log"
	"strings"
	"testing"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/stretchr/testify/assert"
)

// sinkRecorder collects everything an assembler sends to its sinks, in order.
type sinkRecorder struct {
	segments, notes, progress []string
	segmentErr                error
}

// sinks returns the recorder's sinks. With notesOn false onNote stays nil, the
// way every caller passes it before Task 6 wires notes in.
func (r *sinkRecorder) sinks(notesOn bool) replySinks {
	s := replySinks{
		onSegment: func(text string) error {
			r.segments = append(r.segments, text)
			return r.segmentErr
		},
		onProgress: func(text string) { r.progress = append(r.progress, text) },
	}
	if notesOn {
		s.onNote = func(text string) { r.notes = append(r.notes, text) }
	}
	return s
}

func (r *sinkRecorder) lastProgress() string {
	if len(r.progress) == 0 {
		return "<no progress call>"
	}
	return r.progress[len(r.progress)-1]
}

func newTestAssembler(notesOn bool) (*replyAssembler, *sinkRecorder) {
	rec := &sinkRecorder{}
	return newReplyAssembler(rec.sinks(notesOn)), rec
}

func TestReplyAssembler_NotesOffMatchesToday(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	a, rec := newTestAssembler(false)

	a.blockStart("text")
	a.textDone(" Hi ")
	assert.Empty(t, rec.segments, "a text block's text waits for its run's end")

	a.blockStart("thinking") // any block but text ends the run
	assert.Equal(t, []string{"Hi"}, rec.segments)
	a.thinkingDone("Checking")
	assert.Empty(t, rec.notes)

	a.blockStart("mcp_tool_use")
	a.blockStart("text")
	a.textDone("Short.")
	a.blockStart("mcp_tool_use")
	assert.Equal(t, []string{"Hi", "Short."}, rec.segments, "short text before a tool call is committed at its run's end with notes off")
	assert.Empty(t, rec.notes)

	a.responseEnd(anthropic.BetaStopReasonEndTurn)
	assert.Equal(t, []string{"Hi", "Short."}, rec.segments)
	assert.Equal(t, "Hi\n\nShort.", a.reply())
	assert.Empty(t, rec.progress, "blockStart and responseEnd never redraw with notes off")
}

func TestReplyAssembler_NotesOffEmptyTextIgnored(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	a, rec := newTestAssembler(false)
	a.blockStart("text")
	a.textDone("  \n ")
	a.responseEnd(anthropic.BetaStopReasonEndTurn) // the run ends: only spaces, so nothing
	assert.Empty(t, rec.segments)
	assert.Equal(t, "", a.reply())
}

func TestReplyAssembler_NotesOffSegmentErrorKeepsReply(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	var logged bytes.Buffer
	prev := ErrorLogger
	ErrorLogger = log.New(&logged, "", 0)
	t.Cleanup(func() { ErrorLogger = prev })

	a, rec := newTestAssembler(false)
	rec.segmentErr = errors.New("telegram is down")
	a.textDone("Hi")
	a.responseEnd(anthropic.BetaStopReasonEndTurn)

	assert.Equal(t, "Hi", a.reply(), "a failed onSegment does not lose the text")
	assert.Contains(t, logged.String(), "[stream] onSegment failed: telegram is down")
}

func TestReplyAssembler_NilSinksAreSafe(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, sinks := range []replySinks{{}, {onNote: func(string) {}}} {
		assert.NotPanics(t, func() {
			a := newReplyAssembler(sinks)
			a.blockStart("tool_use")
			a.thinkingDone("Checking")
			a.blockStart("text")
			a.progress("Hi there")
			a.textDone("Hi")
			a.blockStart("tool_use")
			a.responseEnd(anthropic.BetaStopReasonEndTurn)
		})
	}
}

func TestReplyAssembler_ProgressShowsReplySoFar(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	a, rec := newTestAssembler(true)
	a.progress("Hel")
	assert.Equal(t, "Hel", rec.lastProgress())

	a.textDone("Hello.")
	a.responseEnd(anthropic.BetaStopReasonPauseTurn) // held: a short run not yet known to be an answer
	a.progress("Next")
	assert.Equal(t, "Hello.\n\nNext", rec.lastProgress(), "the held text is part of the draft until it is decided")

	a.blockStart("text") // the next block is text, so the held text is the answer
	a.progress("Next")
	assert.Equal(t, "Hello.\n\nNext", rec.lastProgress())
}

func TestReplyAssembler_ThinkingNote(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	a, rec := newTestAssembler(true)
	a.blockStart("thinking")
	a.thinkingDone(" Checking the docs ")
	assert.Equal(t, []string{"Checking the docs"}, rec.notes)
	assert.Equal(t, "", a.reply(), "a note is never part of the reply")
	assert.Empty(t, rec.segments)
}

func TestReplyAssembler_ThinkingNoteLogged(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	var logged bytes.Buffer
	prev := InfoLogger
	InfoLogger = log.New(&logged, "", 0)
	t.Cleanup(func() { InfoLogger = prev })

	a, rec := newTestAssembler(true)
	a.logNotes = true // debug_screening on: the note's text is logged (HC2-3)
	a.thinkingDone("Checking the docs")
	assert.Contains(t, logged.String(), "[note] Checking the docs")

	logged.Reset()
	long := strings.Repeat("ж", 600)
	a.thinkingDone(long)
	assert.Equal(t, []string{"Checking the docs", long}, rec.notes, "the sink gets the whole note")
	assert.Contains(t, logged.String(), "[note] "+strings.Repeat("ж", 500)+"...(truncated)")
	assert.NotContains(t, logged.String(), strings.Repeat("ж", 501))

	logged.Reset()
	a.logNotes = false // debug_screening off: its size alone
	a.thinkingDone("Checking the docs")
	assert.Equal(t, "[note] (17 bytes, shown with debug_screening)\n", logged.String())
	assert.Equal(t, []string{"Checking the docs", long, "Checking the docs"}, rec.notes, "the sink gets it all the same")
}

func TestReplyAssembler_EmptyThinkingIgnored(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	a, rec := newTestAssembler(true)
	a.thinkingDone("  ")
	a.thinkingDone("")
	assert.Empty(t, rec.notes)
}

func TestReplyAssembler_PlaceholderNeverShown(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	a, rec := newTestAssembler(true)
	a.thinkingDone(interruptedNotePlaceholder)
	a.thinkingDone("  " + interruptedNotePlaceholder + "\n")
	a.textDone(interruptedNotePlaceholder)
	a.responseEnd(anthropic.BetaStopReasonEndTurn)
	assert.Empty(t, rec.notes)
	assert.Empty(t, rec.segments)
	assert.Equal(t, "", a.reply())
}

func TestReplyAssembler_EmptyTextDropped(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	a, rec := newTestAssembler(true)
	a.textDone("   ")
	a.responseEnd(anthropic.BetaStopReasonEndTurn)
	assert.Empty(t, rec.segments)
	assert.Empty(t, rec.notes)
	assert.Equal(t, "", a.reply())
}

func TestReplyAssembler_ShortTextBeforeToolIsNote(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, kind := range []string{"tool_use", "server_tool_use", "mcp_tool_use"} {
		t.Run(kind, func(t *testing.T) {
			a, rec := newTestAssembler(true)
			a.textDone("Let me check the docs.")
			assert.Empty(t, rec.segments, "a short text block waits for the next block")

			a.blockStart(kind)
			assert.Equal(t, []string{"Let me check the docs."}, rec.notes)
			assert.Empty(t, rec.segments)
			assert.Equal(t, "", a.reply())
			assert.Equal(t, "", rec.lastProgress(), "the draft drops the text that became a note")

			a.responseEnd(anthropic.BetaStopReasonEndTurn)
			assert.Empty(t, rec.segments, "the note is not committed again at the end")
			assert.Equal(t, "", a.reply())
		})
	}
}

func TestReplyAssembler_NoteDropsOnlyHeldTextFromDraft(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	a, rec := newTestAssembler(true)
	a.textDone("First answer is long enough to commit. " + strings.Repeat("x", maxTextNoteRunes))
	a.blockStart("thinking") // the first run ends: committed
	a.blockStart("text")
	a.textDone("Let me check.")
	a.blockStart("mcp_tool_use")
	assert.Equal(t, []string{"Let me check."}, rec.notes)
	assert.Equal(t, a.reply(), rec.lastProgress(), "the draft falls back to the committed answer")
	assert.NotEmpty(t, a.reply())
}

func TestReplyAssembler_ShortTextBeforeOtherBlockIsAnswer(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, kind := range []string{"thinking", "redacted_thinking", "web_search_tool_result", "mcp_tool_result", "a_kind_not_named"} {
		t.Run(kind, func(t *testing.T) {
			a, rec := newTestAssembler(true)
			a.textDone("Sure.")
			assert.Empty(t, rec.segments)

			a.blockStart(kind)
			assert.Equal(t, []string{"Sure."}, rec.segments)
			assert.Empty(t, rec.notes)
			assert.Equal(t, "Sure.", a.reply())
		})
	}
	// After a pause the next request's first block decides, a text block
	// too: it starts a run of its own.
	for _, kind := range []string{"text", "thinking"} {
		t.Run("after a pause, "+kind, func(t *testing.T) {
			a, rec := newTestAssembler(true)
			a.textDone("Sure.")
			a.responseEnd(anthropic.BetaStopReasonPauseTurn)
			assert.Empty(t, rec.segments)

			a.blockStart(kind)
			assert.Equal(t, []string{"Sure."}, rec.segments)
			assert.Empty(t, rec.notes)
			assert.Equal(t, "Sure.", a.reply())
		})
	}
}

func TestReplyAssembler_LongTextBeforeToolIsAnswer(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	a, rec := newTestAssembler(true)
	a.textDone(strings.Repeat("a", maxTextNoteRunes+1))
	assert.Empty(t, rec.segments, "the run is not over yet")

	a.blockStart("mcp_tool_use")
	assert.Empty(t, rec.notes)
	assert.Equal(t, []string{strings.Repeat("a", maxTextNoteRunes+1)}, rec.segments, "over the limit, committed at the run's end")
}

func TestReplyAssembler_RuneBoundary(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	atLimit := strings.Repeat("ж", maxTextNoteRunes) // 560 bytes, 280 runes
	assert.Greater(t, len(atLimit), maxTextNoteRunes)

	a, rec := newTestAssembler(true)
	a.textDone(atLimit)
	a.blockStart("tool_use")
	assert.Equal(t, []string{atLimit}, rec.notes, "280 runes still count as a note")
	assert.Empty(t, rec.segments)

	b, rec2 := newTestAssembler(true)
	b.textDone(atLimit + "ж")
	b.blockStart("tool_use")
	assert.Equal(t, []string{atLimit + "ж"}, rec2.segments, "281 runes are an answer")
	assert.Empty(t, rec2.notes)
}

func TestReplyAssembler_LimitAppliesAfterTrimming(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	a, rec := newTestAssembler(true)
	a.textDone("  " + strings.Repeat("ж", maxTextNoteRunes) + "\n\n")
	a.blockStart("tool_use")
	assert.Len(t, rec.notes, 1)
	assert.Empty(t, rec.segments)
}

func TestReplyAssembler_HeldTextFlushedAtEnd(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	a, rec := newTestAssembler(true)
	a.textDone("All done.")
	a.responseEnd(anthropic.BetaStopReasonEndTurn)
	assert.Equal(t, []string{"All done."}, rec.segments)
	assert.Empty(t, rec.notes)
	assert.Equal(t, "All done.", a.reply())
}

func TestReplyAssembler_PauseTurnKeepsHeldText(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	a, rec := newTestAssembler(true)
	a.textDone("Let me look.")
	a.responseEnd(anthropic.BetaStopReasonPauseTurn)
	assert.Empty(t, rec.segments)
	assert.Empty(t, rec.notes)
	assert.Equal(t, "", a.reply())

	a.blockStart("server_tool_use") // the continuation opens with the tool call
	assert.Equal(t, []string{"Let me look."}, rec.notes)
	assert.Empty(t, rec.segments)
}

func TestReplyAssembler_AccumulatesAcrossResponses(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	a, rec := newTestAssembler(true)
	a.textDone("Let me look.")
	a.responseEnd(anthropic.BetaStopReasonPauseTurn)
	a.blockStart("text") // the continuation opens with text, so the held text was an answer
	a.textDone("Found it.")
	a.responseEnd(anthropic.BetaStopReasonEndTurn)
	assert.Equal(t, []string{"Let me look.", "Found it."}, rec.segments)
	assert.Equal(t, "Let me look.\n\nFound it.", a.reply())
}

func TestReplyAssembler_NewTextFlushesUndecidedHeldText(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	a, rec := newTestAssembler(true)
	a.textDone("One.")
	a.responseEnd(anthropic.BetaStopReasonPauseTurn) // held across the pause
	a.textDone("Two.")                               // blockStart was skipped; the held text must not be lost
	a.responseEnd(anthropic.BetaStopReasonEndTurn)
	assert.Equal(t, []string{"One.", "Two."}, rec.segments)
	assert.Equal(t, "One.\n\nTwo.", a.reply())
}

// feedRun hands a the text blocks of one run, each opened as the stream
// opens one, with a progress call for its text, then its end.
func feedRun(a *replyAssembler, blocks ...string) {
	for _, block := range blocks {
		a.blockStart("text")
		a.progress(block)
		a.textDone(block)
	}
}

// The API splits a cited answer into several text blocks, each cited passage
// a block of its own. The blocks that follow one another with no other block
// between them are one run: one text, joined as they came, with their own
// spaces and nothing added, trimmed only at its two ends; one segment and one
// part of the answer.
func TestReplyAssembler_ConsecutiveTextBlocksAreOneRun(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, notes := range []bool{false, true} {
		t.Run(fmt.Sprintf("notes %v", notes), func(t *testing.T) {
			a, rec := newTestAssembler(notes)
			feedRun(a, "\n According to the page, ", "the farm is north of the mill", " and ", "it opens at 9", ".\n\n")
			assert.Empty(t, rec.segments, "nothing before the run's end")

			a.responseEnd(anthropic.BetaStopReasonEndTurn)
			want := "According to the page, the farm is north of the mill and it opens at 9."
			assert.Equal(t, []string{want}, rec.segments)
			assert.Equal(t, want, a.reply())
			assert.Empty(t, rec.notes)
		})
	}
	// Two blocks with spaces at their inner ends keep them all: no block is
	// trimmed, nothing is put between them.
	a, rec := newTestAssembler(false)
	feedRun(a, "two  ", "  spaces")
	a.responseEnd(anthropic.BetaStopReasonEndTurn)
	assert.Equal(t, []string{"two    spaces"}, rec.segments)

	// textDone calls with no blockStart between them are one run too.
	b, rec2 := newTestAssembler(true)
	b.textDone("One.")
	b.textDone("Two.")
	b.responseEnd(anthropic.BetaStopReasonEndTurn)
	assert.Equal(t, []string{"One.Two."}, rec2.segments)
	assert.Equal(t, "One.Two.", b.reply())
}

// Any block other than text ends the run, before that block's own handling:
// the text either side of it is two runs, two segments, joined in the answer
// with a blank line as before.
func TestReplyAssembler_ABlockOtherThanTextEndsTheRun(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	kinds := []string{"tool_use", "server_tool_use", "mcp_tool_use", "web_search_tool_result", "web_fetch_tool_result",
		"mcp_tool_result", "thinking", "redacted_thinking", "a_kind_not_named"}
	for _, kind := range kinds {
		t.Run(kind, func(t *testing.T) {
			a, rec := newTestAssembler(false)
			feedRun(a, "Part ", "one.")
			a.blockStart(kind)
			assert.Equal(t, []string{"Part one."}, rec.segments, "the run ended at the block's start")
			feedRun(a, "Part ", "two.")
			a.responseEnd(anthropic.BetaStopReasonEndTurn)
			assert.Equal(t, []string{"Part one.", "Part two."}, rec.segments)
			assert.Equal(t, "Part one.\n\nPart two.", a.reply())
		})
	}
}

// A short run right before a tool call is a progress note only when it is
// one text block. A run of several is text the API split, as it splits an
// answer at each citation: the answer, however short.
func TestReplyAssembler_ARunOfSeveralBlocksBeforeAToolIsAnswer(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, kind := range []string{"tool_use", "server_tool_use", "mcp_tool_use"} {
		t.Run(kind, func(t *testing.T) {
			a, rec := newTestAssembler(true)
			feedRun(a, "Let me ", "check", " the docs. ")
			a.blockStart(kind)
			assert.Equal(t, []string{"Let me check the docs."}, rec.segments)
			assert.Empty(t, rec.notes)
			assert.Equal(t, "Let me check the docs.", a.reply())
		})
	}

	half := strings.Repeat("ж", maxTextNoteRunes/2) // 140 runes
	a, rec := newTestAssembler(true)
	feedRun(a, half, half) // two blocks, 280 runes in all
	a.blockStart("tool_use")
	assert.Empty(t, rec.notes)
	assert.Equal(t, []string{half + half}, rec.segments)

	// One block of the same 280 runes is a note.
	b, rec2 := newTestAssembler(true)
	feedRun(b, half+half)
	b.blockStart("tool_use")
	assert.Equal(t, []string{half + half}, rec2.notes)
	assert.Empty(t, rec2.segments)
	assert.Equal(t, "", rec2.lastProgress(), "the draft drops the run that became a note")
}

// feedCited hands a one text block of the run that cites a source, as the
// stream reports one: its start, its citation, its text.
func feedCited(a *replyAssembler, text string) {
	a.blockStart("text")
	a.cites()
	a.progress(text)
	a.textDone(text)
}

// A run citing a source is the answer, never a note, however short: a
// citation in any of its blocks makes it so. The citation is its run's alone:
// the next run, one short block citing nothing, before a tool call, is a
// note.
func TestReplyAssembler_ACitedRunBeforeAToolIsAnswer(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, kind := range []string{"tool_use", "server_tool_use", "mcp_tool_use"} {
		t.Run(kind, func(t *testing.T) {
			a, rec := newTestAssembler(true)
			feedCited(a, "The farm reopened on Monday.")
			a.blockStart(kind)
			assert.Equal(t, []string{"The farm reopened on Monday."}, rec.segments)
			assert.Empty(t, rec.notes)

			feedRun(a, "Let me check its hours.")
			a.blockStart(kind)
			assert.Equal(t, []string{"Let me check its hours."}, rec.notes, "the next run cites nothing")
			assert.Equal(t, []string{"The farm reopened on Monday."}, rec.segments)
			assert.Equal(t, "The farm reopened on Monday.", a.reply())
		})
	}
	// The cited block ends the run, after an uncited one.
	a, rec := newTestAssembler(true)
	feedRun(a, "Per the news, ")
	feedCited(a, "the farm reopened.")
	a.blockStart("server_tool_use")
	assert.Equal(t, []string{"Per the news, the farm reopened."}, rec.segments)
	assert.Empty(t, rec.notes)
}

// A cut in a run of two blocks, and the same two blocks before a tool call,
// give the same answer: one rule decides at every end of a run.
func TestReplyAssembler_ACutAndAToolCallTakeARunAlike(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, cited := range []bool{false, true} {
		t.Run(fmt.Sprintf("second block cited %v", cited), func(t *testing.T) {
			two := func(a *replyAssembler) {
				feedRun(a, "Let me ")
				if cited {
					feedCited(a, "check the docs.")
				} else {
					feedRun(a, "check the docs.")
				}
			}
			cut, rec := newTestAssembler(true)
			two(cut)
			cut.blockStart("text")
			cut.progress(" Hm") // never finished
			cut.streamCut()

			tool, rec2 := newTestAssembler(true)
			two(tool)
			tool.blockStart("server_tool_use")

			assert.Equal(t, []string{"Let me check the docs."}, rec.segments)
			assert.Equal(t, rec.segments, rec2.segments)
			assert.Empty(t, rec.notes)
			assert.Empty(t, rec2.notes)
		})
	}
}

// A run never spans two requests: a pause_turn ends it, and the next
// request's text is a run of its own. The held rule across the pause is as
// before: a run that may be a note, one short block citing nothing, is held,
// and the next request's first block decides. Any other run is answer at the
// pause.
func TestReplyAssembler_APauseEndsTheRun(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	t.Run("notes off", func(t *testing.T) {
		a, rec := newTestAssembler(false)
		feedRun(a, "Let me ", "look.")
		a.responseEnd(anthropic.BetaStopReasonPauseTurn)
		assert.Equal(t, []string{"Let me look."}, rec.segments, "the run ended with its response")
		feedRun(a, "Found ", "it.")
		a.responseEnd(anthropic.BetaStopReasonEndTurn)
		assert.Equal(t, []string{"Let me look.", "Found it."}, rec.segments)
		assert.Equal(t, "Let me look.\n\nFound it.", a.reply())
	})
	t.Run("notes on, one block, text next", func(t *testing.T) {
		a, rec := newTestAssembler(true)
		feedRun(a, "Let me look.")
		a.responseEnd(anthropic.BetaStopReasonPauseTurn)
		assert.Empty(t, rec.segments, "a short block is held across the pause")
		feedRun(a, "Found ", "it.") // the first block, text: the held run was answer
		assert.Equal(t, []string{"Let me look."}, rec.segments)
		a.responseEnd(anthropic.BetaStopReasonEndTurn)
		assert.Equal(t, []string{"Let me look.", "Found it."}, rec.segments)
		assert.Equal(t, "Let me look.\n\nFound it.", a.reply())
		assert.Empty(t, rec.notes)
	})
	t.Run("notes on, one block, a tool call next", func(t *testing.T) {
		a, rec := newTestAssembler(true)
		feedRun(a, "Let me look.")
		a.responseEnd(anthropic.BetaStopReasonPauseTurn)
		a.blockStart("server_tool_use")
		assert.Equal(t, []string{"Let me look."}, rec.notes)
		feedRun(a, "Found ", "it.")
		a.responseEnd(anthropic.BetaStopReasonEndTurn)
		assert.Equal(t, []string{"Found it."}, rec.segments)
	})
	for _, c := range []struct {
		name string
		feed func(*replyAssembler)
	}{
		{"two blocks", func(a *replyAssembler) { feedRun(a, "Let me ", "look.") }},
		{"one cited block", func(a *replyAssembler) { feedCited(a, "Let me look.") }},
	} {
		t.Run("notes on, "+c.name+", a tool call next", func(t *testing.T) {
			a, rec := newTestAssembler(true)
			c.feed(a)
			a.responseEnd(anthropic.BetaStopReasonPauseTurn)
			assert.Equal(t, []string{"Let me look."}, rec.segments, "answer at the pause")
			a.blockStart("server_tool_use")
			assert.Empty(t, rec.notes)
			feedRun(a, "Found ", "it.")
			a.responseEnd(anthropic.BetaStopReasonEndTurn)
			assert.Equal(t, []string{"Let me look.", "Found it."}, rec.segments)
			assert.Equal(t, "Let me look.\n\nFound it.", a.reply())
		})
	}
}

// The draft shows the run as it streams, raw: the answer so far, then the
// run's finished blocks and the block streaming, with nothing between them.
func TestReplyAssembler_ProgressShowsTheRunRaw(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, notes := range []bool{false, true} {
		t.Run(fmt.Sprintf("notes %v", notes), func(t *testing.T) {
			a, rec := newTestAssembler(notes)
			a.blockStart("text")
			a.progress("According to ")
			a.progress("According to the page, ")
			a.textDone("According to the page, ")
			a.blockStart("text")
			a.progress("the farm")
			assert.Equal(t, "According to the page, the farm", rec.lastProgress())

			a.textDone("the farm is north of the mill.")
			a.blockStart("thinking") // the run ends
			a.blockStart("text")
			a.progress("It opens ")
			assert.Equal(t, "According to the page, the farm is north of the mill.\n\nIt opens ", rec.lastProgress(),
				"a new run after the committed one")
		})
	}
}

// A run of blocks holding only spaces and newlines gives nothing, as an empty
// block always did. Nor does it leave anything behind: with notes on, a
// short line in the next run, before a tool call, is a note, a run of one
// block as if the empty run had never been.
func TestReplyAssembler_AWhitespaceRunGivesNothing(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, notes := range []bool{false, true} {
		a, rec := newTestAssembler(notes)
		feedRun(a, " ", "\n\n", "\t ")
		a.blockStart("tool_use")
		feedRun(a, "  ")
		a.responseEnd(anthropic.BetaStopReasonEndTurn)
		assert.Empty(t, rec.segments, "notes %v", notes)
		assert.Empty(t, rec.notes, "notes %v", notes)
		assert.Equal(t, "", a.reply(), "notes %v", notes)
	}

	const check = "Let me check its opening hours."
	for _, empty := range []string{"", "\n\n"} {
		t.Run(fmt.Sprintf("a block of %q, then a short line before a tool call", empty), func(t *testing.T) {
			a, rec := newTestAssembler(true)
			feedRun(a, empty)
			a.blockStart("server_tool_use")
			feedRun(a, check)
			a.blockStart("server_tool_use")
			feedRun(a, "It opens at 9.")
			a.responseEnd(anthropic.BetaStopReasonEndTurn)
			assert.Equal(t, []string{check}, rec.notes, "the empty run left no count behind")
			assert.Equal(t, []string{"It opens at 9."}, rec.segments)
			assert.Equal(t, "It opens at 9.", a.reply())
		})
	}
}

// A run of one block goes exactly as a text block always did: trimmed; with
// notes off, a segment; with notes on, a note before a tool call when it is
// short, else a segment.
func TestReplyAssembler_ALoneBlockGoesAsBefore(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	long := strings.Repeat("a", maxTextNoteRunes+1)
	for _, c := range []struct {
		name           string
		notes          bool
		text, next     string
		segments, note []string
	}{
		{"notes off, before a tool", false, " Hi ", "tool_use", []string{"Hi"}, nil},
		{"notes off, at the end", false, " Hi ", "", []string{"Hi"}, nil},
		{"notes on, short, before a tool", true, " Hi ", "mcp_tool_use", nil, []string{"Hi"}},
		{"notes on, short, before thinking", true, " Hi ", "thinking", []string{"Hi"}, nil},
		{"notes on, short, at the end", true, " Hi ", "", []string{"Hi"}, nil},
		{"notes on, long, before a tool", true, long, "server_tool_use", []string{long}, nil},
		{"notes on, the placeholder", true, interruptedNotePlaceholder, "", nil, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			a, rec := newTestAssembler(c.notes)
			feedRun(a, c.text)
			if c.next != "" {
				a.blockStart(c.next)
			}
			a.responseEnd(anthropic.BetaStopReasonEndTurn)
			assert.Equal(t, c.segments, rec.segments)
			assert.Equal(t, c.note, rec.notes)
			assert.Equal(t, strings.Join(c.segments, "\n\n"), a.reply())
		})
	}
}

// With notes on, a block that is the API's placeholder is left out of its
// run, so it is never shown, beside other text too.
func TestReplyAssembler_APlaceholderBlockIsLeftOutOfItsRun(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	a, rec := newTestAssembler(true)
	feedRun(a, "Here is the answer.", " "+interruptedNotePlaceholder+"\n")
	a.responseEnd(anthropic.BetaStopReasonEndTurn)
	assert.Equal(t, []string{"Here is the answer."}, rec.segments)

	// After a cited block of its run too: a citation is its own block's.
	c, rec3 := newTestAssembler(true)
	feedCited(c, "Here is the answer.")
	feedRun(c, " "+interruptedNotePlaceholder+"\n")
	c.responseEnd(anthropic.BetaStopReasonEndTurn)
	assert.Equal(t, []string{"Here is the answer."}, rec3.segments)

	// With notes off no block is a progress update's: the text is the
	// model's, kept as any.
	b, rec2 := newTestAssembler(false)
	feedRun(b, interruptedNotePlaceholder)
	b.responseEnd(anthropic.BetaStopReasonEndTurn)
	assert.Equal(t, []string{interruptedNotePlaceholder}, rec2.segments)
}

// A block citing a source is the source's words, never the API's: one whose
// text is the placeholder stays in its run, with notes on too.
func TestReplyAssembler_ACitedPlaceholderStaysInItsRun(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	const want = `The page's last line reads: "` + interruptedNotePlaceholder + `" and nothing follows it.`
	a, rec := newTestAssembler(true)
	feedRun(a, `The page's last line reads: "`)
	feedCited(a, interruptedNotePlaceholder)
	feedRun(a, `" and nothing follows it.`)
	a.responseEnd(anthropic.BetaStopReasonEndTurn)
	assert.Equal(t, []string{want}, rec.segments)
	assert.Equal(t, want, a.reply())

	// Alone too.
	b, rec2 := newTestAssembler(true)
	feedCited(b, interruptedNotePlaceholder)
	b.responseEnd(anthropic.BetaStopReasonEndTurn)
	assert.Equal(t, []string{interruptedNotePlaceholder}, rec2.segments)
}

// A stream that ends before its response does (an error, a cancel) ends the
// run with its finished blocks; the block still streaming is no part of its
// text. The finished blocks go as at the response's end: a run of one held
// when it is short, with notes on, for the next request, if any, to decide;
// but once a text block started after the run's first, the run is answer,
// as it is before a tool call.
func TestReplyAssembler_AStreamCutEndsTheRun(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, notes := range []bool{false, true} {
		t.Run(fmt.Sprintf("notes %v: a text block streaming", notes), func(t *testing.T) {
			a, rec := newTestAssembler(notes)
			feedRun(a, "According to the page, ", "the farm is north of the mill")
			a.blockStart("text")
			a.progress(" and it op") // never finished
			a.streamCut()
			assert.Equal(t, []string{"According to the page, the farm is north of the mill"}, rec.segments)
			assert.Equal(t, "According to the page, the farm is north of the mill", a.reply())
			assert.Empty(t, rec.notes)
		})
		t.Run(fmt.Sprintf("notes %v: between blocks", notes), func(t *testing.T) {
			a, rec := newTestAssembler(notes)
			feedRun(a, "According to the page, ", "the farm is north of the mill")
			a.streamCut()
			assert.Equal(t, []string{"According to the page, the farm is north of the mill"}, rec.segments)
			assert.Empty(t, rec.notes)
		})
		t.Run(fmt.Sprintf("notes %v: one block streaming after one", notes), func(t *testing.T) {
			a, rec := newTestAssembler(notes)
			feedRun(a, "According to the page,")
			a.blockStart("text")
			a.progress(" the farm")
			a.streamCut()
			assert.Equal(t, []string{"According to the page,"}, rec.segments)
			assert.Equal(t, "According to the page,", a.reply())
		})
	}

	// A run of one finished block, nothing after it: as at a pause, held
	// when short with notes on, for the next request's first block.
	a, rec := newTestAssembler(true)
	feedRun(a, "Let me look.")
	a.streamCut()
	assert.Empty(t, rec.segments)
	assert.Empty(t, rec.notes)
	a.blockStart("server_tool_use") // the retried request opens with a tool call
	assert.Equal(t, []string{"Let me look."}, rec.notes)

	b, rec2 := newTestAssembler(false)
	feedRun(b, "Let me look.")
	b.streamCut()
	assert.Equal(t, []string{"Let me look."}, rec2.segments, "with notes off a run is answer")

	// The first block streaming: nothing finished, nothing goes.
	c, rec3 := newTestAssembler(true)
	c.blockStart("text")
	c.progress("Accord")
	c.streamCut()
	c.responseEnd(anthropic.BetaStopReasonEndTurn)
	assert.Empty(t, rec3.segments)
	assert.Equal(t, "", c.reply())

	// A run counts its own blocks: one block after an earlier run of two,
	// and a tool call between, is a run of one.
	e, rec5 := newTestAssembler(true)
	feedRun(e, "Let me check ", "the page.")
	e.blockStart("server_tool_use")
	assert.Equal(t, []string{"Let me check the page."}, rec5.segments, "a run of two is answer")
	feedRun(e, "Let me look.")
	e.streamCut()
	assert.Equal(t, []string{"Let me check the page."}, rec5.segments, "held, as a run of one")
	assert.Empty(t, rec5.notes)

	// And its own citations: one block citing nothing after a cited run is
	// held at a cut too.
	f, rec6 := newTestAssembler(true)
	feedCited(f, "The farm reopened.")
	f.blockStart("server_tool_use")
	feedRun(f, "Let me look.")
	f.streamCut()
	assert.Equal(t, []string{"The farm reopened."}, rec6.segments, "held, citing nothing")
	f.blockStart("server_tool_use") // the retried request opens with a tool call
	assert.Equal(t, []string{"Let me look."}, rec6.notes)

	// A lone cited block, nothing after it, is answer at a cut.
	g, rec7 := newTestAssembler(true)
	feedCited(g, "The farm reopened.")
	g.streamCut()
	assert.Equal(t, []string{"The farm reopened."}, rec7.segments)

	// The next request's run is a run of its own.
	d, rec4 := newTestAssembler(false)
	feedRun(d, "One ", "two")
	d.streamCut()
	feedRun(d, "Three")
	d.responseEnd(anthropic.BetaStopReasonEndTurn)
	assert.Equal(t, []string{"One two", "Three"}, rec4.segments)
}
