package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/go-telegram/bot"
)

// Every message the bot writes into a chat, but for its progress notes
// (status.go), a reply's drafts (draft.go) and a voice reply's audio
// (sendVoiceReply), which go out on their own, goes out through
// deliverText, or deliverTurnText, its form for a part of a turn's reply
// and for a notice: a turn's reply in segments, its final message after a
// draft, a stopped partial, an error reply, a sticker's answer, a voice
// note's text fallback, and a notice. It splits the text to Telegram's
// limit and rides out flood control within a bound, and it tells its
// caller what reached the user, so that only that is recorded (H1).
const (
	// telegramMessageLimit is the text cap of sendMessage and
	// sendMessageDraft: "1-4096 characters after entities parsing". The Bot
	// API does not say what it counts; the bot counts UTF-16 code units, as
	// Telegram's entity offsets do. That is the stricter reading: a text of
	// at most 4096 units holds at most 4096 code points.
	telegramMessageLimit = 4096
	// sendAttempts is how often one message is sent at most: once, and again
	// after each 429 whose retry_after the delivery can still wait.
	sendAttempts = 3
	// floodWaitBudget is the most one delivery waits on 429s in all, over
	// all its messages, so a flooded chat cannot hold the conversation's
	// turn for long: Telegram's own guidance is about a message per second
	// per chat, and 20 a minute in a group. Each send attempt is bounded by
	// the Telegram client's own request timeout.
	floodWaitBudget = 30 * time.Second
)

// floodBudget is what one delivery may still wait on 429s.
type floodBudget struct{ left time.Duration }

func newFloodBudget() *floodBudget { return &floodBudget{left: floodWaitBudget} }

// retryAfter is how long a 429 asks the bot to wait before it sends again
// (ResponseParameters.retry_after, at least a second), and whether err is
// one.
func retryAfter(err error) (time.Duration, bool) {
	var tooMany *bot.TooManyRequestsError
	if !errors.As(err, &tooMany) {
		return 0, false
	}
	return max(time.Duration(tooMany.RetryAfter)*time.Second, time.Second), true
}

// withFloodRetries runs send, and runs it again once a 429's retry_after has
// passed: at most sendAttempts times in all, and only while budget can still
// wait that long. Any other failure is final: a send that failed otherwise
// may still have gone out, and is never repeated. ctx ends a wait. maybe
// reports whether the send's last failure may have reached Telegram all the
// same (mayHaveReached), as the trace of its request tells (sendTraced).
func (b *Bot) withFloodRetries(ctx context.Context, budget *floodBudget, send func(ctx context.Context) (int, error)) (id int, maybe bool, err error) {
	for attempt := 1; ; attempt++ {
		var seen sendTrace
		id, seen, err = sendTraced(ctx, send)
		wait, flooded := retryAfter(err)
		if !flooded || attempt >= sendAttempts || wait > budget.left {
			return id, err != nil && mayHaveReached(err, seen), err
		}
		budget.left -= wait
		InfoLogger.Printf("[%s] flood control: sending again in %v (attempt %d of %d)", b.config.ID, wait, attempt+1, sendAttempts)
		select {
		case <-b.floodAfter(wait):
		case <-ctx.Done():
			return id, false, err // a 429: Telegram did not take it
		}
	}
}

// sendTrace is what the trace of a send's request saw (sendTraced):
// whether the transport's last attempt at it wrote it out whole (wrote), and
// the HTTP status of the answer it got, 0 for none (status).
type sendTrace struct {
	wrote  bool
	status int
}

// answerStatusKey is the context key under which a send asks the Telegram
// client for the HTTP status of its answer (telegramHTTP).
type answerStatusKey struct{}

