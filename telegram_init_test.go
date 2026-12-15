package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"path"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-telegram/bot"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// HC2-79: a bot's Telegram init (getMe, then the default commands'
// setMyCommands) is tried again while its errors may pass, until the
// process stops; a bad token ends the start at once, as before, and the
// steward marks only that (startFailed). A creation that fails after the
// video gate's grant gives the grant back (U-3).

// telegramStub stands in for Telegram's Bot API for a bot's init
// (initTelegramBot), which it is made the server of for the test
// (telegramInitOptions): each method answers from its script, in order,
// then as Telegram does. It counts each method's calls.
type telegramStub struct {
	mu      sync.Mutex
	scripts map[string][]http.HandlerFunc
	calls   map[string]int
}

func newTelegramStub(t *testing.T) *telegramStub {
	t.Helper()
	s := &telegramStub{scripts: map[string][]http.HandlerFunc{}, calls: map[string]int{}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		method := path.Base(r.URL.Path)
		s.mu.Lock()
		n := s.calls[method]
		s.calls[method]++
		var answer http.HandlerFunc
		if script := s.scripts[method]; n < len(script) {
			answer = script[n]
		}
		s.mu.Unlock()
		switch {
		case answer != nil:
			answer(w, r)
		case method == "getMe":
			telegramOK(w, `{"id":4242,"is_bot":true,"first_name":"Stub","username":"stub_bot"}`)
		default:
			telegramOK(w, `true`)
		}
	}))
	t.Cleanup(srv.Close)
	prev := telegramInitOptions
	telegramInitOptions = []bot.Option{bot.WithServerURL(srv.URL)}
	t.Cleanup(func() { telegramInitOptions = prev })
	return s
}

// script makes method's next calls answer with answers, one each.
func (s *telegramStub) script(method string, answers ...http.HandlerFunc) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.scripts[method] = append(s.scripts[method], answers...)
}

// callsOf is how many calls of method the stub got.
func (s *telegramStub) callsOf(method string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls[method]
}

func telegramOK(w http.ResponseWriter, result string) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = fmt.Fprintf(w, `{"ok":true,"result":%s}`, result)
}

// telegramRefusal is Telegram's ok=false answer with code, as its HTTP
// status too, and retry_after when it is above 0.
func telegramRefusal(code int, description string, retryAfter int) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		params := ""
		if retryAfter > 0 {
			params = fmt.Sprintf(`,"parameters":{"retry_after":%d}`, retryAfter)
		}
		_, _ = fmt.Fprintf(w, `{"ok":false,"error_code":%d,"description":%q%s}`, code, description, params)
	}
}

// proxyPage is a page that is not Telegram's JSON, with status.
func proxyPage(status int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}
}

// cutConnection resets the request's connection, with no answer.
func cutConnection(w http.ResponseWriter, _ *http.Request) {
	conn, _, err := w.(http.Hijacker).Hijack()
	if err != nil {
		return
	}
	if tcp, ok := conn.(*net.TCPConn); ok {
		_ = tcp.SetLinger(0) // a reset, not a close
	}
	_ = conn.Close()
}

// recordInitWaits takes the waits of the Telegram init's tries (the
// telegramInitWait seam) without waiting them, for the test, and returns
// them as they come. Its 50th ends the creation, as a stop would, so an
// init that never stops trying ends its test.
func recordInitWaits(t *testing.T) *[]time.Duration {
	t.Helper()
	var waits []time.Duration
	prev := telegramInitWait
	telegramInitWait = func(ctx context.Context, d time.Duration) bool {
		waits = append(waits, d)
		return ctx.Err() == nil && len(waits) < 50
	}
	t.Cleanup(func() { telegramInitWait = prev })
	return &waits
}

// initTestConfig is the config of a bot whose Telegram init the test runs.
func initTestConfig(id string) BotConfig {
	return BotConfig{ID: id, OwnerTelegramID: 1, TelegramToken: "123:token-" + id, MemorySize: 10,
		MessagePerHour: 5, MessagePerDay: 10, Model: "claude-haiku-4-5", Active: true}
}

// startInit makes cfg's bot as main does (processBots.newBot), its Telegram
// client its own (the stub's), on a database of the test's.
func startInit(t *testing.T, cfg BotConfig) (processBots, *Bot, error) {
	t.Helper()
	shared := newProcessBots([]BotConfig{cfg}, configsNotRun{})
	b, err := shared.newBot(context.Background(), setupTestDB(t), cfg, &MockClock{currentTime: time.Now()}, nil)
	return shared, b, err
}

