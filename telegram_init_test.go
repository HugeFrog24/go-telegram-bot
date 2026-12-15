package main

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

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

// The digest's red: a bot's start was dropped for one "connection reset by
// peer" on getMe (progress.md L525). Two resets, then Telegram answers: the
// bot starts, its name learned, after a second's and two seconds' wait,
// each failure logged, then that the init succeeded.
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

// next makes method's next call answer with answer, whatever calls of it
// came before.
func (s *telegramStub) next(method string, answer http.HandlerFunc) {
	s.mu.Lock()
	defer s.mu.Unlock()
	script := s.scripts[method]
	for len(script) < s.calls[method] {
		script = append(script, nil) // a call made already: never answered from here
	}
	s.scripts[method] = append(script, answer)
}

// echoPage is a proxy's page, with status, that echoes the request's URL
// as echo writes it.
func echoPage(status int, echo func(*http.Request) string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		proxyPage(status, "<html><body>Blocked: "+echo(r)+"</body></html>")(w, r)
	}
}

// R2-1 (a): tokenMasked masks the token, and its secret part (what follows
// its first ':', when it holds 8 characters or more), each as written, as
// strconv.Quote, url.PathEscape and url.QueryEscape write it, and as a
// request's URL writes it in its path; never an empty form, so a token
// that makes no URL (its URL form none) leaves the rest of the text as it
// was.
func TestTelegramInit_TheTokenIsMaskedInEachOfTheMaskersForms(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, c := range []struct{ name, token, text, want string }{
		{"as written", "123456:SECRETabcdefgh", "x /bot123456:SECRETabcdefgh/getMe y", "x /bot***/getMe y"},
		{"query-escaped (a page's link)", "123456:SECRETabcdefgh",
			"url=https%3A%2F%2Fapi.telegram.org%2Fbot123456%3ASECRETabcdefgh%2FgetMe", "url=https%3A%2F%2Fapi.telegram.org%2Fbot***%2FgetMe"},
		{"the ':' escaped in lower case: the secret part", "123456:SECRETabcdefgh", "bot123456%3aSECRETabcdefgh/getMe", "bot123456%3a***/getMe"},
		{"the ':' as an HTML entity: the secret part", "123456:SECRETabcdefgh", "bot123456&#58;SECRETabcdefgh", "bot123456&#58;***"},
		{"a space, in a request's URL", "123:SECRET tail x", `Post "http://h/bot123:SECRET%20tail%20x/getMe": refused`, `Post "http://h/bot***/getMe": refused`},
		{"a space, query-escaped", "123:SECRET tail x", "url=bot123%3ASECRET+tail+x%2FgetMe", "url=bot***%2FgetMe"},
		{"a space, with the ':' escaped too (encodeURIComponent)", "123:SECRET tail x", "bot123%3ASECRET%20tail%20x%2FgetMe", "bot123%3A***%2FgetMe"},
		{"a ',' and a space, in a request's URL", "123:SECRET,tail x", `Post "http://h/bot123:SECRET,tail%20x/getMe": refused`, `Post "http://h/bot***/getMe": refused`},
		{"a ',' and a space, path-escaped", "123:SECRET,tail x", "page: 123:SECRET%2Ctail%20x", "page: ***"},
		{"a quote, quoted", "123:SECRET\"quote", `parse "http://h/bot123:SECRET\"quote/getMe": bad`, `parse "http://h/bot***/getMe": bad`},
		{"a quote, in a request's URL", "123:SECRET\"quote", `Post "http://h/bot123:SECRET%22quote/getMe": refused`, `Post "http://h/bot***/getMe": refused`},
		{"a non-ASCII letter, in a request's URL", "123:SECRET\u00e9-tail", `Post "http://h/bot123:SECRET%C3%A9-tail/getMe": refused`, `Post "http://h/bot***/getMe": refused`},
		{"a token that makes no URL, quoted", "123:SECRET\x7fno-url",
			`parse "http://h/bot123:SECRET\x7fno-url/getMe": net/url: invalid control character in URL`,
			`parse "http://h/bot***/getMe": net/url: invalid control character in URL`},
		{"a secret part of 7: the whole token alone", "123:abcdefg", "abcdefg 123:abcdefg abcdefgh", "abcdefg *** abcdefgh"},
		{"a secret part of 8: masked apart", "123:abcdefgh", "abcdefgh 123:abcdefgh", "*** ***"},
		{"an empty secret part", "123:", "x 123: y", "x *** y"},
		{"no ':'", "SECRETnocolon", "a SECRETnocolon b", "a *** b"},
	} {
		t.Run(c.name, func(t *testing.T) {
			masked := tokenMasked{err: errors.New(c.text), token: c.token}
			assert.Equal(t, c.want, masked.Error())
		})
	}
}

