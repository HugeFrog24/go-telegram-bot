package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/go-telegram/bot"
)

// The Telegram init's calls (initTelegramBot) are tried again while their
// errors may pass (HC2-79): a bot whose getMe meets a dropped connection is
// not dropped for it, and the other bots of the process run on whatever one
// bot's init meets.
const (
	// telegramInitTimeout bounds each attempt of a call of the init: the five
	// seconds getMe always had, and as many for setMyCommands.
	telegramInitTimeout = 5 * time.Second
	// telegramInitFirstWait is the wait after a call's first failed attempt,
	// doubling after each one, up to telegramInitMaxWait (initBackoff).
	telegramInitFirstWait = time.Second
	telegramInitMaxWait   = time.Minute
)

// errStartStopped is a bot's creation that the process's stop ended while
// its Telegram init was being tried (initTelegramBot): the bot did not start,
// and is not marked as one whose start failed (processBots.newBot).
var errStartStopped = errors.New("the process stopped before the bot's Telegram init succeeded")

// The Telegram init's server and its wait between attempts: variables so
// that tests can stand a stub in for Telegram (bot.WithServerURL) and take
// the waits without waiting them out.
var (
	telegramInitOptions []bot.Option
	telegramInitWait    = waitUnlessStopped
)

// telegramInitCall makes call, the call of the Telegram init named method,
// until an attempt of it succeeds (initTelegramBot): each attempt within
// telegramInitTimeout, the client noting the HTTP status of its answer
// (answerStatusKey, telegramHTTP). An attempt that fails with an error that
// may pass (initRetryWait) is logged, with its number, its error and the
// wait, and tried again after that wait. It returns how many attempts
// failed, and nil once one succeeds, the error of the first that will not
// pass, or errStartStopped once ctx, the process's run, has ended, during an
// attempt or a wait. The bot's token is masked in what it logs and returns
// (tokenMasked).
func (b *Bot) telegramInitCall(ctx context.Context, method string, call func(context.Context) error) (failed int, err error) {
	for attempt := 1; ; attempt++ {
		var status atomic.Int64
		attemptCtx, cancel := context.WithTimeout(context.WithValue(ctx, answerStatusKey{}, &status), telegramInitTimeout)
		err := call(attemptCtx)
		cancel()
		switch {
		case err == nil:
			return failed, nil
		case ctx.Err() != nil:
			return failed, fmt.Errorf("%w (%s)", errStartStopped, method)
		}
		failed++
		masked := tokenMasked{err: err, token: b.config.TelegramToken}
		wait, passes := initRetryWait(err, int(status.Load()), attempt)
		if !passes {
			return failed, masked
		}
		WarnLogger.Printf("[%s] Telegram init: %s failed (attempt %d): %v; trying again in %v",
			b.config.ID, method, attempt, masked, wait.Round(time.Millisecond))
		if !telegramInitWait(ctx, wait) {
			return failed, fmt.Errorf("%w (%s)", errStartStopped, method)
		}
	}
}

// initRetryWait reports whether a call of the Telegram init whose attempt-th
// attempt failed with err, its answer's HTTP status being status (0 for no
// answer), may succeed if tried again, and how long to wait first
// (initBackoff, or a 429's retry_after where that is longer). go-telegram's
// typed errors (its errors.go) are told by errors.Is and errors.As, and a
// 5xx, which it gives no type, by status, never by an error's text. It may
// pass after:
//   - no answer, or one cut short: a network error, a net.Error in err's
//     chain (the client's *url.Error: a dial, DNS or TLS failure, a reset, a
//     refused redirect, the attempt's timeout; or a reset or a timeout as
//     the answer's body is read), or a body cut short (io.ErrUnexpectedEOF);
//   - an answer that is not Telegram's JSON, which go-telegram fails to
//     decode (a *json.SyntaxError or *json.UnmarshalTypeError in err's
//     chain): a proxy's or a gateway's page, whatever its status;
//   - an answer with an HTTP status of 500 or more: Telegram's ok=false with
//     a 5xx code, or a gateway's JSON;
//   - Telegram's 409 (bot.ErrorConflict), and its 429
//     (*bot.TooManyRequestsError), after its retry_after at least.
//
// Anything else will not pass, and ends the init: Telegram's 400, 401, 403
// and 404 (bot.ErrorBadRequest, ErrorUnauthorized, ErrorForbidden,
// ErrorNotFound: a bad token, or one revoked), its other codes, and a
// request that could not be made (a token that makes no URL, which net/url
// reports as a *url.Error of its own, "parse").
func initRetryWait(err error, status, attempt int) (time.Duration, bool) {
	var flood *bot.TooManyRequestsError
	var urlErr *url.Error
	var netErr net.Error
	var syntaxErr *json.SyntaxError
	var typeErr *json.UnmarshalTypeError
	switch {
	case errors.Is(err, bot.ErrorBadRequest), errors.Is(err, bot.ErrorUnauthorized), errors.Is(err, bot.ErrorForbidden),
		errors.Is(err, bot.ErrorNotFound):
		return 0, false
	case errors.As(err, &urlErr) && urlErr.Op == "parse":
		return 0, false
	case errors.As(err, &flood):
		return max(initBackoff(attempt), time.Duration(flood.RetryAfter)*time.Second), true
	case errors.Is(err, bot.ErrorConflict):
		return initBackoff(attempt), true
	case status >= http.StatusInternalServerError:
		return initBackoff(attempt), true
	case errors.As(err, &netErr), errors.Is(err, io.ErrUnexpectedEOF):
		return initBackoff(attempt), true
	case errors.As(err, &syntaxErr), errors.As(err, &typeErr):
		return initBackoff(attempt), true
	}
	return 0, false
}

// initBackoff is the wait after the attempt-th attempt of a call of the
// Telegram init failed: telegramInitFirstWait, doubling with each attempt,
// telegramInitMaxWait at most, less up to a quarter of it at random, so the
// bots of a process whose inits failed together do not all try again at once.
// The doubling stops at the 17th attempt, so that a long outage's count
// never overflows the shift; the cap has long held by then.
func initBackoff(attempt int) time.Duration {
	wait := min(telegramInitFirstWait<<min(attempt-1, 16), telegramInitMaxWait)
	return wait - rand.N(wait/4) // #nosec G404 -- a retry's jitter, no secret
}

// waitUnlessStopped waits d, and reports whether it did: false once ctx
// ends first.
func waitUnlessStopped(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// tokenMasked is err with the bot's token masked ("***") in its text, as it
// is written and as strconv.Quote writes it, for the errors go-telegram does
// not mask it in (it masks only a failed request's URL: its rawRequest): one
// that quotes an answer's body (a proxy's page may echo the request's URL),
// or a request that could not be made, whose URL net/url quotes. errors.Is
// and errors.As see err. token is never blank: go-telegram makes no client
// for a blank one (its New).
type tokenMasked struct {
	err   error
	token string
}

func (e tokenMasked) Error() string {
	quoted := strconv.Quote(e.token)
	return strings.NewReplacer(e.token, "***", quoted[1:len(quoted)-1], "***").Replace(e.err.Error())
}

func (e tokenMasked) Unwrap() error { return e.err }
