package main

// Video Task 7 round 2: a turn's frame lookups leave a short record with
// its reply (the user's decision of 2026-12-01, "save a short lookup
// record"). The reply's row, and its copy in memory, carry the record of the
// successful lookups of the call that wrote it, whose frames a request of
// that call carried to the model (LookupNote); later requests show it to the
// model after the reply's text; no user is ever shown it; the frames are
// never kept.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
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

// recordOf is the record naming each of entries, as lookupRecord writes it.
func recordOf(entries ...string) string {
	return "[frames you looked at this turn, not kept: " + strings.Join(entries, "; ") + "]"
}

// replyRowsOf is conversation k's rows of the bot's replies, deleted or
// not, aside or not, in the order they were stored.
func replyRowsOf(t *testing.T, b *Bot, k convKey) []Message {
	t.Helper()
	scope, args := b.convScope(k)
	var rows []Message
	require.NoError(t, b.db.Unscoped().Where(scope, args...).Where("is_user = ? AND user_role = ?", false, "assistant").
		Order("id").Find(&rows).Error)
	return rows
}

// liveReplies is replyRowsOf without the notices: the rows not aside and
// not deleted.
func liveReplies(t *testing.T, b *Bot, k convKey) []Message {
	t.Helper()
	var live []Message
	for _, r := range replyRowsOf(t, b, k) {
		if !r.Aside && !r.DeletedAt.Valid {
			live = append(live, r)
		}
	}
	return live
}

// memoryReplies is conversation k's memory copies of the bot's replies.
func memoryReplies(b *Bot, k convKey) []Message {
	b.chatMemoriesMu.RLock()
	defer b.chatMemoriesMu.RUnlock()
	var replies []Message
	if mem := b.chatMemories[k]; mem != nil {
		for _, m := range mem.Messages {
			if !m.IsUser && m.UserRole == "assistant" {
				replies = append(replies, m)
			}
		}
	}
	return replies
}

// assistantBlocks is the content of each assistant message of request i of
// stub, each block as its raw JSON.
func assistantBlocks(t *testing.T, stub *anthropicStub, i int) [][]string {
	t.Helper()
	var out [][]string
	for _, m := range requestOf(t, stub, i).Messages {
		if m.Role != "assistant" {
			continue
		}
		var blocks []string
		for _, raw := range m.Content {
			blocks = append(blocks, string(raw))
		}
		out = append(out, blocks)
	}
	return out
}

// textBlock is a text block's JSON as a request carries it, without a cache
// breakpoint.
func textBlock(text string) string {
	return `{"text":` + jsonString(text) + `,"type":"text"}`
}

// recordBot is a bot with video on whose model answers with streams, in
// turn, and whose lookups' probe and render stand in (standInLookupTools),
// with a 5 s stand-in video, v1, in conversation k, of Telegram message 9.
func recordBot(t *testing.T, k convKey, streams ...[]string) (*Bot, *anthropicStub, *lookupTools) {
	t.Helper()
	stub := newAnthropicStub(t, streams...)
	b := lookupBot(t, stub)
	tools := standInLookupTools(t)
	v, _ := standInVideo(t, b, k, 9)
	require.Equal(t, "v1", v.Ref)
	return b, stub, tools
}

