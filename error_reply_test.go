package main

// HC2-3: no message content in the normal logs (the [note], [thinking],
// [mcp] and [web] lines print a size, and their text only with
// debug_screening), and the raw error of a failed model call only for an
// elevated sender in a private chat with the bot; anyone else gets the
// plain apology with a reference that the error's log line carries too.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// errorRefIn matches the reference an error reply ends with
// (anthropicErrorReplyIn).
var errorRefIn = regexp.MustCompile(` \(ref ([0-9a-f]{8})\)$`)

// refless is texts with each error reply's reference, random, put as
// " (ref)", for tests that compare replies.
func refless(texts ...string) []string {
	out := make([]string, len(texts))
	for i, s := range texts {
		out[i] = errorRefIn.ReplaceAllString(s, " (ref)")
	}
	return out
}

// genericReply is the reply to a failed model call a sender who sees no raw
// error gets, as refless shows it.
func genericReply(b *Bot) string { return b.anthropicErrorReply(nil, false) + " (ref)" }

// sentErrorReply is the one generic error reply among sent, its reference
// and all, as the bot sent and filed it.
func sentErrorReply(t *testing.T, b *Bot, sent []string) string {
	t.Helper()
	var found []string
	for _, s := range sent {
		if strings.HasPrefix(s, b.anthropicErrorReply(nil, false)) {
			found = append(found, s)
		}
	}
	require.Len(t, found, 1, "one error reply among %q", sent)
	require.Regexp(t, errorRefIn, found[0], "with its reference")
	return found[0]
}

// withAdmin gives b a user 456 with the admin role.
func withAdmin(t *testing.T, b *Bot) int64 {
	t.Helper()
	role, err := b.getRoleByName("admin")
	require.NoError(t, err)
	require.NoError(t, b.db.Create(&User{BotID: b.botID, TelegramID: 456, Username: "admin", RoleID: role.ID, Role: role}).Error)
	return 456
}

// An admin, and the owner, in a group get the plain apology and a
// reference, never the raw error; the error's log line holds the same
// reference and the error. Each reply's reference is its own.
func TestErrorReply_AnElevatedSenderInAGroupGetsAReference(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := setupBotForTest(t, 123)
	admin := withAdmin(t, b)
	boom := errors.New("upstream said RAW-ERROR-MARKER")
	group := replyTarget{chatID: -100500, shared: true}
	for _, userID := range []int64{admin, 123} {
		errs := captureErrors(t)
		reply := b.anthropicErrorReplyIn(group, boom, userID)
		m := errorRefIn.FindStringSubmatch(reply)
		require.NotNil(t, m, "a reference: %q", reply)
		assert.Equal(t, "I'm sorry, I'm having trouble processing your request right now. (ref "+m[1]+")", reply)
		assert.NotContains(t, reply, "RAW-ERROR-MARKER")
		assert.Equal(t, fmt.Sprintf("[%s] model call failed in chat -100500 (ref %s): upstream said RAW-ERROR-MARKER\n", b.config.ID, m[1]), errs.String(),
			"the log line holds the reference and the error")
	}
	first := errorRefIn.FindStringSubmatch(b.anthropicErrorReplyIn(group, boom, admin))
	second := errorRefIn.FindStringSubmatch(b.anthropicErrorReplyIn(group, boom, admin))
	assert.NotEqual(t, first[1], second[1], "each reply has its own reference")
}

// An admin in a private chat with the bot gets the raw error, as before,
// with no reference; the log line says the sender was shown it.
func TestErrorReply_AnElevatedSenderInAPrivateChatGetsTheRawError(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := setupBotForTest(t, 123)
	admin := withAdmin(t, b)
	errs := captureErrors(t)
	reply := b.anthropicErrorReplyIn(replyTarget{chatID: admin}, errors.New("upstream said RAW-ERROR-MARKER"), admin)
	assert.Equal(t, "⚠️ Anthropic call failed: upstream said RAW-ERROR-MARKER", reply)
	assert.Equal(t, fmt.Sprintf("[%s] model call failed in chat 456, the error shown to its sender: upstream said RAW-ERROR-MARKER\n", b.config.ID), errs.String())
}

