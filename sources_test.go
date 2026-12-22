package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A reply that cites web pages is followed by one message that names them:
// "Sources:", then a URL a line.

const newsURL = "https://news.example.org/a"

// sourcesOf is the message that names pages.
func sourcesOf(pages ...string) string { return "Sources:\n" + strings.Join(pages, "\n") }

// sendLog records every sendMessage a bot makes, whole, and the id each
// delivered one went out as, from 5001. fail, when set, may refuse a send.
type sendLog struct {
	mu   sync.Mutex
	sent []bot.SendMessageParams
	ids  []int
	fail func(ctx context.Context, text string) error
}

func logSends(b *Bot) *sendLog {
	l := &sendLog{}
	b.tgBot.(*MockTelegramClient).SendMessageFunc = func(ctx context.Context, p *bot.SendMessageParams) (*models.Message, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if l.fail != nil {
			if err := l.fail(ctx, p.Text); err != nil {
				return nil, err
			}
		}
		l.mu.Lock()
		defer l.mu.Unlock()
		l.sent, l.ids = append(l.sent, *p), append(l.ids, 5001+len(l.ids))
		return &models.Message{ID: l.ids[len(l.ids)-1]}, nil
	}
	return l
}

func (l *sendLog) params() []bot.SendMessageParams {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.sent)
}

func (l *sendLog) texts() []string { return sentTexts(l.params) }

func isSources(text string) bool { return strings.HasPrefix(text, "Sources:") }

// webSearchFromJSON gives b the web_search block of a config that holds it.
func webSearchFromJSON(t *testing.T, b *Bot, block string) {
	t.Helper()
	b.config.WebSearch = &WebSearchConfig{}
	require.NoError(t, json.Unmarshal([]byte(block), b.config.WebSearch))
}

// evFetched is a web_fetch's result, call id, of url, its document titled
// title: the block index.
func evFetched(index int, id, url, title string) []string {
	return []string{
		evBlockStart(index, `{"type":"web_fetch_tool_result","tool_use_id":`+jsonString(id)+`,"content":{"type":"web_fetch_result","url":`+jsonString(url)+
			`,"retrieved_at":"2026-12-20T00:00:00Z","content":{"type":"document","source":{"type":"text","media_type":"text/plain","data":"x"},"title":`+jsonString(title)+`,"citations":{"enabled":true}}}}`),
		evBlockStop(index),
	}
}

// evFetchFailed is the result of a web_fetch that failed, call id.
func evFetchFailed(index int, id string) []string {
	return []string{
		evBlockStart(index, `{"type":"web_fetch_tool_result","tool_use_id":`+jsonString(id)+`,"content":{"type":"web_fetch_tool_result_error","error_code":"url_not_accessible"}}`),
		evBlockStop(index),
	}
}

// citing is a stream whose answer is text, one block citing each of pages, by
// web search.
func citing(text string, pages ...string) []string {
	events := []string{evBlockStart(0, `{"type":"text","text":"","citations":[]}`)}
	for _, page := range pages {
		events = append(events, fmt.Sprintf(`{"type":"content_block_delta","index":0,"delta":{"type":"citations_delta","citation":%s}}`, webSearchLocation(page, "A title", "x")))
	}
	return evStream(append(events, evDelta(0, "text_delta", "text", text), evBlockStop(0)), evMessageEnd("end_turn"))
}

// In every chat, by web fetch or web search, with notes or without, the
// sources are one message after the reply's last, sent where the reply was,
// as plain text with no link preview. No draft holds them, nor the reply
// filed, its message ids, memory, or the next request.
func TestSources_FollowACitedReplyInEveryChat(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, answer := range []struct {
		name, text, source string
		stream             []string
	}{
		{"web fetch", citedFetchText, citedFetchURL, citedFetchStream("end_turn")},
		{"web search", citedSearchText, newsURL, citedSearchStream()},
	} {
		for _, c := range citedChats() {
			for _, notes := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s in %s, notes %v", answer.name, c.name, notes), func(t *testing.T) {
					stub := newAnthropicStub(t, answer.stream, candleFarmStream())
					b, _ := citedBot(t, c, notes, stub)
					sends := logSends(b)
					drafts := draftTexts(b)

					b.handleUpdate(context.Background(), nil, c.ask(900, "where is the farm?"))
					waitAllIdle(t, b)

					require.Equal(t, []string{answer.text, sourcesOf(answer.source)}, sends.texts())
					sent := sends.params()
					want := sent[0]
					want.Text = sourcesOf(answer.source)
					want.LinkPreviewOptions = &models.LinkPreviewOptions{IsDisabled: bot.True()}
					assert.Equal(t, want, sent[1], "sent as the reply was, but for its preview")
					assert.Empty(t, sent[1].ParseMode)
					assert.Empty(t, sent[1].Entities)
					for _, d := range drafts() {
						assert.NotContains(t, d, "Sources:")
					}
					rows := liveRows(t, b, c.key)
					require.Len(t, rows, 2)
					assert.Equal(t, answer.text, rows[1].Text)
					assert.Equal(t, []int{5001}, []int(rows[1].TelegramMessageIDs), "not on the reply's row")
					assert.Equal(t, []string{"where is the farm?", answer.text}, memoryIn(b, c.key))

					b.handleUpdate(context.Background(), nil, c.ask(902, "and the mill?"))
					waitAllIdle(t, b)
					require.Len(t, stub.requestBetas(), 2)
					assert.NotContains(t, string(stub.body(t, 1)), "Sources:")
					assert.NotContains(t, string(stub.body(t, 1)), answer.source)
				})
			}
		}
	}
}