// sendTraced runs send on ctx with a trace of its HTTP request. A request is
// written out whole once httptrace's WroteRequest says so with no error,
// and, on a connection that counts what is written to it (countWrites), once
// bytes left on it after the attempt got it (GotConn): WroteRequest fires as
// soon as the request is in the transport's buffer, before its flush (blind
// H-A r2 #1). Until then Telegram cannot have it, as a request cut short is
// no request to it. Each of the transport's own attempts (a retry on a new
// connection once a pooled one failed with nothing written, an HTTP/2 retry)
// gets its connection afresh (GetConn), and starts unwritten and uncounted:
// what counts is what the last attempt wrote (ruling R-e), on its own
// connection. The Telegram client notes the HTTP status of the answer on
// the context (telegramHTTP).
func sendTraced(ctx context.Context, send func(ctx context.Context) (int, error)) (id int, seen sendTrace, err error) {
	var wrote atomic.Bool
	var status, before atomic.Int64
	var conn atomic.Pointer[countedConn]
	traced := httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		GetConn: func(string) { // each attempt starts unwritten, its connection not counted yet
			wrote.Store(false)
			conn.Store(nil)
		},
		GotConn: func(info httptrace.GotConnInfo) {
			if c := countedOf(info.Conn); c != nil {
				before.Store(c.written.Load())
				conn.Store(c)
			}
		},
		WroteRequest: func(info httptrace.WroteRequestInfo) {
			if info.Err == nil {
				wrote.Store(true)
			}
		},
	})
	id, err = send(context.WithValue(traced, answerStatusKey{}, &status))
	seen = sendTrace{wrote: wrote.Load(), status: int(status.Load())}
	if c := conn.Load(); c != nil && c.written.Load() == before.Load() {
		seen.wrote = false // not a byte left on the connection: the request was never flushed
	}
	return id, seen, err
}

// countedConn is a connection that counts the bytes written to it: what of
// a request left the bot (sendTraced). Bytes of other requests on the same
// connection (HTTP/2) count too, so a request may count as written when it
// was not, never the other way.
type countedConn struct {
	net.Conn
	written atomic.Int64
}

func (c *countedConn) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	c.written.Add(int64(n))
	return n, err
}

// connLayers bounds how many layers countedOf looks through.
const connLayers = 8

// countedOf is the countedConn conn is, or the one under it, through the
// layers that name the connection under them (NetConn): TLS, and TLS in TLS
// behind an https:// proxy (blind H-A r3 #3); nil when none.
func countedOf(conn net.Conn) *countedConn {
	for range connLayers {
		switch c := conn.(type) {
		case *countedConn:
			return c
		case interface{ NetConn() net.Conn }:
			conn = c.NetConn()
		default:
			return nil
		}
	}
	return nil
}

// countWrites is base, if it is an *http.Transport, as a copy of it whose
// connections count the bytes written to them (countedConn); any other
// round tripper as it is.
func countWrites(base http.RoundTripper) http.RoundTripper {
	t, ok := base.(*http.Transport)
	if !ok {
		return base
	}
	t = t.Clone()
	dial := t.DialContext
	if dial == nil {
		dial = (&net.Dialer{}).DialContext
	}
	t.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		c, err := dial(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		return &countedConn{Conn: c}, nil
	}
	return t
}

// telegramHTTP is the HTTP client the bot gives go-telegram, for every
// request of its to Telegram, the init's and those after the start: client,
// which follows no redirect (refuseRedirect), and which tells a send that
// asks (answerStatusKey) the HTTP status of its answer, which go-telegram
// does not report when the answer is not Telegram's JSON (a proxy's or a
// gateway's page). The *url.Error a failed request returns names only the
// request's scheme and host, and no part of a redirect's Location but the
// host refuseRedirect names, whether the Location parses or not (Do).
type telegramHTTP struct {
	client *http.Client
	// answered, when set, is told of every answer (the bot notes its Date:
	// noteAnswerDate).
	answered func(*http.Response)
}

// Do sends req on c.client. The URL of the *url.Error it returns, if any,
// is cut to req's scheme and host ("https://api.telegram.org"): no path,
// which holds the bot's token, no query and no fragment. net/http quotes
// the request's URL there, or, for a redirect refused, the redirect's
// target, whose query a captive portal may fill with the request's URL,
// the token in it written in a form no mask knows (base64). A redirect
// whose Location does not parse, which net/http fails before its
// CheckRedirect (refuseRedirect) sees it, quoting the Location in the
// error's cause, is refused all the same: that cause gives way to
// errLocationUnparsed (locationCut), which names no part of it. The
// *url.Error itself, its Op and the rest of its chain are left as they
// are: errors.Is and errors.As see what they saw (mayHaveReached,
// initRetryWait), and a refused redirect, its Location parsing or not, as
// errRedirectRefused.
func (c telegramHTTP) Do(req *http.Request) (*http.Response, error) {
	resp, err := c.client.Do(req) // #nosec G704 -- go-telegram's own request, to the Bot API server it was built for
	if status, ok := req.Context().Value(answerStatusKey{}).(*atomic.Int64); ok && resp != nil {
		status.Store(int64(resp.StatusCode))
	}
	if c.answered != nil && resp != nil {
		c.answered(resp)
	}
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		urlErr.URL = (&url.URL{Scheme: req.URL.Scheme, Host: req.URL.Host}).String()
		urlErr.Err = locationCut(urlErr.Err)
	}
	return resp, err
}