// Anyone else gets the reference wherever they are: a regular user in a
// private chat, the owner in a Business chat (shared, where no sender may
// change the model), an admin in a topic, a group's or one of their own
// private chat with the bot, and an admin in a chat the bot never sees but
// the check does not take on trust: another's private chat, or a shared
// one whose id is the admin's. Nor does the gate take shared on trust
// (round 2): a group's own id holding the admin role, its chat not marked
// shared, and a Business chat not marked shared, get the reference too.
func TestErrorReply_AnyoneElseGetsAReference(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := setupBotForTest(t, 123)
	admin := withAdmin(t, b)
	createUserWithRole(t, b, groupChatID, "thegroup", "admin")
	createUserWithRole(t, b, 777, "customer", "admin")
	_ = captureErrors(t)
	boom := errors.New("upstream said RAW-ERROR-MARKER")
	for name, c := range map[string]struct {
		to     replyTarget
		userID int64
	}{
		"a regular user, privately":     {replyTarget{chatID: 789}, 789},
		"the owner, in a Business chat": {replyTarget{chatID: 777, businessConnectionID: "bc1", shared: true}, 123},
		"an admin, in another's chat":   {replyTarget{chatID: 999}, admin},
		"an admin, in a group's topic":  {replyTarget{chatID: -100500, threadID: 7, shared: true, forum: true, forumChat: true}, admin},
		"an admin, in a private topic":  {replyTarget{chatID: admin, threadID: 7, forum: true}, admin},
		"an admin, in a shared chat":    {replyTarget{chatID: admin, shared: true}, admin},
		"a group's own id, unmarked":    {replyTarget{chatID: groupChatID}, groupChatID},
		"a Business chat, unmarked":     {replyTarget{chatID: 777, businessConnectionID: "bc1"}, 777},
	} {
		reply := b.anthropicErrorReplyIn(c.to, boom, c.userID)
		assert.Equal(t, []string{genericReply(b)}, refless(reply), name)
	}
}

// The gate's private chat with the bot is one in its own right (round 2,
// R2-1): not shared, a positive chat id, no Business connection, no
// direct-messages topic and no topic, each term on its own, whatever the
// target's shared says. Today hasScopeIn refuses an elevated scope in any
// Business chat, and a direct-messages chat's id is a channel's, below 0,
// so through the turn path those two terms change nothing; this pins them
// for a target that comes some other way.
func TestErrorReply_APrivateChatWithTheBotInItsOwnRight(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	cases := map[string]struct {
		to   replyTarget
		want bool
	}{
		"a private chat":                   {replyTarget{chatID: ownerChat}, true},
		"shared":                           {replyTarget{chatID: ownerChat, shared: true}, false},
		"a group's id":                     {replyTarget{chatID: groupChatID}, false},
		"a Business chat":                  {replyTarget{chatID: ownerChat, businessConnectionID: "bc1"}, false},
		"a direct-messages topic":          {replyTarget{chatID: ownerChat, threadID: 7, directTopic: true}, false},
		"a direct-messages chat, no topic": {replyTarget{chatID: ownerChat, directTopic: true}, false},
		"a topic":                          {replyTarget{chatID: ownerChat, threadID: 7}, false},
	}
	for name, tc := range cases {
		assert.Equal(t, tc.want, privateWithBot(tc.to), name)
	}
}

// A turn's request keeps its chat's shared (round 2): every target built
// from a request, whatever the kind of turn, is as shared as the one it
// was made for, so the error reply's gate sees a group as a group.
func TestErrorReply_ATurnsTargetKeepsShared(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for name, to := range map[string]replyTarget{
		"a private chat":                    {chatID: 456},
		"a group":                           {chatID: groupChatID, shared: true},
		"a group topic":                     {chatID: groupChatID, threadID: 7, forum: true, shared: true},
		"a Business chat":                   {chatID: 777, businessConnectionID: "bc1", shared: true},
		"a channel's direct-messages topic": {chatID: -100700, threadID: 9, directTopic: true, shared: true},
	} {
		assert.Equal(t, to, turnRequest{}.to(to).target(), name)
	}
}

