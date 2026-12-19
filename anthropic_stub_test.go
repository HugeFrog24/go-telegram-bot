package main

import (
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// stubReport is a testing.TB for a test helper's own test (the Anthropic
// stub's, requireJobsFree's): it records what the helper reports with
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
