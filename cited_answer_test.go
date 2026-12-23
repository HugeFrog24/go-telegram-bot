package main

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// An answer that cites its sources, as the API streams one: with web search,
// whose citations are always on, or web fetch, whose citations the bot turns
// on (webSearchTools), the text comes as several text blocks, each cited
// passage a block of its own that carries its citation (Anthropic's web
// search docs show the shape). The bot takes the run of them as one text
// (replyAssembler): one segment, one message, one part of the answer and of
// the reply it files.

const citedFetchURL = "https://docs.example.com/farm"

// The texts the two answers below make, their blocks joined as they came.
const (
	citedFetchText  = "According to the page, the farm is north of the mill and it opens at 9."
	citedSearchText = "Per the news, the farm reopened."
)

// evCitedTextBlock is a text block carrying one citation, as the API streams
// one: it opens with no citations, a citations_delta adds the citation, then
// each of pieces is a text_delta.
func evCitedTextBlock(index int, citation string, pieces ...string) []string {
	events := []string{
		evBlockStart(index, `{"type":"text","text":"","citations":[]}`),
		fmt.Sprintf(`{"type":"content_block_delta","index":%d,"delta":{"type":"citations_delta","citation":%s}}`, index, citation),
	}
	for _, piece := range pieces {
		events = append(events, evDelta(index, "text_delta", "text", piece))
	}
	return append(events, evBlockStop(index))
}

// charLocation is a web fetch citation: a passage of document doc of the
// call's web fetch results, which it names by its title.
func charLocation(doc int, title, cited string) string {
	return fmt.Sprintf(`{"type":"char_location","document_index":%d,"document_title":%s,"start_char_index":0,"end_char_index":10,"cited_text":%s,"file_id":""}`,
		doc, jsonString(title), jsonString(cited))
}

// webSearchLocation is a web search citation: a passage of the result at url.
func webSearchLocation(url, title, cited string) string {
	return fmt.Sprintf(`{"type":"web_search_result_location","url":%s,"title":%s,"encrypted_index":"ZW5j","cited_text":%s}`,
		jsonString(url), jsonString(title), jsonString(cited))
}

// evWebFetch is a web_fetch call of url and its result, a document titled
// title holding data: the blocks index and index+1.
func evWebFetch(index int, url, title, data string) []string {
	return []string{
		evBlockStart(index, `{"type":"server_tool_use","id":"srvtoolu_2","name":"web_fetch","input":{}}`),
		evDelta(index, "input_json_delta", "partial_json", `{"url":`+jsonString(url)+`}`),
		evBlockStop(index),
		evBlockStart(index+1, `{"type":"web_fetch_tool_result","tool_use_id":"srvtoolu_2","content":{"type":"web_fetch_result","url":`+jsonString(url)+
			`,"retrieved_at":"2026-12-20T00:00:00Z","content":{"type":"document","source":{"type":"text","media_type":"text/plain","data":`+jsonString(data)+
			`},"title":`+jsonString(title)+`,"citations":{"enabled":true}}}}`),
		evBlockStop(index + 1),
	}
}

// citedFetchBlocks is a web fetch, then the answer as the API splits it at
// its two citations: uncited, cited, uncited, cited, uncited (blocks 2 to
// 6). The cited blocks stream their text in two pieces each.
func citedFetchBlocks() [][]string {
	return [][]string{
		evWebFetch(0, citedFetchURL, "Farm guide", "The farm is north of the mill. It opens at 9."),
		evTextBlock(2, "According to the page, "),
		evCitedTextBlock(3, charLocation(0, "Farm guide", "The farm is north of the mill."), "the farm", " is north of the mill"),
		evTextBlock(4, " and "),
		evCitedTextBlock(5, charLocation(0, "Farm guide", "It opens at 9."), "it opens", " at 9"),
		evTextBlock(6, "."),
	}
}

// citedFetchStream is citedFetchBlocks' response, ended with stop.
func citedFetchStream(stop string) []string {
	return evStream(append(citedFetchBlocks(), evMessageEnd(stop))...)
}

// citedSearchStream is a web search and its result, then the answer cited
// with a web_search_result_location: uncited, cited, uncited.
func citedSearchStream() []string {
	return evStream(
		evServerToolBlock(0),
		[]string{
			evBlockStart(1, `{"type":"web_search_tool_result","tool_use_id":"srvtoolu_1","content":[{"type":"web_search_result","url":"https://news.example.org/a","title":"A title","encrypted_content":"ZW5j","page_age":"1 day"}]}`),
			evBlockStop(1),
		},
		evTextBlock(2, "Per the news, "),
		evCitedTextBlock(3, webSearchLocation("https://news.example.org/a", "A title", "The farm reopened."), "the farm reopened"),
		evTextBlock(4, "."),
		evMessageEnd("end_turn"),
	)
}