// The gate, through the turn path (round 2: turnRequest.target carried no
// shared, so a group whose own id held the admin role got the raw error).
// One failed model call each: an anonymous admin of a group whose id holds
// the admin role, and a named admin in that group, get the reference; that
// admin in their private chat gets the raw error; in a Business chat the
// owner and an admin, writing as customers, get the reference.
func TestErrorReply_TheGateThroughTheTurnPath(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, `{"type":"error","error":{"type":"invalid_request_error","message":"ELEVATED-DETAIL"}}`, http.StatusBadRequest)
	}))
	t.Cleanup(srv.Close)
	b, tg := historyTestBot(t, nil)
	useAnthropicStub(b, &anthropicStub{url: srv.URL})
	b.config.MessagePerHour, b.config.MessagePerDay = 100, 100
	createUserWithRole(t, b, groupChatID, "thegroup", "admin") // the group's own sender identity, elevated
	named := createUserWithRole(t, b, 7777, "admin7777", "admin")
	errs := captureErrorsLocked(t)

	for i, c := range []struct {
		name   string
		update *models.Update
		raw    bool
	}{
		{"an anonymous admin, the group's id elevated", asAnonymousAdmin(textUpdate(groupChatID, 9010, anonymousAdmin, "ANON: hi")), false},
		{"a named admin in the group", textUpdate(groupChatID, 9011, named, "NAMED: hi"), false},
		{"that admin in their private chat", directText(9012, named, "PRIVATE: hi"), true},
		{"the owner in a Business chat", businessText("bc1", 9013, botOwner, "OWNER AS A CUSTOMER: hi"), false},
		{"an admin in a Business chat", businessText("bc1", 9014, named, "ADMIN AS A CUSTOMER: hi"), false},
	} {
		b.handleUpdate(context.Background(), nil, c.update)
		waitAllIdle(t, b)
		sent := sentTexts(tg.sent)
		require.Len(t, sent, i+1, c.name)
		if c.raw {
			assert.Contains(t, sent[i], "ELEVATED-DETAIL", c.name)
			assert.NotRegexp(t, errorRefIn, sent[i], c.name)
			continue
		}
		assert.Equal(t, []string{genericReply(b)}, refless(sent[i]), c.name)
		assert.NotContains(t, sent[i], "ELEVATED-DETAIL", c.name)
		ref := errorRefIn.FindStringSubmatch(sent[i])[1]
		assert.Contains(t, errs.String(), "(ref "+ref+"): ", "%s: the log line holds the reference", c.name)
	}
	assert.Contains(t, errs.String(), fmt.Sprintf("model call failed in chat %d (ref ", groupChatID))
	assert.Equal(t, 1, strings.Count(errs.String(), "the error shown to its sender"), "the private chat's alone")
}

// contentStream is a stream holding each kind of content the logs could
// print: a progress note (a thinking block, notes on), an MCP call and its
// result (one the connector could not serialize, for the error line), a
// web search and its result, then the answer. Each carries a marker.
func contentStream() []string {
	return evStream(
		evThinkingBlock(0, "NOTE-MARKER checking the docs"),
		[]string{
			evBlockStart(1, `{"type":"mcp_tool_use","id":"mcptoolu_1","name":"list_documents","server_name":"docs","input":{}}`),
			evDelta(1, "input_json_delta", "partial_json", `{"query":"MCP-INPUT-MARKER"}`),
			evBlockStop(1),
			evBlockStart(2, `{"type":"mcp_tool_result","tool_use_id":"mcptoolu_1","is_error":false,"content":[{"type":"text","text":"MCP-RESULT-MARKER `+mcpUnsupportedSentinel+`"}]}`),
			evBlockStop(2),
			evBlockStart(3, `{"type":"server_tool_use","id":"srvtoolu_1","name":"web_search","input":{}}`),
			evDelta(3, "input_json_delta", "partial_json", `{"query":"WEB-INPUT-MARKER"}`),
			evBlockStop(3),
			evBlockStart(4, `{"type":"web_search_tool_result","tool_use_id":"srvtoolu_1","content":[{"type":"web_search_result","url":"https://example.com/WEB-RESULT-MARKER","title":"WEB-RESULT-MARKER","encrypted_content":"e30="}]}`),
			evBlockStop(4),
		},
		evTextBlock(5, "Open the Farm tab."),
		evMessageEnd("end_turn"),
	)
}