// R2-1 (a), the scoped review's P1 inverted: a token that a URL's path
// escapes (a space in it, as a pasted config can hold, a non-ASCII letter,
// a quote; a ',' and a space, which url.PathEscape writes otherwise than
// the URL does) shows in no retry's line: net/http's *url.Error, which
// quoted the URL, escaped, past go-telegram's mask (the token as written),
// names only its scheme and host (R3-2: telegramHTTP.Do), so no line
// carries the token or its secret part in any form.
func TestTelegramInit_AnEscapedTokenIsMaskedInEachRetrysLine(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := l.Addr().String()
	require.NoError(t, l.Close()) // a refused connection: a net.Error, tried again
	prev := telegramInitOptions
	telegramInitOptions = []bot.Option{bot.WithServerURL("http://" + addr)}
	t.Cleanup(func() { telegramInitOptions = prev })
	for _, token := range []string{"123:SECRET tail", "123:SECRETx ", "123:SECRET\u00e9-tail", "123:SECRET\"quote", "123:SECRET,tail x"} {
		t.Run(token, func(t *testing.T) {
			warned := captureWarnings(t)
			waits := 0
			prevWait := telegramInitWait
			telegramInitWait = func(context.Context, time.Duration) bool { waits++; return waits < 2 } // the 2nd wait ends the creation
			t.Cleanup(func() { telegramInitWait = prevWait })
			cfg := initTestConfig("init_escaped")
			cfg.TelegramToken = token

			_, _, err := startInit(t, cfg)
			require.ErrorIs(t, err, errStartStopped)
			require.Equal(t, 2, strings.Count(warned.String(), "[init_escaped] Telegram init: getMe failed (attempt "), warned.String())
			assert.Contains(t, warned.String(), `getMe, Post "http://`+addr+`": `, "the URL: its scheme and host alone")
			assert.NotContains(t, warned.String(), "/bot", "no path")
			assert.NotContains(t, warned.String(), "SECRET", "no line carries the token")
			assert.NotContains(t, err.Error(), "SECRET")
		})
	}
}

// R3-2 (blind N2, its P14c inverted): a captive portal's redirect, whose
// Location carries the request's URL in its query, query-escaped or in
// base64 (its "orig_url"), and which the bot follows not (refuseRedirect):
// neither the retry's line nor the error a later call returns holds the
// token, its base64, or the Location's query, the *url.Error naming the
// request's scheme and host alone (telegramHTTP.Do).
func TestTelegramInit_ARedirectsLocationReachesNoLine(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	const secret = "SECRETportal_ABCdef-0123456789xyz"
	base64Of := func(s string) string { return base64.URLEncoding.EncodeToString([]byte(s)) }
	for name, encode := range map[string]func(string) string{"query-escaped": url.QueryEscape, "base64": base64Of} {
		t.Run(name, func(t *testing.T) {
			warned := captureWarnings(t)
			tg := newTelegramStub(t)
			hosts := make(chan string, 4)
			portal := func(w http.ResponseWriter, r *http.Request) {
				hosts <- r.Host
				http.Redirect(w, r, "http://portal.invalid/login?orig_url="+encode("https://api.telegram.org"+r.URL.Path), http.StatusFound)
			}
			tg.script("getMe", portal)
			waits := recordInitWaits(t)
			cfg := initTestConfig("init_portal")
			cfg.TelegramToken = "123456:" + secret

			_, b, err := startInit(t, cfg)
			require.NoError(t, err)
			require.Len(t, *waits, 1, "a refused redirect is tried again")
			line := warned.String()
			assert.Contains(t, line, `[init_portal] Telegram init: getMe failed (attempt 1): error do request for method getMe, Post "http://`+<-hosts+`": redirect refused: to portal.invalid; trying again in `)
			tg.next("setMyCommands", portal)
			_, err = b.tgBot.SetMyCommands(t.Context(), &bot.SetMyCommandsParams{})
			require.ErrorIs(t, err, errRedirectRefused)
			for _, text := range []string{line, err.Error()} {
				for _, part := range []string{secret, base64Of("https://api.telegram.org/bot123456:" + secret), "orig_url", "/bot"} {
					assert.NotContains(t, text, part)
				}
			}
		})
	}
}

// R2-1 (a), the blind review's P1 inverted: a proxy's page that echoes the
// request's URL percent-encoded (a "request access" link: the token's ':'
// escaped, %3A, or %3a), or its ':' written otherwise, shows no part of the
// token in the retry's line.
func TestTelegramInit_APageThatEchoesTheURLEscapedShowsNoToken(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	const secret = "SECRETpart_ABCdef-123"
	for name, echo := range map[string]func(*http.Request) string{
		"query-escaped": func(r *http.Request) string { return url.QueryEscape("https://api.telegram.org" + r.URL.Path) },
		"its escapes in lower case": func(r *http.Request) string {
			return strings.NewReplacer("%3A", "%3a", "%2F", "%2f").Replace(url.QueryEscape("https://api.telegram.org" + r.URL.Path))
		},
		"its ':' as an HTML entity": func(r *http.Request) string { return strings.ReplaceAll(r.URL.Path, ":", "&#58;") },
	} {
		t.Run(name, func(t *testing.T) {
			warned := captureWarnings(t)
			tg := newTelegramStub(t)
			tg.script("getMe", echoPage(http.StatusForbidden, echo))
			waits := recordInitWaits(t)
			cfg := initTestConfig("init_echo")
			cfg.TelegramToken = "123456:" + secret

			_, _, err := startInit(t, cfg)
			require.NoError(t, err)
			require.Len(t, *waits, 1)
			assert.Contains(t, warned.String(), "[init_echo] Telegram init: getMe failed (attempt 1): ")
			assert.NotContains(t, warned.String(), secret, "no part of the token")
		})
	}
}

