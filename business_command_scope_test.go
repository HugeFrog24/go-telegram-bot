package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// T8 (blind r3 F6, scoped r3 F8, controller ruling): in a Business chat
// every sender has an ordinary user's scope, whatever their role. A command
// form only an admin or the owner may use (another user's statistics or
// history, the model) is stored nowhere (scoped H-B1 M5), never run, and
// gets no reply; a
// public form runs as an ordinary user's (no bot-wide top users, a bare
// /clear clears the sender's own messages); a failed model call shows no
// raw API error.

// botOwner is the bot's owner (setupBotForTest's), writing as a customer to
// the shop's Business chat: their own business is not connected (D6).
var botOwner = &models.User{ID: 123, Username: "botowner"}

// grantUserScope gives the ordinary user's role scope, in the test's
// database only: the defaults are written again at every start.
func grantUserScope(t *testing.T, b *Bot, scope string) {
	t.Helper()
	var role Role
	require.NoError(t, b.db.Where("name = ?", "user").First(&role).Error)
	var granted Scope
	require.NoError(t, b.db.Where("name = ?", scope).First(&granted).Error)
	require.NoError(t, b.db.Model(&role).Association("Scopes").Append(&granted))
}

// businessCommandFrom is a command from in the shop's Business chat with
// them as the customer.
func businessCommandFrom(from *models.User, msgID int, text string) *models.Update {
	u := businessCommand(from.ID, msgID, from, text)
	return u
}

// Blind r3 F6 inverted (TestProbeB3_OwnerCommandRunsInAnotherBusinessesChat):
// the bot's owner, a customer of a business the bot serves, gets an ordinary
// user's /stats there, and none of the elevated forms run or answer.
func TestBusiness_TheOwnerAsACustomerHasAnOrdinaryUsersScope(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, tg := historyTestBot(t, stub)
	b.config.MessagePerHour, b.config.MessagePerDay = 100, 100
	b.handleUpdate(context.Background(), nil, businessText("bc1", 1, customer, "CUSTOMER: hello"))
	waitAllIdle(t, b)
	ownerChat := convKey{businessConnectionID: "bc1", chatID: botOwner.ID}
	b.handleUpdate(context.Background(), nil, businessText("bc1", 50, botOwner, "OWNER AS A CUSTOMER: hi"))
	waitAllIdle(t, b)
	before := len(tg.sent())

	b.handleUpdate(context.Background(), nil, businessCommandFrom(botOwner, 60, "/stats"))
	waitAllIdle(t, b)
	require.Len(t, tg.sent(), before+1, "the public /stats answers")
	stats := tg.sent()[before].Text
	assert.Contains(t, stats, "Bot Statistics")
	assert.NotContains(t, stats, "Most Active Users", "as an ordinary user's: no one else's names")
	assert.NotContains(t, stats, "customer")

	for i, form := range []string{"/stats user 8001", "/set_model claude-x", "/clear 8001", "/clear_hard 8001 8001"} {
		b.handleUpdate(context.Background(), nil, businessCommandFrom(botOwner, 61+i, form))
	}
	waitAllIdle(t, b)
	assert.Len(t, tg.sent(), before+1, "the elevated forms get no reply")
	assert.Equal(t, "claude-haiku-4-5", b.config.Model, "the model stays")
	assert.Equal(t, []string{"CUSTOMER: hello", "Open the Farm tab."}, memoryIn(b, shopChat), "the customer's history stays")
	assert.Contains(t, liveIn(t, b, shopChat), "CUSTOMER: hello")
	for _, form := range []string{"/stats user 8001", "/set_model claude-x", "/clear 8001", "/clear_hard 8001 8001"} {
		assert.False(t, storedAnywhere(t, b, form), "%s is stored nowhere", form)
	}

	// A bare /clear clears the owner's own messages in that chat, as anyone's.
	b.handleUpdate(context.Background(), nil, businessCommandFrom(botOwner, 70, "/clear"))
	waitAllIdle(t, b)
	assert.Equal(t, ownClearedNotice, tg.sent()[len(tg.sent())-1].Text, "their own messages, not the whole chat")
	assert.NotContains(t, liveIn(t, b, ownerChat), "OWNER AS A CUSTOMER: hi")
	assert.Contains(t, liveIn(t, b, ownerChat), "Open the Farm tab.", "the business's side stays")
}

// T8: an admin's /clear <user_id> sent in a Business chat, where they are a
// customer, clears nothing and gets no reply.
func TestBusiness_AnAdminsClearOfAUserInABusinessChatDoesNotRun(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, tg := historyTestBot(t, stub)
	b.config.MessagePerHour, b.config.MessagePerDay = 100, 100
	admin := createUserWithRole(t, b, 7777, "admin7777", "admin")
	b.handleUpdate(context.Background(), nil, businessText("bc1", 1, customer, "CUSTOMER: my address is X"))
	waitAllIdle(t, b)
	before := len(tg.sent())

	b.handleUpdate(context.Background(), nil, businessCommandFrom(admin, 5, "/clear_hard 8001"))
	waitAllIdle(t, b)

	assert.Len(t, tg.sent(), before, "no reply")
	assert.Contains(t, liveIn(t, b, shopChat), "CUSTOMER: my address is X", "nothing is cleared")
	assert.False(t, storedAnywhere(t, b, "/clear_hard 8001"), "and is stored nowhere")
}

