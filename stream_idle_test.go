package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Blind H-A #5: a streamed model response that goes silent for longer than
// b.streamIdle (120 s in production) ends with an error, the turn's usual
// error path, instead of holding its conversation until shutdown. Silence
// is counted on the bytes of the body, so the API's ping events, which the
// SDK never shows, keep a long silent stretch (long thinking, a server tool)
// alive; and each pause_turn continuation is a request of its own.

// A stream that stalls mid-body times out, its error the idle timeout's.
func TestGetAnthropicResponse_AStalledStreamTimesOut(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub, _ := newGatedAnthropicStub(t, evStream(evTextBlock(0, "Open the"), evMessageEnd("end_turn")), 3)
	b := streamTestBot(t, stub, false)
	b.streamIdle = 300 * time.Millisecond
	start := time.Now()

	_, err := askStubbedModel(t, b, replySinks{})

	require.ErrorIs(t, err, errStreamIdle)
	assert.Contains(t, err.Error(), "silent for 300ms", "the error names the timeout")
	assert.Less(t, time.Since(start), 3*time.Second, "it gave up on the silence, not on the caller's deadline")
}

// A stream that stays silent but for the API's pings, for longer than the
// idle timeout, is alive: it is read to its end.
func TestGetAnthropicResponse_PingsKeepAStreamAlive(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		f := w.(http.Flusher)
		_, _ = io.WriteString(w, sseFrames([]string{evMessageStart()}))
		f.Flush()
		for i := 0; i < 8; i++ { // 800 ms of pings, the idle timeout 300 ms
			time.Sleep(100 * time.Millisecond)
			_, _ = io.WriteString(w, "event: ping\ndata: {\"type\": \"ping\"}\n\n")
			f.Flush()
		}
		_, _ = io.WriteString(w, sseFrames(append(evTextBlock(0, "Open the Farm tab."), evMessageEnd("end_turn")...)))
	}))
	t.Cleanup(srv.Close)
	b := streamTestBot(t, &anthropicStub{url: srv.URL}, false)
	b.streamIdle = 300 * time.Millisecond

	reply, err := askStubbedModel(t, b, replySinks{})

	require.NoError(t, err)
	assert.Equal(t, "Open the Farm tab.", reply)
}

// A turn whose stream stalls ends the usual way: its error reply goes out,
// filed as any reply, and answers the question; its conversation is free
// for the next message.
func TestTurn_AStalledStreamEndsTheTurn(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub, _ := newGatedAnthropicStub(t, evStream(evTextBlock(0, "Open the"), evMessageEnd("end_turn")), 1)
	b, _ := historyTestBot(t, stub)
	b.streamIdle = 300 * time.Millisecond
	sends := installSends(b.tgBot.(*MockTelegramClient), nil)

	b.handleUpdate(context.Background(), nil, directText(10, customer, "Where is the candle farm?"))
	waitAllIdle(t, b)

	_, sent := sends.snapshot()
	assert.Equal(t, []string{genericReply(b)}, refless(sent...), fmt.Sprintf("the error reply, after %d request(s)", len(stub.requestBetas())))
	errorReply := sentErrorReply(t, b, sent)
	assert.Equal(t, []string{"Where is the candle farm?", errorReply}, memoryIn(b, chatKey(customer.ID)))
	assert.NotNil(t, storedRow(t, b, customer.ID, "Where is the candle farm?").AnsweredOn)
}

// Scoped H-A r2 F2 (probe Q1 inverted): the idle timer counts only the time
// a read waits for the API, not the time the bot itself is busy between
// reads. In segment mode (the Business path) a segment goes to Telegram from
// the stream's own loop, and a slow send (here 700 ms, the idle timeout
// 300 ms) is not the model going silent: the reply goes out whole.
func TestTurn_ASlowSegmentSendIsNotASilentModel(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub, open := newGatedAnthropicStub(t, answerStream("Step 1: open the map.", "Step 2: tap Confirm."), firstPartOut)
	b, _ := historyTestBot(t, stub)
	b.streamIdle = 300 * time.Millisecond
	var once sync.Once
	sends := installSends(b.tgBot.(*MockTelegramClient), func(call int, _ string) error {
		if call == 1 {
			once.Do(func() {
				go func() { time.Sleep(30 * time.Millisecond); open() }() // the model goes on at once
			})
			time.Sleep(700 * time.Millisecond) // Telegram is slow to answer this send
		}
		return nil
	})

	b.handleUpdate(context.Background(), nil, directText(10, customer, "How do I keep my item?"))
	waitAllIdle(t, b)

	_, sent := sends.snapshot()
	assert.Equal(t, []string{"Step 1: open the map.", "Step 2: tap Confirm."}, sent, "nothing of the reply is lost")
	assert.Equal(t, []string{"How do I keep my item?", "Step 1: open the map.\n\nStep 2: tap Confirm."}, memoryIn(b, chatKey(customer.ID)))
}

// The idle timer is armed only while a read of the body waits: a body read
// late and slowly, with pauses longer than the timeout before and between
// reads that each find bytes at once, never fires it; a read that waits
// longer does.
func TestIdleBody_CountsOnlyTheWaitForTheAPI(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	fired := make(chan struct{}, 1)
	pr, pw := io.Pipe()
	body := newIdleBody(pr, 100*time.Millisecond, func() { fired <- struct{}{} })
	time.Sleep(250 * time.Millisecond) // the headers are in; the bot has not read yet
	go func() {
		for i := 0; i < 3; i++ {
			_, _ = pw.Write([]byte("x"))
		}
	}()
	buf := make([]byte, 1)
	for i := 0; i < 3; i++ {
		_, err := body.Read(buf)
		require.NoError(t, err)
		time.Sleep(250 * time.Millisecond) // the reader is busy, not the API
	}
	select {
	case <-fired:
		t.Fatal("the timer fired while no read waited")
	default:
	}

	go func() { time.Sleep(400 * time.Millisecond); _ = pw.Close() }()
	_, _ = body.Read(buf) // waits 400 ms for the API
	select {
	case <-fired:
	case <-time.After(2 * time.Second):
		t.Fatal("a read that waited past the timeout did not fire it")
	}
	require.NoError(t, body.Close())
}
