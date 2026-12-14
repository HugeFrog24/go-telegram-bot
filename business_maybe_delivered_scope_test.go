package main

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The guards of ruling R-f (revised): what an unplaced deletion reaches, and
// which replies are marked possibly delivered (scoped H-A r3 F3: the
// reviewer's G1-G5, adapted to replies filed into the conversation), and
// the tombstones of a running turn on a connection the bot no longer knows
// (scoped r3 X6).

// maybeRow stores a possibly delivered Business reply in conversation k,
// answering message answers, and files it into memory, as fileReply does.
func maybeRow(t *testing.T, b *Bot, k convKey, text string, answers int, ids ...int) Message {
	t.Helper()
	m := b.createMessage(k, 0, "", "assistant", text, false)
	m.PossiblyDelivered, m.AnswersTelegramID = true, answers
	if len(ids) > 0 {
		m.TelegramMessageID, m.TelegramMessageIDs = ids[0], ids
	}
	return filedRow(t, b, k, m)
}

// filedRow stores m and files it at the end of conversation k's memory.
func filedRow(t *testing.T, b *Bot, k convKey, m Message) Message {
	t.Helper()
	require.NoError(t, b.storeMessage(&m))
	mem := b.getOrCreateChatMemory(k)
	b.chatMemoriesMu.Lock()
	defer b.chatMemoriesMu.Unlock()
	if !containsRow(mem.Messages, m.ID) {
		b.insertLocked(mem, m, len(mem.Messages))
	}
	return m
}

// containsRow reports whether messages hold the row with id.
func containsRow(messages []Message, id uint) bool {
	for _, m := range messages {
		if m.ID == id {
			return true
		}
	}
	return false
}

// G1 (X1): a deletion in one conversation of a message no row stands for
// takes that conversation's possibly delivered replies, never another's.
func TestBusiness_AnUnplacedDeletionReachesOnlyItsOwnConversation(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := setupBotForTest(t, 123)
	other := convKey{businessConnectionID: "bc1", chatID: 8002}
	maybeRow(t, b, other, "Another customer's uncertain reply.", 1)
	maybeRow(t, b, shopChat, "This customer's uncertain reply.", 1)

	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 500))

	assert.False(t, storedAnywhere(t, b, "This customer's uncertain reply."), "its own conversation's goes")
	assert.NotContains(t, memoryIn(b, shopChat), "This customer's uncertain reply.")
	assert.True(t, storedAnywhere(t, b, "Another customer's uncertain reply."), "another conversation's stays")
	assert.Contains(t, memoryIn(b, other), "Another customer's uncertain reply.")
}

// G2 (X2): a reply whose every message is known, filed while a deletion of a
// message no row stands for was handled, is not taken: the deletion cannot
// be of it.
func TestBusiness_AnUnplacedDeletionDuringATurnLeavesAKnownReply(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := setupBotForTest(t, 123)
	joinedQuestion(t, b, shopChat, customer, 1, "When does order 77 ship?")
	req := turnRequest{ctx: context.Background(), chatID: customer.ID, businessConnectionID: "bc1", userID: customer.ID}
	turn, _, ok := b.beginTextTurn(req, b.newestAnswerableSeqInChat(shopChat))
	require.True(t, ok)
	b.snapshotForTurn(turn, b.getOrCreateChatMemory(shopChat))
	require.NoError(t, b.claimReply(turn, replyPart))
	b.noteSent(turn, delivered{text: "REPLY: ships Monday", ids: []int{2001}})

	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 3000)) // a message the bot holds no row of
	b.recordDelivered(turn, shopChat)
	b.finishTurn(turn)

	assert.True(t, storedAnywhere(t, b, "REPLY: ships Monday"), "a reply with known ids is not the deleted message")
	assert.Contains(t, memoryIn(b, shopChat), "REPLY: ships Monday")
}

// G3 (X3): a deletion of a reply's second message, which its row holds only
// among TelegramMessageIDs, is placed: it takes that reply, not a possibly
// delivered one.
func TestBusiness_AMessageHeldAmongAReplysIDsIsPlaced(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := setupBotForTest(t, 123)
	known := b.createMessage(shopChat, 0, "", "assistant", "Known two-part reply.", false)
	known.TelegramMessageID, known.TelegramMessageIDs, known.AnswersTelegramID = 2001, []int{2001, 2002}, 1
	filedRow(t, b, shopChat, known)
	maybeRow(t, b, shopChat, "Uncertain reply.", 1)

	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 2002))

	assert.False(t, storedAnywhere(t, b, "Known two-part reply."), "the reply the message is of goes")
	assert.True(t, storedAnywhere(t, b, "Uncertain reply."), "the possibly delivered one stays")
	assert.Equal(t, []string{"Uncertain reply."}, memoryIn(b, shopChat))
}

