package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// L5 (Task B r2 carry): the restarts a customer's deletions drive are
// bounded, per conversation and per customer: past the bound the turn is
// still cancelled, and its rerun waits for the budget, or for an earlier
// flush of the conversation, to answer what is left.

// holdingModel is a model whose answers, while hold is set, start (no text
// yet) and then wait until their request is cancelled, or open lets them
// finish: a turn that shows nothing until a restart cancels it. Unheld, it
// answers at once.
type holdingModel struct {
	hold    atomic.Bool
	release chan struct{}
	once    sync.Once
	mu      sync.Mutex
	bodies  []string
}

// open lets every answer held, and every later one, finish.
func (m *holdingModel) open() {
	m.hold.Store(false)
	m.once.Do(func() { close(m.release) })
}

func (m *holdingModel) serve(t *testing.T) string {
	t.Helper()
	m.release = make(chan struct{})
	t.Cleanup(m.open)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		held := m.hold.Load() // before the request shows: a test that saw it may let the later ones go
		m.mu.Lock()
		m.bodies = append(m.bodies, string(body))
		m.mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		events := candleFarmStream()
		if held {
			_, _ = io.WriteString(w, sseFrames(events[:1]))
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			select {
			case <-r.Context().Done():
				return
			case <-m.release:
			}
			events = events[1:]
		}
		_, _ = io.WriteString(w, sseFrames(events))
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func (m *holdingModel) requests() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.bodies...)
}

// restartBot is a bot answering Business chats through model, with a
// history of answered customer messages, Telegram ids 1 to n, in the
// conversation of connection conn.
func restartBot(t *testing.T, model *holdingModel, conns []string, n int) *Bot {
	t.Helper()
	b, _ := historyTestBot(t, nil)
	b.anthropicClient = anthropic.NewClient(option.WithBaseURL(model.serve(t)), option.WithAPIKey("test"), option.WithMaxRetries(0))
	b.config.MessagePerHour, b.config.MessagePerDay = 1000, 1000
	for _, conn := range conns {
		k := convKey{businessConnectionID: conn, chatID: customer.ID}
		for id := 1; id <= n; id++ {
			m := b.createMessage(k, customer.ID, "customer", "user", fmt.Sprintf("OLD-%s-%d", conn, id), true)
			m.TelegramMessageID = id
			require.NoError(t, b.storeMessage(&m))
			_, ok := b.joinConversation(m)
			require.True(t, ok)
		}
		answerIn(t, b, k, "answered")
	}
	return b
}

// heldRequest waits until conversation k has a turn whose request is in.
func heldRequest(t *testing.T, b *Bot, model *holdingModel, k convKey, requests int) {
	t.Helper()
	require.Eventually(t, func() bool { return len(model.requests()) >= requests && !chatIdle(b, k.chatID) }, 5*time.Second,
		time.Millisecond, "request %d in", requests)
}

func TestRestart_ADeleteAndResendLoopIsBounded(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	model := &holdingModel{}
	model.hold.Store(true)
	b := restartBot(t, model, []string{"bc1"}, 20)
	_ = captureInfo(t)
	b.restartBudget = restartRules{convBurst: 3, convEvery: 2 * time.Second, userBurst: 6, userEvery: 100 * time.Millisecond}
	b.config.MessagePerHour = 4 // the question and three resends admitted
	go b.handleUpdate(context.Background(), nil, businessText("bc1", 100, customer, "Q: the question"))
	heldRequest(t, b, model, shopChat, 1)

	for round := 1; round <= 10; round++ { // delete what the turn read, and resend it
		b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, round))
		time.Sleep(30 * time.Millisecond) // a restart's rerun reads memory and asks
		b.handleUpdate(context.Background(), nil, businessText("bc1", 100+round, customer, fmt.Sprintf("RESENT-%d", round)))
		time.Sleep(30 * time.Millisecond)
	}
	time.Sleep(100 * time.Millisecond)
	inLoop := len(model.requests())
	t.Logf("model requests during ten delete-and-resend rounds: %d", inLoop)
	assert.LessOrEqual(t, inLoop, 1+3+3, "the first, three deletion restarts, three resends' restarts at most")

	model.open() // the budget refills: the conversation is answered
	require.Eventually(t, func() bool {
		return chatIdle(b, customer.ID) && answeredOn(t, b, storedRow(t, b, customer.ID, "Q: the question").ID) != nil
	},
		5*time.Second, 10*time.Millisecond, "answered once the bound clears")
	waitAllIdle(t, b)
	time.Sleep(2500 * time.Millisecond) // any deferred rerun left fires, and finds nothing to answer
	var replies int64
	require.NoError(t, b.db.Model(&Message{}).Where("chat_id = ? AND is_user = ? AND aside = ? AND text <> ?", customer.ID, false, false, "answered").Count(&replies).Error)
	assert.EqualValues(t, 1, replies, "answered once (I3)")
	requests := model.requests()
	last := requests[len(requests)-1]
	for id := 1; id <= 10; id++ {
		assert.NotContains(t, last, fmt.Sprintf("OLD-bc1-%d\"", id), "the delivered reply's request holds no deleted message")
	}
}