// locationUnparsed is how net/http's client begins the cause of the
// *url.Error it returns for a redirect whose Location does not parse
// ("failed to parse Location header %q: %v", the Location quoted: its
// client.go), so that locationCut can tell it. A Go whose text differs
// fails TestDelivery_NetHTTPsTextForALocationThatDoesNotParse.
const locationUnparsed = "failed to parse Location header"

// errLocationUnparsed is the cause of the *url.Error of a redirect whose
// Location does not parse, in place of net/http's (locationCut): refused,
// as refuseRedirect refuses one that parses, and naming no part of it.
var errLocationUnparsed = fmt.Errorf("%w: to a Location that does not parse", errRedirectRefused)

// locationCut is cause, the cause of a request's *url.Error, or
// errLocationUnparsed in its place when it is net/http's for a redirect
// whose Location does not parse (locationUnparsed), which quotes the
// Location: a captive portal's may hold the request's URL, the token in
// it, in a form no mask knows (base64). A Location that parses is refused
// by refuseRedirect, which names its host alone. net/http follows only a
// 301, 302, 303, 307 or 308 with a Location: a 300, 304, 305 or 306, a 307
// or 308 whose body cannot be sent again, and any 3xx with no Location are
// no redirect to it, and it returns each as the request's answer, its
// Location, if any, never parsed: possibly delivered (mayHaveReached).
func locationCut(cause error) error {
	if cause != nil && strings.HasPrefix(cause.Error(), locationUnparsed) {
		return errLocationUnparsed
	}
	return cause
}

// mayHaveReached reports whether a send that failed with err, its request's
// trace having seen seen, may have reached the user all the same (ruling
// R-e, which refines R-b). When it is unclear whether Telegram processed
// it, it counts as delivered: a duplicate answer is worse than a reply the
// user can ask for again.
//
// Not delivered:
//   - Telegram's ok=false with a 4xx code: go-telegram's typed errors (400,
//     401, 403, 404, 409, a 429, a migration), and its "error response from
//     telegram" with any other 4xx code;
//   - an answer not in Telegram's JSON, or in JSON with no error code (a
//     gateway's own), with a 4xx status: a proxy or a gateway refused it;
//   - an answer that redirects it, its Location parsing or not
//     (refuseRedirect, locationCut: errRedirectRefused);
//   - a failure on the write side of the socket (a write-side *net.OpError
//     in its chain, as a socket's failed write and TLS keep it): the
//     request's bytes did not all leave the bot, also on a fresh connection,
//     which the transport never retries;
//   - anything before the request was out (wrote false): a refusal of the
//     bot's own, which sends no request (a stopped connection), a dial, DNS
//     or TLS failure, a context that ended first, and a request not a byte
//     of which left the bot's connection, whatever the failure that
//     followed.
//
// Possibly delivered: Telegram's ok=false with a 5xx code, an answer not in
// its JSON, or with no error code, with a 5xx, a 2xx or a 3xx status that
// net/http does not follow (a 300, 304, 305 or 306, a 307 or 308 whose body
// cannot be sent again, and any 3xx with no Location: no redirect to it,
// locationCut), and any other failure once the request was out: a timeout,
// or a connection dropped while waiting for the answer.
func mayHaveReached(err error, seen sendTrace) bool {
	if telegramRefused(err) || errors.Is(err, errRedirectRefused) {
		return false
	}
	// An ok=false with no error code is not Telegram's: a gateway's JSON,
	// whose HTTP status tells (scoped H-A r3 F2).
	if code, ok := telegramErrorCode(err); ok && code != 0 {
		return !clientError(code)
	}
	if seen.status != 0 {
		return !clientError(seen.status)
	}
	var op *net.OpError
	if errors.As(err, &op) && op.Op == "write" {
		return false
	}
	return seen.wrote
}