// newsLocation is the citation of the news page evNewsSearch finds.
var newsLocation = webSearchLocation("https://news.example.org/a", "A title", "The farm reopened on Monday.")

// evNewsSearchResult is the result of a web search that finds a news page:
// the block index.
func evNewsSearchResult(index int) []string {
	return []string{
		evBlockStart(index, `{"type":"web_search_tool_result","tool_use_id":"srvtoolu_1","content":[{"type":"web_search_result","url":"https://news.example.org/a","title":"A title","encrypted_content":"ZW5j","page_age":"1 day"}]}`),
		evBlockStop(index),
	}
}

// evNewsSearch is a web search and its result: the blocks index and
// index+1.
func evNewsSearch(index int) []string {
	return append(evServerToolBlock(index), evNewsSearchResult(index+1)...)
}

// A short finding of a search that the model writes before it searches
// again, then its answer: the finding cites the news in its middle, so the
// API splits it in three text blocks (citedFindingStream), or is one cited
// block (loneFindingStream).
const (
	citedFindingText = "The farm reopened on Monday, according to the local news. Let me check its opening hours."
	loneFindingText  = "The farm reopened on Monday."
	findingAnswer    = "It opens at 9 on weekdays."
)

func citedFindingStream() []string {
	return evStream(
		evNewsSearch(0),
		evTextBlock(2, "The farm reopened on Monday, "),
		evCitedTextBlock(3, newsLocation, "according to the local news"),
		evTextBlock(4, ". Let me check its opening hours."),
		evNewsSearch(5),
		evTextBlock(7, findingAnswer),
		evMessageEnd("end_turn"),
	)
}

func loneFindingStream() []string {
	return evStream(
		evNewsSearch(0),
		evCitedTextBlock(2, newsLocation, loneFindingText),
		evNewsSearch(3),
		evTextBlock(5, findingAnswer),
		evMessageEnd("end_turn"),
	)
}

// eventIndex is the index of event in events, failing the test when it is
// not there.
func eventIndex(t *testing.T, events []string, event string) int {
	t.Helper()
	i := slices.Index(events, event)
	require.GreaterOrEqual(t, i, 0, "no event %s", event)
	return i
}

// overloadedEvent is the error event the API may send mid-stream.
const overloadedEvent = `{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`

// setNotes turns b's progress notes on or off, the way the config does it.
func setNotes(b *Bot, on bool) {
	if on {
		b.config.Thinking = ThinkingModeAdaptive
		b.config.ThinkingDisplay = ThinkingDisplayUpdates
	}
}

// draftTexts records the text of every draft b sends.
func draftTexts(b *Bot) func() []string {
	var mu sync.Mutex
	var texts []string
	b.tgBot.(*MockTelegramClient).SendMessageDraftFunc = func(_ context.Context, p *bot.SendMessageDraftParams) (bool, error) {
		mu.Lock()
		defer mu.Unlock()
		texts = append(texts, p.Text)
		return true, nil
	}
	return func() []string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(texts)
	}
}

// assistantTexts is the text of each assistant message of a request body.
func assistantTexts(t *testing.T, body []byte) []string {
	t.Helper()
	var req struct {
		Messages []struct {
			Role    string `json:"role"`
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		} `json:"messages"`
	}
	require.NoError(t, json.Unmarshal(body, &req))
	var texts []string
	for _, m := range req.Messages {
		if m.Role != "assistant" {
			continue
		}
		var sb strings.Builder
		for _, c := range m.Content {
			sb.WriteString(c.Text)
		}
		texts = append(texts, sb.String())
	}
	return texts
}

// citedAsker writes to the bot in a private chat.
var citedAsker = &models.User{ID: 7001, Username: "asker"}

// citedChat is a chat of each delivery the bot has: segments in a group, in a
// Business chat and in a private chat with drafts off; a draft and its final
// message in a private chat with drafts on.
type citedChat struct {
	name   string
	drafts bool
	key    convKey
	ask    func(msgID int, text string) *models.Update
}

func citedChats() []citedChat {
	direct := func(id int, text string) *models.Update { return directText(id, citedAsker, text) }
	return []citedChat{
		{"a group", false, chatKey(-1002), func(id int, text string) *models.Update { return textUpdate(-1002, id, citedAsker, text) }},
		{"a Business chat", false, shopChat, func(id int, text string) *models.Update { return businessText("bc1", id, customer, text) }},
		{"a private chat, drafts off", false, chatKey(citedAsker.ID), direct},
		{"a private chat, drafts on", true, chatKey(citedAsker.ID), direct},
	}
}

