package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/go-telegram/bot"
)

// The Telegram init's calls (initTelegramBot) are tried again while their
// errors may pass (HC2-79): a bot whose getMe meets a dropped connection is
// not dropped for it, and the other bots of the process run on whatever one
// bot's init meets.
const (
	// telegramInitFirstWait is the wait after a call's first failed attempt,
	// doubling after each one, up to telegramInitMaxWait (initBackoff).
	telegramInitFirstWait = time.Second
	telegramInitMaxWait   = time.Minute
)

// errStartStopped is a bot's creation that the process's stop ended while
// its Telegram init was being tried (initTelegramBot), or before it, while
// its video gate ran (errGateStopped, resolveVideo): the bot did not
// start, and is not marked as one whose start failed (processBots.newBot).
var errStartStopped = errors.New("the process stopped before the bot's Telegram init succeeded")

// The Telegram init's server, its wait between attempts and its bound on
// each: variables so that tests can stand a stub in for Telegram
// (bot.WithServerURL), take the waits without waiting them out, and lower
// the bound.
var (
	telegramInitOptions []bot.Option
	telegramInitWait    = waitUnlessStopped
	// telegramInitTimeout bounds each attempt of a call of the init: the five
	// seconds getMe always had, and as many for setMyCommands (an elevated
	// user's, and a promoted one's, each call).
	telegramInitTimeout = 5 * time.Second
)

// telegramInitCall makes call, the call of the Telegram init named method,
// until an attempt of it succeeds (initTelegramBot): each attempt within
// telegramInitTimeout, the client noting the HTTP status of its answer
// (answerStatusKey, telegramHTTP). An attempt that fails with an error that
// may pass (initRetryWait) is logged, with its number, its error (the token
// masked, then escaped and cut to 1 KiB: loggedError) and the wait, and
// tried again after that wait. It returns how many attempts failed, and nil
// once one succeeds, the error of the first that will not pass, or
// errStartStopped once ctx, the process's run, has ended, during an attempt
// or a wait. The bot's token is masked in what it logs and returns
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
		WarnLogger.Printf("[%s] Telegram init: %s failed (attempt %d): %s; trying again in %v",
			b.config.ID, method, attempt, loggedError(masked), wait.Round(time.Millisecond))
		if !telegramInitWait(ctx, wait) {
			return failed, fmt.Errorf("%w (%s)", errStartStopped, method)
		}
	}
}

// initRetryWait reports whether a call of the Telegram init whose attempt-th
// attempt failed with err, its answer's HTTP status being status (0 for no
// answer), may succeed if tried again, and how long to wait first
// (initBackoff, or a 429's retry_after where that is longer). go-telegram's
// typed errors (its errors.go) are told by errors.Is and errors.As, and an
// answer it gives no type (a 5xx code, a gateway's JSON) by its HTTP status
// alone, never by an error's text. It may pass after:
//   - no answer, or one cut short: a network error, a net.Error in err's
//     chain (the client's *url.Error: a dial, DNS or TLS failure, a reset, a
//     refused redirect, the attempt's timeout; or a reset or a timeout as
//     the answer's body is read), or a body cut short (io.ErrUnexpectedEOF);
//   - an answer that is not Telegram's JSON, which go-telegram fails to
//     decode (a *json.SyntaxError or *json.UnmarshalTypeError in err's
//     chain): a proxy's or a gateway's page, whatever its status;
//   - an answer with an HTTP status of 500 or more, 408 or 429, whatever it
//     holds but Telegram's refusals (below): Telegram's ok=false with a 5xx
//     code, or a gateway's own JSON ({}, a message of its own);
//   - Telegram's 409 (bot.ErrorConflict), and its 429
//     (*bot.TooManyRequestsError), after its retry_after at least.
//
// Anything else will not pass, and ends the init: Telegram's 400, 401, 403
// and 404 (bot.ErrorBadRequest, ErrorUnauthorized, ErrorForbidden,
// ErrorNotFound: a bad token, or one revoked), told first, so under any
// status; its other codes, and a gateway's other JSON, under another status
// (a 403 of a gateway's; a 200 that is not Telegram's answer: {}, null, or
// Telegram's shape with a 5xx code); and a request that could not be made
// (a token that makes no URL, which net/url reports as a *url.Error of its
// own, "parse").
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
	case status >= http.StatusInternalServerError, status == http.StatusRequestTimeout, status == http.StatusTooManyRequests:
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

// tokenMasked is err with the bot's token masked ("***") in its text, and
// its secret part when long enough, in each form tokenMasker names, for the
// errors whose text can hold it past go-telegram's mask (which covers only
// a failed request's URL, and there only the token as written: its
// rawRequest): one that quotes an answer's body (a proxy's page may echo
// the request's URL, percent-encoded or not), or a request that could not
// be made, whose URL net/url quotes. The bot's Telegram client wraps each
// of its calls' errors in one (maskedTelegram), as the init wraps each of
// its own (telegramInitCall). A request sent that failed holds no path in
// the URL field of its *url.Error, and no part of a redirect's Location
// but its host, there or in the cause (telegramHTTP.Do); the cause may
// still quote what the answer held: net/http's "malformed HTTP status code
// %q" quotes the answer's status line, which a peer that echoes the
// request line fills with the request's path, the token in it, which this
// mask masks. errors.Is and errors.As see err. token is never blank:
// go-telegram makes no client for a blank one (its New).
type tokenMasked struct {
	err   error
	token string
}