// R1, R2, R3, R4 (the brief's first test): a turn that looks twice with
// success and fails once (a ref of no video here) stores its reply's row
// with the record of the two, in order, their real frame times as their
// results gave them, and nothing of the failure; its copy in memory carries
// it too; and the next turn's request shows it to the model right after the
// reply's text, whether memory still holds the reply or a restart reloads it
// from the database.
func TestLookupRecord_ATurnsSuccessfulLookupsGoWithItsReply(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, reload := range []bool{false, true} {
		t.Run(map[bool]string{false: "the next turn reads memory", true: "the next turn reads the database again (a restart)"}[reload], func(t *testing.T) {
			k := chatKey(ownerChat)
			b, stub, _ := recordBot(t, k,
				callsOf("a", viewFramesToolName, frameAt("v1", 1, 1, 1), frameAt("v9", 0, 0, 1)),
				callsOf("b", viewFramesToolName, frameAt("v1", 0, 4, 4)),
				answer("A cat crosses the room."),
				answer("It sits down."))
			want := "[frames you looked at this turn, not kept: v1 0:01.0 (1 frame); v1 0:00.0–0:03.0 (4 frames)]"

			b.handleUpdate(context.Background(), nil, directText(57, owner, "what happens in v1?"))
			waitAllIdle(t, b)

			require.Len(t, stub.requestBetas(), 3)
			failed := toolResultsOf(t, stub, 1)
			require.Len(t, failed, 2)
			assert.Equal(t, "frame at 0:01.0, lookups left: 5", failed[0].text())
			assert.True(t, failed[1].IsError)
			assert.Equal(t, "video v9 not found in this chat", failed[1].text(), "the failed lookup")
			assert.Equal(t, "frames at 0:00.0–0:03.0, lookups left: 3", toolResultsOf(t, stub, 2)[0].text())
			rows := replyRowsOf(t, b, k)
			require.Len(t, rows, 1, "one reply")
			assert.Equal(t, "A cat crosses the room.", rows[0].Text, "the reply's text is its answer alone")
			assert.Equal(t, want, rows[0].LookupNote, "the row carries the record of the two, in order")
			mem := memoryReplies(b, k)
			require.Len(t, mem, 1)
			assert.Equal(t, want, mem[0].LookupNote, "and so does its copy in memory")
			assert.Equal(t, int32(2), rowsWithNote(t, b), "only the reply's row has a record")

			if reload {
				dropChatMemory(b, ownerChat)
			}
			b.handleUpdate(context.Background(), nil, directText(58, owner, "and then?"))
			waitAllIdle(t, b)

			require.Len(t, stub.requestBetas(), 4)
			assert.Equal(t, [][]string{{textBlock("A cat crosses the room."), textBlock(want)}}, assistantBlocks(t, stub, 3),
				"the record follows the reply's text, a block of its own")
			assert.Equal(t, 1, strings.Count(string(stub.body(t, 3)), "frames you looked at"), "once")
			assert.NotContains(t, string(stub.body(t, 3)), "v9", "nothing of the failed lookup")
		})
	}
}

// rowsWithNote is twice the number of rows whose record is not empty: the
// count from SQL and from gorm's load, added, so either alone can't pass.
func rowsWithNote(t *testing.T, b *Bot) int32 {
	t.Helper()
	var n int64
	require.NoError(t, b.db.Unscoped().Model(&Message{}).Where("COALESCE(lookup_note, '') != ''").Count(&n).Error)
	var rows []Message
	require.NoError(t, b.db.Unscoped().Find(&rows).Error)
	loaded := 0
	for _, r := range rows {
		if r.LookupNote != "" {
			loaded++
		}
	}
	return int32(n) + int32(loaded)
}

// R1, R4: a turn that looks at nothing stores no record (the column empty),
// and the next request shows its reply as before, its text alone; a bot
// with video on that looks at nothing sends what it sent before.
func TestLookupRecord_ATurnWithNoLookupHasNone(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	k := chatKey(ownerChat)
	b, stub, _ := recordBot(t, k, answer("Hello."), answer("Bye."))

	b.handleUpdate(context.Background(), nil, directText(57, owner, "hi"))
	waitAllIdle(t, b)
	b.handleUpdate(context.Background(), nil, directText(58, owner, "bye"))
	waitAllIdle(t, b)

	rows := replyRowsOf(t, b, k)
	require.Len(t, rows, 2)
	for _, r := range rows {
		assert.Empty(t, r.LookupNote)
	}
	assert.Zero(t, rowsWithNote(t, b))
	require.Len(t, stub.requestBetas(), 2)
	assert.Equal(t, [][]string{{textBlock("Hello.")}}, assistantBlocks(t, stub, 1), "the reply's text alone, as before")
	var req struct {
		Messages json.RawMessage `json:"messages"`
	}
	require.NoError(t, json.Unmarshal(stub.body(t, 1), &req))
	assert.JSONEq(t, `[{"content":[{"text":"hi","type":"text"}],"role":"user"},{"content":[{"text":"Hello.","type":"text"}],"role":"assistant"},`+
		`{"content":[{"text":"bye","cache_control":{"type":"ephemeral"},"type":"text"}],"role":"user"}]`, string(req.Messages))
}

// R4: the record is shown for the bot's reply alone, after its text, and
// never for anyone else's row, whatever it holds (no writer gives another
// row one); a blank one is not shown; a reply without one shows what it
// showed before.
func TestContentBlocksForMessage_TheRecordFollowsTheBotsReplyAlone(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := setupBotForTest(t, 123)
	k := chatKey(ownerChat)
	note := recordOf("v1 0:01.0 (1 frame)")
	reply := b.createMessage(k, 0, "", "assistant", "A cat.", false)
	user := b.createMessage(k, owner.ID, "owner", "user", "look", true)
	shop := b.createMessage(k, testShopID, "shop", roleBusinessOwner, "the owner's words", false)
	peer := b.createMessage(k, 9009, "peer", rolePeerBusiness, "a peer's words", true)
	blocks := func(m Message) []string {
		var out []string
		for _, block := range contentBlocksForMessage(m) {
			raw, err := json.Marshal(block)
			require.NoError(t, err)
			out = append(out, string(raw))
		}
		return out
	}
	withNote := func(m Message, n string) Message { m.LookupNote = n; return m }

	assert.Equal(t, []string{textBlock("A cat.")}, blocks(reply), "no record: as before")
	assert.Equal(t, []string{textBlock("A cat."), textBlock(note)}, blocks(withNote(reply, note)))
	assert.Equal(t, []string{textBlock("A cat."), textBlock(note)}, blocks(withNote(reply, "  "+note+"\n")), "trimmed")
	assert.Equal(t, []string{textBlock("A cat.")}, blocks(withNote(reply, " \n ")), "a blank one is not shown")
	for name, m := range map[string]Message{"a user's": user, "the business owner's": shop, "another business's": peer} {
		assert.Equal(t, blocks(m), blocks(withNote(m, note)), "%s row never shows one", name)
	}
	assert.True(t, answerable(withNote(user, note)) == answerable(user))
}