// assertBackoff checks that wait is the attempt-th backoff: a second
// doubled for each attempt before, a minute at most, less under a quarter
// of it.
func assertBackoff(t *testing.T, wait time.Duration, attempt int) {
	t.Helper()
	base := min(time.Second<<(attempt-1), time.Minute)
	assert.Greater(t, wait, base-base/4, "attempt %d's wait", attempt)
	assert.LessOrEqual(t, wait, base, "attempt %d's wait", attempt)
}

// The digest's red: thatskymod_bot's start was dropped for one "connection
// reset by peer" on getMe (progress.md L525). Two resets, then Telegram
// answers: the bot starts, its name learned, after a second's and two
// seconds' wait, each failure logged, then that the init succeeded.
func TestTelegramInit_TwoResetsThenAnAnswerStartTheBot(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	warned, logged := captureWarnings(t), captureInfo(t)
	tg := newTelegramStub(t)
	tg.script("getMe", cutConnection, cutConnection)
	waits := recordInitWaits(t)
	cfg := initTestConfig("init_resets")

	shared, b, err := startInit(t, cfg)
	require.NoError(t, err, "two resets do not end the start")
	assert.Equal(t, "stub_bot", b.username)
	assert.Equal(t, int64(4242), b.selfID)
	assert.Equal(t, 3, tg.callsOf("getMe"))
	require.Len(t, *waits, 2)
	assertBackoff(t, (*waits)[0], 1)
	assertBackoff(t, (*waits)[1], 2)
	assert.Contains(t, warned.String(), "[init_resets] Telegram init: getMe failed (attempt 1): ")
	assert.Contains(t, warned.String(), "[init_resets] Telegram init: getMe failed (attempt 2): ")
	assert.Contains(t, logged.String(), "[init_resets] Telegram init: succeeded after 2 failed attempt(s)")
	assert.False(t, shared.orphans.failedToStart(cfg.ID))
}

// A gateway's 502 page, then Telegram's 429 asking for a second: the third
// attempt goes after a second at least, and the bot starts.
func TestTelegramInit_A502PageThenA429WaitsItsRetryAfter(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	_ = captureWarnings(t)
	tg := newTelegramStub(t)
	tg.script("getMe", proxyPage(http.StatusBadGateway, "<html><body><h1>502 Bad Gateway</h1></body></html>"),
		telegramRefusal(http.StatusTooManyRequests, "Too Many Requests: retry after 1", 1))
	waits := recordInitWaits(t)

	_, b, err := startInit(t, initTestConfig("init_502_429"))
	require.NoError(t, err)
	assert.Equal(t, "stub_bot", b.username)
	assert.Equal(t, 3, tg.callsOf("getMe"))
	require.Len(t, *waits, 2)
	assertBackoff(t, (*waits)[0], 1)
	assert.GreaterOrEqual(t, (*waits)[1], time.Second, "the 429's retry_after: a second at least before the third attempt")
}

// A 429's retry_after is the least wait, past the backoff and past its
// minute's cap.
func TestTelegramInit_A429sRetryAfterIsTheLeastWait(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	_ = captureWarnings(t)
	tg := newTelegramStub(t)
	tg.script("getMe", telegramRefusal(http.StatusTooManyRequests, "Too Many Requests: retry after 90", 90))
	waits := recordInitWaits(t)

	_, _, err := startInit(t, initTestConfig("init_429"))
	require.NoError(t, err)
	assert.Equal(t, []time.Duration{90 * time.Second}, *waits)
}

// setMyCommands is tried again too: Telegram's 500, then it takes the
// commands.
func TestTelegramInit_ASetMyCommands500IsTriedAgain(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	warned := captureWarnings(t)
	tg := newTelegramStub(t)
	tg.script("setMyCommands", telegramRefusal(http.StatusInternalServerError, "Internal Server Error", 0))
	waits := recordInitWaits(t)

	_, b, err := startInit(t, initTestConfig("init_commands"))
	require.NoError(t, err, "a 500 to setMyCommands does not end the start")
	assert.Equal(t, "stub_bot", b.username)
	assert.Equal(t, 1, tg.callsOf("getMe"))
	assert.GreaterOrEqual(t, tg.callsOf("setMyCommands"), 2, "the default commands, twice; the owner's after")
	require.Len(t, *waits, 1)
	assert.Contains(t, warned.String(), "[init_commands] Telegram init: setMyCommands failed (attempt 1): ")
}