// In a forum's topic and in a channel's direct messages, the sources go to
// the reply's topic.
func TestSources_GoToTheRepliesTopic(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	inForum := textUpdate(topicChatID, 900, citedAsker, "where is the farm?")
	inForum.Message.IsTopicMessage, inForum.Message.MessageThreadID, inForum.Message.Chat.IsForum = true, topicThreadID, true
	for name, ask := range map[string]*models.Update{
		"a forum's topic":            inForum,
		"a channel's direct message": channelDM(900, citedAsker, 41, "where is the farm?"),
	} {
		t.Run(name, func(t *testing.T) {
			b, _ := historyTestBot(t, newAnthropicStub(t, citedSearchStream()))
			sends := logSends(b)
			b.handleUpdate(context.Background(), nil, ask)
			waitAllIdle(t, b)

			sent := sends.params()
			require.Len(t, sent, 2)
			require.Equal(t, sourcesOf(newsURL), sent[1].Text)
			assert.NotZero(t, sent[0].MessageThreadID+sent[0].DirectMessagesTopicID)
			assert.Equal(t, sent[0].MessageThreadID, sent[1].MessageThreadID)
			assert.Equal(t, sent[0].DirectMessagesTopicID, sent[1].DirectMessagesTopicID)
		})
	}
}

// web_search.show_sources false leaves the message out; true, or no key,
// does not.
func TestSources_AreOnUnlessTheConfigTurnsThemOff(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for block, want := range map[string][]string{
		`{}`:                      {citedSearchText, sourcesOf(newsURL)},
		`{"show_sources": true}`:  {citedSearchText, sourcesOf(newsURL)},
		`{"show_sources": false}`: {citedSearchText},
	} {
		for _, c := range citedChats() {
			t.Run(block+" in "+c.name, func(t *testing.T) {
				b, _ := citedBot(t, c, false, newAnthropicStub(t, citedSearchStream()))
				webSearchFromJSON(t, b, block)
				sends := logSends(b)
				b.handleUpdate(context.Background(), nil, c.ask(900, "is the farm open?"))
				waitAllIdle(t, b)
				assert.Equal(t, want, sends.texts())
			})
		}
	}
}

// Turning the sources off is logged at startup, with what Anthropic's docs
// ask; leaving them on is not.
func TestSources_TurningThemOffIsLogged(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	_ = captureInfo(t)
	for block, off := range map[string]bool{`{}`: false, `{"show_sources":true}`: false, `{"show_sources":false}`: true} {
		cfg := BotConfig{ID: "b", WebSearch: &WebSearchConfig{}}
		require.NoError(t, json.Unmarshal([]byte(block), cfg.WebSearch))
		logged := captureWarnings(t)
		logConfigAdvisories(&cfg)
		if off {
			assert.Contains(t, logged.String(), "web_search.show_sources is false")
			assert.Contains(t, logged.String(), "Anthropic's docs require citations to the original source where answers are shown to end users")
		} else {
			assert.Empty(t, logged.String(), block)
		}
	}
	logConfigAdvisories(&BotConfig{ID: "b"}) // no web_search block at all
}

// A reply that cites nothing sends what it always sent, and nothing more.
func TestSources_AnUncitedReplySendsNothingMore(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, c := range citedChats() {
		t.Run(c.name, func(t *testing.T) {
			stream := evStream(evNewsSearch(0), evTextBlock(2, "It opens at 9."), evMessageEnd("end_turn"))
			b, _ := citedBot(t, c, false, newAnthropicStub(t, stream))
			sends := logSends(b)
			b.handleUpdate(context.Background(), nil, c.ask(900, "when does it open?"))
			waitAllIdle(t, b)
			assert.Equal(t, []bot.SendMessageParams{{ChatID: c.key.chatID, BusinessConnectionID: c.key.businessConnectionID, Text: "It opens at 9."}}, sends.params())
		})
	}
}

// Every page once, in the order first cited, over several stretches of the
// reply; and a list too long for one message is split between its lines.
func TestSources_AreListedOnceInOrderAndSplitBetweenLines(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	c := citedChats()[0]
	ask := func(t *testing.T, stream []string) []string {
		b, _ := citedBot(t, c, false, newAnthropicStub(t, stream))
		sends := logSends(b)
		b.handleUpdate(context.Background(), nil, c.ask(900, "what is new?"))
		waitAllIdle(t, b)
		return sends.texts()
	}
	loc := func(page string) string { return webSearchLocation(page, "T", "x") }
	assert.Equal(t, []string{"One.Two.", "Three. Four.", sourcesOf("https://b.example/", "https://a.example/", "https://c.example/")}, ask(t, evStream(
		evCitedTextBlock(0, loc("https://b.example/"), "One."),
		evCitedTextBlock(1, loc("https://a.example/"), "Two."),
		evPartBreak(2),
		evCitedTextBlock(3, loc("https://b.example/#part"), "Three."),
		[]string{ // its citations listed at its start
			evBlockStart(4, `{"type":"text","text":"","citations":[`+loc("https://a.example/")+`,`+loc("https://c.example/")+`]}`),
			evDelta(4, "text_delta", "text", " Four."), evBlockStop(4),
		},
		evMessageEnd("end_turn"),
	)))

	var pages []string
	for i := range 60 {
		pages = append(pages, fmt.Sprintf("https://site%02d.example/%s", i, strings.Repeat("a", 150)))
	}
	sent := ask(t, citing("Much is new.", pages...))
	require.Greater(t, len(sent), 3, "more than one message of sources")
	var listed []string
	for _, text := range sent[1:] {
		assert.LessOrEqual(t, utf16Len(text), telegramMessageLimit)
		listed = append(listed, strings.Split(text, "\n")...)
	}
	assert.Equal(t, append([]string{"Sources:"}, pages...), listed, "no URL cut, none lost")
}

