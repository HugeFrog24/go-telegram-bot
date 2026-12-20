package main

import (
	"context"
	"io"
	"math/rand/v2"
	"net/http"
	"strconv"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2/option"
)

// An upload to the Files API is sent again by the bot itself, never by the
// Anthropic SDK's retries (HC2-76, blind H-B1 r4 #1c): the SDK sends the
// same request again, the same name with it, so an upload the Files API
// stored before its answer was lost could be stored twice under one journal
// entry's name, and the bot would record one of the two files, close the
// entry, and leave the other one named by no entry, which the reconcile
// never deletes. The bot sends each attempt under a name and a journal
// entry of its own (uploadItemImage), so each file the Files API may have
// stored is named by an entry of its own; it resends what the SDK would have
// resent, as often (uploadAttempts), after the wait the SDK would have
// waited (but a 2xx that names its file, a success whatever its
// x-should-retry says; a wait past what is left of the upload's time, which
// the SDK began and the deadline cut short, and the bot does not begin:
// waitToResend; and a request whose bearer credentials could not be
// fetched, which never reaches record, so the bot sends it no more, where
// the SDK would have sent it again). Nothing else sends an upload again
// once the Files API may have taken it (blind hc2h F4): the SDK's bearer
// auth resends one after a 401, for credentials it renews (OAuth,
// federation, a profile), and Go's HTTP transport one it wrote none of, or,
// over HTTP/2, one whose stream the server refused or never processed
// (recheckOnResend's doc says how often), none of which the Files API took.

// uploadAttempts is how many times uploadItemImage sends an upload at most:
// once, and twice again, as the SDK's own resends did (its MaxRetries 2).
const uploadAttempts = 3

// uploadAnswer is what one upload request came back with, as the SDK's
// send loop sees it with no resend left (anthropic-sdk-go v2.9.0,
// requestconfig.go's send): whether it reached record, the call's
// middleware, which the SDK runs as it hands the request to the HTTP client
// (sent: a request the SDK fails before that, as one it cannot build or
// fetch credentials for, never does; one that does may still leave no
// byte, its context already over), its answer (nil for none: a connection
// that failed, or dropped before the answer's status came), and whether
// reading that answer's body failed (a connection that dropped as it
// came). record notes all three; the SDK reads the body on the call's own
// goroutine, before the call returns.
type uploadAnswer struct {
	sent bool
	res  *http.Response
	cut  bool
}

// watch is the upload call's option that records a: its middleware.
func (a *uploadAnswer) watch() option.RequestOption {
	return option.WithMiddleware(a.record)
}

// record is the upload call's middleware (watch).
func (a *uploadAnswer) record(req *http.Request, next option.MiddlewareNext) (*http.Response, error) {
	a.sent = true
	res, err := next(req)
	a.res = res
	if res != nil && res.Body != nil {
		res.Body = &watchedBody{ReadCloser: res.Body, cut: &a.cut}
	}
	return res, err
}

// watchedBody is an answer's body that notes a read failing with anything
// but its end (cut), its end told as the SDK's io.ReadAll tells it.
type watchedBody struct {
	io.ReadCloser
	cut *bool
}

func (w *watchedBody) Read(p []byte) (int, error) {
	n, err := w.ReadCloser.Read(p)
	if err != nil && err != io.EOF {
		*w.cut = true
	}
	return n, err
}

// resend reports whether a failed upload may be sent again: as the SDK's
// send loop would have resent it (shouldRetry, shouldRetryDroppedBody), a
// request that got no answer, or an answer whose x-should-retry header says
// "true"; with no such header, one cut short, or a 408, 409, 429 or any
// status from 500. A "false" there is never resent, even cut short; nor is
// a request that was never sent, nor any other answer.
func (a *uploadAnswer) resend() bool {
	switch {
	case !a.sent:
		return false
	case a.res == nil:
		return true
	}
	switch a.res.Header.Get("x-should-retry") {
	case "true":
		return true
	case "false":
		return false
	}
	s := a.res.StatusCode
	return a.cut || s == http.StatusRequestTimeout || s == http.StatusConflict || s == http.StatusTooManyRequests ||
		s >= http.StatusInternalServerError
}

// refused reports whether the Files API turned the upload down outright, so
// it stored nothing: an answer with a status of 400 to 499 other than 408
// and 409 (a 429 among them). Any other failure may have stored a file.
func (a *uploadAnswer) refused() bool {
	if a.res == nil {
		return false
	}
	s := a.res.StatusCode
	return s >= http.StatusBadRequest && s < http.StatusInternalServerError &&
		s != http.StatusRequestTimeout && s != http.StatusConflict
}

// uploadRetryDelay is how long an upload answered res (nil for no answer)
// waits before it is sent again for the (n+1)th time, as the SDK's
// retryDelay reckons it: the Retry-After-Ms the answer names, or else its
// Retry-After (seconds, or an HTTP date); with neither, half a second,
// doubling each time, 8 s at most, less up to a quarter of it at random.
func uploadRetryDelay(res *http.Response, n int) time.Duration {
	if res != nil {
		if ms, err := strconv.ParseFloat(res.Header.Get("Retry-After-Ms"), 64); err == nil {
			return max(0, time.Duration(ms*float64(time.Millisecond)))
		}
		if after := res.Header.Get("Retry-After"); after != "" {
			if s, err := strconv.ParseFloat(after, 64); err == nil {
				return max(0, time.Duration(s*float64(time.Second)))
			}
			if at, err := time.Parse(time.RFC1123, after); err == nil {
				return max(0, time.Until(at))
			}
		}
	}
	delay := min(500*time.Millisecond<<min(n, 4), 8*time.Second)
	return delay - rand.N(delay/4) // #nosec G404 -- a resend's jitter, no secret
}

// waitToResend waits wait before an upload is sent again, and reports
// whether it may be: not once ctx, the upload's own, has ended, nor when
// what is left of it is no more than wait, which it then does not wait.
func waitToResend(ctx context.Context, wait time.Duration) bool {
	if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) <= wait {
		return false
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