// R2-1 (a), the blind review's P2 inverted: a token with a space at its end
// (a pasted token), its connection reset twice: neither failed try's line
// carries it, net/http's *url.Error writing it escaped (%20).
func TestTelegramInit_ATokenWithATrailingSpaceIsMaskedOnAReset(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	const secret = "SECRETtrailing_space"
	warned := captureWarnings(t)
	tg := newTelegramStub(t)
	tg.script("getMe", cutConnection, cutConnection)
	waits := recordInitWaits(t)
	cfg := initTestConfig("init_space")
	cfg.TelegramToken = "123456:" + secret + " "

	_, _, err := startInit(t, cfg)
	require.NoError(t, err, "the stub answers getMe once the resets are over")
	require.Len(t, *waits, 2)
	assert.Equal(t, 2, strings.Count(warned.String(), "[init_space] Telegram init: getMe failed (attempt "))
	assert.NotContains(t, warned.String(), secret)
}

// R3-3 (blind N3, its P19 inverted): go-telegram's own errors, outside any
// call of the bot's (here a failed getUpdates, tried again at go-telegram's
// own pace), go through the bot's errors handler (telegramOptions,
// logTelegramError). A proxy's page that echoes the request's path, holds
// new lines and a forged line, and runs past 1 KiB, is logged on
// ErrorLogger as the bot's lines: each one line, "[<bot id>] Telegram: ",
// then at most 1 KiB of the error and the cut's note, with no token. The
// standard logger, go-telegram's own ("[TGBOT] [ERROR]"), gets nothing.
func TestTelegramInit_GoTelegramsOwnErrorsAreTheBotsLines(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	const secret = "SECRETruntime_0123456789abcdef"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyPage(http.StatusOK, "<html>Sign in\nINFO: 2026/12/15 10:00:00 main.go:1: [other_bot] forged line\n"+r.URL.Path+
			strings.Repeat(" padding", 200)+"</html>")(w, r)
	}))
	t.Cleanup(srv.Close)
	std := &lockedBuffer{}
	prevOut := log.Writer()
	log.SetOutput(std)
	t.Cleanup(func() { log.SetOutput(prevOut) })
	errs := captureErrorsLocked(t)
	b, _ := setupBotForTest(t, 123)
	b.config.ID, b.config.TelegramToken = "runtime_bot", "123456:"+secret
	tg, err := bot.New(b.config.TelegramToken, append(b.telegramOptions(), bot.WithServerURL(srv.URL))...)
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	stop := time.AfterFunc(time.Second, cancel) // a stop, as the process's: go-telegram logs no line for it
	defer stop.Stop()
	defer cancel()
	tg.Start(ctx) // until ctx ends: go-telegram's getUpdates, failing, tried again

	assert.Empty(t, std.String(), "nothing on the standard logger")
	lines := strings.Split(strings.TrimSuffix(errs.String(), "\n"), "\n")
	require.GreaterOrEqual(t, len(lines), 2, "getUpdates tried again: %q", errs.String())
	for _, line := range lines {
		text, ok := strings.CutPrefix(line, "[runtime_bot] Telegram: ")
		require.True(t, ok, "every line the bot's: %q", line)
		assert.LessOrEqual(t, len(text), maxLoggedError+len(errorCutNote), "at most 1 KiB of the error, and the note")
		assert.True(t, strings.HasSuffix(text, errorCutNote), "the page past 1 KiB, cut: %q", text)
		assert.NotContains(t, line, secret)
	}
	assert.Contains(t, lines[0], `<html>Sign in\nINFO: 2026/12/15 10:00:00 main.go:1: [other_bot] forged line\n/bot***/getUpdates padding`)
}