// R1, R2: what a record names, and how. A successful lookup of one frame,
// with its real time to the tenth (lookupTime); a sheet, from its first frame's
// time to its last's, and its frame count; never a failed lookup (a ref of
// no video, an invalid input, a render's failure), a call past the budget,
// nor a call of an unknown tool; nothing at all for none. At most
// maxLookupRecord lookups, the first ones, whatever the budget.
func TestLookupBudget_TheRecordNamesTheSuccessfulLookupsAlone(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b := lookupBot(t, nil)
	_ = captureInfoLocked(t)
	_ = captureErrors(t)
	tools := standInLookupTools(t)
	k := chatKey(42)
	v, _ := standInVideo(t, b, k, 10)
	tools.mu.Lock()
	tools.durations[v.Path] = 300
	tools.mu.Unlock()
	require.NoError(t, b.db.Model(&Video{}).Where("id = ?", v.ID).Update("duration", 300).Error)

	budget := b.newLookupBudget()
	assert.Empty(t, budget.record(len(budget.seen)), "none yet")
	tools.set(nil, nil, func(_ context.Context, _ string, spec sheetSpec) error {
		if spec.Start == 50 {
			return fmt.Errorf("probe: %w", errToolFailed)
		}
		return nil
	})
	msg := toolCallMessage(t,
		[2]string{viewFramesToolName, frameAt("v1", 125.25, 0, 1)},
		[2]string{viewFramesToolName, frameAt("v7", 1, 1, 1)},
		[2]string{"other_tool", `{}`},
		[2]string{viewFramesToolName, frameAt("v1", 1, 1, 0)},
		[2]string{viewFramesToolName, frameAt("v1", 50, 50, 1)},
		[2]string{viewFramesToolName, frameAt("v1", 60, 90, 3)},
		[2]string{viewFramesToolName, frameAt("v1", 2, 2, 1)},
		[2]string{viewFramesToolName, frameAt("v1", 4, 4, 1)})
	results := resultViews(t, b.runClientTools(t.Context(), k, msg, budget))
	require.Len(t, results, 8)
	for i, isErr := range []bool{false, true, true, true, true, false, false, true} {
		assert.Equal(t, isErr, results[i].IsError, "call %d: %s", i+1, results[i].text())
	}
	assert.Equal(t, "lookup budget used up (6 per turn); answer from what you have", results[7].text())
	assert.Equal(t, recordOf("v1 2:05.3 (1 frame)", "v1 1:00.0–1:20.0 (3 frames)", "v1 0:02.0 (1 frame)"), budget.record(len(budget.seen)))
	assert.Equal(t, recordOf("v1 2:05.3 (1 frame)"), budget.record(1), "the first sent ones")

	b.video.MaxLookups = 25 // past the config's bound (20), to reach the cap
	budget = b.newLookupBudget()
	calls := make([][2]string, 25)
	for i := range calls {
		calls[i] = [2]string{viewFramesToolName, frameAt("v1", float64(i), 0, 1)}
	}
	assert.Len(t, resultViews(t, b.runClientTools(t.Context(), k, toolCallMessage(t, calls...), budget)), 25)
	assert.Equal(t, 25, budget.used)
	entries := make([]string, maxLookupRecord)
	for i := range entries {
		entries[i] = fmt.Sprintf("v1 %s (1 frame)", lookupTime(float64(i)))
	}
	assert.Equal(t, 20, maxLookupRecord)
	assert.Equal(t, recordOf(entries...), budget.record(len(budget.seen)), "the first 20 alone")
}