// telegramRefused reports whether err is one of go-telegram's typed errors
// for Telegram's answer that it did not do what it was asked (ok=false),
// each of them a 4xx.
func telegramRefused(err error) bool {
	var flood *bot.TooManyRequestsError
	var migrate *bot.MigrateError
	for _, refusal := range []error{bot.ErrorForbidden, bot.ErrorBadRequest, bot.ErrorUnauthorized, bot.ErrorNotFound, bot.ErrorConflict} {
		if errors.Is(err, refusal) {
			return true
		}
	}
	return errors.As(err, &flood) || errors.As(err, &migrate)
}

// telegramAnswered is how go-telegram's error for Telegram's ok=false with
// a code it has no type for begins: "error response from telegram for
// method <method>, <code> <description>".
const telegramAnswered = "error response from telegram for method "

// telegramErrorCode is the error_code of Telegram's ok=false answer that err
// is go-telegram's untyped error for. Only the start of the error is read,
// which go-telegram writes itself, so an answer that is not Telegram's JSON,
// whose body go-telegram's decode error quotes, cannot pass for one.
func telegramErrorCode(err error) (int, bool) {
	rest, ok := strings.CutPrefix(err.Error(), telegramAnswered)
	if !ok {
		return 0, false
	}
	if _, rest, ok = strings.Cut(rest, ", "); !ok {
		return 0, false
	}
	digits, _, _ := strings.Cut(rest, " ")
	code, convErr := strconv.Atoi(digits)
	return code, convErr == nil
}

// clientError reports whether HTTP status code is a 4xx.
func clientError(code int) bool { return code >= 400 && code < 500 }

// textChunk is one piece of a text split to a limit: its text, trimmed, and
// the byte offset in the whole text just past it.
type textChunk struct {
	text string
	end  int
}

// splitText splits text into pieces of at most limit units, as size counts
// them per rune (cutPieces), and leaves out every piece Telegram would
// refuse as empty (emptyToTelegram): an empty message would cut the reply
// short (blind H-A #2, r2 #3, r3 #1). Only a whole piece is left out, one of
// blanks alone, as a run of blanks longer than a message makes; what of
// such characters stands next to other text is kept, as it may mean
// something there (a flag's tag characters, a direction mark, a joiner;
// blind H-A r3 #2). A text of blanks has no piece.
func splitText(text string, limit int, size func(rune) int) []textChunk {
	return slices.DeleteFunc(cutPieces(text, limit, size), func(c textChunk) bool { return emptyToTelegram(c.text) })
}

// cutPieces cuts text into pieces of at most limit units, as size counts
// them per rune, preferring paragraph breaks, then line breaks, then spaces,
// and cutting between runes only when a piece has none of them. Pieces are
// trimmed of ordinary whitespace (unicode.IsSpace, as strings.TrimSpace
// trims) on both sides alike, and of nothing else; none is "".
func cutPieces(text string, limit int, size func(rune) int) []textChunk {
	var out []textChunk
	start := 0
	for {
		// Skip the whitespace a cut left at the front, so offsets stay exact.
		rest := text[start:]
		start += len(rest) - len(strings.TrimLeftFunc(rest, unicode.IsSpace))
		rest = text[start:]
		if rest == "" {
			return out
		}
		cut := len(rest)
		if off := prefixWithin(rest, limit, size); off < len(rest) {
			cut = -1
			for _, sep := range []string{"\n\n", "\n", " "} {
				if i := strings.LastIndex(rest[:off], sep); i > 0 {
					cut = i
					break
				}
			}
			if cut < 0 {
				cut = max(off, len(firstRune(rest))) // a piece holds at least one rune
			}
		}
		// rest starts past every space, so the piece holds at least its
		// first rune.
		piece := strings.TrimRightFunc(rest[:cut], unicode.IsSpace)
		out = append(out, textChunk{text: piece, end: start + len(piece)})
		start += cut
	}
}

// emptyToTelegram reports whether Telegram would refuse s as a message's text
// for being empty: every rune of it is blank to it (telegramBlank).
func emptyToTelegram(s string) bool {
	return !strings.ContainsFunc(s, func(r rune) bool { return !telegramBlank(r) })
}