// Telegram's 409, and a proxy's page go-telegram cannot decode (its status
// a 4xx, so the page alone says it may pass), are tried again. The page
// echoes the request's URL, the token in it, as some proxies' pages do: the
// log masks it.
func TestTelegramInit_A409AndAPageThatIsNotTelegramsAreTriedAgain(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	const secret = "SECRET-init-token"
	for name, answer := range map[string]http.HandlerFunc{
		"409": telegramRefusal(http.StatusConflict, "Conflict: terminated by other getUpdates request", 0),
		"a proxy's page": proxyPage(http.StatusForbidden,
			"<html><body>Access denied: http://api.telegram.org/bot123:"+secret+"/getMe</body></html>"),
	} {
		t.Run(name, func(t *testing.T) {
			warned := captureWarnings(t)
			tg := newTelegramStub(t)
			tg.script("getMe", answer)
			waits := recordInitWaits(t)
			cfg := initTestConfig("init_passing")
			cfg.TelegramToken = "123:" + secret

			_, b, err := startInit(t, cfg)
			require.NoError(t, err)
			assert.Equal(t, "stub_bot", b.username)
			assert.Equal(t, 2, tg.callsOf("getMe"))
			assert.Len(t, *waits, 1)
			assert.Contains(t, warned.String(), "[init_passing] Telegram init: getMe failed (attempt 1): ")
			assert.NotContains(t, warned.String(), secret, "no log line carries the token")
		})
	}
}

// A pin (as before): Telegram's 400, 401, 403 or 404 ends the start at once,
// after one attempt, with no wait, and the steward marks the bot
// (startFailed).
func TestTelegramInit_ARefusalEndsTheStartAtOnce(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, tc := range []struct {
		code int
		want error
	}{
		{http.StatusBadRequest, bot.ErrorBadRequest},
		{http.StatusUnauthorized, bot.ErrorUnauthorized},
		{http.StatusForbidden, bot.ErrorForbidden},
		{http.StatusNotFound, bot.ErrorNotFound},
	} {
		t.Run(fmt.Sprint(tc.code), func(t *testing.T) {
			warned := captureWarnings(t)
			tg := newTelegramStub(t)
			tg.script("getMe", telegramRefusal(tc.code, http.StatusText(tc.code), 0))
			waits := recordInitWaits(t)
			cfg := initTestConfig("init_refused")

			shared, b, err := startInit(t, cfg)
			require.ErrorIs(t, err, tc.want)
			assert.Nil(t, b)
			assert.Equal(t, 1, tg.callsOf("getMe"), "one attempt")
			assert.Empty(t, *waits)
			assert.NotContains(t, warned.String(), "trying again")
			assert.True(t, shared.orphans.failedToStart(cfg.ID), "a bot whose start failed for good is marked")
		})
	}
}

// A token that makes no URL ends the start at once: no request can be made,
// and the error, which main logs, does not carry the token, which net/url's
// error quotes.
func TestTelegramInit_ATokenThatMakesNoURLEndsTheStartUnshown(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	tg := newTelegramStub(t)
	waits := recordInitWaits(t)
	cfg := initTestConfig("init_no_url")
	cfg.TelegramToken = "123:SECRET\x7fno-url"

	shared, _, err := startInit(t, cfg)
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "SECRET", "the error does not carry the token")
	assert.Contains(t, err.Error(), "***")
	assert.Zero(t, tg.callsOf("getMe"))
	assert.Empty(t, *waits)
	assert.True(t, shared.orphans.failedToStart(cfg.ID))
}

// The waits double from a second up to a minute, each less under a quarter
// of it at random.
func TestTelegramInit_TheWaitsDoubleUpToAMinute(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	_ = captureWarnings(t)
	tg := newTelegramStub(t)
	resets := make([]http.HandlerFunc, 9)
	for i := range resets {
		resets[i] = cutConnection
	}
	tg.script("getMe", resets...)
	waits := recordInitWaits(t)

	_, _, err := startInit(t, initTestConfig("init_backoff"))
	require.NoError(t, err)
	require.Len(t, *waits, 9)
	for i, wait := range *waits {
		assertBackoff(t, wait, i+1)
	}
}