// R6: the tool's description tells the model that frames of an earlier turn
// are not kept, that a note names them, and to look again.
func TestViewFramesDescription_SaysEarlierFramesAreNotKept(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	d := viewFramesDescription(12)
	assert.True(t, strings.HasSuffix(d, " Frames looked at in an earlier turn are not kept: a note after that turn's reply names them, "+
		"and to see them again, look again."), d)
	assert.Equal(t, 1, strings.Count(d, "not kept"))
}

// Step 0, segment mode (a Business chat): a reply sent as several messages,
// the text before a lookup and the answer after it, is stored as one row,
// which carries the record once; the next request shows it once, after
// that row's text.
func TestLookupRecord_SegmentsOfOneReplyCarryItOnce(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, stub, _ := recordBot(t, shopChat,
		evStream(evTextBlock(0, "Let me look."), evToolUseBlock(1, "toolu_a1", viewFramesToolName, frameAt("v1", 2, 2, 1)), evMessageEnd("tool_use")),
		answer("A cat."),
		answer("Sure."))
	sends := installSends(b.tgBot.(*MockTelegramClient), nil)
	want := recordOf("v1 0:02.0 (1 frame)")

	b.handleUpdate(context.Background(), nil, businessText("bc1", 20, customer, "what is in v1?"))
	waitAllIdle(t, b)

	_, sent := sends.snapshot()
	assert.Equal(t, []string{"Let me look.", "A cat."}, sent, "two messages, neither with the record")
	rows := replyRowsOf(t, b, shopChat)
	require.Len(t, rows, 1, "one row for the reply")
	assert.Equal(t, "Let me look.\n\nA cat.", rows[0].Text)
	assert.Equal(t, []int{2001, 2002}, rows[0].TelegramMessageIDs)
	assert.Equal(t, want, rows[0].LookupNote)

	b.handleUpdate(context.Background(), nil, businessText("bc1", 21, customer, "thanks"))
	waitAllIdle(t, b)
	require.Len(t, stub.requestBetas(), 3)
	assert.Equal(t, [][]string{{textBlock("Let me look.\n\nA cat."), textBlock(want)}}, assistantBlocks(t, stub, 2))
	assert.Equal(t, 1, strings.Count(string(stub.body(t, 2)), "frames you looked at"))
}

// R1, Step 0 (a Stop): a turn the user stops stores what its draft showed,
// with the record of the lookups whose frames reached the model: the first
// step's; not the second step's, one stopped in its render and one done
// just before, whose frames no request carried.
func TestLookupRecord_AStoppedTurnsPartialCarriesWhatTheModelSaw(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	k := chatKey(ownerChat)
	b, stub, tools := recordBot(t, k,
		callsOf("a", viewFramesToolName, frameAt("v1", 1, 1, 1)),
		evStream(evTextBlock(0, "In the frames, a cat"), evToolUseBlock(1, "toolu_b1", viewFramesToolName, frameAt("v1", 2, 2, 1)),
			evToolUseBlock(2, "toolu_b2", viewFramesToolName, frameAt("v1", 3, 3, 1)), evMessageEnd("tool_use")),
		answer("never asked"))
	b.config.StreamDrafts = true
	_ = captureErrors(t)
	tg := b.tgBot.(*MockTelegramClient)
	sends := installSends(tg, nil)
	drafted := make(chan struct{})
	var draftOnce sync.Once
	tg.SendMessageDraftFunc = func(context.Context, *bot.SendMessageDraftParams) (bool, error) {
		draftOnce.Do(func() { close(drafted) })
		return true, nil
	}
	stopped := make(chan bool, 1)
	tools.set(nil, nil, func(ctx context.Context, _ string, spec sheetSpec) error {
		if spec.Start != 3 {
			return nil
		}
		select {
		case <-drafted:
		case <-time.After(10 * time.Second):
			return errors.New("no draft")
		}
		time.Sleep(100 * time.Millisecond) // the draft's sender marks it shown once its call is back
		b.turnsMu.Lock()
		seq := b.turns[k].seq
		b.turnsMu.Unlock()
		stopped <- b.stopTurn(k, int(seq))
		<-ctx.Done()
		return ctx.Err()
	})

	b.handleUpdate(context.Background(), nil, directText(57, owner, "what is in v1?"))
	waitAllIdle(t, b)

	require.True(t, await(t, stopped, "the Stop"))
	assert.Len(t, stub.requestBetas(), 2, "no request after the Stop")
	_, sent := sends.snapshot()
	assert.Equal(t, []string{"In the frames, a cat"}, sent, "the partial goes out as a message")
	rows := replyRowsOf(t, b, k)
	require.Len(t, rows, 1)
	assert.Equal(t, "In the frames, a cat", rows[0].Text)
	assert.Equal(t, recordOf("v1 0:01.0 (1 frame)"), rows[0].LookupNote, "the first step's lookup alone")
}