// A Stop's partial is followed by the sources of what of it cites a page: the
// passage still streaming included, one not begun not.
func TestSources_FollowAStoppedPartial(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, stop := range []struct {
		name, shown string
		want        []string
	}{
		{"in a cited passage", "According to the page, the farm", []string{"According to the page, the farm", sourcesOf(citedFetchURL)}},
		{"after a cited passage", "According to the page, the farm is north of the mill and ", []string{"According to the page, the farm is north of the mill and", sourcesOf(citedFetchURL)}},
		{"before any cited passage", "According to the page, ", []string{"According to the page,"}},
	} {
		for _, notes := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, notes %v", stop.name, notes), func(t *testing.T) {
				events := citedFetchStream("end_turn")
				last := map[string]string{
					"in a cited passage":       evDelta(3, "text_delta", "text", "the farm"),
					"after a cited passage":    evDelta(4, "text_delta", "text", " and "),
					"before any cited passage": evDelta(2, "text_delta", "text", "According to the page, "),
				}[stop.name]
				stub, _ := newGatedAnthropicStub(t, events, eventIndex(t, events, last)+1)
				c := citedChats()[3]
				b, _ := citedBot(t, c, notes, stub)
				sends := logSends(b)
				b.draftKeepalive = 20 * time.Millisecond
				var calls atomic.Int32
				shown := make(chan struct{})
				b.tgBot.(*MockTelegramClient).SendMessageDraftFunc = func(_ context.Context, p *bot.SendMessageDraftParams) (bool, error) {
					// Sent again: the sender marked the first send shown.
					if p.Text == stop.shown && calls.Add(1) == 2 {
						close(shown)
					}
					return true, nil
				}
				ran := make(chan struct{})
				go func() {
					defer close(ran)
					b.handleUpdate(context.Background(), nil, c.ask(900, "where is the farm?"))
				}()
				await(t, shown, "the draft on screen")
				b.turnsMu.Lock()
				turn := b.turns[c.key]
				b.turnsMu.Unlock()
				require.True(t, b.stopTurn(c.key, int(turn.seq)))
				await(t, ran, "the stopped turn")
				waitAllIdle(t, b)

				assert.Equal(t, stop.want, sends.texts())
				assert.Equal(t, []string{stop.want[0]}, filedReplies(t, b, c.key))
			})
		}
	}
}

// An answer an error cuts after a cited segment went out is followed by the
// error reply, then the sources of the segment: not those of the passage
// that was streaming. In a draft nothing of the answer goes out, so no
// source does.
func TestSources_FollowAnAnswerCutByAnError(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stream := evStream(
		evCitedTextBlock(0, webSearchLocation("https://sent.example/", "T", "x"), "The farm is open."),
		evPartBreak(1),
		evCitedTextBlock(2, webSearchLocation("https://dropped.example/", "T", "x"), "I")[:3], // as the error reply starts
		[]string{overloadedEvent},
	)
	for _, c := range citedChats() {
		t.Run(c.name, func(t *testing.T) {
			b, _ := citedBot(t, c, false, newAnthropicStub(t, stream))
			sends := logSends(b)
			_ = captureErrorsLocked(t)
			b.handleUpdate(context.Background(), nil, c.ask(900, "is it open?"))
			waitAllIdle(t, b)

			sent := sends.texts()
			if c.drafts {
				require.Len(t, sent, 1, "the error reply")
				assert.False(t, isSources(sent[0]))
				return
			}
			require.Len(t, sent, 3)
			assert.Equal(t, "The farm is open.", sent[0])
			assert.False(t, isSources(sent[1]), "the error reply")
			assert.Equal(t, sourcesOf("https://sent.example/"), sent[2])
		})
	}
}

// photoTurn runs a turn of b whose history holds a photo the Files API no
// longer has, its model called as a text turn's is.
func photoTurn(t *testing.T, b *Bot, chatID int64) {
	t.Helper()
	storePhoto(t, b, chatID, "where is this?")
	req := textReq(chatID)
	turn, turnCtx, ok := b.beginTextTurn(req, b.newestAnswerableSeqInChat(chatKey(chatID)))
	require.True(t, ok)
	b.runTextTurn(turn, turnCtx, req)
	waitAllIdle(t, b)
}

// A self-heal restarts the call after a segment that cites a page went out:
// the page stays among the sources. What the dropped request fetched does
// not: the restarted answer's citation, of a page with the same title, is of
// the page the restarted call fetched.
func TestSources_OfASelfHealedCallAreThoseOfTheTextSent(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	api := &thinkingAPI{dead: map[int]string{1: "file_dead"}, streams: [][]string{
		evStream(evThinkingBlock(0, "look"), evFetched(1, "f1", "https://dropped.example/", "Guide"),
			evCitedTextBlock(2, webSearchLocation("https://sent.example/", "T", "x"), "It is a farm."), evMessageEnd("pause_turn")),
		nil,
		evStream(evFetched(0, "f2", "https://kept.example/", "Guide"), evCitedTextBlock(1, charLocation(0, "Guide", "x"), "By the mill."), evMessageEnd("end_turn")),
	}}
	b, _ := historyTestBot(t, nil)
	b.anthropicClient = api.client(t)
	_ = captureErrorsLocked(t)
	sends := logSends(b)

	photoTurn(t, b, -1002)

	assert.Equal(t, 3, api.count())
	assert.Equal(t, []string{"It is a farm.", "By the mill.", sourcesOf("https://sent.example/", "https://kept.example/")}, sends.texts())
}

