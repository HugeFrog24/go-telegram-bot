package main

import (
	"bytes"
	"context"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// HC2-76 (blind H-B1 r4 #1c): the Anthropic SDK sent a failed upload again
// as it was, its name with it, so a file the Files API stored before its
// answer was lost could be stored twice under one name: the bot recorded the
// file whose answer came, closed the entry, and left the other named by no
// entry, which the reconcile never deletes (and, with retention_days 0, which
// never expires). The bot now sends an upload again itself (uploadItemImage),
// each attempt under a name and a journal entry of its own, the SDK's
// resends off; it resends what the SDK resent, as often, after the wait the
// SDK waited.

// sendsAtMost is how many times an upload is sent at most: once, and twice
// again, as the SDK's MaxRetries 2 sent it (uploadAttempts).
const sendsAtMost = 3

// uploadFront is how filesFront answers one upload: with answer, after the
// Files API behind it stored the upload (stored: the answer lost), or with
// the upload never passed on (the Files API refused it, or never got it).
type uploadFront struct {
	stored bool
	answer func(w http.ResponseWriter)
}

// postedUpload is an upload filesFront got: its name, and when it came.
type postedUpload struct {
	name string
	at   time.Time
}

// filesFront serves files' Files API from a server of its own, which
// answers the first uploads itself, one front each, in order; files answers
// the uploads after those, and every other call. posts is every upload it
// got, in order.
func filesFront(t *testing.T, files *filesListing, fronts ...uploadFront) (base string, posts func() []postedUpload) {
	t.Helper()
	target, err := url.Parse(files.serve(t))
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(target)
	var mu sync.Mutex
	var posted []postedUpload
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "/v1/files") {
			proxy.ServeHTTP(w, r)
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusTeapot)
			return
		}
		mu.Lock()
		n := len(posted)
		posted = append(posted, postedUpload{name: multipartFileName(t, r.Header.Get("Content-Type"), body), at: time.Now()})
		mu.Unlock()
		r.Body, r.ContentLength = io.NopCloser(bytes.NewReader(body)), int64(len(body))
		if n >= len(fronts) {
			proxy.ServeHTTP(w, r)
			return
		}
		if fronts[n].stored {
			out, err := http.NewRequest(r.Method, target.String()+r.URL.Path, bytes.NewReader(body))
			if err != nil {
				http.Error(w, err.Error(), http.StatusTeapot)
				return
			}
			out.Header = r.Header.Clone()
			res, err := http.DefaultTransport.RoundTrip(out)
			if err != nil {
				http.Error(w, err.Error(), http.StatusTeapot)
				return
			}
			_, _ = io.Copy(io.Discard, res.Body)
			_ = res.Body.Close()
		}
		fronts[n].answer(w)
	}))
	t.Cleanup(srv.Close)
	return srv.URL, func() []postedUpload {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(posted)
	}
}

// multipartFileName is the name of the file an upload's multipart body
// (body, of contentType) carries.
func multipartFileName(t *testing.T, contentType string, body []byte) string {
	_, params, err := mime.ParseMediaType(contentType)
	if err != nil {
		t.Errorf("an upload's content type %q: %v", contentType, err)
		return ""
	}
	parts := multipart.NewReader(bytes.NewReader(body), params["boundary"])
	for {
		part, err := parts.NextPart()
		if err != nil {
			t.Errorf("an upload with no file: %v", err)
			return ""
		}
		if part.FormName() == "file" {
			return part.FileName()
		}
	}
}