// R1, Step 0 (a cut-off answer): a Business connection disabled while the
// turn looks stops the turn, which files what of its reply went out (ruling
// R-a), with the record of the lookups whose frames reached the model.
func TestLookupRecord_ACutOffReplyCarriesWhatTheModelSaw(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, stub, tools := recordBot(t, shopChat,
		evStream(evTextBlock(0, "Here is what I see."), evToolUseBlock(1, "toolu_a1", viewFramesToolName, frameAt("v1", 1, 1, 1)), evMessageEnd("tool_use")),
		evStream(evTextBlock(0, "More:"), evToolUseBlock(1, "toolu_b1", viewFramesToolName, frameAt("v1", 2, 2, 1)),
			evToolUseBlock(2, "toolu_b2", viewFramesToolName, frameAt("v1", 3, 3, 1)), evMessageEnd("tool_use")),
		answer("never asked"))
	_ = captureErrors(t)
	sends := installSends(b.tgBot.(*MockTelegramClient), nil)
	disabled := make(chan struct{})
	tools.set(nil, nil, func(ctx context.Context, _ string, spec sheetSpec) error {
		if spec.Start != 3 {
			return nil
		}
		go func() {
			defer close(disabled)
			b.handleUpdate(context.Background(), nil, connectionUpdate("bc1", testShopID, false))
		}()
		<-ctx.Done()
		return ctx.Err()
	})

	b.handleUpdate(context.Background(), nil, businessText("bc1", 20, customer, "what is in v1?"))
	await(t, disabled, "the disable")
	waitAllIdle(t, b)

	assert.Len(t, stub.requestBetas(), 2)
	_, sent := sends.snapshot()
	assert.Equal(t, []string{"Here is what I see.", "More:"}, sent)
	rows := replyRowsOf(t, b, shopChat)
	require.Len(t, rows, 1, "what went out is filed")
	assert.Equal(t, "Here is what I see.\n\nMore:", rows[0].Text)
	assert.Equal(t, recordOf("v1 0:01.0 (1 frame)"), rows[0].LookupNote)
}

// R1, Step 0 (an edit restart): an edit of the question while the turn
// looks restarts the turn, which files nothing; its rerun, a turn of its
// own, looks again, and its reply carries its own call's record alone.
func TestLookupRecord_AnEditRestartRecordsTheRerunsLookupsAlone(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	k := chatKey(ownerChat)
	b, stub, tools := recordBot(t, k,
		callsOf("a", viewFramesToolName, frameAt("v1", 1, 1, 1)),
		callsOf("b", viewFramesToolName, frameAt("v1", 2, 2, 1)),
		callsOf("c", viewFramesToolName, frameAt("v1", 3, 3, 1)),
		answer("At 0:03 a cat."))
	_ = captureErrors(t)
	edited := make(chan struct{})
	var once sync.Once
	tools.set(nil, nil, func(ctx context.Context, _ string, spec sheetSpec) error {
		if spec.Start != 2 {
			return nil
		}
		once.Do(func() {
			go func() {
				defer close(edited)
				b.handleUpdate(context.Background(), nil, editUpdate(ownerChat, 57, "what is at 0:03 of v1?"))
			}()
		})
		<-ctx.Done()
		return ctx.Err()
	})

	b.handleUpdate(context.Background(), nil, directText(57, owner, "what is in v1?"))
	await(t, edited, "the edit")
	waitAllIdle(t, b)

	require.Len(t, stub.requestBetas(), 4, "the turn's two, its rerun's two")
	_, text := stub.lastMessage(t, 2)
	assert.Equal(t, "what is at 0:03 of v1?", text, "the rerun reads the edit")
	rows := replyRowsOf(t, b, k)
	require.Len(t, rows, 1, "the restarted turn filed nothing")
	assert.Equal(t, "At 0:03 a cat.", rows[0].Text)
	assert.Equal(t, recordOf("v1 0:03.0 (1 frame)"), rows[0].LookupNote, "the rerun's lookup alone")
}

