package main

import (
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

// HC2-76's pin: the wait before an upload is sent again is the one the
// SDK's retryDelay waited (anthropic-sdk-go v2.9.0): the answer's
// Retry-After-Ms, else its Retry-After, in seconds or as an HTTP date, none
// below 0; with neither, half a second doubling each time, 8 s at most, less
// up to a quarter at random.
func TestUploadRetry_TheWaitIsTheOneTheSDKWaited(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	answer := func(headers ...string) *http.Response {
		res := &http.Response{Header: http.Header{}}
		for i := 0; i+1 < len(headers); i += 2 {
			res.Header.Set(headers[i], headers[i+1])
		}
		return res
	}
	assert.Equal(t, 250*time.Millisecond, uploadRetryDelay(answer("Retry-After-Ms", "250", "Retry-After", "9"), 0), "Retry-After-Ms first")
	assert.Equal(t, 2*time.Second, uploadRetryDelay(answer("Retry-After-Ms", "soon", "Retry-After", "2"), 0), "Retry-After, in seconds, after an unreadable Retry-After-Ms")
	assert.Equal(t, 1500*time.Millisecond, uploadRetryDelay(answer("Retry-After", "1.5"), 1))
	assert.Zero(t, uploadRetryDelay(answer("Retry-After-Ms", "-40"), 0), "none below 0")
	at := time.Now().Add(30 * time.Second).UTC()
	assert.InDelta(t, float64(30*time.Second), float64(uploadRetryDelay(answer("Retry-After", at.Format(http.TimeFormat)), 0)), float64(2*time.Second), "an HTTP date")
	for n, want := range []time.Duration{500 * time.Millisecond, time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 8 * time.Second} {
		for _, res := range []*http.Response{nil, answer(), answer("Retry-After", "later")} {
			got := uploadRetryDelay(res, n)
			assert.LessOrEqual(t, got, want, "resend %d", n+1)
			assert.Greater(t, got, want*3/4, "resend %d", n+1)
		}
	}
}