// failingSend makes the shop's send number n time out once its request is
// out, the others going out as ordinary messages.
func failingSend(b *Bot, n int32) *atomic.Int32 {
	mock := b.tgBot.(*MockTelegramClient)
	installSends(mock, nil)
	inner := mock.SendMessageFunc
	var calls atomic.Int32
	mock.SendMessageFunc = func(ctx context.Context, p *bot.SendMessageParams) (*models.Message, error) {
		if calls.Add(1) == n {
			return nil, wroteThenFailed(ctx, context.DeadlineExceeded)
		}
		return inner(ctx, p)
	}
	return &calls
}

// replyRowOf is the one reply row of the customer's, soft-deleted or not.
func replyRowOf(t *testing.T, b *Bot) Message {
	t.Helper()
	var rows []Message
	require.NoError(t, b.db.Unscoped().Where("chat_id = ? AND is_user = ?", customer.ID, false).Find(&rows).Error)
	require.Len(t, rows, 1)
	return rows[0]
}

// G4 (X4): a Business reply whose first part may have gone out, followed by
// an error reply that did go out (ruling R-d), stays possibly delivered: in
// the conversation, and taken by a deletion of a message no row stands for.
func TestBusiness_AnErrorReplyAfterAPossiblyDeliveredPartKeepsTheMark(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	const reply = "Noted: you live at 1 Main St."
	overloaded := `{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`
	b, _ := historyTestBot(t, newAnthropicStub(t, append(evStream(evTextBlock(0, reply)), overloaded)))
	b.config.MessagePerHour, b.config.MessagePerDay = 100, 100
	calls := failingSend(b, 1)

	b.handleUpdate(context.Background(), nil, businessText("bc1", 1, customer, "My address is 1 Main St"))
	waitAllIdle(t, b)

	require.GreaterOrEqual(t, calls.Load(), int32(2), "the error reply went out")
	row := replyRowOf(t, b)
	assert.True(t, row.PossiblyDelivered, "possibly delivered")
	assert.False(t, row.Aside, "in the conversation")

	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 5000))
	waitAllIdle(t, b)
	assert.False(t, storedAnywhere(t, b, reply), "a deletion of a message no row stands for takes it")
	assert.NotContains(t, memoryIn(b, shopChat), reply)
}

// G5 (X5): a reply one part of which went out with its id and the next of
// which may have gone out is possibly delivered.
func TestBusiness_AReplyWithAKnownPartAndAPossiblyDeliveredOneIsMarked(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, newAnthropicStub(t, answerStream("Step 1: open the map.", "Step 2: tap Confirm.")))
	b.config.MessagePerHour, b.config.MessagePerDay = 100, 100
	failingSend(b, 2)

	b.handleUpdate(context.Background(), nil, businessText("bc1", 1, customer, "How do I keep my item?"))
	waitAllIdle(t, b)

	row := replyRowOf(t, b)
	assert.NotEmpty(t, row.TelegramMessageIDs, "the first part's id is known")
	assert.True(t, row.PossiblyDelivered, "the second part may have gone out with no id")
	assert.False(t, row.Aside, "in the conversation")
}

// X6: a deletion through a connection the bot knows nothing of now (evicted
// from its cache, or after a restart), which the lookup finds disabled,
// while a turn its disable stopped still runs there, lays its tombstones as
// for a served one (ruling R-a, scoped r2 F1): the reply, filed after it,
// is not kept.
func TestBusiness_ADeletionThroughAnUnknownConnectionWithARunningTurnTakesItsReply(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, mock := setupBotForTest(t, 123)
	turn := disabledTurnWithQuestion(t, b)
	disableBC1(b)
	mock.GetBusinessConnectionFunc = func(_ context.Context, p *bot.GetBusinessConnectionParams) (*models.BusinessConnection, error) {
		id, _ := p.BusinessConnectionID.(string)
		return &models.BusinessConnection{ID: id, User: models.User{ID: testShopID}, IsEnabled: false, Rights: fullBusinessRights()}, nil
	}
	b.businessConnsMu.Lock()
	delete(b.businessConns, "bc1") // evicted
	b.businessConnsMu.Unlock()
	_, known := b.cachedBusinessConn("bc1", 0)
	require.False(t, known)

	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 2001))
	b.noteSent(turn, delivered{text: "REPLY: ships Monday", ids: []int{2001}})
	b.recordDelivered(turn, shopChat)
	b.finishTurn(turn)

	assert.NotContains(t, memoryIn(b, shopChat), "REPLY: ships Monday", "the deleted reply is not in the conversation")
	assert.False(t, storedAnywhere(t, b, "REPLY: ships Monday"), "nor in the database")
}

