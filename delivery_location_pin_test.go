package main

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// net/http's client fails a redirect whose Location does not parse with a
// *url.Error whose cause begins with locationUnparsed, the text locationCut
// tells it by: a Go whose text differs fails here, before a Location can
// reach a log line past the mask.
func TestDelivery_NetHTTPsTextForALocationThatDoesNotParse(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	srv := httptest.NewServer(redirectingTo(portalLocation))
	t.Cleanup(srv.Close)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL+"/bot123:token/getMe", nil)
	require.NoError(t, err)
	resp, err := (&http.Client{}).Do(req)
	if resp != nil {
		_ = resp.Body.Close()
	}
	var urlErr *url.Error
	require.True(t, errors.As(err, &urlErr), "a *url.Error: %v", err)
	assert.True(t, strings.HasPrefix(urlErr.Err.Error(), locationUnparsed), "net/http's cause: %q", urlErr.Err.Error())
	assert.Equal(t, errLocationUnparsed, locationCut(urlErr.Err), "which locationCut replaces")
	other := errors.New("dial tcp: connection refused")
	assert.Equal(t, other, locationCut(other), "any other cause is left as it is")
}