// citedBot is a bot for c, with notes on or off, whose model answers with
// streams; drafts are sent at once.
func citedBot(t *testing.T, c citedChat, notes bool, stub *anthropicStub) (*Bot, telegramRecord) {
	t.Helper()
	b, tg := historyTestBot(t, stub)
	setNotes(b, notes)
	b.config.StreamDrafts = c.drafts
	b.config.MessagePerHour, b.config.MessagePerDay = 100, 100
	b.draftInterval = time.Millisecond
	return b, tg
}

// The model's split answer reaches the sinks as one segment, the reply as one
// text, and the draft as the run so far, raw: every redraw a prefix of it.
func TestCitedAnswer_IsOneSegmentAndOneReply(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, notes := range []bool{false, true} {
		for _, c := range []struct {
			name, want string
			stream     []string
		}{
			{"web fetch", citedFetchText, citedFetchStream("end_turn")},
			{"web search", citedSearchText, citedSearchStream()},
			{"web fetch, max_tokens", citedFetchText, citedFetchStream("max_tokens")},
			{"web fetch, refusal", citedFetchText, citedFetchStream("refusal")},
		} {
			t.Run(fmt.Sprintf("%s, notes %v", c.name, notes), func(t *testing.T) {
				b := streamTestBot(t, newAnthropicStub(t, c.stream), notes)
				rec := &sinkRecorder{}

				reply, err := askStubbedModel(t, b, rec.sinks(notes))

				require.NoError(t, err)
				assert.Equal(t, []string{c.want}, rec.segments)
				assert.Equal(t, c.want, reply)
				assert.Empty(t, rec.notes)
				assert.Equal(t, c.want, rec.lastProgress())
				for _, p := range rec.progress {
					assert.True(t, strings.HasPrefix(c.want, p), "the draft %q is the run so far, raw", p)
				}
			})
		}
	}

	// A pause ends the run: the continuation's text is a run, and a segment,
	// of its own.
	stub := newAnthropicStub(t,
		evStream(append(citedFetchBlocks()[:3], evMessageEnd("pause_turn"))...),
		evStream(evTextBlock(0, "It opens "), evCitedTextBlock(1, charLocation(0, "Farm guide", "It opens at 9."), "at 9."), evMessageEnd("end_turn")),
	)
	b := streamTestBot(t, stub, false)
	rec := &sinkRecorder{}
	reply, err := askStubbedModel(t, b, rec.sinks(false))
	require.NoError(t, err)
	assert.Equal(t, []string{"According to the page, the farm is north of the mill", "It opens at 9."}, rec.segments)
	assert.Equal(t, "According to the page, the farm is north of the mill\n\nIt opens at 9.", reply)
}

// firstTextPieceIndex is the index of the first text delta in events: once
// the bot has it, answer text has streamed.
func firstTextPieceIndex(t *testing.T, events []string) int {
	t.Helper()
	i := slices.IndexFunc(events, func(e string) bool { return strings.Contains(e, `"type":"text_delta"`) })
	require.GreaterOrEqual(t, i, 0, "no text delta")
	return i
}

// In every chat the cited answer goes out as one message, with no blank line
// in it, before the one that names its sources: the one segment, or the
// draft's final message, the drafts before it each the run so far. The reply filed, in memory and in its row, is that
// text, and the next request's assistant message carries it. The stream
// holds after the answer's first piece of text; in a chat with drafts it
// goes on only once a draft of it is out. The draft sender is a goroutine of
// its own, and an answer that ended before it came round would leave no
// draft, the final message going out all the same.
func TestCitedAnswer_GoesOutAsOneMessageAndIsFiledWhole(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, answer := range []struct {
		name, want, source string
		stream             []string
	}{
		{"web fetch", citedFetchText, citedFetchURL, citedFetchStream("end_turn")},
		{"web search", citedSearchText, newsURL, citedSearchStream()},
	} {
		for _, c := range citedChats() {
			for _, notes := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s in %s, notes %v", answer.name, c.name, notes), func(t *testing.T) {
					stub, open := newGatedAnthropicStub(t, answer.stream, firstTextPieceIndex(t, answer.stream)+1, candleFarmStream())
					b, tg := citedBot(t, c, notes, stub)
					drafts := draftTexts(b)

					ran := make(chan struct{})
					go func() { // in tests the turn runs inside handleUpdate
						defer close(ran)
						b.handleUpdate(context.Background(), nil, c.ask(900, "where is the farm?"))
					}()
					stub.awaitHeld(t)
					if c.drafts {
						require.Eventually(t, func() bool { return len(drafts()) > 0 },
							10*time.Second, time.Millisecond, "the answer streamed as drafts")
					}
					open()
					await(t, ran, "the turn")
					waitAllIdle(t, b)

					assert.Equal(t, []string{answer.want, sourcesOf(answer.source)}, sentTexts(tg.sent), "one message, then its sources")
					if c.drafts {
						require.NotEmpty(t, drafts(), "the answer streamed as drafts")
					} else {
						assert.Empty(t, drafts())
					}
					for _, d := range drafts() {
						assert.True(t, strings.HasPrefix(answer.want, d), "the draft %q is the run so far, raw", d)
					}
					assert.Equal(t, []string{"where is the farm?", answer.want}, memoryIn(b, c.key))
					assert.Equal(t, []string{answer.want}, filedReplies(t, b, c.key))

					b.handleUpdate(context.Background(), nil, c.ask(902, "and the mill?"))
					waitAllIdle(t, b)
					require.Len(t, stub.requestBetas(), 2)
					assert.Equal(t, []string{answer.want}, assistantTexts(t, stub.body(t, 1)), "the next request carries the reply whole")
				})
			}
		}
	}
}