// A sticker's answer, held whole, is written again when a clear catches it:
// the sources are those of the answer that went out, none when it cites
// nothing.
func TestSources_OfAReplyWrittenAgainAreItsOwn(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for name, again := range map[string]struct {
		stream []string
		want   []string
	}{
		"citing nothing":      {answerStream("Hello again."), []string{"Hello again."}},
		"citing another page": {citing("Hello again.", "https://second.example/"), []string{"Hello again.", sourcesOf("https://second.example/")}},
	} {
		t.Run(name, func(t *testing.T) {
			stub, open := newGatedAnthropicStub(t, citing("Hello again.", "https://first.example/"), 1, again.stream)
			b, _ := historyTestBot(t, stub)
			b.config.MessagePerHour, b.config.MessagePerDay = 100, 100
			sends := logSends(b)
			askedAndAnswered(t, b, customer)
			done := make(chan struct{})
			go func() {
				defer close(done)
				b.handleUpdate(context.Background(), nil, &models.Update{Message: stickerFrom(customer, 14)})
			}()
			stub.awaitHeld(t)
			b.handleUpdate(context.Background(), nil, privateCommand(customer, 10, "/clear"))
			before := len(sends.texts())
			open()
			await(t, done, "the sticker's turn")
			waitAllIdle(t, b)

			require.Len(t, stub.requestBetas(), 2, "written again")
			assert.Equal(t, again.want, sends.texts()[before:])
		})
	}
}

// A rollback drops a step of the call: the page cited in what the step had
// sent stays among the sources. What the step fetched does not: the citation
// that follows, of a page with the same title, is of the page fetched after
// the rollback.
func TestSources_OfARolledBackCallAreThoseOfTheTextSent(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	api := &thinkingAPI{streams: [][]string{
		thinkingStep("look at v1", "toolu_a_1", frameAt("v1", 1, 1, 1)),
		evStream(evThinkingBlock(0, "now v2"), evFetched(1, "f1", "https://dropped.example/", "Guide"),
			evCitedTextBlock(2, webSearchLocation("https://sent.example/", "T", "x"), "It is a farm."),
			evToolUseBlock(3, "toolu_b_1", viewFramesToolName, frameAt("v2", 1, 1, 1)), evMessageEnd("tool_use")),
		evStream(evFetched(0, "f2", "https://kept.example/", "Guide"), evCitedTextBlock(1, charLocation(0, "Guide", "x"), "By the mill."), evMessageEnd("end_turn")),
	}}
	b := lookupBot(t, nil)
	b.anthropicClient = api.client(t)
	b.videoCap = int64(2 * len(standInClip))
	logged := captureInfoLocked(t)
	_ = captureErrors(t)
	tools := standInLookupTools(t)
	b.getOrCreateChatMemory(shopChat)
	_, _ = standInVideo(t, b, shopChat, 10)
	v2, _ := standInVideo(t, b, shopChat, 11)
	// The render of v2 evicts v1, whose frame the second step's thinking stands on.
	tools.set(nil, nil, func(_ context.Context, path string, _ sheetSpec) error {
		if path == v2.Path {
			probe := mp4Probe()
			probe.Width, probe.Height = 320, 240
			_, _ = b.saveVideo(otherChat, 99, "video", standInClip, probe)
		}
		return nil
	})
	messages := []anthropic.BetaMessageParam{anthropic.NewBetaUserMessage(anthropic.NewBetaTextBlock("look"))}
	markTrailingCacheBreakpoint(messages)
	var cited citedReply
	var sent []string
	reply, err := b.getAnthropicResponse(inTurnReadingAll(t.Context(), t, b), shopChat, messages, false, "alice", "Alice", "", false, "en", 0, replySinks{
		onSegment: func(text string) error { sent = append(sent, text); return nil },
		onCited:   func(c citedReply) { cited = c },
	})
	require.NoError(t, err)
	require.Contains(t, logged.String(), "the call rolls back")
	assert.Equal(t, []string{"It is a farm.", "By the mill."}, sent)
	assert.Equal(t, []string{"https://sent.example/", "https://kept.example/"}, cited.pages(reply))
}

// A draft's final message is written again when a clear catches it: the
// sources are the second answer's, though the two read the same.
func TestSources_OfADraftsFinalMessageWrittenAgainAreItsOwn(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _, sends, turn, turnCtx, req := draftTurn(t)
	useAnthropicStub(b, newAnthropicStub(t, citing("Hello again.", "https://first.example/"), citing("Hello again.", "https://second.example/")))
	clearOnFirstClaim(b, func() {})
	calls := 0
	b.runTurn(turn, turnCtx, req, func(ctx context.Context, out replyOutput) (string, error) {
		calls++
		sinks := out.sinks()
		sinks.onProgress = nil // no draft on screen yet: one shown is not written again
		history, _ := b.snapshotForTurn(turn, b.getOrCreateChatMemory(chatKey(customer.ID)))
		return b.getAnthropicResponse(ctx, chatKey(customer.ID), history, false, "", "", "", false, "en", 0, sinks)
	})
	waitAllIdle(t, b)
	require.Equal(t, 2, calls, "written again")
	_, sent := sends.snapshot()
	assert.Equal(t, []string{clearedNotice, "Hello again.", sourcesOf("https://second.example/")}, sent)
}

func stickerFrom(from *models.User, msgID int) *models.Message {
	return &models.Message{ID: msgID, Chat: models.Chat{ID: from.ID, Type: models.ChatTypePrivate}, From: from,
		Sticker: &models.Sticker{FileID: "stk", Emoji: "😀"}}
}