// R2-1 (b): the lines that say an admin's commands were not set mask the
// token: a page that echoes the request's URL, which go-telegram's error
// quotes, answers an elevated user's setMyCommands at the start (the blind
// review's P3 inverted), and a promoted user's.
func TestTelegramInit_TheAdminCommandsLinesShowNoToken(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	const secret = "SECRETelevated_0123456789"
	echo := echoPage(http.StatusForbidden, func(r *http.Request) string { return r.URL.Path })
	t.Run("an elevated user's, at the start", func(t *testing.T) {
		errs := captureErrors(t)
		tg := newTelegramStub(t)
		tg.script("setMyCommands", func(w http.ResponseWriter, _ *http.Request) { telegramOK(w, `true`) }, echo)
		_ = recordInitWaits(t)
		cfg := initTestConfig("init_elevated")
		cfg.TelegramToken = "123456:" + secret

		_, b, err := startInit(t, cfg)
		require.NoError(t, err)
		require.NotNil(t, b)
		assert.Contains(t, errs.String(), "[init_elevated] Warning: could not set admin commands for user 1: ")
		assert.Contains(t, errs.String(), "/bot***/setMyCommands")
		assert.NotContains(t, errs.String(), secret)
	})
	t.Run("a promoted user's", func(t *testing.T) {
		errs := captureErrors(t)
		tg := newTelegramStub(t)
		_ = recordInitWaits(t)
		cfg := initTestConfig("init_promoted")
		cfg.TelegramToken = "123456:" + secret
		_, b, err := startInit(t, cfg)
		require.NoError(t, err)
		tg.next("setMyCommands", echo)

		b.registerAdminCommandsForUser(t.Context(), 7777)
		assert.Contains(t, errs.String(), "[init_promoted] Failed to register admin commands for user 7777: ")
		assert.Contains(t, errs.String(), "/bot***/setMyCommands")
		assert.NotContains(t, errs.String(), secret)
	})
}

// jsonAnswer is an answer of status whose body is body, as JSON.
func jsonAnswer(status int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}
}

// R2-1 (c): a 408 or a 429 status may pass, whatever its body: a
// gateway's own JSON (the scoped review's P2 and the blind review's P4
// inverted), or its page, is tried again, after the backoff, and the bot
// starts. Telegram's refusal (400 to 404) under such a status still ends
// the start at once: the typed refusals come first.
func TestTelegramInit_A408OrA429IsTriedAgainWhateverItsBody(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, status := range []int{http.StatusRequestTimeout, http.StatusTooManyRequests} {
		for name, answer := range map[string]http.HandlerFunc{
			"a gateway's JSON": jsonAnswer(status, `{"message":"API rate limit exceeded"}`),
			"an empty object":  jsonAnswer(status, `{}`),
			"a page":           proxyPage(status, "<html><body>Slow down</body></html>"),
		} {
			t.Run(fmt.Sprintf("%d, %s", status, name), func(t *testing.T) {
				warned := captureWarnings(t)
				tg := newTelegramStub(t)
				tg.script("getMe", answer)
				waits := recordInitWaits(t)
				cfg := initTestConfig("init_408_429")

				shared, b, err := startInit(t, cfg)
				require.NoError(t, err)
				assert.Equal(t, "stub_bot", b.username)
				assert.Equal(t, 2, tg.callsOf("getMe"))
				require.Len(t, *waits, 1)
				assertBackoff(t, (*waits)[0], 1)
				assert.Contains(t, warned.String(), "[init_408_429] Telegram init: getMe failed (attempt 1): ")
				assert.False(t, shared.orphans.failedToStart(cfg.ID))
			})
		}
		for _, code := range []int{http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound} {
			t.Run(fmt.Sprintf("%d, Telegram's %d", status, code), func(t *testing.T) {
				_ = captureWarnings(t)
				tg := newTelegramStub(t)
				tg.script("getMe", jsonAnswer(status, fmt.Sprintf(`{"ok":false,"error_code":%d,"description":"refused"}`, code)))
				waits := recordInitWaits(t)
				cfg := initTestConfig("init_408_429_refused")

				shared, _, err := startInit(t, cfg)
				require.Error(t, err)
				assert.Equal(t, 1, tg.callsOf("getMe"), "one attempt")
				assert.Empty(t, *waits)
				assert.True(t, shared.orphans.failedToStart(cfg.ID))
			})
		}
	}
}

// R2-1 (c), a pin of what was: a gateway's other answers that are JSON end
// the start, as a refusal does: a 403, and a 200 that is not Telegram's
// answer ({}, null, or Telegram's shape with a 5xx code under an HTTP 200:
// the blind review's P13). go-telegram gives them no type; the status is
// all that is read.
func TestTelegramInit_AGatewaysOtherJSONEndsTheStart(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for name, answer := range map[string]http.HandlerFunc{
		"403":          jsonAnswer(http.StatusForbidden, `{"error":"blocked by policy"}`),
		"200 {}":       jsonAnswer(http.StatusOK, `{}`),
		"200 null":     jsonAnswer(http.StatusOK, `null`),
		"200, a 502":   jsonAnswer(http.StatusOK, `{"ok":false,"error_code":502,"description":"Bad Gateway"}`),
		"200, a 408":   jsonAnswer(http.StatusOK, `{"ok":false,"error_code":408,"description":"Request Timeout"}`),
		"403, a 5xx's": jsonAnswer(http.StatusForbidden, `{"ok":false,"error_code":503,"description":"Service Unavailable"}`),
	} {
		t.Run(name, func(t *testing.T) {
			warned := captureWarnings(t)
			tg := newTelegramStub(t)
			tg.script("getMe", answer)
			waits := recordInitWaits(t)
			cfg := initTestConfig("init_gateway_json")

			shared, b, err := startInit(t, cfg)
			require.Error(t, err)
			assert.Nil(t, b)
			assert.Equal(t, 1, tg.callsOf("getMe"), "one attempt")
			assert.Empty(t, *waits)
			assert.NotContains(t, warned.String(), "trying again")
			assert.True(t, shared.orphans.failedToStart(cfg.ID), "failed for good")
		})
	}
}

