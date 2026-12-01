package main

import (
	"context"
	"testing"

	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
)

// ownerCommand is a command the shop's owner types into the customer's chat.
func ownerCommand(msgID int, text string, length int) *models.Update {
	u := ownerText(msgID, text)
	u.BusinessMessage.Entities = []models.MessageEntity{{Type: "bot_command", Offset: 0, Length: length}}
	return u
}

// R12 (scoped RV1-8 inverted, Concern 4): the business owner's bot-command
// text in a Business chat is meant for a bot, not the customer: it is stored
// aside, never context, and never run; the owner's commands stay refused.
func TestOwner_ACommandIsStoredAsideAndNotRun(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, tg := historyTestBot(t, stub)
	b.handleUpdate(context.Background(), nil, businessText("bc1", 59, customer, "CUSTOMER: hi"))
	waitAllIdle(t, b)

	b.handleUpdate(context.Background(), nil, ownerCommand(60, "/clear", len("/clear")))
	b.handleUpdate(context.Background(), nil, ownerCommand(61, "/stats@thisbot please", len("/stats@thisbot")))
	waitAllIdle(t, b)

	assert.Equal(t, []string{"CUSTOMER: hi", "Open the Farm tab."}, memoryIn(b, shopChat), "neither joins the conversation")
	assert.Contains(t, liveIn(t, b, shopChat), "CUSTOMER: hi", "the owner's /clear cleared nothing")
	row := storedRow(t, b, customer.ID, "/clear")
	assert.True(t, row.Aside, "stored aside")
	assert.False(t, row.IsUser)
	assert.Equal(t, shop.ID, row.UserID)
	assert.Len(t, stub.requestBetas(), 1, "no turn")
	assert.Len(t, tg.sent(), 1, "nothing sent for them")
}

// R12: a command the owner mentions inside a message to the customer is
// part of what they said: the message is context, as any other.
func TestOwner_ACommandInsideAMessageIsContext(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, _ := historyTestBot(t, stub)
	u := ownerText(62, "OWNER: send /start to our bot")
	u.BusinessMessage.Entities = []models.MessageEntity{{Type: "bot_command", Offset: 12, Length: len("/start")}}

	b.handleUpdate(context.Background(), nil, u)

	assert.Equal(t, []string{"OWNER: send /start to our bot"}, memoryIn(b, shopChat))
}