// A Business notice, sent outside a model turn, that may have gone out
// with no id is marked possibly delivered as a reply is, so a deletion of a
// message no row stands for takes it too (scoped H-A r3 deviation 3c).
func TestBusiness_APossiblyDeliveredNoticeIsTakenByAnUnplacedDeletion(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	const notice = "Rate limit exceeded. Please try again later."
	b, _ := setupBotForTest(t, 123)
	failingSend(b, 1)

	err := b.sendResponse(context.Background(), replyTarget{chatID: customer.ID, businessConnectionID: "bc1", shared: true}, notice)
	require.Error(t, err)
	row := rowByText(t, b, notice)
	assert.True(t, row.Aside, "a notice is never in the conversation")
	assert.True(t, row.PossiblyDelivered, "it may have gone out with no id")

	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 4300))
	assert.False(t, storedAnywhere(t, b, notice), "a deletion of a message no row stands for takes it")
}

// shopNotice is a notice the bot sends the customer through bc1.
const shopNotice = "Rate limit exceeded. Please try again later."

// sendShopNotice sends shopNotice to the customer through bc1, during
// whose send during runs, which returns what the send returns.
func sendShopNotice(b *Bot, during func(ctx context.Context) (*models.Message, error)) error {
	mock := b.tgBot.(*MockTelegramClient)
	installSends(mock, nil)
	mock.SendMessageFunc = func(ctx context.Context, _ *bot.SendMessageParams) (*models.Message, error) {
		return during(ctx)
	}
	return b.sendResponse(context.Background(), replyTarget{chatID: customer.ID, businessConnectionID: "bc1", shared: true}, shopNotice)
}

// HC2-73 (the batch G digest's probe): a Business notice whose send times
// out once its request is out, and a deletion of a message no row stands
// for, handled while that send is out: the deletion may be of the notice
// (noteUnplacedDeletion notes it on the notice in flight), so it takes it,
// as it takes one marked possibly delivered before it. At fdd197a the
// notice's row stayed, marked possibly delivered.
func TestBusiness_ADeletionWhileANoticesSendIsOutTakesIt(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := setupBotForTest(t, 123)
	_ = captureInfo(t)
	err := sendShopNotice(b, func(ctx context.Context) (*models.Message, error) {
		b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 4300)) // the customer deletes it at once
		return nil, wroteThenFailed(ctx, context.DeadlineExceeded)
	})
	require.Error(t, err)
	assert.False(t, storedAnywhere(t, b, shopNotice), "the deletion may be of it: it goes")
}

// A notice whose send returns its message's id went out as that message: a
// deletion of another message no row stands for, handled while its send is
// out, leaves it.
func TestBusiness_ANoticeThatWentOutWithAnIDSurvivesADeletionDuringItsSend(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := setupBotForTest(t, 123)
	_ = captureInfo(t)
	err := sendShopNotice(b, func(context.Context) (*models.Message, error) {
		b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 4300))
		return &models.Message{ID: 4400}, nil
	})
	require.NoError(t, err)
	require.True(t, storedAnywhere(t, b, shopNotice), "not the deleted message: it stays")
	row := rowByText(t, b, shopNotice)
	assert.False(t, row.PossiblyDelivered)
	assert.Equal(t, 4400, row.TelegramMessageID)
}

// The possibly delivered mark reaches a notice's row a delete soft-deleted
// while its send was out (its delete for good still to come), so a later
// deletion of a message no row stands for still finds it, and takes it for
// good (possiblyDeliveredRows reads soft-deleted rows too).
func TestBusiness_ANoticeSoftDeletedDuringItsSendIsStillMarkedPossiblyDelivered(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := setupBotForTest(t, 123)
	_ = captureInfo(t)
	err := sendShopNotice(b, func(ctx context.Context) (*models.Message, error) {
		require.NoError(t, b.db.Where("text = ?", shopNotice).Delete(&Message{}).Error)
		return nil, wroteThenFailed(ctx, context.DeadlineExceeded)
	})
	require.Error(t, err)
	var row Message
	require.NoError(t, b.db.Unscoped().Where("text = ?", shopNotice).First(&row).Error)
	assert.True(t, row.PossiblyDelivered, "marked though soft-deleted")

	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 4300))
	assert.False(t, storedAnywhere(t, b, shopNotice), "the later deletion takes it for good")
}
