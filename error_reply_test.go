package main

// HC2-3: no message content in the normal logs (the [note], [thinking],
// [mcp] and [web] lines print a size, and their text only with
// debug_screening), and the raw error of a failed model call only for an
// elevated sender in a private chat with the bot; anyone else gets the
// plain apology with a reference that the error's log line carries too.

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"testing"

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
// one whose id is the admin's.
func TestErrorReply_AnyoneElseGetsAReference(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := setupBotForTest(t, 123)
	admin := withAdmin(t, b)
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
	} {
		reply := b.anthropicErrorReplyIn(c.to, boom, c.userID)
		assert.Equal(t, []string{genericReply(b)}, refless(reply), name)
	}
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