// R1, Step 0 (a redo): a turn whose error reply a clear of the whole
// conversation catches before it goes out writes its reply again, with a
// call of its own; the reply carries that call's record alone: none when
// that call looked at nothing, its own when it looked again.
func TestLookupRecord_ARedoRecordsItsOwnCallsLookupsAlone(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for name, c := range map[string]struct {
		second []string
		want   string
	}{
		"the second call looks at nothing": {answer("Tomorrow is fine."), ""},
		"the second call looks again":      {callsOf("c", viewFramesToolName, frameAt("v1", 2, 2, 1)), recordOf("v1 0:02.0 (1 frame)")},
	} {
		t.Run(name, func(t *testing.T) {
			k := chatKey(customer.ID)
			streams := [][]string{callsOf("a", viewFramesToolName, frameAt("v1", 1, 1, 1)), evStream(evMessageEnd("end_turn")), c.second, answer("Tomorrow is fine.")}
			stub := newAnthropicStub(t, streams...)
			b := lookupBot(t, stub)
			b.config.MessagePerHour, b.config.MessagePerDay = 100, 100
			_ = captureErrors(t)
			standInLookupTools(t)
			sends := installSends(b.tgBot.(*MockTelegramClient), nil)
			askedAndAnswered(t, b, customer)
			standInVideo(t, b, k, 11) // sent after the clear (10): it stays
			q := joinedQuestion(t, b, k, customer, 12, "Q12: what is in v1?")
			req := turnRequest{ctx: context.Background(), chatID: customer.ID, userID: customer.ID, username: customer.Username}
			turn, turnCtx, ok := b.beginTextTurn(req, q.Seq)
			require.True(t, ok)
			clearOnFirstClaim(b, func() {})

			b.runTextTurn(turn, turnCtx, req)
			waitAllIdle(t, b)

			_, sent := sends.snapshot()
			assert.Equal(t, []string{"Your chat history has been cleared.", "Tomorrow is fine."}, sent, "the error reply was written again")
			replies := liveReplies(t, b, k)
			require.Len(t, replies, 1, "the answer before the clear went with it")
			assert.Equal(t, "Tomorrow is fine.", replies[0].Text)
			assert.Equal(t, c.want, replies[0].LookupNote, "the second call's record alone")
			assert.Equal(t, []string{"Q12: what is in v1?", "Tomorrow is fine."}, nonEmpty(memoryIn(b, k)))
		})
	}
}

// nonEmpty is texts without the empty ones (a stand-in video's row).
func nonEmpty(texts []string) []string {
	var out []string
	for _, s := range texts {
		if s != "" {
			out = append(out, s)
		}
	}
	return out
}

// Step 0, the sticker and voice turns: their replies carry their call's
// record too.
func TestLookupRecord_StickerAndVoiceRepliesCarryIt(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	t.Run("a sticker's reply", func(t *testing.T) {
		b, stub, _, files := stickerBot(t)
		standInLookupTools(t)
		standInVideo(t, b, shopChat, 9)
		stub.streams = [][]string{callsOf("a", viewFramesToolName, frameAt("v1", 1, 1, 1)), answer("🙂")}
		files.put("s58", standInClip)

		b.handleUpdate(context.Background(), nil, stickerUpdate(58, len(standInClip)))
		waitAllIdle(t, b)

		require.Len(t, stub.requestBetas(), 2)
		replies := liveReplies(t, b, shopChat)
		require.Len(t, replies, 1)
		assert.Equal(t, "🙂", replies[0].Text)
		assert.Equal(t, recordOf("v1 0:01.0 (1 frame)"), replies[0].LookupNote)
	})
	t.Run("a voice note's reply", func(t *testing.T) {
		k := chatKey(ownerChat)
		b, stub, _ := recordBot(t, k, callsOf("a", viewFramesToolName, frameAt("v1", 1, 1, 1)), answer("A cat."))
		_ = captureErrors(t)
		tg := b.tgBot.(*MockTelegramClient)
		sent := recordSends(tg)
		(&voiceStubs{text: "what is in v1?"}).install(t, b, tg)
		voice := voiceMessage(ownerChat, 906)
		userMsg, err := b.screenIncomingMessage(voice, targetFor(voice, voice.BusinessConnectionID))
		require.NoError(t, err)

		b.handleVoiceMessage(context.Background(), voice, userMsg, replyTarget{chatID: ownerChat}, 123, "owner", "", "", false, "en", 0)

		require.Len(t, stub.requestBetas(), 2)
		require.Len(t, sent(), 1, "the answer, in text, as speech is off")
		assert.Equal(t, "A cat.", sent()[0].Text)
		replies := liveReplies(t, b, k)
		require.Len(t, replies, 1)
		assert.Equal(t, recordOf("v1 0:01.0 (1 frame)"), replies[0].LookupNote)
	})
}