// A sticker's answer is followed by its sources. When the call fails after
// it wrote a cited passage, the stock answer goes out alone.
func TestSources_OfAStickersAnswer(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	whole := citing("That's a cool sticker!", newsURL)
	cut := append(slices.Clone(whole[:len(whole)-2]), overloadedEvent)
	for name, c := range map[string]struct {
		stream []string
		want   []string
	}{
		"answered":         {whole, []string{"That's a cool sticker!", sourcesOf(newsURL)}},
		"its call failing": {cut, []string{"That's a cool sticker!"}},
	} {
		t.Run(name, func(t *testing.T) {
			b, _ := historyTestBot(t, newAnthropicStub(t, c.stream))
			_ = captureErrorsLocked(t)
			sends := logSends(b)
			b.handleUpdate(context.Background(), nil, &models.Update{Message: stickerFrom(customer, 14)})
			waitAllIdle(t, b)
			assert.Equal(t, c.want, sends.texts())
		})
	}
}

// A photo's answer is followed by its sources.
func TestSources_OfAPhotosAnswer(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, newAnthropicStub(t, citedSearchStream()))
	serveTelegramFiles(t, b.tgBot.(*MockTelegramClient), nil)
	sends := logSends(b)
	b.handleUpdate(context.Background(), nil, &models.Update{Message: &models.Message{ID: 14,
		Chat: models.Chat{ID: customer.ID, Type: models.ChatTypePrivate}, From: customer, Caption: "what is this?",
		Photo: []models.PhotoSize{{FileID: "p14", Width: 1, Height: 1}}}})
	waitAllIdle(t, b)
	assert.Equal(t, []string{citedSearchText, sourcesOf(newsURL)}, sends.texts())
}

// The sources of a voice reply are a text message after its audio, or after
// the text that stands in for it, and are never spoken.
func TestSources_OfAVoiceReplyAreTextAfterIt(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, speaks := range []bool{true, false} {
		t.Run(fmt.Sprintf("speaks %v", speaks), func(t *testing.T) {
			b, _ := historyTestBot(t, newAnthropicStub(t, citedSearchStream()))
			tg := b.tgBot.(*MockTelegramClient)
			(&voiceStubs{text: transcript}).install(t, b, tg)
			spoken := func() []string { return nil }
			if speaks {
				spoken = ttsRequests(t, b)
			}
			_ = captureErrorsLocked(t)
			sends := logSends(b)
			var beforeAudio atomic.Int32
			tg.SendAudioFunc = func(context.Context, *bot.SendAudioParams) (*models.Message, error) {
				beforeAudio.Store(int32(len(sends.texts())))
				return &models.Message{ID: 3001}, nil
			}

			b.handleUpdate(context.Background(), nil, &models.Update{Message: voiceMessage(123, 906)})
			waitAllIdle(t, b)

			if speaks {
				assert.Equal(t, []string{citedSearchText}, spoken())
				assert.Zero(t, beforeAudio.Load(), "nothing before the audio")
				assert.Equal(t, []string{sourcesOf(newsURL)}, sends.texts())
			} else {
				assert.Equal(t, []string{citedSearchText, sourcesOf(newsURL)}, sends.texts())
			}
			rows := replyRows(t, b, 123)
			require.Len(t, rows, 1)
			assert.Equal(t, citedSearchText, rows[0].Text)
		})
	}
}

// Which page a web fetch's citation is of, across a pause, with a failed
// fetch among the fetches: the one with its title; else the one at its
// index; else, when neither tells, every page fetched.
func TestSources_OfWebFetchCitations(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	const a, b2, c2 = "https://a.example/", "https://b.example/", "https://c.example/"
	paused := evStream(evFetchFailed(0, "f0"), evFetched(1, "f1", a, "Guide"), evFetched(2, "f2", b2, "Hours"), evMessageEnd("pause_turn"))
	for _, c := range []struct {
		name, title string
		index       int
		last        string // the title of the page fetched after the pause
		want        []string
	}{
		{"by its title, whatever the index", "Hours", 7, "Map", []string{b2}},
		{"by the title of the page after the pause", "Map", 0, "Map", []string{c2}},
		{"by its index, two pages sharing the title", "Hours", 2, "Hours", []string{c2}},
		{"by its index, with no title", "", 1, "Map", []string{b2}},
		{"by its index, the page having no title", "Other", 2, "", []string{c2}},
		{"every page, no title matching and the index's page having another", "Other", 0, "Map", []string{a, b2, c2}},
		{"every page, the index out of range", "", 9, "Map", []string{a, b2, c2}},
	} {
		t.Run(c.name, func(t *testing.T) {
			stub := newAnthropicStub(t, paused, evStream(evFetched(0, "f3", c2, c.last),
				evCitedTextBlock(1, charLocation(c.index, c.title, "x"), "It opens at 9."), evMessageEnd("end_turn")))
			b, _ := historyTestBot(t, stub)
			logged := captureInfoLocked(t)
			sends := logSends(b)
			b.handleUpdate(context.Background(), nil, textUpdate(-1002, 900, citedAsker, "when does it open?"))
			waitAllIdle(t, b)
			assert.Equal(t, []string{"It opens at 9.", sourcesOf(c.want...)}, sends.texts())
			assert.Equal(t, len(c.want) > 1, strings.Contains(logged.String(), "does not tell which fetched page it is of"), "the unsure case is logged")
		})
	}
}