// telegramBlank reports whether r is a blank to Telegram, of which a
// message cannot be made alone (emptyToTelegram): one strings.TrimSpace
// knows (unicode.IsSpace), or one Telegram counts as empty. The Bot API
// server, through TDLib's fix_formatted_text (td/telegram/MessageEntity.cpp),
// first cleans a message's text (clean_input_string, td/telegram/misc.cpp):
// it makes the C0 controls but the line feed spaces, and drops U+000D,
// U+2028-U+202E and the vertical lines U+030A, U+0333 and U+033F; then it
// refuses what is_empty_string (misc.cpp) calls empty, which takes as
// spaces U+1680, U+180E, U+2000-U+200A, U+202F, U+205F, U+2800, U+3000,
// U+FFFC and the tags U+E0000-U+E007F, trims the ASCII blanks, and skips
// U+200B-U+200F, U+FEFF and U+00A0: a text of nothing else is empty (blind
// H-A r3 #1).
func telegramBlank(r rune) bool {
	switch {
	case unicode.IsSpace(r), r >= 0 && r <= 0x20, r == 0x030A, r == 0x0333, r == 0x033F, r == 0x180E,
		r >= 0x200B && r <= 0x200F, r >= 0x2028 && r <= 0x202E, r == 0x2800, r == 0xFEFF, r == 0xFFFC:
		return true
	}
	return r >= 0xE0000 && r <= 0xE007F
}

// prefixWithin is the byte length of the longest prefix of s whose runes add
// up to at most limit units, as size counts them.
func prefixWithin(s string, limit int, size func(rune) int) int {
	units := 0
	for i, r := range s {
		if units += size(r); units > limit {
			return i
		}
	}
	return len(s)
}

// firstRune is s's first rune, as a string.
func firstRune(s string) string {
	_, n := utf8.DecodeRuneInString(s)
	return s[:n]
}

// utf16Units is how many UTF-16 code units r takes: what Telegram's limit
// counts (telegramMessageLimit).
func utf16Units(r rune) int {
	if r >= 0x10000 {
		return 2
	}
	return 1
}

// oneUnit counts every rune as one: what a limit in characters counts.
func oneUnit(rune) int { return 1 }

// telegramChunks is text split into messages Telegram accepts.
func telegramChunks(text string) []textChunk {
	return splitText(text, telegramMessageLimit, utf16Units)
}

// clampToTelegram is text cut to what one Telegram message holds: a draft
// shows the start of a reply that grew past it.
func clampToTelegram(text string) string {
	return text[:prefixWithin(text, telegramMessageLimit, utf16Units)]
}

// delivered is what of a text reached the user: the text of the messages
// that went out, as far as they reached into it, and their Telegram ids;
// whether a message of it was lost on the way, after which nothing more of
// the reply may go out but an error reply (lost; ruling R-d); and whether a
// message of it may have reached the user with no id (maybe: its send failed
// once its request was out, mayHaveReached).
type delivered struct {
	text  string
	ids   []int
	lost  bool
	maybe bool
}

// deliverText sends text to the target as one message, or as few as
// Telegram's limit allows (telegramChunks), each sent again after a 429
// within budget (withFloodRetries). It stops at the first message that
// fails, as what follows a lost part would read as if nothing were missing,
// and returns what went out before it, lost, with that failure; a message
// whose send failed once its request was out counts as gone out
// (mayHaveReached), with no id.
func (b *Bot) deliverText(ctx context.Context, to replyTarget, text string, budget *floodBudget) (delivered, error) {
	return b.deliverTurnText(ctx, nil, nil, to, text, budget)
}