// R5: no user is ever shown the record: not in a message, a draft, a
// progress note or its status message, through a private chat with drafts
// and a Business chat's segments, with progress notes on; nor in a log
// line. The model is: the next request carries it.
func TestLookupRecord_NoUserIsEverShownIt(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for name, c := range map[string]struct {
		k      convKey
		drafts bool
		ask    func(id int, text string) *models.Update
	}{
		"a private chat with drafts": {chatKey(ownerChat), true, func(id int, text string) *models.Update { return directText(id, owner, text) }},
		"a Business chat's segments": {shopChat, false, func(id int, text string) *models.Update { return businessText("bc1", id, customer, text) }},
	} {
		t.Run(name, func(t *testing.T) {
			b, stub, _ := recordBot(t, c.k,
				evStream(evThinkingBlock(0, "Zooming in on 0:01."), evTextBlock(1, "Looking."),
					evToolUseBlock(2, "toolu_a1", viewFramesToolName, frameAt("v1", 1, 1, 1)), evMessageEnd("tool_use")),
				answer("A cat."),
				answer("Bye."))
			b.config.Thinking, b.config.ThinkingDisplay = ThinkingModeAdaptive, ThinkingDisplayUpdates
			b.config.StreamDrafts = c.drafts
			b.config.DebugScreening = true
			var logged lockedBuffer
			prevInfo, prevErr := InfoLogger, ErrorLogger
			InfoLogger, ErrorLogger = log.New(&logged, "", 0), log.New(&logged, "", 0)
			t.Cleanup(func() { InfoLogger, ErrorLogger = prevInfo, prevErr })
			tg := b.tgBot.(*MockTelegramClient)
			var mu sync.Mutex
			var shown []string
			show := func(kind, text string) {
				mu.Lock()
				defer mu.Unlock()
				shown = append(shown, kind+": "+text)
			}
			var next atomic.Int32
			next.Store(3000)
			tg.SendMessageFunc = func(_ context.Context, p *bot.SendMessageParams) (*models.Message, error) {
				show("message", p.Text)
				return &models.Message{ID: int(next.Add(1))}, nil
			}
			tg.SendMessageDraftFunc = func(_ context.Context, p *bot.SendMessageDraftParams) (bool, error) {
				show("draft", p.Text)
				return true, nil
			}
			tg.EditMessageTextFunc = func(_ context.Context, p *bot.EditMessageTextParams) (*models.Message, error) {
				show("edit", p.Text)
				return &models.Message{}, nil
			}

			b.handleUpdate(context.Background(), nil, c.ask(57, "what is in v1?"))
			waitAllIdle(t, b)
			b.handleUpdate(context.Background(), nil, c.ask(58, "bye"))
			waitAllIdle(t, b)

			want := recordOf("v1 0:01.0 (1 frame)")
			replies := liveReplies(t, b, c.k)
			require.Len(t, replies, 2)
			require.Equal(t, want, replies[0].LookupNote, "the reply has its record")
			require.Len(t, stub.requestBetas(), 3)
			assert.Contains(t, string(stub.body(t, 2)), jsonString(want)[1:len(jsonString(want))-1], "the model is shown it")
			mu.Lock()
			defer mu.Unlock()
			require.NotEmpty(t, shown)
			assert.Contains(t, strings.Join(shown, "\n"), "A cat.", "the reply went out")
			for _, s := range shown {
				assert.NotContains(t, s, "frames you looked at", "no user is shown it")
				assert.NotContains(t, s, "not kept")
				assert.NotContains(t, s, "(1 frame)")
			}
			assert.Contains(t, logged.String(), "A cat.", "the debug log prints texts")
			assert.NotContains(t, logged.String(), "frames you looked at", "and never the record")
		})
	}
}

// R3: a /clear and a deletion take the record with its row, as they take
// the row: the clear's rows soft-deleted (a /clear_hard's gone for good),
// the deleted reply gone for good, its copy in memory gone either way; the
// next request shows neither the reply nor its record.
func TestLookupRecord_GoesWithItsRow(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, c := range []struct {
		name   string
		k      convKey
		ask    func(id int, text string) *models.Update
		remove func(b *Bot, reply Message) *models.Update
		hard   bool
	}{
		{"a /clear", chatKey(ownerChat), func(id int, text string) *models.Update { return directText(id, owner, text) },
			func(*Bot, Message) *models.Update { return privateCommand(owner, 60, "/clear") }, false},
		{"a /clear_hard", chatKey(ownerChat), func(id int, text string) *models.Update { return directText(id, owner, text) },
			func(*Bot, Message) *models.Update { return privateCommand(owner, 60, "/clear_hard") }, true},
		{"a deletion of the reply's message", shopChat, func(id int, text string) *models.Update { return businessText("bc1", id, customer, text) },
			func(_ *Bot, reply Message) *models.Update {
				return deletion("bc1", customer.ID, reply.TelegramMessageID)
			}, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			b, stub, _ := recordBot(t, c.k, callsOf("a", viewFramesToolName, frameAt("v1", 1, 1, 1)), answer("A cat."), answer("Hello again."))
			_ = captureInfo(t)
			numberSends(b.tgBot.(*MockTelegramClient))
			b.handleUpdate(context.Background(), nil, c.ask(57, "what is in v1?"))
			waitAllIdle(t, b)
			rows := replyRowsOf(t, b, c.k)
			require.Len(t, rows, 1)
			reply := rows[0]
			require.Equal(t, recordOf("v1 0:01.0 (1 frame)"), reply.LookupNote)
			require.NotZero(t, reply.TelegramMessageID)

			b.handleUpdate(context.Background(), nil, c.remove(b, reply))
			waitAllIdle(t, b)

			var left []Message
			require.NoError(t, b.db.Unscoped().Where("id = ?", reply.ID).Find(&left).Error)
			if c.hard {
				assert.Empty(t, left, "the row is gone for good, its record with it")
			} else {
				require.Len(t, left, 1)
				assert.True(t, left[0].DeletedAt.Valid, "the row is deleted, as every row the clear reaches")
			}
			assert.Empty(t, memoryReplies(b, c.k), "nor is it in memory")
			b.handleUpdate(context.Background(), nil, c.ask(61, "hello?"))
			waitAllIdle(t, b)
			require.Len(t, stub.requestBetas(), 3)
			body := string(stub.body(t, 2))
			assert.NotContains(t, body, "A cat.")
			assert.NotContains(t, body, "frames you looked at")
		})
	}
}