// In a Business chat the sources are the bot's own message that no row
// stands for: deleting it takes no reply, not even one that may have gone
// out under an unknown id; and Telegram's echo of it is not the owner's hand
// reply, and is stored nowhere.
func TestSources_InABusinessChatAreTheBotsOwn(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, newAnthropicStub(t, citedSearchStream(), answerStream("At 9.")))
	b.config.MessagePerHour, b.config.MessagePerDay = 100, 100
	sends := logSends(b)
	b.handleUpdate(context.Background(), nil, businessText("bc1", 20, customer, "is it open?"))
	waitAllIdle(t, b)
	require.Equal(t, []string{citedSearchText, sourcesOf(newsURL)}, sends.texts())
	require.NoError(t, b.db.Model(&Message{}).Where("text = ?", citedSearchText).Update("possibly_delivered", true).Error)

	b.config.DebounceMs = int(bufferOnly / time.Millisecond)
	b.handleUpdate(context.Background(), nil, businessText("bc1", 5000, customer, "and when?")) // waiting, sent before the echo
	echo := ownerText(5002, sourcesOf(newsURL))
	echo.BusinessMessage.SenderBusinessBot = &models.User{ID: b.selfID, IsBot: true}
	b.handleUpdate(context.Background(), nil, echo)
	assert.Equal(t, []string{"is it open?", citedSearchText, "and when?"}, memoryIn(b, shopChat), "the echo joins nothing")
	flushPending(t, b, customer.ID)
	waitAllIdle(t, b)
	assert.Contains(t, sends.texts(), "At 9.", "the echo answered nothing in the bot's place")

	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 5002))
	assert.Contains(t, filedReplies(t, b, shopChat), citedSearchText, "its deletion takes no reply")
}

// A send of the sources that fails is logged and costs nothing: the reply is
// filed, its question answered, and the next turn runs.
func TestSources_AFailedSendIsLoggedAlone(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, c := range citedChats() {
		t.Run(c.name, func(t *testing.T) {
			b, _ := citedBot(t, c, false, newAnthropicStub(t, citedSearchStream(), answerStream("At 9.")))
			errs := captureErrorsLocked(t)
			sends := logSends(b)
			filed := false
			sends.fail = func(_ context.Context, text string) error {
				if !isSources(text) {
					return nil
				}
				filed = len(filedReplies(t, b, c.key)) == 1
				return errBlocked
			}
			b.handleUpdate(context.Background(), nil, c.ask(900, "is it open?"))
			waitAllIdle(t, b)

			assert.True(t, filed, "the reply is filed before its sources go")
			assert.Contains(t, errs.String(), "sending its sources")
			assert.Equal(t, []string{citedSearchText}, filedReplies(t, b, c.key))
			b.handleUpdate(context.Background(), nil, c.ask(902, "when?"))
			waitAllIdle(t, b)
			assert.Equal(t, []string{citedSearchText, "At 9."}, sends.texts())
		})
	}
}

// Once a message of the sources is lost, none after it is sent.
func TestSources_NothingFollowsALostMessage(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	var pages []string
	for i := range 60 {
		pages = append(pages, fmt.Sprintf("https://site%02d.example/%s", i, strings.Repeat("a", 150)))
	}
	b, _ := historyTestBot(t, newAnthropicStub(t, citing("Much is new.", pages...)))
	errs := captureErrorsLocked(t)
	sends := logSends(b)
	sends.fail = func(_ context.Context, text string) error {
		if isSources(text) {
			return errBlocked
		}
		return nil
	}
	b.handleUpdate(context.Background(), nil, textUpdate(-1002, 900, citedAsker, "what is new?"))
	waitAllIdle(t, b)
	assert.Equal(t, []string{"Much is new."}, sends.texts())
	assert.Contains(t, errs.String(), "sending its sources")
}

// The status message is deleted before the sources go, not once the turn is
// over: they may wait on flood control.
func TestSources_FollowTheStatusMessagesDeletion(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	const note = "Checking the hours next."
	for _, c := range []struct {
		name string
		ask  *models.Update
		// The stream halts after held of its blocks, until the note shows.
		blocks [][]string
		held   int
		want   []string
	}{
		{"a group turn", textUpdate(-1002, 900, citedAsker, "is it open?"),
			[][]string{evCitedTextBlock(0, newsLocation, "The farm reopened."), evThinkingBlock(1, note)}, 2,
			[]string{"send The farm reopened.", "send note", "delete note", "send " + sourcesOf(newsURL)}},
		{"a voice note", &models.Update{Message: voiceMessage(123, 906)},
			[][]string{evThinkingBlock(0, note), evCitedTextBlock(1, newsLocation, "The farm reopened.")}, 1,
			[]string{"send note", "audio", "delete note", "send " + sourcesOf(newsURL)}},
	} {
		t.Run(c.name, func(t *testing.T) {
			stream := evStream(append(slices.Clone(c.blocks), evMessageEnd("end_turn"))...)
			stub, open := newGatedAnthropicStub(t, stream, len(evStream(c.blocks[:c.held]...)))
			b, _ := historyTestBot(t, stub)
			tg := b.tgBot.(*MockTelegramClient)
			(&voiceStubs{text: transcript}).install(t, b, tg)
			ttsRequests(t, b)
			setNotes(b, true)
			b.statusFirstDelay = time.Millisecond
			rec := &turnTelegram{nextID: 100}
			rec.install(tg)
			tg.SendAudioFunc = func(context.Context, *bot.SendAudioParams) (*models.Message, error) {
				rec.record(turnCall{kind: "audio"})
				return &models.Message{ID: 3001}, nil
			}
			noteID := func() int {
				for _, call := range rec.snapshot() {
					if call.kind == "send" && strings.Contains(call.text, note) {
						return call.id
					}
				}
				return 0
			}
			done := make(chan struct{})
			go func() {
				defer close(done)
				b.handleUpdate(context.Background(), nil, c.ask)
			}()
			require.Eventually(t, func() bool { return noteID() != 0 }, 5*time.Second, time.Millisecond, "the note on screen")
			open()
			await(t, done, "the turn")
			waitAllIdle(t, b)

			var calls []string
			for _, call := range rec.snapshot() {
				switch {
				case call.kind == "audio":
					calls = append(calls, "audio")
				case call.id == noteID():
					calls = append(calls, call.kind+" note")
				default:
					calls = append(calls, call.kind+" "+call.text)
				}
			}
			assert.Equal(t, c.want, calls)
		})
	}
}