// deliverTurnText is deliverText for a part of turn's reply: before each
// message it checks the turn, and once a clear stopped it (cancelClear),
// the rest does not go out (errStaleReply), whatever context the reply goes
// out on (scoped H-A F4). Each message that went out under an id is noted
// as the turn's as soon as its send returns (noteSending, R3-2), and as
// notice's, a notice's registration until its row records it (I-7). A nil
// turn is no turn's, a nil notice no notice's.
func (b *Bot) deliverTurnText(ctx context.Context, turn *chatTurn, notice *noticeIDs, to replyTarget, text string, budget *floodBudget) (delivered, error) {
	var out delivered
	for _, chunk := range telegramChunks(text) {
		if turn != nil && b.clearedTurn(turn) {
			return out, errStaleReply
		}
		id, maybe, err := b.withFloodRetries(ctx, budget, func(ctx context.Context) (int, error) { return b.sendSegment(ctx, to, chunk.text) })
		if err != nil {
			out.lost = true
			if maybe {
				WarnLogger.Printf("[%s] a message to chat %v may have reached it before its send failed (%s): it counts as sent (R-b)",
					b.config.ID, to.conv(), loggedError(err))
				out.text = strings.TrimSpace(text[:chunk.end])
				out.maybe = true
			}
			return out, err
		}
		out.text = strings.TrimSpace(text[:chunk.end])
		if id != 0 {
			out.ids = append(out.ids, id)
			b.noteSending(turn, notice, id)
		}
	}
	return out, nil
}

// noteSending records message id, just sent, as one of turn's reply's
// while the part it belongs to is still being sent (sendingIDs), and as one
// notice, a Business notice's registration (noticeIDsSending), has gone out
// as until its row records it (I-7), under turnsMu, taken alone: a deletion
// of it meanwhile is of the bot's own message (runningSentIDs, R3-2;
// noticeSentIDs). A nil turn is no turn's, a nil notice no notice's.
func (b *Bot) noteSending(turn *chatTurn, notice *noticeIDs, id int) {
	if turn == nil && notice == nil {
		return
	}
	b.turnsMu.Lock()
	defer b.turnsMu.Unlock()
	if turn != nil {
		turn.sendingIDs = append(turn.sendingIDs, id)
	}
	if notice != nil {
		notice.ids = append(notice.ids, id)
	}
}

// sendReply sends text as part of turn's reply (deliverTurnText), of kind,
// as sendClaimed does.
func (b *Bot) sendReply(ctx context.Context, turn *chatTurn, to replyTarget, text string, kind replyKind) (delivered, error) {
	return b.sendClaimed(turn, kind, func(budget *floodBudget) (delivered, error) {
		return b.deliverTurnText(ctx, turn, nil, to, text, budget)
	})
}

// sendClaimed is how every part of a turn's reply, of kind, goes out: once
// the turn may send it (claimReply), send sends it within the turn's flood
// budget, and what went out is noted on the turn (noteSent). Once a part was
// lost, no later part goes out (errDeliveryBroken): the user would read the
// rest as if nothing were missing; but for an error reply, which says that
// something is (ruling R-d). A nil turn is a delivery of its own, with a
// budget of its own.
func (b *Bot) sendClaimed(turn *chatTurn, kind replyKind, send func(budget *floodBudget) (delivered, error)) (delivered, error) {
	if err := b.claimReply(turn, kind); err != nil {
		return delivered{}, err
	}
	budget := newFloodBudget()
	if turn != nil {
		budget = &turn.flood
	}
	got, err := send(budget)
	b.noteSent(turn, got)
	return got, err
}

// recordDelivered files what of turn's reply reached the user (noteSent) as
// its reply, where its context ended (recordTurnReply).
//
// A reply none of which went out is filed nowhere and answers nothing: the
// messages the turn covered stay unanswered, in memory and in their rows,
// and the conversation's next turn answers them. That is the work collected
// behind this turn, which runs once it ends (it wants a later message), or
// else the turn of the next message the user sends, whose context holds them
// unanswered, and whose reply answers them too. The bot does not ask the
// model again by itself: a delivery that failed past its flood retries
// failed for good (the bot blocked, the chat gone, its connection disabled,
// Telegram down), and a rerun now would most likely fail too, at the cost of
// another model call.
func (b *Bot) recordDelivered(turn *chatTurn, k convKey) {
	text := b.replySent(turn).text
	if text == "" {
		if !b.clearedTurn(turn) {
			InfoLogger.Printf("[%s] turn %d for chat %v: no part of its reply reached the user; what it answers stays unanswered",
				b.config.ID, turn.seq, k)
		}
		return
	}
	if _, err := b.recordTurnReply(turn, k, text); err != nil && !errors.Is(err, errStaleReply) {
		ErrorLogger.Printf("Error recording assistant turn: %v", err)
	}
}