// With debug_screening off, every content line is logged with a size and
// none of the content; on, with the content. The note reaches its sink
// either way.
func TestLogs_ContentOnlyWithDebugScreening(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	markers := []string{"NOTE-MARKER", "MCP-INPUT-MARKER", "MCP-RESULT-MARKER", "WEB-INPUT-MARKER", "WEB-RESULT-MARKER"}
	lines := []string{"[note] ", "[thinking] block complete: ", "[mcp] tool_use server=", "[mcp] tool_result tool_use_id=",
		"[mcp][unsupported] connector", "[web] web_search id=", "[web] web_search_tool_result content="}
	for _, debug := range []bool{false, true} {
		t.Run(fmt.Sprintf("debug_screening=%v", debug), func(t *testing.T) {
			infos := captureInfoLocked(t)
			errs := captureErrorsLocked(t)
			stub := newAnthropicStub(t, contentStream())
			b := streamTestBot(t, stub, true)
			b.config.DebugScreening = debug
			rec := &sinkRecorder{}
			reply, err := askStubbedModel(t, b, rec.sinks(true))
			require.NoError(t, err)
			assert.Equal(t, "Open the Farm tab.", reply)
			assert.Equal(t, []string{"NOTE-MARKER checking the docs"}, rec.notes)

			logs := infos.String() + errs.String()
			for _, line := range lines {
				assert.Contains(t, logs, line)
			}
			for _, m := range markers {
				if debug {
					assert.Contains(t, logs, m)
				} else {
					assert.NotContains(t, logs, m)
				}
			}
			if debug {
				assert.NotContains(t, logs, "shown with debug_screening")
			} else {
				assert.Contains(t, logs, "[note] (29 bytes, shown with debug_screening)")
				assert.Contains(t, logs, `input=(28 bytes, shown with debug_screening)`)
			}
		})
	}
}

// /stats user with an argument that is no user ID logs the argument's
// length alone, never the argument, which is the sender's text (HC2-3
// round 2), and answers with its usage.
func TestLogs_AStatsArgumentIsLoggedByItsLengthAlone(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	infos := captureInfoLocked(t)
	errs := captureErrorsLocked(t)
	b, tg := setupBotForTest(t, ownerChat)
	var sent []string
	tg.SendMessageFunc = func(_ context.Context, params *bot.SendMessageParams) (*models.Message, error) {
		sent = append(sent, params.Text)
		return &models.Message{ID: 900 + len(sent)}, nil
	}
	b.handleUpdate(context.Background(), nil, &models.Update{Message: &models.Message{
		ID: 41, Chat: models.Chat{ID: ownerChat, Type: models.ChatTypePrivate}, From: &models.User{ID: ownerChat, Username: "owner"},
		Text: "/stats user NOT-AN-ID-MARKER", Entities: []models.MessageEntity{{Type: "bot_command", Offset: 0, Length: 6}},
	}})

	assert.Equal(t, []string{"Invalid user ID format. Usage: /stats user [user_id]"}, sent)
	assert.Contains(t, infos.String(), fmt.Sprintf("User %d provided invalid user ID format (16 bytes)", ownerChat))
	assert.NotContains(t, infos.String()+errs.String(), "MARKER")
}