// A short stretch of answer that cites a source is the answer, never a
// progress note, though a search follows it at once: in every chat it goes
// out, as a message of its own in segments and in the final message of a
// draft, it is filed with the reply, and the next request carries it. With
// notes off it was answer already.
func TestCitedAnswer_AShortCitedStretchBeforeASearchIsAnswer(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, finding := range []struct {
		name, text string
		stream     []string
	}{
		{"a finding cited in its middle", citedFindingText, citedFindingStream()},
		{"a finding that is one cited block", loneFindingText, loneFindingStream()},
	} {
		for _, c := range citedChats() {
			for _, notes := range []bool{true, false} {
				t.Run(fmt.Sprintf("%s in %s, notes %v", finding.name, c.name, notes), func(t *testing.T) {
					stub := newAnthropicStub(t, finding.stream, candleFarmStream())
					b, tg := citedBot(t, c, notes, stub)

					b.handleUpdate(context.Background(), nil, c.ask(900, "is the farm open?"))
					waitAllIdle(t, b)

					reply := finding.text + "\n\n" + findingAnswer
					want := []string{finding.text, findingAnswer}
					if c.drafts {
						want = []string{reply}
					}
					assert.Equal(t, append(want, sourcesOf(newsURL)), sentTexts(tg.sent), "the finding goes out")
					assert.Equal(t, []string{"is the farm open?", reply}, memoryIn(b, c.key))
					assert.Equal(t, []string{reply}, filedReplies(t, b, c.key))

					b.handleUpdate(context.Background(), nil, c.ask(902, "and on Sunday?"))
					waitAllIdle(t, b)
					require.Len(t, stub.requestBetas(), 2)
					assert.Equal(t, []string{reply}, assistantTexts(t, stub.body(t, 1)), "the next request carries the finding")
				})
			}
		}
	}
}

// The bot reads a citation from a text block alone: from the block's start,
// when it lists one, and from a citations_delta. A citation the stream puts
// in a block of another kind marks no run: the short text after it, citing
// nothing, is a note before the next search. Nor does a text block whose
// start lists none, its citations an empty list.
func TestCitedAnswer_ACitationIsReadFromItsTextBlock(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	const check = "Let me check its opening hours."
	strayDelta := fmt.Sprintf(`{"type":"content_block_delta","index":1,"delta":{"type":"citations_delta","citation":%s}}`, newsLocation)
	for _, c := range []struct {
		name            string
		before          [][]string
		segments, notes []string
	}{
		{"a text block whose start lists it", [][]string{evNewsSearch(0), {
			evBlockStart(2, `{"type":"text","text":"","citations":[`+newsLocation+`]}`),
			evDelta(2, "text_delta", "text", loneFindingText),
			evBlockStop(2),
		}}, []string{loneFindingText, findingAnswer}, nil},
		{"a citations_delta in a text block", [][]string{evNewsSearch(0), evCitedTextBlock(2, newsLocation, loneFindingText)},
			[]string{loneFindingText, findingAnswer}, nil},
		{"a search result whose start lists one", [][]string{evServerToolBlock(0), {
			evBlockStart(1, `{"type":"web_search_tool_result","tool_use_id":"srvtoolu_1","content":[],"citations":[`+newsLocation+`]}`),
			evBlockStop(1),
		}, evTextBlock(2, check)}, []string{findingAnswer}, []string{check}},
		{"a citations_delta in a search result", [][]string{evServerToolBlock(0), {
			evBlockStart(1, `{"type":"web_search_tool_result","tool_use_id":"srvtoolu_1","content":[]}`),
			strayDelta,
			evBlockStop(1),
		}, evTextBlock(2, check)}, []string{findingAnswer}, []string{check}},
		{"a text block whose start lists none", [][]string{evNewsSearch(0), {
			evBlockStart(2, `{"type":"text","text":"","citations":[]}`),
			evDelta(2, "text_delta", "text", check),
			evBlockStop(2),
		}}, []string{findingAnswer}, []string{check}},
	} {
		t.Run(c.name, func(t *testing.T) {
			stream := evStream(append(c.before, evNewsSearch(3), evTextBlock(5, findingAnswer), evMessageEnd("end_turn"))...)
			b := streamTestBot(t, newAnthropicStub(t, stream), true)
			rec := &sinkRecorder{}

			reply, err := askStubbedModel(t, b, rec.sinks(true))

			require.NoError(t, err)
			assert.Equal(t, c.segments, rec.segments)
			assert.Equal(t, c.notes, rec.notes)
			assert.Equal(t, strings.Join(c.segments, "\n\n"), reply)
		})
	}
}