// answerStatus is an uploadFront's answer: status, with the headers given
// (name, value, ...), and an API error's body.
func answerStatus(status int, headers ...string) func(w http.ResponseWriter) {
	return func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "application/json")
		for i := 0; i+1 < len(headers); i += 2 {
			w.Header().Set(headers[i], headers[i+1])
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{"type":"error","error":{"type":"api_error","message":"an upload front's answer"}}`))
	}
}

// answerCut is an uploadFront's answer: a 200 whose body is cut short, the
// connection dropped as it comes.
func answerCut(w http.ResponseWriter) {
	conn, buf, err := w.(http.Hijacker).Hijack()
	if err != nil {
		return
	}
	_, _ = buf.WriteString("HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: 400\r\n\r\n{\"id\":")
	_ = buf.Flush()
	_ = conn.Close()
}

// frontsOf is n uploadFronts alike.
func frontsOf(n int, front uploadFront) []uploadFront {
	out := make([]uploadFront, n)
	for i := range out {
		out[i] = front
	}
	return out
}

// frontedUploadBot is a bot whose Files API is files, behind a filesFront
// with fronts, through the client production builds (anthropicOptions: the
// SDK's own resends on, MaxRetries 2), its uploads stored 2 hours before its
// clock (past the reconcile's grace).
func frontedUploadBot(t *testing.T, files *filesListing, fronts ...uploadFront) (*Bot, func() []postedUpload) {
	t.Helper()
	b := reconcileBot(t, files)
	_ = captureInfo(t)
	_ = captureErrors(t)
	files.mu.Lock()
	files.uploadedAt = b.clock.Now().Add(-2 * time.Hour)
	files.mu.Unlock()
	base, posts := filesFront(t, files, fronts...)
	b.anthropicClient = anthropic.NewClient(append(anthropicOptions(b.config), option.WithBaseURL(base), option.WithAPIKey("test"))...)
	return b, posts
}

// itemUpload uploads one photo of customer's (message 7) through
// uploadItemImage, live asked as live says (nil: always live).
func itemUpload(b *Bot, live func() error) (string, error) {
	if live == nil {
		live = func() error { return nil }
	}
	return b.uploadItemImage(context.Background(), Message{ChatID: customer.ID}, 7, []byte("jpeg"), live)
}

// filesHeld is what files holds now.
func filesHeld(files *filesListing) []listedFile {
	files.mu.Lock()
	defer files.mu.Unlock()
	return slices.Clone(files.files)
}

// postedNames is the names of posts, in order.
func postedNames(posts []postedUpload) []string {
	var names []string
	for _, p := range posts {
		names = append(names, p.name)
	}
	return names
}

// HC2-76's red, after a store whose answer is lost: the upload goes again,
// under a name of its own, and its first file, which no message records, is
// named by an open entry, so the reconcile deletes it; no entry is left open.
func assertNoUnjournaledFile(t *testing.T, answer func(w http.ResponseWriter)) {
	t.Helper()
	files := &filesListing{}
	b, posts := frontedUploadBot(t, files, uploadFront{stored: true, answer: answer})

	fileID, err := itemUpload(b, nil)
	require.NoError(t, err, "sent again, and stored")
	holdUpload(t, b, chatKey(customer.ID), "the photo's row", fileID)
	b.closeJournal([]string{fileID}) // as recordMediaRow does
	stored := filesHeld(files)
	b.reconcileUploads(context.Background())

	t.Logf("posted %v; stored %+v; recorded %s; reconcile deleted %v", postedNames(posts()), stored, fileID, files.deletes())
	require.Len(t, stored, 2, "two files stored")
	assert.NotEqual(t, stored[0].name, stored[1].name, "each stored file has a name of its own")
	var orphan listedFile
	for _, f := range stored {
		if f.id != fileID {
			orphan = f
		}
	}
	assert.Equal(t, []string{orphan.id}, files.deletes(), "the file no message holds is reconciled, and only it")
	assert.Empty(t, journalNames(t, b), "no entry left open")
}

// HC2-76's red (the digest's probe, TestDigestH_HC76_A500AfterTheStore-
// LeavesNoUnjournaledFile): a 5xx after the store (a gateway's, or the API's
// own). At 333fd50 the SDK sent the same name again: two files of one name,
// the first named by no entry, never reconciled.
func TestUploadRetry_A500AfterTheStoreLeavesNoUnjournaledFile(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	assertNoUnjournaledFile(t, answerStatus(http.StatusInternalServerError, "Retry-After-Ms", "1"))
}

// HC2-76's red (the digest's TestDigestH_HC76_ADropped200LeavesNoUnjournaled-
// File): a 200 whose body is cut (the connection drops as the answer comes),
// which the SDK counted as a lost connection and sent again.
func TestUploadRetry_ADropped200LeavesNoUnjournaledFile(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	assertNoUnjournaledFile(t, answerCut)
}

// answerNone is an uploadFront's answer: none, the connection dropped
// before its status comes.
func answerNone(w http.ResponseWriter) {
	conn, _, err := w.(http.Hijacker).Hijack()
	if err != nil {
		return
	}
	_ = conn.Close()
}

// HC2-76: no answer at all after the store (the connection drops before the
// answer's status comes), which the SDK counted as a lost connection and
// sent again under the same name: the bot sends it again under a name of
// its own (uploadAnswer's resend: no answer).
func TestUploadRetry_NoAnswerAfterTheStoreLeavesNoUnjournaledFile(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	assertNoUnjournaledFile(t, answerNone)
}

// HC2-76: a 400 (the Files API refusing the upload outright: it stored
// nothing) is not sent again, and its entry is closed at once: no entry
// waits for a file that cannot exist. At 333fd50 the entry stayed open.
func TestUploadRetry_A400IsNotSentAgainAndItsEntryIsClosed(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	files := &filesListing{}
	b, posts := frontedUploadBot(t, files, frontsOf(sendsAtMost, uploadFront{answer: answerStatus(http.StatusBadRequest)})...)

	_, err := itemUpload(b, nil)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "anthropic files upload: ", "the attempt's error, wrapped as ever")
	assert.Contains(t, err.Error(), "400")
	assert.Len(t, posts(), 1, "not sent again")
	assert.Empty(t, journalNames(t, b), "its entry closed")
}

// HC2-76: a 429 (the Files API's rate limit: it stored nothing) is sent
// again after the wait its Retry-After names, under a name and an entry of
// its own: two uploads of two names; the 429's entry is closed at once, and
// the second's is the one its file is recorded with. At 333fd50 the SDK sent
// the same name twice.
func TestUploadRetry_A429ThenASuccessMakesTwoUploadsUnderTwoNames(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	files := &filesListing{}
	b, posts := frontedUploadBot(t, files, uploadFront{answer: answerStatus(http.StatusTooManyRequests, "Retry-After", "1")})

	fileID, err := itemUpload(b, nil)

	require.NoError(t, err)
	sent := posts()
	require.Len(t, sent, 2, "sent again once")
	assert.NotEqual(t, sent[0].name, sent[1].name, "under a name of its own")
	assert.GreaterOrEqual(t, sent[1].at.Sub(sent[0].at), 900*time.Millisecond, "after the second its Retry-After names")
	assert.Equal(t, []string{sent[1].name}, journalNames(t, b), "the 429's entry closed at once; the second's open until its file is recorded")
	stored := filesHeld(files)
	require.Len(t, stored, 1)
	assert.Equal(t, fileID, stored[0].id)
	b.closeJournal([]string{fileID})
	assert.Empty(t, journalNames(t, b), "the second's entry is the one its file is recorded with")
}

// HC2-76: live refusing as a resend's entry is written (a clear, or a
// deletion, took the item meanwhile) ends the upload there: that attempt's
// entry is closed, nothing more is sent, and the refusal is returned as it
// is, so the caller's errors.Is holds (errItemDeleted); the first attempt's
// entry, whose upload a 500 answered, stays open for the reconcile.
func TestUploadRetry_LiveRefusingBeforeAResendEndsTheUpload(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	files := &filesListing{}
	b, posts := frontedUploadBot(t, files, frontsOf(sendsAtMost, uploadFront{answer: answerStatus(http.StatusInternalServerError, "Retry-After-Ms", "1")})...)
	asked := 0

	_, err := itemUpload(b, func() error {
		asked++
		if asked > 1 {
			return errItemDeleted
		}
		return nil
	})

	assert.Same(t, errItemDeleted, err, "the refusal, as it is")
	assert.ErrorIs(t, err, errPhotoCleared)
	assert.Equal(t, 2, asked, "asked once for each attempt's entry")
	sent := posts()
	require.Len(t, sent, 1, "nothing sent after the refusal")
	assert.Equal(t, []string{sent[0].name}, journalNames(t, b), "the refused attempt's entry closed; the 500's open")
}

// HC2-76: a Retry-After past what is left of the upload's 2 minutes ends
// the upload at once, with that attempt's error, waiting for nothing: a
// resend could not go out in time. At 333fd50 the SDK waited out the 2
// minutes.
func TestUploadRetry_ARetryAfterPastTheTimeLeftEndsTheUploadAtOnce(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	files := &filesListing{}
	b, posts := frontedUploadBot(t, files, frontsOf(sendsAtMost, uploadFront{answer: answerStatus(http.StatusServiceUnavailable, "Retry-After", "300")})...)
	type result struct {
		err  error
		took time.Duration
	}
	done := make(chan result, 1)
	go func() {
		start := time.Now()
		_, err := itemUpload(b, nil)
		done <- result{err, time.Since(start)}
	}()

	var r result
	select {
	case r = <-done:
	case <-time.After(10 * time.Second): // bounded: the test fails on what it finds, never hangs
		t.Fatal("the upload waited for its Retry-After")
	}

	require.Error(t, r.err)
	assert.Contains(t, r.err.Error(), "503")
	assert.Less(t, r.took, 5*time.Second, "no wait")
	assert.Len(t, posts(), 1, "not sent again")
	assert.Len(t, journalNames(t, b), 1, "its entry stays open: a 503 may follow a store")
}

// HC2-76: each name is sent once: two attempts whose answers a 500 lost
// (each stored, Retry-After-Ms 1) and a third that succeeds are three
// uploads under three names, each a file of its own named by an entry of
// its own. At 333fd50 the SDK sent the one name three times.
func TestUploadRetry_EachNameIsSentOnce(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	files := &filesListing{}
	b, posts := frontedUploadBot(t, files, frontsOf(2, uploadFront{stored: true, answer: answerStatus(http.StatusInternalServerError, "Retry-After-Ms", "1")})...)

	fileID, err := itemUpload(b, nil)

	require.NoError(t, err)
	names := postedNames(posts())
	require.Len(t, names, 3)
	seen := map[string]int{}
	for _, name := range names {
		seen[name]++
	}
	for name, n := range seen {
		assert.Equal(t, 1, n, "%s sent once", name)
	}
	assert.Len(t, seen, 3, "three names")
	stored := filesHeld(files)
	require.Len(t, stored, 3)
	assert.ElementsMatch(t, names, []string{stored[0].name, stored[1].name, stored[2].name})
	assert.ElementsMatch(t, names, journalNames(t, b), "each attempt's entry open: two for the reconcile, one until its file is recorded")
	assert.Contains(t, []string{stored[0].id, stored[1].id, stored[2].id}, fileID)
}

// HC2-76: three attempts each stored and each answered with a 500 fail the
// upload, with the last attempt's error, and leave three entries open, each
// naming one of the three files: once past its grace, the reconcile deletes
// each, and closes its entry. At 333fd50 one entry named three files of one
// name, and the reconcile deleted only the oldest.
func TestUploadRetry_ThreeFailedAttemptsLeaveAnEntryForEachFile(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	files := &filesListing{}
	b, posts := frontedUploadBot(t, files, frontsOf(sendsAtMost+1, uploadFront{stored: true, answer: answerStatus(http.StatusInternalServerError, "Retry-After-Ms", "1")})...)

	_, err := itemUpload(b, nil)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "anthropic files upload: ")
	assert.Contains(t, err.Error(), "500")
	names := postedNames(posts())
	assert.Len(t, names, sendsAtMost, "sent three times, no more")
	stored := filesHeld(files)
	var storedNames, ids []string
	for _, f := range stored {
		storedNames, ids = append(storedNames, f.name), append(ids, f.id)
	}
	assert.ElementsMatch(t, names, storedNames, "each stored once, under its own name")
	assert.ElementsMatch(t, names, journalNames(t, b), "an open entry for each")

	assert.Equal(t, len(stored), b.reconcileUploads(context.Background()))
	assert.ElementsMatch(t, ids, files.deletes(), "the reconcile deletes each")
	assert.Empty(t, journalNames(t, b), "and closes each entry")
}

// HC2-76: an answer's x-should-retry header decides, as it did for the SDK:
// a 400 whose header says "true" is sent again (its entry closed at once,
// as a 400 stored nothing), a 500 whose header says "false" is not (its
// entry left open, as a 500 may follow a store). At 333fd50 the SDK sent the
// 400's name again.
func TestUploadRetry_TheAnswersXShouldRetryDecides(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	t.Run("a 400 that says true", func(t *testing.T) {
		files := &filesListing{}
		b, posts := frontedUploadBot(t, files, uploadFront{answer: answerStatus(http.StatusBadRequest, "x-should-retry", "true", "Retry-After-Ms", "1")})

		fileID, err := itemUpload(b, nil)

		require.NoError(t, err)
		sent := posts()
		require.Len(t, sent, 2, "sent again")
		assert.NotEqual(t, sent[0].name, sent[1].name)
		assert.Equal(t, []string{sent[1].name}, journalNames(t, b), "the 400's entry closed")
		assert.NotEmpty(t, fileID)
	})
	t.Run("a 500 that says false", func(t *testing.T) {
		files := &filesListing{}
		b, posts := frontedUploadBot(t, files, frontsOf(sendsAtMost, uploadFront{answer: answerStatus(http.StatusInternalServerError, "x-should-retry", "false")})...)

		_, err := itemUpload(b, nil)

		require.Error(t, err)
		sent := posts()
		require.Len(t, sent, 1, "not sent again")
		assert.Equal(t, []string{sent[0].name}, journalNames(t, b), "its entry open")
	})
}

// An upload the SDK fails before sending it (here, a base URL it cannot
// parse, which fails before the SDK's send loop) got no answer, as a
// dropped connection gets none, but is not sent again: the SDK never resent
// a request it failed before that loop. One it fails inside the loop before
// sending it, as one whose bearer credentials cannot be fetched, the SDK
// would resend, and the bot does not (upload_retry.go's header). Its one
// entry stays, as every failed attempt's but a refused one's does.
func TestUploadRetry_AnUploadNeverSentIsNotSentAgain(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	files := &filesListing{}
	b, posts := frontedUploadBot(t, files)
	b.anthropicClient = anthropic.NewClient(append(anthropicOptions(b.config), option.WithBaseURL("http://[::1"), option.WithAPIKey("test"))...)

	_, err := itemUpload(b, nil)

	require.Error(t, err)
	assert.Empty(t, posts(), "nothing reached the Files API")
	assert.Len(t, journalNames(t, b), 1, "one attempt, and its entry")
}

// answerBody is an uploadFront's answer: status, with body, as JSON, and the
// headers given (name, value, ...).
func answerBody(status int, body string, headers ...string) func(w http.ResponseWriter) {
	return func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "application/json")
		for i := 0; i+1 < len(headers); i += 2 {
			w.Header().Set(headers[i], headers[i+1])
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}
}

// Blind hc2h F1 (the walk's "200 {} after the store" and "200 id of the
// wrong type after the store"): a 2xx answer that names no file, its id
// absent, empty, or no JSON string (the SDK reads {"id":5} as "5"), after
// the Files API stored the upload, is a failed attempt: nothing is
// recorded, and its entry stays open, so the reconcile deletes the file
// stored under its name. It is sent again only as a 2xx whose body fails to
// decode is: when its x-should-retry says "true" (the last case). At 2add94f
// the bot recorded "" or "5", which closed the one entry that named the
// stored file: no stored file may be left that no message holds and no
// entry names.
func TestUploadRetry_A2xxThatNamesNoFileIsAFailedAttempt(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, c := range []struct{ name, body string }{
		{"no id", `{}`},
		{"an id of the wrong type", `{"id":5,"type":"file"}`},
		{"an empty id", `{"id":"","type":"file"}`},
	} {
		t.Run(c.name, func(t *testing.T) {
			files := &filesListing{}
			b, posts := frontedUploadBot(t, files, uploadFront{stored: true, answer: answerBody(http.StatusOK, c.body)})

			fileID, err := itemUpload(b, nil)
			if err == nil { // recorded on its row, as recordMediaRow records a success
				holdUpload(t, b, chatKey(customer.ID), "the photo's row", fileID)
				b.closeJournal([]string{fileID})
			}
			stored := filesHeld(files)
			b.reconcileUploads(context.Background())

			t.Logf("posted %v; stored %+v; returned %q, %v; reconcile deleted %v", postedNames(posts()), stored, fileID, err, files.deletes())
			require.Len(t, stored, 1, "the upload stored")
			assert.Empty(t, filesHeld(files), "no stored file left that no message holds: its entry named it, and the reconcile deleted it")
			assert.Equal(t, []string{stored[0].id}, files.deletes())
			assert.Empty(t, journalNames(t, b), "its entry closed by the reconcile")
			require.Error(t, err, "a failed attempt")
			assert.Contains(t, err.Error(), "anthropic files upload: ", "wrapped as the call's other errors")
			assert.Empty(t, fileID)
			assert.Len(t, posts(), 1, "not sent again")
		})
	}
	// No answer body at all (null): its id is absent too.
	t.Run("no body", func(t *testing.T) {
		files := &filesListing{}
		b, posts := frontedUploadBot(t, files, uploadFront{stored: true, answer: answerBody(http.StatusOK, `null`)})

		var err error
		assert.NotPanics(t, func() { _, err = itemUpload(b, nil) }, "a failed attempt, not a panic")

		require.Error(t, err)
		assert.Contains(t, err.Error(), "anthropic files upload: ")
		sent := posts()
		require.Len(t, sent, 1, "not sent again")
		assert.Equal(t, []string{sent[0].name}, journalNames(t, b), "its entry open, for the reconcile")
	})
	// An answer's x-should-retry decides, as for any failed attempt: one that
	// says "true" is sent again under a name of its own, and the first
	// attempt's entry, open, has its file reconciled.
	t.Run("no id, and x-should-retry true", func(t *testing.T) {
		assertNoUnjournaledFile(t, answerBody(http.StatusOK, `{}`, "x-should-retry", "true", "Retry-After-Ms", "1"))
	})
}

// A 2xx answer's file id is taken whatever its form, as long as it is a
// JSON string, not empty (blind hc2h F1's fix makes no rule of its form: a
// change of the Files API's id format must not fail every upload): one
// with no file_ prefix lands, and its entry is the one its record closes.
func TestUploadRetry_AFileIDOfAnyFormIsRecorded(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	files := &filesListing{}
	b, posts := frontedUploadBot(t, files, uploadFront{answer: answerBody(http.StatusOK,
		`{"id":"9f2c-upload.7","type":"file","filename":"x.jpg","mime_type":"image/jpeg","size_bytes":4,"created_at":"2026-12-15T00:00:00Z","downloadable":false}`)})

	fileID, err := itemUpload(b, nil)

	require.NoError(t, err)
	assert.Equal(t, "9f2c-upload.7", fileID)
	sent := posts()
	require.Len(t, sent, 1)
	assert.Equal(t, []string{sent[0].name}, journalNames(t, b), "its entry open until its file is recorded")
	b.closeJournal([]string{fileID})
	assert.Empty(t, journalNames(t, b), "its entry is the one its record closes")
}

// The scoped hc2h S2 (the controller's F-H1): a 409 after the store (a
// conflict the API may have met after it took the upload) is sent again
// under a name of its own, and the first attempt's entry is left open, as
// a 409 may follow a store, so the reconcile deletes the file it stored.
func TestUploadRetry_A409AfterTheStoreLeavesNoUnjournaledFile(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	assertNoUnjournaledFile(t, answerStatus(http.StatusConflict, "Retry-After-Ms", "1"))
}

// The scoped hc2h S2: the same for a 408 (the API gave up waiting for the
// request, which it may have taken by then).
func TestUploadRetry_A408AfterTheStoreLeavesNoUnjournaledFile(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	assertNoUnjournaledFile(t, answerStatus(http.StatusRequestTimeout, "Retry-After-Ms", "1"))
}

// The scoped hc2h S3: each attempt's answer is its own. A first attempt
// whose answer was cut short, after the store, is sent again (after the
// backoff, half a second at most), and the resend's 400 is not sent a third
// time: the cut attempt's entry stays open, the 400's is closed.
func TestUploadRetry_ACutAnswerThenA400IsNotSentAThirdTime(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	files := &filesListing{}
	b, posts := frontedUploadBot(t, files,
		uploadFront{stored: true, answer: answerCut},
		uploadFront{answer: answerStatus(http.StatusBadRequest)})

	_, err := itemUpload(b, nil)

	require.Error(t, err, "the 400 ends the upload")
	assert.Contains(t, err.Error(), "400")
	sent := posts()
	require.Len(t, sent, 2, "the 400 is not sent again")
	assert.Equal(t, []string{sent[0].name}, journalNames(t, b), "the cut attempt's entry open, the 400's closed")
}

// The scoped hc2h S3: the last attempt's failure is returned at once, with
// no wait for a resend that is never made, even one its answer asks for and
// that would fit (a Retry-After of 30 s, the first two answers' waits a
// millisecond each). Bounded, so as not to wait out a wait to prove there
// was none: the upload must be back within 15 s, and is, at once, when
// right; one that waited after its last attempt fails the test at the 15 s,
// before its 30 s are out.
func TestUploadRetry_TheLastAttemptsFailureIsReturnedWithoutAWait(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	files := &filesListing{}
	b, posts := frontedUploadBot(t, files,
		uploadFront{answer: answerStatus(http.StatusServiceUnavailable, "Retry-After-Ms", "1")},
		uploadFront{answer: answerStatus(http.StatusServiceUnavailable, "Retry-After-Ms", "1")},
		uploadFront{answer: answerStatus(http.StatusServiceUnavailable, "Retry-After", "30")})
	done := make(chan error, 1)
	start := time.Now()
	go func() {
		_, err := itemUpload(b, nil)
		done <- err
	}()

	select {
	case err := <-done:
		require.Error(t, err)
		assert.Contains(t, err.Error(), "503")
	case <-time.After(15 * time.Second): // bounded: fails on what it finds, never hangs
		t.Fatal("the upload waited after its last attempt")
	}
	assert.Less(t, time.Since(start), 10*time.Second, "no wait after the last attempt")
	assert.Len(t, posts(), 3, "three attempts")
}