func (e tokenMasked) Error() string {
	return tokenMasker(e.token).Replace(e.err.Error())
}

func (e tokenMasked) Unwrap() error { return e.err }

// minMaskedSecret is the fewest characters a token's secret part (what
// follows its first ':') holds for tokenMasker to mask it apart from the
// whole token: a shorter one ("123:abc") would mask the same letters
// wherever an error's text holds them. The whole token is masked whatever
// its length.
const minMaskedSecret = 8

// tokenMasker masks ("***") token, and its secret part when that is
// minMaskedSecret characters or more, each in five forms: as written; as
// strconv.Quote writes it (a URL that does not parse, which net/url
// quotes); as url.PathEscape and url.QueryEscape write it (a proxy's page
// that echoes the request's URL, or part of it, percent-encoded:
// "123%3ASECRET"); and as a request's URL writes it in its path
// (requestPathForm: a page that echoes the request's path as sent). It
// cannot mask a token a page writes in any other form: base64, case-folded,
// cut off (a prefix of the secret, as an echo cut short leaves it), split
// by a line wrap or by markup, its characters written as JSON's \u00XX
// escapes or as HTML entities, or percent-encoded whole (each byte, not
// only those url.PathEscape and url.QueryEscape escape). An empty form is
// never masked; a longer form is masked before one it holds.
func tokenMasker(token string) *strings.Replacer {
	parts := []string{token}
	if _, secret, ok := strings.Cut(token, ":"); ok && utf8.RuneCountInString(secret) >= minMaskedSecret {
		parts = append(parts, secret)
	}
	var forms []string
	for _, part := range parts {
		quoted := strconv.Quote(part)
		forms = append(forms, part, quoted[1:len(quoted)-1], url.PathEscape(part), url.QueryEscape(part), requestPathForm(part))
	}
	slices.SortFunc(forms, func(a, b string) int { return cmp.Or(cmp.Compare(len(b), len(a)), strings.Compare(a, b)) })
	var oldnew []string
	for _, form := range slices.Compact(forms) {
		if form != "" {
			oldnew = append(oldnew, form, "***")
		}
	}
	return strings.NewReplacer(oldnew...)
}

// requestPathForm is s as net/url writes it in the path of a request's URL
// (go-telegram's "<server>/bot<token>/<method>", as URL.String writes it,
// and as the request goes out): s as written, or, where s holds a
// character a URL's path escapes (a space, a non-ASCII letter, '"'),
// percent-encoded as that path writes it, which leaves '/', ';' and ','
// as they are (url.PathEscape does not). "" when s makes no URL.
func requestPathForm(s string) string {
	u, err := url.Parse("/bot" + s)
	if err != nil {
		return ""
	}
	return strings.TrimPrefix(u.String(), "/bot")
}

// maxLoggedError is the most of an error's text, in bytes, that a log line
// writes through loggedError: the Telegram init's (a proxy's page is quoted
// whole in go-telegram's error, its rawRequest, and every failed attempt is
// logged), go-telegram's own errors' (logTelegramError: each failed
// getUpdates, the same), each line that writes an error a call of the bot's
// Telegram client returned (maskedTelegram: a send's, the same), and each
// that writes an error a call of the Anthropic API returned, a model call's
// (fallBack's lines, its canary's among them) or the Files API's upload,
// delete or list (an API error quotes its answer's body), or one of
// ElevenLabs' (with debug_screening its error quotes its answer's body).
const maxLoggedError = 1 << 10

// errorCutNote follows an error's text that loggedError cut.
const errorCutNote = " … (cut)"

// loggedError is err's text as a log line of the Telegram init, of
// go-telegram's own errors (logTelegramError), of an error a call of the
// bot's Telegram client returned (maskedTelegram), or of one a call of the
// Anthropic API (a model call, the Files API's) or of ElevenLabs returned
// writes it, so that no page or body an answer brings can fill the log or
// forge a line of it: err's text as it is (a tokenMasked's, the token
// masked in it first), each rune of it that strconv.IsPrint does not take
// (a newline, a carriage return, a tab, ESC, U+2028, a byte that is not
// UTF-8) written as strconv.Quote writes it (\n, \r, \t, \x1b, \u2028,
// \xff), and that cut, at a rune, to maxLoggedError bytes at most,
// errorCutNote after it. A text within the bound is written whole, with no
// note.
func loggedError(err error) string {
	text := err.Error()
	var logged strings.Builder
	for i := 0; i < len(text); {
		r, size := utf8.DecodeRuneInString(text[i:])
		piece := text[i : i+size]
		if r == utf8.RuneError && size == 1 || !strconv.IsPrint(r) {
			quoted := strconv.Quote(piece)
			piece = quoted[1 : len(quoted)-1]
		}
		if logged.Len()+len(piece) > maxLoggedError {
			return logged.String() + errorCutNote
		}
		logged.WriteString(piece)
		i += size
	}
	return logged.String()
}