// With notes on, a cited passage whose text is the API's placeholder is a
// page's own words, and stays in the answer: only a block citing nothing is
// ever the API's. So whether its citation comes in a citations_delta or is
// listed at its block's start.
func TestCitedAnswer_ACitedPassageThatReadsAsThePlaceholderIsKept(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	const want = `The page's last line reads: "` + interruptedNotePlaceholder + `" and nothing follows it.`
	for _, c := range []struct {
		name    string
		passage []string
	}{
		{"its citation in a citations_delta", evCitedTextBlock(3, newsLocation, interruptedNotePlaceholder)},
		{"its citation listed at its start", []string{
			evBlockStart(3, `{"type":"text","text":"","citations":[`+newsLocation+`]}`),
			evDelta(3, "text_delta", "text", interruptedNotePlaceholder),
			evBlockStop(3),
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			stream := evStream(
				evNewsSearch(0),
				evTextBlock(2, `The page's last line reads: "`),
				c.passage,
				evTextBlock(4, `" and nothing follows it.`),
				evMessageEnd("end_turn"),
			)
			b := streamTestBot(t, newAnthropicStub(t, stream), true)
			rec := &sinkRecorder{}

			reply, err := askStubbedModel(t, b, rec.sinks(true))

			require.NoError(t, err)
			assert.Equal(t, []string{want}, rec.segments)
			assert.Equal(t, want, reply)
			assert.Empty(t, rec.notes)
		})
	}
}

// A stream that fails mid-answer ends the run with its finished blocks; the
// block still streaming is never part of it. In segments the run goes out as
// one message before the error reply, where blocks went out one by one
// before, and is filed with it: once a text block has started after the
// run's first, notes or none. A run of one block, nothing after it, goes as
// a lone block always did: with notes on, short, it may be a note, and the
// failed call drops it. In a draft the error reply alone goes out, as
// before.
func TestCitedAnswer_AStreamErrorKeepsTheRunsFinishedBlocks(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, cut := range []struct {
		name  string
		after string // the stream fails right after this event
		want  map[bool][]string
	}{
		{"the run's first block streaming", evDelta(2, "text_delta", "text", "According to the page, "),
			map[bool][]string{false: nil, true: nil}},
		{"after the run's first block, nothing after it", evBlockStop(2),
			map[bool][]string{false: {"According to the page,"}, true: nil}},
		{"after the run's first block, the second streaming", evDelta(3, "text_delta", "text", "the farm"),
			map[bool][]string{false: {"According to the page,"}, true: {"According to the page,"}}},
		{"after the run's second block, nothing after it", evBlockStop(3),
			map[bool][]string{
				false: {"According to the page, the farm is north of the mill"},
				true:  {"According to the page, the farm is north of the mill"},
			}},
		{"after the run's third block, the fourth streaming", evDelta(5, "text_delta", "text", "it opens"),
			map[bool][]string{
				false: {"According to the page, the farm is north of the mill and"},
				true:  {"According to the page, the farm is north of the mill and"},
			}},
	} {
		for _, c := range citedChats() {
			if c.name == "a private chat, drafts off" {
				continue // a group's segments stand for it
			}
			for _, notes := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s, in %s, notes %v", cut.name, c.name, notes), func(t *testing.T) {
					events := citedFetchStream("end_turn")
					events = append(slices.Clone(events[:eventIndex(t, events, cut.after)+1]), overloadedEvent)
					b, tg := citedBot(t, c, notes, newAnthropicStub(t, events))

					b.handleUpdate(context.Background(), nil, c.ask(900, "where is the farm?"))
					waitAllIdle(t, b)

					sent := sentTexts(tg.sent)
					errorReply := sentErrorReply(t, b, sent)
					want := cut.want[notes]
					if c.drafts {
						want = nil
					}
					filed := append(slices.Clone(want), errorReply)
					wantSent := slices.Clone(filed)
					if len(want) > 0 && strings.Contains(want[0], "north of the mill") { // the cited passage went out
						wantSent = append(wantSent, sourcesOf(citedFetchURL))
					}
					assert.Equal(t, wantSent, sent)
					assert.Equal(t, []string{"where is the farm?", strings.Join(filed, "\n\n")}, memoryIn(b, c.key), "filed as it went out")
				})
			}
		}
	}
}