// awaitStart is the outcome of a creation running on its own goroutine,
// within a bound.
func awaitStart(t *testing.T, done <-chan error, within time.Duration) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(within):
		t.Fatalf("the creation did not end within %v", within)
		return nil
	}
}

// A stop during the wait ends the creation at once, with errStartStopped,
// and the bot is not marked as failed: the process is ending.
func TestTelegramInit_AStopDuringTheWaitEndsTheStart(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	warned := captureWarningsLocked(t)
	tg := newTelegramStub(t)
	tg.script("getMe", telegramRefusal(http.StatusTooManyRequests, "Too Many Requests: retry after 3600", 3600))
	cfg := initTestConfig("init_stop_wait")
	shared := newProcessBots([]BotConfig{cfg}, configsNotRun{})
	db := setupTestDB(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan error, 1)
	go func() {
		_, err := shared.newBot(ctx, db, cfg, &MockClock{currentTime: time.Now()}, nil)
		done <- err
	}()
	require.Eventually(t, func() bool { return strings.Contains(warned.String(), "trying again in 1h0m0s") },
		10*time.Second, 5*time.Millisecond, "the creation waits the 429's hour")
	stopped := time.Now()
	cancel()
	err := awaitStart(t, done, 10*time.Second)
	require.ErrorIs(t, err, errStartStopped)
	assert.Less(t, time.Since(stopped), 2*time.Second, "the stop ends the wait at once")
	assert.Equal(t, 1, tg.callsOf("getMe"))
	assert.False(t, shared.orphans.failedToStart(cfg.ID), "a bot whose start the stop ended is not marked")
}

// A stop during an attempt ends it, and the creation, at once: no failure
// to try again is logged, and the bot is not marked.
func TestTelegramInit_AStopDuringAnAttemptEndsTheStart(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	warned := captureWarningsLocked(t)
	tg := newTelegramStub(t)
	arrived := make(chan struct{})
	tg.script("getMe", holdAnswer(t, arrived))
	cfg := initTestConfig("init_stop_attempt")
	shared := newProcessBots([]BotConfig{cfg}, configsNotRun{})
	db := setupTestDB(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan error, 1)
	go func() {
		_, err := shared.newBot(ctx, db, cfg, &MockClock{currentTime: time.Now()}, nil)
		done <- err
	}()
	select {
	case <-arrived:
	case <-time.After(10 * time.Second):
		t.Fatal("getMe never arrived")
	}
	stopped := time.Now()
	cancel()
	err := awaitStart(t, done, 10*time.Second)
	require.ErrorIs(t, err, errStartStopped)
	assert.Less(t, time.Since(stopped), 2*time.Second, "the stop ends the attempt at once")
	assert.NotContains(t, warned.String(), "trying again", "a stop is no failure to try again")
	assert.False(t, shared.orphans.failedToStart(cfg.ID))
}

// holdAnswer is an answer that is never given: it tells arrived that the
// request came, then holds it until the request ends, or the test does.
func holdAnswer(t *testing.T, arrived chan<- struct{}) http.HandlerFunc {
	t.Helper()
	release := make(chan struct{})
	t.Cleanup(func() { close(release) }) // before the stub's server closes, which waits for its requests
	return func(_ http.ResponseWriter, r *http.Request) {
		close(arrived)
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}
}

// A stop while an elevated user's commands are set (once each, a failure
// only logged) ends that call, and the creation, at once.
func TestTelegramInit_AStopWhileTheOwnersCommandsAreSetEndsTheStart(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	_ = captureErrorsLocked(t)
	tg := newTelegramStub(t)
	arrived := make(chan struct{})
	tg.script("setMyCommands", func(w http.ResponseWriter, _ *http.Request) { telegramOK(w, `true`) }, holdAnswer(t, arrived))
	cfg := initTestConfig("init_stop_owner")
	shared := newProcessBots([]BotConfig{cfg}, configsNotRun{})
	db := setupTestDB(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan error, 1)
	go func() {
		_, err := shared.newBot(ctx, db, cfg, &MockClock{currentTime: time.Now()}, nil)
		done <- err
	}()
	select {
	case <-arrived:
	case <-time.After(10 * time.Second):
		t.Fatal("the owner's setMyCommands never arrived")
	}
	stopped := time.Now()
	cancel()
	err := awaitStart(t, done, 10*time.Second)
	require.ErrorIs(t, err, errStartStopped)
	assert.Less(t, time.Since(stopped), 2*time.Second, "the stop ends the call at once")
	assert.Equal(t, 2, tg.callsOf("setMyCommands"), "the default commands, then the owner's")
	assert.False(t, shared.orphans.failedToStart(cfg.ID))
}