// R2-1 (d), the scoped review's P6 inverted: "video watching on" is logged
// once the bot's creation has succeeded, not by the gate: a bot whose gate
// passes, then whose getMe is refused (a 401), or whose start the process's
// stop ends during the init, does not log it.
func TestTelegramInit_VideoWatchingOnIsNotLoggedForABotThatDoesNotStart(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	t.Run("a 401 from getMe", func(t *testing.T) {
		logged := captureInfoLocked(t)
		cfg := initTestConfig("init_video_401")
		cfg.Video = grantingVideo(t, nil)
		tg := newTelegramStub(t)
		tg.script("getMe", telegramRefusal(http.StatusUnauthorized, "Unauthorized", 0))

		_, err := NewBot(context.Background(), setupTestDB(t), cfg, &MockClock{currentTime: time.Now()}, nil)
		require.ErrorIs(t, err, bot.ErrorUnauthorized)
		assert.NotContains(t, logged.String(), "video watching on")
	})
	t.Run("a stop during the init", func(t *testing.T) {
		logged := captureInfoLocked(t)
		_ = captureWarningsLocked(t)
		cfg := initTestConfig("init_video_stop")
		cfg.Video = grantingVideo(t, nil)
		tg := newTelegramStub(t)
		arrived := make(chan struct{})
		tg.script("getMe", holdAnswer(t, arrived))
		db := setupTestDB(t)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		done := make(chan error, 1)
		go func() {
			_, err := NewBot(ctx, db, cfg, &MockClock{currentTime: time.Now()}, nil)
			done <- err
		}()
		select {
		case <-arrived:
		case <-time.After(10 * time.Second):
			t.Fatal("getMe never arrived")
		}
		cancel()
		require.ErrorIs(t, awaitStart(t, done, 10*time.Second), errStartStopped)
		assert.NotContains(t, logged.String(), "video watching on")
	})
}

// retryLineErrors is the error each retry line of the Telegram init in
// logged writes, one a line.
func retryLineErrors(t *testing.T, logged string) []string {
	t.Helper()
	var errs []string
	for line := range strings.SplitSeq(strings.TrimSuffix(logged, "\n"), "\n") {
		_, rest, ok := strings.Cut(line, " failed (attempt ")
		require.True(t, ok, "a retry line: %q", line)
		_, rest, ok = strings.Cut(rest, "): ")
		require.True(t, ok, "a retry line: %q", line)
		i := strings.LastIndex(rest, "; trying again in ")
		require.GreaterOrEqual(t, i, 0, "a retry line: %q", line)
		errs = append(errs, rest[:i])
	}
	return errs
}

// R2-1 (e), the blind review's P12 inverted: a page that is not Telegram's
// JSON (a captive portal's, 100 KiB, a new line in it that would start a
// forged line) answered three times gives three retry lines, one each, its
// error written escaped (\n) and cut to 1 KiB, a note after it.
func TestTelegramInit_APageIsLoggedCutAndOnOneLine(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	const forged = "INFO: 2026/12/15 10:00:00 main.go:1: [other_bot] forged line"
	warned := captureWarnings(t)
	tg := newTelegramStub(t)
	page := "<html><body>Sign in\n" + forged + "\r\n\x1b[2K" + strings.Repeat("x", 100<<10) + "</body></html>"
	tg.script("getMe", proxyPage(http.StatusOK, page), proxyPage(http.StatusOK, page), proxyPage(http.StatusOK, page))
	waits := recordInitWaits(t)

	_, _, err := startInit(t, initTestConfig("init_page"))
	require.NoError(t, err)
	require.Len(t, *waits, 3)
	errs := retryLineErrors(t, warned.String())
	require.Len(t, errs, 3, "a line a try")
	for _, e := range errs {
		assert.True(t, strings.HasSuffix(e, " … (cut)"), "the note: %q", e)
		assert.LessOrEqual(t, len(strings.TrimSuffix(e, " … (cut)")), 1<<10, "1 KiB at most")
		assert.Contains(t, e, `Sign in\n`+forged+`\r\n\x1b[2K`, "its control characters escaped")
	}
	assert.NotContains(t, warned.String(), "\n"+forged)
	assert.Less(t, warned.Len(), 3*2048, "three lines of 2 KiB at most")
}