// A reply a part of which was lost gets no sources: nothing more of it goes
// out.
func TestSources_NoneOfABrokenReply(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stream := evStream(evCitedTextBlock(0, newsLocation, "One."), evPartBreak(1), evTextBlock(2, "Two."), evMessageEnd("end_turn"))
	b, _ := historyTestBot(t, newAnthropicStub(t, stream))
	_ = captureErrorsLocked(t)
	sends := logSends(b)
	sends.fail = func(_ context.Context, text string) error {
		if text == "Two." {
			return errBlocked
		}
		return nil
	}
	b.handleUpdate(context.Background(), nil, textUpdate(-1002, 900, citedAsker, "what is new?"))
	waitAllIdle(t, b)
	assert.Equal(t, []string{"One."}, sends.texts())
}

// While the sources wait out flood control, once the reply is filed: they go
// out after the wait, within what the reply left of its budget; a new
// message waits for them and is answered after them; an edit of the question
// asks nothing again; a clear of the whole conversation, which stops the turn,
// and a disable of the Business connection stop them, a clear logged as
// that and not as a failed send; a group member's clear
// of their own messages, which does not stop the turn, does not, and neither
// does a Stop: the answer it would cut is out whole.
func TestSources_WaitingOnFloodControl(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, c := range []struct {
		name      string
		meanwhile func(b *Bot)
		want      []string
		requests  int
	}{
		{"nothing meanwhile", func(*Bot) {}, []string{citedSearchText, sourcesOf(newsURL)}, 1},
		{"a new message", func(b *Bot) {
			b.handleUpdate(context.Background(), nil, businessText("bc1", 21, customer, "and when?"))
		}, []string{citedSearchText, sourcesOf(newsURL), "At 9."}, 2},
		{"an edit", func(b *Bot) {
			b.handleUpdate(context.Background(), nil, &models.Update{EditedBusinessMessage: businessText("bc1", 20, customer, "is the farm open?").BusinessMessage})
		}, []string{citedSearchText, sourcesOf(newsURL)}, 1},
		{"a disable", func(b *Bot) {
			b.handleUpdate(context.Background(), nil, connectionUpdate("bc1", testShopID, false))
		}, []string{citedSearchText}, 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			stub := newAnthropicStub(t, citedSearchStream(), answerStream("At 9."))
			b, _ := historyTestBot(t, stub)
			b.config.MessagePerHour, b.config.MessagePerDay = 100, 100
			waiting, goOn := floodOnce(t, b)
			sends := logSends(b)
			sends.fail = refuseSourcesOnce()
			done := make(chan struct{})
			go func() {
				defer close(done)
				b.handleUpdate(context.Background(), nil, businessText("bc1", 20, customer, "is it open?"))
			}()
			await(t, waiting, "the sources waiting")
			assert.Equal(t, []string{citedSearchText}, filedReplies(t, b, shopChat), "filed already")
			c.meanwhile(b)
			goOn()
			await(t, done, "the turn")
			waitAllIdle(t, b)
			assert.Equal(t, c.want, sends.texts())
			assert.Len(t, stub.requestBetas(), c.requests)
			assert.Contains(t, filedReplies(t, b, shopChat), citedSearchText)
		})
	}

	inWait := func(u *models.Update) func(*testing.T, *Bot) {
		return func(_ *testing.T, b *Bot) { b.handleUpdate(context.Background(), nil, u) }
	}
	for _, c := range []struct {
		name      string
		ask       *models.Update
		meanwhile func(*testing.T, *Bot)
		want      []string
	}{
		{"a clear of the whole conversation", directText(20, customer, "is it open?"), inWait(privateCommand(customer, 6000, "/clear")),
			[]string{citedSearchText, clearedNotice}},
		{"a clear, of a sticker's answer", &models.Update{Message: stickerFrom(customer, 20)}, inWait(privateCommand(customer, 6000, "/clear")),
			[]string{citedSearchText, clearedNotice}},
		{"a clear, of a voice reply", &models.Update{Message: voiceMessage(123, 20)}, inWait(privateCommand(&models.User{ID: 123, Username: "owner"}, 6000, "/clear")),
			[]string{citedSearchText, clearedNotice}},
		{"a member's own clear in a group", textUpdate(-1002, 20, customer, "is it open?"), inWait(commandUpdate(-1002, 6000, customer, "/clear")),
			[]string{citedSearchText, ownClearedNotice, sourcesOf(newsURL)}},
		{"a Stop", directText(20, customer, "is it open?"), func(t *testing.T, b *Bot) {
			b.turnsMu.Lock()
			turn := b.turns[chatKey(customer.ID)]
			b.turnsMu.Unlock()
			require.NotNil(t, turn)
			b.handleUpdate(context.Background(), nil, &models.Update{StoppedMessageGeneration: &models.MessageGenerationStopped{
				Chat: models.Chat{ID: customer.ID}, DraftID: int(turn.seq),
			}})
			assert.Equal(t, cancelStop, b.turnReason(turn))
		}, []string{citedSearchText, sourcesOf(newsURL)}},
	} {
		t.Run(c.name, func(t *testing.T) {
			b, _ := historyTestBot(t, newAnthropicStub(t, citedSearchStream()))
			b.config.StreamDrafts = true // a Stop belongs to a draft
			(&voiceStubs{text: transcript}).install(t, b, b.tgBot.(*MockTelegramClient))
			errs, logged := captureErrorsLocked(t), captureInfoLocked(t)
			waiting, goOn := floodOnce(t, b)
			sends := logSends(b)
			sends.fail = refuseSourcesOnce()
			done := make(chan struct{})
			go func() {
				defer close(done)
				b.handleUpdate(context.Background(), nil, c.ask)
			}()
			await(t, waiting, "the sources waiting")
			c.meanwhile(t, b)
			goOn()
			await(t, done, "the turn")
			waitAllIdle(t, b)
			assert.Equal(t, c.want, sends.texts())
			stopped := !slices.ContainsFunc(c.want, isSources)
			assert.Equal(t, stopped, strings.Contains(logged.String(), "its sources not sent, the turn was stopped"))
			assert.NotContains(t, errs.String(), "its sources", "no failed send")
		})
	}
}