// A start the process's stop ended is logged as an information, not as an
// error; a failure for good as "Error creating bot", as before.
func TestTelegramInit_AStartTheStopEndedIsNotLoggedAsAnError(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	logged := captureLogs(t)
	logStartFailure("init_logged", fmt.Errorf("failed to initialize Telegram bot: %w", errStartStopped))
	assert.Equal(t, "[init_logged] not started: failed to initialize Telegram bot: "+errStartStopped.Error()+"\n", logged.String())

	logged.Reset()
	logStartFailure("init_logged", fmt.Errorf("failed to initialize Telegram bot: %w", bot.ErrorUnauthorized))
	assert.Equal(t, "Error creating bot init_logged: failed to initialize Telegram bot: unauthorized\n", logged.String())
}

// grantingVideo is a video block whose gate passes with the tools let run
// without a whole sandbox (no Landlock, video.allow_unsandboxed): the
// gate's grant (unsandboxedGrants), restored as it was when the test ends.
// selfTest stands in for the gate's self-test, a passing one when nil.
func grantingVideo(t *testing.T, selfTest func(context.Context, string, bool) (sandboxReport, error)) *VideoConfig {
	t.Helper()
	onPath(t)
	if videoTempRoot == "" {
		useVideoTempRoot(t)
	}
	if selfTest == nil {
		selfTest = func(context.Context, string, bool) (sandboxReport, error) { return sandboxReport{}, nil }
	}
	stubGate(t, func() (int, error) { return 0, errors.New("simulated: no Landlock") }, selfTest)
	prev := unsandboxedGrants.Load()
	t.Cleanup(func() { unsandboxedGrants.Store(prev) })
	video := &VideoConfig{AllowUnsandboxed: true}
	if !gateVersionStubbed {
		video.AcceptToolVersion = testAcceptedTools(t)
	}
	return video
}

// U-3: a creation that fails after its gate's grant (a 401 from getMe, a
// database read that fails) gives the grant back: a bot that does not start
// runs no tool. One that starts keeps it.
func TestTelegramInit_AFailedCreationGivesItsGateGrantBack(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	t.Run("a 401 from getMe", func(t *testing.T) {
		_ = captureInfo(t)
		cfg := initTestConfig("init_grant_401")
		cfg.Video = grantingVideo(t, nil)
		tg := newTelegramStub(t)
		tg.script("getMe", telegramRefusal(http.StatusUnauthorized, "Unauthorized", 0))
		before := unsandboxedGrants.Load()

		_, err := NewBot(context.Background(), setupTestDB(t), cfg, &MockClock{currentTime: time.Now()}, nil)
		require.ErrorIs(t, err, bot.ErrorUnauthorized)
		assert.Equal(t, before, unsandboxedGrants.Load(), "the grant goes with the bot that did not start")
	})

	t.Run("a database read that fails after the gate", func(t *testing.T) {
		_ = captureInfo(t)
		db := setupTestDB(t)
		cfg := initTestConfig("init_grant_db")
		cfg.Video = grantingVideo(t, func(context.Context, string, bool) (sandboxReport, error) {
			require.NoError(t, db.Migrator().DropTable(&Message{})) // the newest row's read, after the gate, fails
			return sandboxReport{}, nil
		})
		before := unsandboxedGrants.Load()

		_, err := NewBot(context.Background(), db, cfg, &MockClock{currentTime: time.Now()}, &MockTelegramClient{})
		require.ErrorContains(t, err, "reading the newest message row")
		assert.Equal(t, before, unsandboxedGrants.Load(), "the grant goes with the bot that did not start")
	})

	t.Run("a creation that succeeds keeps it", func(t *testing.T) {
		_ = captureInfo(t)
		cfg := initTestConfig("init_grant_kept")
		cfg.Video = grantingVideo(t, nil)
		_ = newTelegramStub(t)
		before := unsandboxedGrants.Load()

		b, err := NewBot(context.Background(), setupTestDB(t), cfg, &MockClock{currentTime: time.Now()}, nil)
		require.NoError(t, err)
		assert.True(t, b.videoOn())
		assert.Equal(t, before+1, unsandboxedGrants.Load(), "the started bot keeps its grant")
	})
}