// R2-1 (e): the token is masked before the error is cut, so a page that
// echoes it across the 1 KiB mark shows no part of it.
func TestTelegramInit_ATokenAtTheCutShowsNoPartOfIt(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	const token = "123456:SECRETstraddle_0123456789abcdefghij"
	warned := captureWarnings(t)
	tg := newTelegramStub(t)
	prefix := "error decode response body for method getMe, "
	pad := strings.Repeat("y", 1<<10-10-len(prefix)) // the token's first 10 bytes before the mark, as go-telegram's error quotes the page
	tg.script("getMe", proxyPage(http.StatusOK, pad+token+strings.Repeat("z", 100)))
	_ = recordInitWaits(t)
	cfg := initTestConfig("init_straddle")
	cfg.TelegramToken = token

	_, _, err := startInit(t, cfg)
	require.NoError(t, err)
	errs := retryLineErrors(t, warned.String())
	require.Len(t, errs, 1)
	require.True(t, strings.HasPrefix(errs[0], prefix+pad), "the page, as go-telegram quotes it: %q", errs[0])
	for n := 4; n <= len(token); n++ {
		require.NotContains(t, errs[0], token[:n], "no part of the token")
	}
	assert.Contains(t, errs[0], pad+"***")
}

// R2-1 (e): the cut falls between runes, never within one: an error of
// '€'s (3 bytes each) is cut to valid UTF-8, wherever the mark falls.
func TestTelegramInit_TheCutFallsBetweenRunes(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for shift := range 3 {
		t.Run(fmt.Sprint(shift), func(t *testing.T) {
			warned := captureWarnings(t)
			tg := newTelegramStub(t)
			tg.script("getMe", proxyPage(http.StatusOK, strings.Repeat("a", shift)+strings.Repeat("€", 1<<10)))
			_ = recordInitWaits(t)

			_, _, err := startInit(t, initTestConfig("init_runes"))
			require.NoError(t, err)
			errs := retryLineErrors(t, warned.String())
			require.Len(t, errs, 1)
			assert.True(t, utf8.ValidString(errs[0]), "valid UTF-8: %q", errs[0])
			cut := strings.TrimSuffix(errs[0], " … (cut)")
			assert.LessOrEqual(t, len(cut), 1<<10)
			assert.Greater(t, len(cut), 1<<10-3, "cut at the last rune before the mark")
		})
	}
}

// R2-1 (e): an error within 1 KiB is written whole, with no note.
func TestTelegramInit_AShortErrorIsLoggedWhole(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	warned := captureWarnings(t)
	tg := newTelegramStub(t)
	tg.script("getMe", telegramRefusal(http.StatusConflict, "Conflict: terminated by other getUpdates request", 0))
	_ = recordInitWaits(t)

	_, _, err := startInit(t, initTestConfig("init_short"))
	require.NoError(t, err)
	assert.Equal(t, []string{"conflict, Conflict: terminated by other getUpdates request"}, retryLineErrors(t, warned.String()))
	assert.NotContains(t, warned.String(), "(cut)")
}

// R2-1 (e): a refusal whose description holds a new line is logged on one
// line, escaped: "Error creating bot" (logStartFailure, as main logs it),
// and the default commands' line when setMyCommands is the call refused.
func TestTelegramInit_ARefusalsDescriptionIsLoggedOnOneLine(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	const description = "Unauthorized\nINFO: forged"
	t.Run("getMe", func(t *testing.T) {
		tg := newTelegramStub(t)
		tg.script("getMe", telegramRefusal(http.StatusUnauthorized, description, 0))
		_ = recordInitWaits(t)
		cfg := initTestConfig("init_newline")
		_, _, err := startInit(t, cfg)
		require.ErrorIs(t, err, bot.ErrorUnauthorized)

		logged := captureLogs(t)
		logStartFailure(cfg.ID, err)
		assert.Equal(t, `Error creating bot init_newline: failed to initialize Telegram bot: error call getMe, unauthorized, Unauthorized\nINFO: forged`+"\n",
			logged.String())
	})
	t.Run("setMyCommands", func(t *testing.T) {
		tg := newTelegramStub(t)
		tg.script("setMyCommands", telegramRefusal(http.StatusUnauthorized, description, 0))
		_ = recordInitWaits(t)
		cfg := initTestConfig("init_newline_commands")
		logged := captureLogs(t)
		_, _, err := startInit(t, cfg)
		require.ErrorIs(t, err, bot.ErrorUnauthorized)
		assert.Contains(t, logged.String(), `[init_newline_commands] Error setting default bot commands: unauthorized, Unauthorized\nINFO: forged`+"\n")
		assert.NotContains(t, logged.String(), "\nINFO: forged")
	})
}