// A stream that goes silent after the run's second block, past the idle
// timeout, ends as a failed call does: the run's finished blocks go out as
// one message before the error reply, where each went out as a message of
// its own (with notes on, the second, short, was dropped), and are filed
// with it. In a draft the error reply alone goes out, as before.
func TestCitedAnswer_AStalledStreamKeepsTheRunsFinishedBlocks(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	const run = "According to the page, the farm is north of the mill"
	for _, c := range []citedChat{citedChats()[0], citedChats()[3]} {
		for _, notes := range []bool{false, true} {
			t.Run(fmt.Sprintf("in %s, notes %v", c.name, notes), func(t *testing.T) {
				events := citedFetchStream("end_turn")
				stub, _ := newGatedAnthropicStub(t, events, eventIndex(t, events, evBlockStop(3))+1)
				b, tg := citedBot(t, c, notes, stub)
				b.streamIdle = 300 * time.Millisecond

				b.handleUpdate(context.Background(), nil, c.ask(900, "where is the farm?"))
				waitAllIdle(t, b)

				sent := sentTexts(tg.sent)
				errorReply := sentErrorReply(t, b, sent)
				filed := []string{run, errorReply}
				want := append(slices.Clone(filed), sourcesOf(citedFetchURL))
				if c.drafts {
					filed = []string{errorReply}
					want = filed
				}
				assert.Equal(t, want, sent)
				assert.Equal(t, []string{"where is the farm?", strings.Join(filed, "\n\n")}, memoryIn(b, c.key), "filed as it went out")
			})
		}
	}
}

// A run whose message Telegram refuses is lost whole, and nothing of the
// reply after it goes out, nor is anything filed. Before, the run's first
// block went out as a message of its own and was filed, and its second was
// the message lost.
func TestCitedAnswer_ALostRunSendsNothingAfterIt(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stream := evStream(append(citedFetchBlocks(), evPartBreak(7), evTextBlock(8, "See you there."), evMessageEnd("end_turn"))...)
	for _, notes := range []bool{false, true} {
		t.Run(fmt.Sprintf("notes %v", notes), func(t *testing.T) {
			c := citedChats()[0]
			b, _ := citedBot(t, c, notes, newAnthropicStub(t, stream))
			sends := installSends(b.tgBot.(*MockTelegramClient), func(_ int, text string) error {
				if strings.Contains(text, "the farm") {
					return fmt.Errorf("%w, Bad Request: message can't be sent", bot.ErrorBadRequest)
				}
				return nil
			})

			b.handleUpdate(context.Background(), nil, c.ask(900, "where is the farm?"))
			waitAllIdle(t, b)

			calls, sent := sends.snapshot()
			assert.Equal(t, []string{citedFetchText}, calls, "the run, one message, and nothing after it")
			assert.Empty(t, sent)
			assert.Empty(t, filedReplies(t, b, c.key), "nothing went out, nothing is filed")
		})
	}
}

// heldCitedStream is the web fetch answer held after the first piece of
// its second text block: the run's first block finished, the second
// streaming.
func heldCitedStream(t *testing.T) (*anthropicStub, func()) {
	t.Helper()
	events := citedFetchStream("end_turn")
	return newGatedAnthropicStub(t, events, eventIndex(t, events, evDelta(3, "text_delta", "text", "the farm"))+1)
}

