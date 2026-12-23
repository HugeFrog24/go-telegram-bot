package main

import (
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/anthropics/anthropic-sdk-go/v2"
)

const (
	// maxTextNoteRunes is the longest text that can still be a progress
	// note: a run (replyAssembler.run) of one text block citing no source,
	// no longer than this after trimming, that a tool call follows at once
	// (endRun). Any other text is the answer.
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
	// onCited gets what the call cited as the call ends, however it ends
	// (getAnthropicResponse): for the turn's sources (citedSink). nil, and
	// nothing cited is noted.
	onCited func(citedReply)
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
// of one text block citing no source that a tool call follows at once. The
// model's next block is the only way to tell the two apart, so such a run is
// held until then. A run citing a source (cites) is a passage of the answer
// however short, and so is a run of several blocks: text the API split, as it
// splits an answer at each citation.
type replyAssembler struct {
	sinks  replySinks
	answer string // committed answer text, joined with joinNonEmpty
	// run is the raw text of the finished text blocks of the run being read,
	// joined as they came. runBlocks is how many text blocks of it started,
	// and runCited whether one of them cited a source; both count the block
	// still streaming.
	run       string
	runBlocks int
	runCited  bool
	// blockCited: the text block being read cited a source.
	blockCited bool
	// passages are the finished text blocks that cite web pages, as far as
	// they are part of the answer, with what is held and the run; pages is
	// the URLs the text block being read cites, and open its text so far.
	passages []citedPassage
	pages    []string
	open     string
	// cut is the answer up to where the last cut stream stopped, the text
	// block still streaming included (citedReply).
	cut citedText
	// fetched is the pages the call's web fetches got so far, in the
	// request's order: those it sends back (requestStart), then the
	// response's (pageFetched).
	fetched []fetchedPage
	held    string // a short run that may yet turn out to be a note
	// logNotes: the [note] log line prints a note's text, the bot's
	// debug_screening on; otherwise only its size.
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
// anything else is done with that block, which has cited nothing yet. A text
// block is one more of the run (runBlocks); any other block ends the run
// (endRun). Then it settles the held text: a tool call right after it makes
// it a note, any other block makes it part of the answer.
func (a *replyAssembler) blockStart(kind string) {
	a.blockCited, a.pages, a.open = false, nil, ""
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
	a.open = currentText
	if a.sinks.onProgress != nil {
		a.sinks.onProgress(joinNonEmpty(joinNonEmpty(a.answer, a.held), a.run+currentText))
	}
}

// cites is called when the text block being read cites a source: its start
// lists a citation, or a citations_delta brings one. Its run is then a
// passage of the answer, never a note (endRun); and with notes on the block
// is kept even when its text is the API's placeholder, as a source's words
// are never the API's (textDone). The pages the citations point at
// (citedPages) are the block's, for the reply's sources.
func (a *replyAssembler) cites(citations ...anthropic.BetaTextCitationUnion) {
	a.blockCited, a.runCited = true, true
	if a.sinks.onCited == nil {
		return
	}
	for _, c := range citations {
		pages, unsure := citedPages(c, a.fetched)
		switch {
		case len(pages) == 0:
			WarnLogger.Printf("[%s] a citation of type %q names no page the bot knows: its source is not shown", a.botID, c.Type)
		case unsure:
			InfoLogger.Printf("[%s] a citation of type %q does not tell which fetched page it is of: all %d count as its source", a.botID, c.Type, len(pages))
		}
		a.pages = append(a.pages, pages...)
	}
}

// requestStart is called before each request of the call with the paused
// responses and tool steps it sends back: the pages fetched in them are
// those a citation may be of. A response the call dropped (a rollback, a
// restart) is not among them.
func (a *replyAssembler) requestStart(resumed []anthropic.BetaMessageParam) {
	if a.sinks.onCited != nil {
		a.fetched = fetchedPagesIn(resumed)
	}
}

// pageFetched is called with each web fetch's result.
func (a *replyAssembler) pageFetched(result anthropic.BetaWebFetchToolResultBlockContentUnion) {
	if page, ok := fetchedPageOf(result); ok {
		a.fetched = append(a.fetched, page)
	}
}

// citedWith is the answer so far, with what is held and the run, followed by
// text, the text block being read, as one more passage when it cites a page.
func (a *replyAssembler) citedWith(text string) citedText {
	before := solid(a.answer + a.held + a.run)
	c := citedText{text: before + solid(text), passages: slices.Clone(a.passages)}
	if len(a.pages) > 0 {
		c.passages = append(c.passages, citedPassage{start: len(before), end: len(c.text), pages: a.pages})
	}
	return c
}

// cited is what the call cited so far.
func (a *replyAssembler) cited() citedReply {
	return citedReply{answer: citedText{text: solid(a.answer + a.held + a.run), passages: a.passages}, cut: a.cut}
}

// textDone is called with the raw text of a finished text block, which joins
// the run as it is. With notes on, a block that is the API's placeholder, and
// cites nothing, is left out of it.
func (a *replyAssembler) textDone(text string) {
	if a.notesOn() && !a.blockCited && strings.TrimSpace(text) == interruptedNotePlaceholder {
		return
	}
	a.passages = a.citedWith(text).passages
	a.run += text
	a.pages, a.open = nil, ""
}

// endRun ends the run. Its text, trimmed at its two ends, is nothing when it
// is empty. With notes on, a run that may be a progress note, one text block
// citing no source and no longer than maxTextNoteRunes, is held for the next
// block to decide. Any other is committed, as one segment and one part of
// the answer.
func (a *replyAssembler) endRun() {
	text := strings.TrimSpace(a.run)
	mayBeNote := a.runBlocks <= 1 && !a.runCited && utf8.RuneCountInString(text) <= maxTextNoteRunes
	a.run, a.runBlocks, a.runCited = "", 0, false
	if text == "" {
		return
	}
	if a.notesOn() {
		a.flushHeld() // blockStart settles this first; keep order if it was skipped
		if mayBeNote {
			a.held = text
			return
		}
	}
	a.commit(text)
}

// streamCut is called when one request's stream ended before its response
// did: an error, or the turn's cancel, but not the connection's failure once
// the response began, which ends it as responseEnd does. The run ends there
// with its finished blocks, as at the response's end (endRun). A text block
// still streaming never finished, and its text is no part of the run; it
// still counts as one of the run's blocks, so a run in which a second text
// block started is answer, as it would have been had the stream gone on. A
// draft may show that block all the same, so what was cited up to there is
// kept apart (cut).
func (a *replyAssembler) streamCut() {
	a.cut = a.citedWith(a.open)
	a.pages, a.open = nil, ""
	a.endRun()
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

// responseEnd is called when one request's stream has ended cleanly, or was
// cut by its connection once its response began (errAnswerCut). It ends the
// run, as the next request starts one of its own. After a pause_turn the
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