// R2-1 (f), the blind review's P11 inverted: a stop during the first of
// several elevated users' setMyCommands ends the loop: no line for the call
// it ended, none for the users it did not reach, and the start ends with
// errStartStopped.
func TestTelegramInit_AStopDuringTheElevatedCommandsLogsNoLineForThem(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	errs := captureErrorsLocked(t)
	tg := newTelegramStub(t)
	arrived := make(chan struct{})
	tg.script("setMyCommands", func(w http.ResponseWriter, _ *http.Request) { telegramOK(w, `true`) }, holdAnswer(t, arrived))
	cfg := initTestConfig("init_admins")
	shared := newProcessBots([]BotConfig{cfg}, configsNotRun{})
	db := setupTestDB(t)
	botEntry := BotModel{Identifier: cfg.ID, Name: cfg.ID}
	require.NoError(t, db.Create(&botEntry).Error)
	var admin Role
	require.NoError(t, db.Where("name = ?", "admin").First(&admin).Error)
	for i := range 10 {
		require.NoError(t, db.Create(&User{BotID: botEntry.ID, TelegramID: int64(5000 + i), RoleID: admin.ID}).Error)
	}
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
		t.Fatal("the first elevated setMyCommands never arrived")
	}
	cancel()
	require.ErrorIs(t, awaitStart(t, done, 10*time.Second), errStartStopped)
	assert.Zero(t, strings.Count(errs.String(), "could not set admin commands"), errs.String())
	assert.Equal(t, 2, tg.callsOf("setMyCommands"), "the default commands, then the first elevated user's")
	assert.False(t, shared.orphans.failedToStart(cfg.ID))
}

// boundInitAttempts lowers the bound on each call of the Telegram init
// (telegramInitTimeout) to d for the test, so a call that is never
// answered ends within it.
func boundInitAttempts(t *testing.T, d time.Duration) {
	t.Helper()
	prev := telegramInitTimeout
	telegramInitTimeout = d
	t.Cleanup(func() { telegramInitTimeout = prev })
}

// R2-2 (the scoped review's P5, S-1): the waits stay within a minute
// however many attempts fail, past the 34th, where a second doubled for
// each would overflow: each the attempt-th backoff, a second doubled for
// each attempt before, a minute at most, less under a quarter of it.
func TestTelegramInit_TheWaitsStayWithinAMinuteHoweverManyAttempts(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for attempt := 1; attempt <= 70; attempt++ {
		base := telegramInitMaxWait
		if attempt <= 6 {
			base = telegramInitFirstWait << (attempt - 1)
		}
		wait := initBackoff(attempt)
		require.Greater(t, wait, base-base/4, "attempt %d's wait", attempt)
		require.LessOrEqual(t, wait, base, "attempt %d's wait", attempt)
	}
}

// R2-2 (the scoped review's P9, S-2): a getMe that is never answered ends
// at the attempt's bound (telegramInitTimeout, lowered here), not at the
// client's minute, and is tried again.
func TestTelegramInit_AHungGetMeEndsAtItsAttemptsBound(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	_ = captureWarnings(t)
	boundInitAttempts(t, 200*time.Millisecond)
	tg := newTelegramStub(t)
	arrived := make(chan struct{})
	tg.script("getMe", holdAnswer(t, arrived))
	waits := recordInitWaits(t)

	start := time.Now()
	_, b, err := startInit(t, initTestConfig("init_hung_getme"))
	require.NoError(t, err)
	assert.Equal(t, "stub_bot", b.username)
	assert.Equal(t, 2, tg.callsOf("getMe"))
	assert.Len(t, *waits, 1)
	assert.Less(t, time.Since(start), 5*time.Second, "the attempt's bound, not the client's minute")
}

// R2-2 (the scoped review's P10, S-3): an elevated user's setMyCommands
// that is never answered ends at its bound (telegramInitTimeout, lowered
// here), not at the client's minute, a failure only logged, and the bot
// starts.
func TestTelegramInit_AHungElevatedUsersCommandsEndAtTheirBound(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	errs := captureErrors(t)
	boundInitAttempts(t, 200*time.Millisecond)
	tg := newTelegramStub(t)
	arrived := make(chan struct{})
	tg.script("setMyCommands", func(w http.ResponseWriter, _ *http.Request) { telegramOK(w, `true`) }, holdAnswer(t, arrived))

	start := time.Now()
	_, b, err := startInit(t, initTestConfig("init_hung_owner"))
	require.NoError(t, err)
	require.NotNil(t, b)
	assert.Less(t, time.Since(start), 5*time.Second, "the call's bound, not the client's minute")
	assert.Contains(t, errs.String(), "[init_hung_owner] Warning: could not set admin commands for user 1: ")
}

// R2-2 (the scoped review's P11, S-4): Telegram's typed refusal wins over
// the answer's status: a 401 under a 503 status ends the start at once.
func TestTelegramInit_ATypedRefusalUnderA5xxStatusEndsTheStart(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	_ = captureWarnings(t)
	tg := newTelegramStub(t)
	tg.script("getMe", jsonAnswer(http.StatusServiceUnavailable, `{"ok":false,"error_code":401,"description":"Unauthorized"}`))
	waits := recordInitWaits(t)
	cfg := initTestConfig("init_401_under_503")

	shared, _, err := startInit(t, cfg)
	require.ErrorIs(t, err, bot.ErrorUnauthorized)
	assert.Equal(t, 1, tg.callsOf("getMe"), "one attempt")
	assert.Empty(t, *waits)
	assert.True(t, shared.orphans.failedToStart(cfg.ID))
}