// Past the bound, with nothing else in the conversation, the deferred rerun
// is the trigger: it answers the question once the budget gives a token.
func TestRestart_PastTheBoundTheDeferredRerunAnswers(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	model := &holdingModel{}
	model.hold.Store(true)
	b := restartBot(t, model, []string{"bc1"}, 10)
	logs := captureInfo(t)
	b.restartBudget = restartRules{convBurst: 1, convEvery: 500 * time.Millisecond, userBurst: 6, userEvery: 10 * time.Millisecond}
	go b.handleUpdate(context.Background(), nil, businessText("bc1", 100, customer, "Q: the question"))
	heldRequest(t, b, model, shopChat, 1)
	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 1)) // within the budget: restarts
	heldRequest(t, b, model, shopChat, 2)
	model.hold.Store(false)
	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 2)) // past it: stopped, its rerun deferred
	require.Eventually(t, func() bool { return chatIdle(b, customer.ID) }, 5*time.Second, time.Millisecond)
	assert.Len(t, model.requests(), 2, "no rerun at once")
	require.Eventually(t, func() bool { return len(model.requests()) == 3 }, 5*time.Second, 10*time.Millisecond, "the deferred rerun runs")
	waitAllIdle(t, b)
	assert.Contains(t, logs.String(), "past its restart budget")
	assert.NotNil(t, answeredOn(t, b, storedRow(t, b, customer.ID, "Q: the question").ID), "and answers")
	assert.NotContains(t, model.requests()[2], "OLD-bc1-2\"", "without the deleted message")
}

// The customer's budget bounds their restarts across their conversations
// with several businesses.
func TestRestart_TheCustomersBudgetBoundsTheirConversationsTogether(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	model := &holdingModel{}
	model.hold.Store(true)
	b := restartBot(t, model, []string{"bc1", "bc2"}, 10)
	_ = captureInfo(t)
	b.restartBudget = restartRules{convBurst: 3, convEvery: time.Hour, userBurst: 4, userEvery: time.Hour}
	for i, conn := range []string{"bc1", "bc2"} {
		go b.handleUpdate(context.Background(), nil, businessText(conn, 100, customer, "Q: "+conn))
		heldRequest(t, b, model, convKey{businessConnectionID: conn, chatID: customer.ID}, i+1)
	}
	for id := 1; id <= 5; id++ {
		for _, conn := range []string{"bc1", "bc2"} {
			b.handleUpdate(context.Background(), nil, deletion(conn, customer.ID, id))
			time.Sleep(20 * time.Millisecond) // the restart's request goes in
		}
	}
	assert.LessOrEqual(t, len(model.requests()), 2+4, "two first requests, four restarts between both")
	stopPendingTimers(b)
	b.stopDeferredRestarts(time.Second)
}

// A deletion that meets a turn already restarting (another deletion's, or
// a message's) costs no token of the budget: the turn restarts once.
func TestRestart_ATurnAlreadyRestartingCostsNoMore(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	b.restartBudget = restartRules{convBurst: 2, convEvery: time.Hour, userBurst: 6, userEvery: time.Hour}
	storeTextIn(t, b, shopChat, customer, "question")
	req := turnRequest{ctx: context.Background(), userID: customer.ID}.to(replyTarget{chatID: customer.ID, businessConnectionID: "bc1"})
	turn, _, ok := b.beginTextTurn(req, b.newestAnswerableSeqInChat(shopChat))
	require.True(t, ok)
	defer b.finishTurn(turn)
	b.chatMemoriesMu.Lock()
	b.turnsMu.Lock()
	b.restartForRemovalLocked(shopChat, turn, removal{budgeted: true})
	b.restartForRemovalLocked(shopChat, turn, removal{budgeted: true})
	b.turnsMu.Unlock()
	b.chatMemoriesMu.Unlock()
	_, now := b.takeRestart(shopChat)
	assert.True(t, now, "one of the two tokens left")
}