// T8: a model call that fails for the owner, writing as a customer in a
// Business chat, answers with the error every customer gets, not the raw
// API error an elevated user sees elsewhere.
func TestBusiness_NoRawAPIErrorInABusinessChat(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, `{"type":"error","error":{"type":"invalid_request_error","message":"ELEVATED-DETAIL"}}`, http.StatusBadRequest)
	}))
	t.Cleanup(srv.Close)
	b, tg := historyTestBot(t, nil)
	useAnthropicStub(b, &anthropicStub{url: srv.URL})

	b.handleUpdate(context.Background(), nil, businessText("bc1", 50, botOwner, "OWNER AS A CUSTOMER: hi"))
	waitAllIdle(t, b)
	require.Len(t, tg.sent(), 1)
	assert.Equal(t, []string{"I'm sorry, I'm having trouble processing your request right now. (ref)"}, refless(tg.sent()[0].Text))
	assert.False(t, strings.Contains(tg.sent()[0].Text, "ELEVATED-DETAIL"))

	b.handleUpdate(context.Background(), nil, directText(51, botOwner, "OWNER: hi in private"))
	waitAllIdle(t, b)
	require.Len(t, tg.sent(), 2)
	assert.Contains(t, tg.sent()[1].Text, "ELEVATED-DETAIL", "in their own chat the owner sees it")
}

// Scoped r4 N3 and blind r4 #3 inverted (TestProbeB4_OwnerVoiceInBusiness
// UsesElevatedTTSScope): voice notes need tts:use, which only admins and the
// owner have, but in a Business chat business.voice_notes alone decides
// (HC2-66), off here: the bot's owner, writing as a customer, is refused as
// any customer is, in a customer's words, and neither note is transcribed
// or answered.
func TestBusiness_AVoiceNoteIsCheckedWithTheOrdinaryUsersScope(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream(), candleFarmStream())
	b, tg := historyTestBot(t, stub)
	b.config.MessagePerHour, b.config.MessagePerDay = 100, 100
	(&voiceStubs{text: "VOICE-WORDS"}).install(t, b, b.tgBot.(*MockTelegramClient))
	note := func(from *models.User, id int) *models.Update {
		return &models.Update{BusinessMessage: &models.Message{
			ID: id, Chat: models.Chat{ID: from.ID, Type: models.ChatTypePrivate}, From: from,
			BusinessConnectionID: "bc1", Voice: &models.Voice{FileID: "voice-file"},
		}}
	}
	b.handleUpdate(context.Background(), nil, note(customer, 30))
	waitAllIdle(t, b)
	b.handleUpdate(context.Background(), nil, note(botOwner, 31))
	waitAllIdle(t, b)

	assert.Empty(t, stub.requestBetas(), "neither note is transcribed and answered")
	refused := "I can't listen to voice messages here. Please type your message."
	assert.Equal(t, []string{refused, refused}, sentTexts(tg.sent), "the owner is refused as a customer is")
}

// Scoped r4 N3: in a Business chat no sender's role exempts their commands
// from the command limit: an admin writing as a customer is limited as any
// customer is. In their own chat with the bot they stay exempt.
func TestBusiness_AnAdminsCommandsAreLimitedInABusinessChat(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, tg := historyTestBot(t, nil)
	admin := createUserWithRole(t, b, 7777, "admin7777", "admin")
	for i := range commandsPerMinute + 1 {
		b.handleUpdate(context.Background(), nil, businessCommandFrom(admin, 10+i, "/whoami"))
	}
	waitAllIdle(t, b)
	sent := sentTexts(tg.sent)
	require.Len(t, sent, commandsPerMinute+1)
	assert.Equal(t, commandsLimited, sent[commandsPerMinute], "the command over the limit is refused")

	before := len(tg.sent())
	for i := range commandsPerMinute + 1 {
		b.handleUpdate(context.Background(), nil, privateCommand(admin, 100+i, "/whoami"))
	}
	waitAllIdle(t, b)
	assert.NotContains(t, sentTexts(tg.sent)[before:], commandsLimited, "in their own chat an admin is exempt")
}

// Scoped H-B1 M5: a command a deletion took before it arrived is stored, to
// go as the deletion took it, and costs its sender nothing of their command
// limit, as before commands were refused unstored.
func TestBusiness_ACommandDeletedBeforeItArrivesCostsNothing(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, tg := historyTestBot(t, newAnthropicStub(t, candleFarmStream()))
	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 40))
	b.handleUpdate(context.Background(), nil, businessCommandFrom(customer, 40, "/whoami"))
	waitAllIdle(t, b)
	before := len(tg.sent())

	for i := range commandsPerMinute {
		b.handleUpdate(context.Background(), nil, businessCommandFrom(customer, 41+i, "/whoami"))
	}
	waitAllIdle(t, b)

	assert.NotContains(t, sentTexts(tg.sent)[before:], commandsLimited, "all five run")
	assert.Len(t, tg.sent(), before+commandsPerMinute)
}