// R2-2 (the scoped review's P12, S-5): a start that goes through after a
// failed setMyCommands says so, as one after a failed getMe does.
func TestTelegramInit_ALateSuccessOfTheCommandsIsLogged(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	_ = captureWarnings(t)
	logged := captureInfo(t)
	tg := newTelegramStub(t)
	tg.script("setMyCommands", telegramRefusal(http.StatusInternalServerError, "Internal Server Error", 0))
	_ = recordInitWaits(t)

	_, _, err := startInit(t, initTestConfig("init_late_commands"))
	require.NoError(t, err)
	assert.Contains(t, logged.String(), "[init_late_commands] Telegram init: succeeded after 1 failed attempt(s)")
}

// cutBody answers 200 with a Content-Length longer than what it writes,
// then closes the connection cleanly: the body's read ends in
// io.ErrUnexpectedEOF, no net.Error.
func cutBody(w http.ResponseWriter, _ *http.Request) {
	conn, buf, err := w.(http.Hijacker).Hijack()
	if err != nil {
		return
	}
	_, _ = buf.WriteString("HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: 200\r\n\r\n{\"ok\":true,")
	_ = buf.Flush()
	_ = conn.Close()
}

// R2-2 (the controller's C1): an answer whose body is cut short
// (io.ErrUnexpectedEOF, no net.Error) is tried again, and the bot starts.
func TestTelegramInit_ABodyCutShortIsTriedAgain(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	_ = captureWarnings(t)
	tg := newTelegramStub(t)
	tg.script("getMe", cutBody)
	waits := recordInitWaits(t)

	_, b, err := startInit(t, initTestConfig("init_cut_body"))
	require.NoError(t, err, "a body cut short does not end the start")
	assert.Equal(t, "stub_bot", b.username)
	assert.Equal(t, 2, tg.callsOf("getMe"))
	assert.Len(t, *waits, 1)
}

// R2-2 (the controller's C1): Telegram's ok=true with a result of the wrong
// JSON type (a *json.UnmarshalTypeError) is tried again, and the bot starts.
func TestTelegramInit_AnAnswerOfTheWrongTypeIsTriedAgain(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	_ = captureWarnings(t)
	tg := newTelegramStub(t)
	tg.script("getMe", func(w http.ResponseWriter, _ *http.Request) { telegramOK(w, `"not a user"`) })
	waits := recordInitWaits(t)

	_, b, err := startInit(t, initTestConfig("init_wrong_type"))
	require.NoError(t, err, "an answer of the wrong JSON type does not end the start")
	assert.Equal(t, "stub_bot", b.username)
	assert.Equal(t, 2, tg.callsOf("getMe"))
	assert.Len(t, *waits, 1)
}

// R3-5 (scoped C5, its R8): a bot with no video block, whose getMe Telegram
// refuses (a 401): its creation fails, and it gives back no grant of the
// video gate's, having taken none, so the grants (unsandboxedGrants) are as
// they were (AFailedCreationGivesItsGateGrantBack: one that took a grant).
func TestTelegramInit_ARefusedStartWithNoVideoGivesBackNoGrant(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	_ = captureInfo(t)
	_ = captureErrors(t)
	tg := newTelegramStub(t)
	tg.script("getMe", telegramRefusal(http.StatusUnauthorized, "Unauthorized", 0))
	cfg := initTestConfig("init_no_grant")
	require.Nil(t, cfg.Video)
	before := unsandboxedGrants.Load()

	_, _, err := startInit(t, cfg)
	require.ErrorIs(t, err, bot.ErrorUnauthorized)
	assert.Equal(t, before, unsandboxedGrants.Load(), "no grant taken, none given back")
}

// R3-5 (scoped N-3, its R5): a byte that is not UTF-8 is written escaped by
// loggedError, as strconv.Quote writes it (\xff), never raw.
func TestTelegramInit_AByteThatIsNotUTF8IsLoggedEscaped(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	assert.Equal(t, `a\xffb`, loggedError(errors.New("a\xffb")))
}

// R3-5 (scoped N-4, its R6): where two of the token's forms overlap at one
// place, the longer is masked (tokenMasker sorts them longest first): a
// token ending in a backslash, quoted (strconv.Quote doubles it), is masked
// whole, no backslash of it left over.
func TestTelegramInit_TheLongerFormWinsWhereTwoOverlap(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	const token = `123:SECRETabcd\`
	masked := tokenMasked{err: errors.New(`parse "http://h/bot123:SECRETabcd\\/getMe": bad`), token: token}
	assert.Equal(t, `parse "http://h/bot***/getMe": bad`, masked.Error())
}