// The user taps Stop while the run's second block streams: the partial sent
// and filed is the draft the user watched, the run so far raw, its finished
// block and the streaming block's text so far with nothing between them.
func TestCitedAnswer_AStopDuringTheRunsSecondBlockSendsTheRunSoFar(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, notes := range []bool{false, true} {
		t.Run(fmt.Sprintf("notes %v", notes), func(t *testing.T) {
			stub, _ := heldCitedStream(t)
			c := citedChats()[3]
			require.True(t, c.drafts)
			b, tg := citedBot(t, c, notes, stub)
			b.draftKeepalive = 20 * time.Millisecond
			var mu sync.Mutex
			var texts []string
			var calls atomic.Int32
			shown := make(chan struct{})
			b.tgBot.(*MockTelegramClient).SendMessageDraftFunc = func(_ context.Context, p *bot.SendMessageDraftParams) (bool, error) {
				mu.Lock()
				texts = append(texts, p.Text)
				mu.Unlock()
				// The draft of the second block's first piece, sent again: the
				// sender marked the first send shown before it came round.
				if strings.HasSuffix(p.Text, "the farm") && calls.Add(1) == 2 {
					close(shown)
				}
				return true, nil
			}

			ran := make(chan struct{})
			go func() { // in tests the turn runs inside handleUpdate
				defer close(ran)
				b.handleUpdate(context.Background(), nil, c.ask(900, "where is the farm?"))
			}()
			await(t, shown, "the draft of the run so far on screen")
			b.turnsMu.Lock()
			turn := b.turns[c.key]
			b.turnsMu.Unlock()
			require.NotNil(t, turn, "the turn runs")
			require.True(t, b.stopTurn(c.key, int(turn.seq)))
			await(t, ran, "the stopped turn")
			waitAllIdle(t, b)

			const partial = "According to the page, the farm"
			assert.Equal(t, []string{partial, sourcesOf(citedFetchURL)}, sentTexts(tg.sent), "the partial the user watched")
			assert.Equal(t, []string{"where is the farm?", partial}, memoryIn(b, c.key))
			mu.Lock()
			defer mu.Unlock()
			for _, d := range texts {
				assert.True(t, strings.HasPrefix(citedFetchText, d), "the draft %q is the run so far, raw", d)
			}
		})
	}
}

// readMarker is an event the bot does nothing with but log: a delta for a
// block its response never opened, which the SDK's accumulator refuses, so
// streamMessages logs "[stream] accumulate failed" and reads on. The bot
// reads a stream's events in order, on one goroutine, so once the marker's
// line is logged (readMarkerLogged, which names the marker's block) it has
// read every event before the marker.
const readMarker = `{"type":"content_block_delta","index":99,"delta":{"type":"signature_delta","signature":"bWFyaw=="}}`

// readMarkerLogged is the head of the line the bot logs for readMarker: the
// SDK's refusal names the event's type and the block's index, 99, which no
// other event of a test's stream has.
const readMarkerLogged = "[stream] accumulate failed: received event of type content_block_delta for content block at index 99 but"

// markedCitedStream is the web fetch answer held as heldCitedStream holds it,
// after the first piece of its second text block, with a readMarker right
// before the hold. read waits, 10 s at most, until the bot has read every
// event up to it: the run's first block finished, its second streaming.
func markedCitedStream(t *testing.T) (stub *anthropicStub, open, read func()) {
	t.Helper()
	logged := captureErrorsLocked(t)
	events := citedFetchStream("end_turn")
	at := eventIndex(t, events, evDelta(3, "text_delta", "text", "the farm")) + 1
	events = slices.Insert(slices.Clone(events), at, readMarker)
	stub, open = newGatedAnthropicStub(t, events, at+1)
	read = func() {
		t.Helper()
		stub.awaitHeld(t)
		require.Eventually(t, func() bool { return strings.Contains(logged.String(), readMarkerLogged) },
			10*time.Second, time.Millisecond, "the bot read the stream up to its marker")
	}
	return stub, open, read
}