// floodOnce holds b's flood-control waits: waiting is closed at the first,
// and every one ends once goOn is called.
func floodOnce(t *testing.T, b *Bot) (waiting chan struct{}, goOn func()) {
	t.Helper()
	waiting = make(chan struct{})
	over := make(chan time.Time)
	var began, ended sync.Once
	b.floodAfter = func(time.Duration) <-chan time.Time {
		began.Do(func() { close(waiting) })
		return over
	}
	goOn = func() { ended.Do(func() { close(over) }) }
	t.Cleanup(goOn)
	return waiting, goOn
}

// refuseSourcesOnce answers the first send of sources with a 429.
func refuseSourcesOnce() func(context.Context, string) error {
	var refused atomic.Bool
	return func(_ context.Context, text string) error {
		if isSources(text) && refused.CompareAndSwap(false, true) {
			return flooded(5)
		}
		return nil
	}
}

// The sources wait on flood control only within what the reply left of the
// turn's budget.
func TestSources_ShareTheReplysFloodBudget(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, newAnthropicStub(t, citedSearchStream()))
	_ = captureErrorsLocked(t)
	waits := recordFloodWaits(b)
	sends := logSends(b)
	var replies atomic.Int32
	sends.fail = func(_ context.Context, text string) error {
		if isSources(text) || replies.Add(1) == 1 {
			return flooded(20)
		}
		return nil
	}
	b.handleUpdate(context.Background(), nil, textUpdate(-1002, 900, citedAsker, "is it open?"))
	waitAllIdle(t, b)
	assert.Equal(t, []string{citedSearchText}, sends.texts())
	assert.Equal(t, []time.Duration{20 * time.Second}, waits(), "the reply's wait left 10 s, less than the sources' 429 asked")
}

// The URLs shown are cleaned (sourceURL); a source that cannot be shown is
// left out, and its log line prints its URL only with debug_screening.
func TestSources_AreCleanedAndABadOneIsLoggedWithoutItsURL(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, debug := range []bool{false, true} {
		b, _ := historyTestBot(t, newAnthropicStub(t, citing("News.", "javascript:alert(1)", "https://user:pw@ok.example/a b#top")))
		b.config.DebugScreening = debug
		logged := captureWarningsLocked(t)
		_ = captureInfoLocked(t)
		sends := logSends(b)
		b.handleUpdate(context.Background(), nil, textUpdate(-1002, 900, citedAsker, "news?"))
		waitAllIdle(t, b)
		assert.Equal(t, []string{"News.", sourcesOf("https://ok.example/a%20b")}, sends.texts())
		assert.Contains(t, logged.String(), "a cited source is not shown")
		assert.Equal(t, debug, strings.Contains(logged.String(), "javascript"))
	}

	b, _ := historyTestBot(t, newAnthropicStub(t, citing("News.", "https://ok.example/wiki/AC%2FDC_Köln")))
	sends := logSends(b)
	b.handleUpdate(context.Background(), nil, textUpdate(-1002, 900, citedAsker, "news?"))
	waitAllIdle(t, b)
	assert.Equal(t, []string{"News.", sourcesOf("https://ok.example/wiki/AC%2FDC_K%C3%B6ln")}, sends.texts(), "the page's own path")

	b, _ = historyTestBot(t, newAnthropicStub(t, citing("News.", "tg://resolve?domain=x")))
	sends = logSends(b)
	b.handleUpdate(context.Background(), nil, textUpdate(-1002, 900, citedAsker, "news?"))
	waitAllIdle(t, b)
	assert.Equal(t, []string{"News."}, sends.texts(), "no header with nothing under it")
}

// The message goes out as Telegram's client sends it: chat, text and the
// preview turned off, no entities and no parse mode.
func TestSources_OnTheWire(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	var mu sync.Mutex
	var forms []map[string]string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/sendMessage") {
			_ = r.ParseMultipartForm(1 << 20)
			form := map[string]string{}
			for k, v := range r.Form {
				form[k] = v[0]
			}
			mu.Lock()
			forms = append(forms, form)
			mu.Unlock()
			_, _ = io.WriteString(w, `{"ok":true,"result":{"message_id":1}}`)
			return
		}
		_, _ = io.WriteString(w, `{"ok":true,"result":true}`)
	}))
	t.Cleanup(srv.Close)
	client, err := bot.New("test:token", bot.WithServerURL(srv.URL), bot.WithSkipGetMe())
	require.NoError(t, err)
	b, _ := historyTestBot(t, newAnthropicStub(t, citedSearchStream()))
	b.tgBot.(*MockTelegramClient).SendMessageFunc = client.SendMessage
	b.handleUpdate(context.Background(), nil, textUpdate(-1002, 900, citedAsker, "is it open?"))
	waitAllIdle(t, b)
	mu.Lock()
	defer mu.Unlock()
	assert.Equal(t, []map[string]string{
		{"chat_id": "-1002", "text": citedSearchText},
		{"chat_id": "-1002", "text": sourcesOf(newsURL), "link_preview_options": `{"is_disabled":true}`},
	}, forms)
}