// R3: a database stored before the record was has no lookup_note column;
// the migration adds it, nullable: an old reply reads with none and shows
// what it showed before; a new one stores and reloads its record.
func TestLookupRecord_TheMigrationAddsItsColumn(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	k := chatKey(ownerChat)
	require.NoError(t, b.db.Exec("ALTER TABLE messages DROP COLUMN lookup_note").Error)
	require.False(t, hasColumn(t, b, "messages", "lookup_note"), "a database from before")
	question := b.createMessage(k, owner.ID, "owner", "user", "old question", true)
	question.BotID = b.botID
	require.NoError(t, b.db.Omit("LookupNote").Create(&question).Error)
	old := b.createMessage(k, 0, "", "assistant", "old answer", false)
	old.BotID, old.Timestamp = b.botID, question.Timestamp.Add(time.Second)
	require.NoError(t, b.db.Omit("LookupNote").Create(&old).Error)

	require.NoError(t, b.db.AutoMigrate(schemaModels()...)) // this build's migration, at its start

	require.True(t, hasColumn(t, b, "messages", "lookup_note"), "the column is added")
	var raw []map[string]any
	require.NoError(t, b.db.Raw("SELECT lookup_note FROM messages WHERE id = ?", old.ID).Scan(&raw).Error)
	require.Len(t, raw, 1)
	assert.Nil(t, raw[0]["lookup_note"], "NULL on the old row")
	history := b.loadChatHistory(k)
	require.Len(t, history, 2)
	assert.Empty(t, history[1].LookupNote)
	assert.Equal(t, []string{textBlock("old answer")}, func() []string {
		var out []string
		for _, block := range contentBlocksForMessage(history[1]) {
			raw, err := json.Marshal(block)
			require.NoError(t, err)
			out = append(out, string(raw))
		}
		return out
	}(), "it shows what it showed before")

	note := recordOf("v1 0:01.0 (1 frame)")
	fresh := b.createMessage(k, 0, "", "assistant", "new answer", false)
	fresh.LookupNote = note
	fresh.Timestamp = old.Timestamp.Add(time.Second)
	require.NoError(t, b.storeMessage(&fresh))
	history = b.loadChatHistory(k)
	require.Len(t, history, 3)
	assert.Equal(t, note, history[2].LookupNote, "a new reply keeps its record through a reload")
	params := b.buildContextMessages(history)
	raw2, err := json.Marshal(params[2])
	require.NoError(t, err)
	assert.JSONEq(t, `{"content":[{"text":"new answer","type":"text"},{"text":`+jsonString(note)+`,"type":"text"}],"role":"assistant"}`,
		stripCache(t, raw2))
}

// hasColumn reports whether table has column, by SQLite's own record.
func hasColumn(t *testing.T, b *Bot, table, column string) bool {
	t.Helper()
	var columns []string
	require.NoError(t, b.db.Raw("SELECT name FROM pragma_table_info(?)", table).Scan(&columns).Error)
	for _, c := range columns {
		if c == column {
			return true
		}
	}
	return false
}

// stripCache is a message's JSON without its cache breakpoints.
func stripCache(t *testing.T, raw []byte) string {
	t.Helper()
	var doc map[string]any
	require.NoError(t, json.Unmarshal(raw, &doc))
	if content, ok := doc["content"].([]any); ok {
		for _, block := range content {
			if bm, ok := block.(map[string]any); ok {
				delete(bm, "cache_control")
			}
		}
	}
	out, err := json.Marshal(doc)
	require.NoError(t, err)
	return string(out)
}