// A3: a deferred rerun stops with the bot: its timer never fires, its hold
// goes, and no goroutine of it is left.
func TestRestart_ADeferredRerunStopsWithTheBot(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	model := &holdingModel{}
	model.hold.Store(true)
	b := restartBot(t, model, []string{"bc1"}, 10)
	_ = captureInfo(t)
	b.restartBudget = restartRules{convBurst: 1, convEvery: time.Hour, userBurst: 6, userEvery: time.Hour}
	go b.handleUpdate(context.Background(), nil, businessText("bc1", 100, customer, "Q: the question"))
	heldRequest(t, b, model, shopChat, 1)
	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 1))
	heldRequest(t, b, model, shopChat, 2)
	b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 2)) // deferred an hour
	require.Eventually(t, func() bool {
		b.restartsMu.Lock()
		defer b.restartsMu.Unlock()
		return len(b.deferredRestarts) == 1
	}, 5*time.Second, time.Millisecond)
	require.Eventually(t, func() bool { return chatIdle(b, customer.ID) }, 5*time.Second, time.Millisecond)

	start := time.Now()
	assert.True(t, b.stop(time.Now().Add(shutdownGrace)))
	assert.Less(t, time.Since(start), time.Second, "within the shutdown's deadline, at once")
	b.holdsMu.Lock()
	assert.Empty(t, b.holds, "its hold released")
	b.holdsMu.Unlock()
	b.restartsMu.Lock()
	assert.Empty(t, b.deferredRestarts)
	b.restartsMu.Unlock()
	time.Sleep(50 * time.Millisecond)
	buf := make([]byte, 1<<20)
	buf = buf[:runtime.Stack(buf, true)]
	for _, g := range strings.Split(string(buf), "\n\n") {
		assert.NotContains(t, g, "deferRestart", "no goroutine of a deferred rerun is left")
	}
	b.deferRestart(shopChat, turnRequest{ctx: context.Background()}.to(replyTarget{chatID: customer.ID, businessConnectionID: "bc1"}), time.Millisecond)
	b.restartsMu.Lock()
	assert.Empty(t, b.deferredRestarts, "nothing is deferred once the bot stopped")
	b.restartsMu.Unlock()
}

// A new message's flush, or an edit's restart, that lands on a turn a
// deletion cancelled past its budget reruns at once: the new message is
// the trigger that answers what is left (L5).
func TestRestart_ANewMessageOrEditAfterADeferralRunsAtOnce(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, by := range []string{"message", "edit"} {
		t.Run(by, func(t *testing.T) {
			b, _ := historyTestBot(t, nil)
			_ = captureInfo(t)
			b.restartBudget = restartRules{convBurst: 1, convEvery: time.Hour, userBurst: 6, userEvery: time.Hour}
			to := replyTarget{chatID: customer.ID, businessConnectionID: "bc1"}
			q := storeTextIn(t, b, shopChat, customer, "question")
			req := turnRequest{ctx: context.Background(), userID: customer.ID}.to(to)
			turn, _, ok := b.beginTextTurn(req, b.newestAnswerableSeqInChat(shopChat))
			require.True(t, ok)
			_, now := b.takeRestart(shopChat)
			require.True(t, now, "the budget spent")
			b.chatMemoriesMu.Lock()
			b.turnsMu.Lock()
			b.restartForRemovalLocked(shopChat, turn, removal{budgeted: true})
			deferred := turn.deferred
			b.turnsMu.Unlock()
			b.chatMemoriesMu.Unlock()
			require.True(t, deferred, "past its budget: deferred")

			if by == "message" {
				later := storeTextIn(t, b, shopChat, customer, "a new message")
				flush := req
				flush.joinedSeq, flush.firstSeq = later.Seq, later.Seq
				mem := b.getOrCreateChatMemory(shopChat)
				b.turnsMu.Lock()
				b.beginTextTurnLocked(flush, later.Seq, mem)
				b.turnsMu.Unlock()
			} else {
				edit := req
				edit.joinedSeq, edit.firstSeq = q.Seq, q.Seq
				require.True(t, b.restartForEdit(edit, q.Seq))
			}
			_, next, _ := b.closeTurn(turn, true)
			require.NotNil(t, next, "its rerun takes the chat at once")
			b.finishTurn(next)
			b.restartsMu.Lock()
			defer b.restartsMu.Unlock()
			assert.Empty(t, b.deferredRestarts, "nothing deferred")
		})
	}
}
