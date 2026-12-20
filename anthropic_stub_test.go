package main

import (
	"errors"
	"fmt"
	"net/http"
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

// stubReport is a testing.TB for a test helper's own test (the Anthropic
// stubs', requireJobsFree's): it records what the helper reports with
// Errorf, where a *testing.T would fail, and passes the rest (Name, Helper,
// Cleanup) to the test it wraps.
type stubReport struct {
	testing.TB
	mu     sync.Mutex
	errors []string
}

func (r *stubReport) Errorf(format string, args ...any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.errors = append(r.errors, fmt.Sprintf(format, args...))
}

// reported is what the helper reported so far.
func (r *stubReport) reported() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.errors...)
}

// I-10 (HC2-82): a messages request to a stub made with no stream fails the
// test that made the stub, with the request's number and the test's name,
// and is answered 500, where the stub indexed streams[-1] and panicked (a
// panic net/http recovers, so the request failed unseen).
func TestAnthropicStub_ARequestToAStubWithNoStreamFailsItsTest(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	report := &stubReport{TB: t}
	stub := serveAnthropicStub(report, &anthropicStub{})
	body := `{"model":"claude-haiku-4-5","max_tokens":1,"stream":true,` +
		`"messages":[{"role":"user","content":[{"type":"text","text":"hello"}]}]}`
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, stub.url+"/v1/messages", strings.NewReader(body))
	require.NoError(t, err)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err, "the stub answers; a panic would cut the request off")
	_ = resp.Body.Close()
	assert.Equal(t, http.StatusInternalServerError, resp.StatusCode)
	assert.Equal(t, []string{"request 0 to the Anthropic stub of " + t.Name() + ", which scripted no stream"},
		report.reported(), "the test that made the stub is failed, the request and the test named")
}

// R2-5 (the scoped I3 review's F-3, the blind review's #7): srStub, the
// holding stub and thinkingAPI fail loudly on a request they have nothing
// scripted for, as I-10 made serveAnthropicStub: the request fails the test
// that made the stub, the request and the test named, and is answered 500.
// Each indexed streams[-1] there and panicked, a panic net/http recovers,
// so the request failed unseen.

// postMessages posts a messages request (not a canary: max_tokens 100) to
// url and returns the status it is answered with; a panic in the stub
// would cut the request off.
func postMessages(t *testing.T, url string) int {
	t.Helper()
	body := `{"model":"claude-haiku-4-5","max_tokens":100,"stream":true,` +
		`"messages":[{"role":"user","content":[{"type":"text","text":"hello"}]}]}`
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, url+"/v1/messages", strings.NewReader(body))
	require.NoError(t, err)
	resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
	require.NoError(t, err, "the stub answers; a panic would cut the request off")
	_ = resp.Body.Close()
	return resp.StatusCode
}

func TestSrStub_ARequestWithNoStreamFailsItsTest(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	report := &stubReport{TB: t}
	url := (&srStub{hold: -1}).serve(report)
	assert.Equal(t, http.StatusInternalServerError, postMessages(t, url))
	assert.Equal(t, []string{"request 0 to the srStub of " + t.Name() + ", which scripted no stream"},
		report.reported(), "the test that made the stub is failed, the request and the test named")
}

func TestHoldingStub_ARequestWithNoStreamFailsItsTest(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	report := &stubReport{TB: t}
	stub := newHoldingStubOf(report, nil, 0)
	assert.Equal(t, http.StatusInternalServerError, postMessages(t, stub.url))
	assert.Equal(t, []string{"request 0 to the holding stub of " + t.Name() + ", which scripted no stream"},
		report.reported(), "the test that made the stub is failed, the request and the test named")
}

// lockReport is a stubReport that counts the reports made while mu, the
// thinkingAPI's, was held.
type lockReport struct {
	*stubReport
	mu        *sync.Mutex
	underLock atomic.Int32
}

func (r *lockReport) Errorf(format string, args ...any) {
	if r.mu.TryLock() {
		r.mu.Unlock()
	} else {
		r.underLock.Add(1)
	}
	r.stubReport.Errorf(format, args...)
}

// thinkingAPI's report is made once api.mu is let go: twice over, the
// second request answered as the first was, so the first left mu free.
func TestThinkingAPI_ARequestWithNoStreamFailsItsTestOutsideItsLock(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	api := &thinkingAPI{}
	report := &lockReport{stubReport: &stubReport{TB: t}, mu: &api.mu}
	client := api.client(report, option.WithRequestTimeout(10*time.Second))
	for i := range 2 {
		_, err := client.Messages.New(t.Context(), anthropic.MessageNewParams{Model: "claude-haiku-4-5", MaxTokens: 100,
			Messages: []anthropic.MessageParam{anthropic.NewUserMessage(anthropic.NewTextBlock("hello"))}})
		var apiErr *anthropic.Error
		require.True(t, errors.As(err, &apiErr), "request %d answered (a panic would cut it off): %v", i, err)
		assert.Equal(t, http.StatusInternalServerError, apiErr.StatusCode, "request %d", i)
	}
	assert.Equal(t, []string{
		"request 0 to the thinkingAPI of " + t.Name() + ", which scripted no stream",
		"request 1 to the thinkingAPI of " + t.Name() + ", which scripted no stream",
	}, report.reported(), "the test that made the API is failed, each request and the test named")
	assert.Zero(t, report.underLock.Load(), "no report is made while api.mu is held")
}