// A cancel that lands while a run streams, in segments, finds nothing of the
// run out: its blocks wait for its end, as a block's text waited for the
// block's end before. Each does what it did with a block not yet out.
func TestCitedAnswer_ACancelDuringTheRunFindsNothingOfItOut(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	// An edit restarts the turn, which has shown nothing: the rerun answers
	// the edited question, once, with the answer whole.
	t.Run("an edit restarts the turn", func(t *testing.T) {
		stub, open, read := markedCitedStream(t)
		c := citedChats()[2]
		require.False(t, c.drafts)
		b, tg := citedBot(t, c, false, stub)
		ran := make(chan struct{})
		go func() {
			defer close(ran)
			b.handleUpdate(context.Background(), nil, c.ask(900, "where is the farm?"))
		}()
		read()
		b.handleUpdate(context.Background(), nil, &models.Update{EditedMessage: &models.Message{
			ID: 900, Chat: models.Chat{ID: citedAsker.ID, Type: models.ChatTypePrivate}, From: citedAsker, Text: "where is the farm, please?",
		}})
		open()
		await(t, ran, "the first turn")
		waitAllIdle(t, b)

		assert.Equal(t, []string{citedFetchText, sourcesOf(citedFetchURL)}, sentTexts(tg.sent), "the rerun's answer alone, whole")
		require.Len(t, stub.requestBetas(), 2, "the turn restarted")
		_, text := stub.lastMessage(t, 1)
		assert.Equal(t, "where is the farm, please?", text)
		assert.Equal(t, []string{"where is the farm, please?", citedFetchText}, memoryIn(b, c.key))
	})

	// A /clear stops the turn: nothing of the run goes out after it, and
	// nothing is filed.
	t.Run("a clear stops the turn", func(t *testing.T) {
		stub, open, read := markedCitedStream(t)
		b, tg := historyTestBot(t, stub)
		owner := &models.User{ID: 123, Username: "owner"}
		ran := make(chan struct{})
		go func() {
			defer close(ran)
			b.handleUpdate(context.Background(), nil, directText(900, owner, "where is the farm?"))
		}()
		read()
		b.handleUpdate(context.Background(), nil, clearUpdate(owner.ID))
		open()
		await(t, ran, "the cleared turn")
		waitIdle(t, b, owner.ID)

		assert.Equal(t, []string{clearedNotice}, sentTexts(tg.sent), "nothing of the run")
		assert.Empty(t, memoryTexts(b, owner.ID), "nothing filed")
	})

	// A disable of the Business connection stops the turn: nothing of the
	// run goes out, and nothing went out to file.
	t.Run("a disable stops the turn", func(t *testing.T) {
		stub, open, read := markedCitedStream(t)
		c := citedChats()[1]
		b, tg := citedBot(t, c, false, stub)
		ran := make(chan struct{})
		go func() {
			defer close(ran)
			b.handleUpdate(context.Background(), nil, c.ask(20, "where is the farm?"))
		}()
		read()
		b.handleUpdate(context.Background(), nil, connectionUpdate("bc1", testShopID, false))
		open()
		await(t, ran, "the cut-off turn")
		waitAllIdle(t, b)

		assert.Empty(t, sentTexts(tg.sent), "nothing of the run")
		assert.Empty(t, filedReplies(t, b, shopChat), "nothing went out, nothing is filed")
	})

	// A Business owner's hand reply stands the turn down: it has shown
	// nothing, so it stops silently, as a turn that showed nothing always
	// did, with no rerun; nothing of the run goes out, and the hand reply is
	// the business's answer.
	t.Run("a stand-down stops the turn silently", func(t *testing.T) {
		stub, open, read := markedCitedStream(t)
		b, tg := historyTestBot(t, stub)
		ran := make(chan struct{})
		go func() {
			defer close(ran)
			b.handleUpdate(context.Background(), nil, businessText("bc1", 80, customer, "CUSTOMER: where is the farm?"))
		}()
		read()
		b.handleUpdate(context.Background(), nil, ownerText(81, "OWNER: north of the mill"))
		open()
		await(t, ran, "the stood-down turn")
		waitAllIdle(t, b)

		assert.Len(t, stub.requestBetas(), 1, "no rerun")
		assert.Empty(t, sentTexts(tg.sent), "nothing of the run")
		assert.Equal(t, []string{"CUSTOMER: where is the farm?", "OWNER: north of the mill"}, memoryIn(b, shopChat), "nothing filed")
	})
}

// A stream that ends with no error and no message_stop, the connection
// closed cleanly mid-response, ends its run with the blocks that finished:
// they go out as one message, the block still streaming no part of them,
// then the notice that the answer was cut short follows, and both are filed.
func TestCitedAnswer_AStreamEndingCleanlyMidRunSendsItsFinishedBlocks(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, cut := range []struct {
		name, after, want string
		sources           []string
	}{
		{"the run's second block streaming", evDelta(3, "text_delta", "text", "the farm"), "According to the page,", nil},
		{"after the run's second block", evBlockStop(3), "According to the page, the farm is north of the mill", []string{sourcesOf(citedFetchURL)}},
	} {
		for _, c := range []citedChat{citedChats()[0], citedChats()[3]} {
			for _, notes := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s, in %s, notes %v", cut.name, c.name, notes), func(t *testing.T) {
					events := citedFetchStream("end_turn")
					events = slices.Clone(events[:eventIndex(t, events, cut.after)+1])
					b, tg := citedBot(t, c, notes, newAnthropicStub(t, events))
					_ = captureErrorsLocked(t)

					b.handleUpdate(context.Background(), nil, c.ask(900, "where is the farm?"))
					waitAllIdle(t, b)

					assert.Equal(t, append([]string{cut.want, cutNotice}, cut.sources...), refless(sentTexts(tg.sent)...))
					assert.Equal(t, []string{"where is the farm?", cut.want + "\n\n" + cutNotice}, refless(memoryIn(b, c.key)...))
				})
			}
		}
	}
}
