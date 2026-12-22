package main

import (
	"strings"
	"testing"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The URL shown for a page's: an http or https one with a host, no userinfo
// and no fragment, its port and query kept, in ASCII Telegram takes whole as
// one link and in which nothing starts a mention, a hashtag or a command.
func TestSourceURL_IsOneCleanLink(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	long := "https://long.example:8080/" + strings.Repeat("a", maxSourceURL)
	for raw, want := range map[string]string{
		"https://example.com":                               "https://example.com",
		"HTTP://Example.COM/Path":                           "http://example.com/Path",
		"https://example.com:8443/a?q=1&r=a+b":              "https://example.com:8443/a?q=1&r=a+b",
		"https://example.com/a#part":                        "https://example.com/a",
		"https://user:pw@example.com/a":                     "https://example.com/a",
		"https://good.example@evil.example/a":               "https://evil.example/a",
		"https://example.com/Foo_(bar)":                     "https://example.com/Foo_%28bar%29",
		"https://example.com/a)":                            "https://example.com/a%29",
		"https://example.com/a b?c d":                       "https://example.com/a%20b?c%20d",
		" https://example.com/a ":                           "https://example.com/a",
		"https://example.com/a.":                            "https://example.com/a%2E",
		"https://example.com/a,":                            "https://example.com/a%2C",
		"https://example.com/a...":                          "https://example.com/a..%2E",
		"https://example.com/a?b=c?":                        "https://example.com/a?b=c%3F",
		"https://example.com/a?":                            "https://example.com/a",
		"https://example.com.":                              "https://example.com",
		"https://example.com:/a":                            "https://example.com/a",
		"https://example.com/é/日本?q=ü":                      "https://example.com/%C3%A9/%E6%97%A5%E6%9C%AC?q=%C3%BC",
		"https://example.com/a\u202eb\u200bc":               "https://example.com/a%E2%80%AEb%E2%80%8Bc",
		"https://example.com/%2F%c3%a9":                     "https://example.com/%2F%c3%a9",
		"https://example.com/wiki/AC%2FDC_Köln":             "https://example.com/wiki/AC%2FDC_K%C3%B6ln",
		"https://example.com/a%2Fb c":                       "https://example.com/a%2Fb%20c",
		"https://example.com/p%3Fq%3D1/é":                   "https://example.com/p%3Fq%3D1/%C3%A9",
		"https://example.com/a%2Bb%40c%3Bd%25/é":            "https://example.com/a%2Bb%40c%3Bd%25/%C3%A9",
		"https://example.com/a%2Fé/100%":                    "https://example.com/a%2F%C3%A9/100%25",
		"https://example.com/é?u=%2Fa%3Db&v=ü":              "https://example.com/%C3%A9?u=%2Fa%3Db&v=%C3%BC",
		"https://example.com/a/../é/./%2E%2E//b":            "https://example.com/a/../%C3%A9/./%2E%2E//b",
		"https://example.com?q=1":                           "https://example.com?q=1",
		"https://example.com/100%?p=5%":                     "https://example.com/100%25?p=5%25",
		"https://example.com/@user/x?t=#h":                  "https://example.com/%40user/x?t=",
		"https://example.com/%23tag/$USD":                   "https://example.com/%23tag/%24USD",
		"https://example.com/a?q=<b>\"'`[]{}|\\^*!":         "https://example.com/a?q=%3Cb%3E%22%27%60%5B%5D%7B%7D%7C%5C%5E%2A%21",
		"https://xn--bcher-kva.example/":                    "https://xn--bcher-kva.example/",
		"http://127.0.0.1:80/a":                             "http://127.0.0.1:80/a",
		"http://[2001:DB8::1]:80/a":                         "http://[2001:db8::1]:80/a",
		long:                                                "https://long.example:8080/",
		"https://e.example/" + strings.Repeat("é", 400):     "https://e.example/", // 2,418 bytes once escaped
		"https://e.example/" + strings.Repeat("a", 2000-18): "https://e.example/" + strings.Repeat("a", 2000-18),
	} {
		got, err := sourceURL(raw)
		require.NoError(t, err, raw)
		assert.Equal(t, want, got, raw)
		assert.LessOrEqual(t, len(got), maxSourceURL)
	}

	for _, raw := range []string{
		"", "example.com/a", "/a", "//example.com/a", "javascript:alert(1)", "data:text/html,x", "tg://resolve?domain=x", "mailto:a@b.example",
		"file:///etc/passwd", "ftp://example.com/", "https://", "https:///a", "https:example.com", "https://:80/", "https://./",
		"https://a..example/", "https://exa mple.com/", "https://exam\nple.com/", "https://example.com/a\nb", "https://bücher.example/",
		"https://ban\u212a.example/", "https://a\u202eb.example/", `https://good.example\@evil.example/`, "https://a,b.example/", "https://a(b.example/",
		"https://[fe80::1%25eth0]/", "https://" + strings.Repeat("a", 64) + ".example/", "https://" + strings.Repeat("a.", 130) + "example/",
	} {
		got, err := sourceURL(raw)
		if assert.Error(t, err, raw) && len(raw) > 9 {
			assert.NotContains(t, err.Error(), raw, "the reason holds no URL")
		}
		assert.Empty(t, got, raw)
	}
}

// Which passages reached the chat, by the text sent: whole, split, trimmed,
// or cut short; a stopped draft is held against the answer as its stream was
// cut, and against the answer when it agrees with that as far.
func TestCitedReply_PagesAreThoseOfTheTextSent(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	at := func(text, passage, page string) citedPassage {
		start := strings.Index(solid(text), solid(passage))
		return citedPassage{start: start, end: start + len(solid(passage)), pages: []string{page}}
	}
	const text = "One two. Three four. Five."
	answer := citedText{text: solid(text), passages: []citedPassage{at(text, "One two.", "p1"), at(text, "Three four.", "p2")}}
	const cutText = "One two. Seven eight"
	cut := citedText{text: solid(cutText), passages: []citedPassage{at(cutText, "One two.", "p1"), at(cutText, "Seven eight", "p7")}}
	for sent, want := range map[string][]string{
		"":                                 nil,
		text:                               {"p1", "p2"},
		"One two.\n\nThree\n\nfour. Five.": {"p1", "p2"},
		"One":                              {"p1"},
		"One two.":                         {"p1"},
		"One two. T":                       {"p1", "p2"},
		"One two. Seven":                   {"p1", "p7"},
		"One two. Take a look. More":       {"p1"}, // a note since dropped, in a draft not redrawn yet
		"Sorry.":                           nil,
	} {
		assert.Equal(t, want, citedReply{answer: answer, cut: cut}.pages(sent), sent)
	}
	same := citedText{text: answer.text, passages: []citedPassage{at(text, "One two.", "dropped")}}
	assert.Equal(t, []string{"p1", "p2"}, citedReply{answer: answer, cut: same}.pages(text), "text written again is the answer's")
}

// A passage still streaming when its stream is cut is no part of the answer:
// its page is kept only with the cut text, and what the call writes next has
// its own.
func TestReplyAssembler_ACutPassageIsNotTheAnswers(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	a, _ := newTestAssembler(false)
	a.sinks.onCited = func(citedReply) {}
	search := func(page string) anthropic.BetaTextCitationUnion {
		return anthropic.BetaTextCitationUnion{Type: "web_search_result_location", URL: page}
	}
	a.blockStart("text")
	a.cites(search("kept"))
	a.textDone("It is a farm.")
	a.blockStart("text")
	a.cites(search("dropped"))
	a.progress(" It is far")
	a.streamCut()
	assert.Equal(t, []string{"kept"}, a.cited().pages("It is a farm."))
	assert.Equal(t, []string{"kept", "dropped"}, a.cited().pages("It is a farm. It is"), "a draft stopped there")

	a.blockStart("text")
	a.cites(search("new"))
	a.textDone("It is far off.")
	a.responseEnd(anthropic.BetaStopReasonEndTurn)
	assert.Equal(t, []string{"kept", "new"}, a.cited().pages(a.reply()))
}

// With no one to tell, nothing cited is noted.
func TestReplyAssembler_NotesNoPagesWithoutASink(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	a, _ := newTestAssembler(false)
	a.blockStart("text")
	a.cites(anthropic.BetaTextCitationUnion{Type: "web_search_result_location", URL: "https://a.example/"})
	a.textDone("It is a farm.")
	a.responseEnd(anthropic.BetaStopReasonEndTurn)
	assert.Empty(t, a.cited().pages(a.reply()))
}

// citedPages, past what a whole turn's tests cover: a page fetched twice is
// one page, and a citation of another kind, or with nothing fetched, names
// none.
func TestCitedPages(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	fetched := []fetchedPage{{"https://a.example/", "Guide"}, {"https://b.example/", "Hours"}, {"https://a.example/", "Guide"}}
	for _, kind := range []string{"char_location", "page_location", "content_block_location"} {
		pages, unsure := citedPages(anthropic.BetaTextCitationUnion{Type: kind, DocumentTitle: "Guide", DocumentIndex: 1}, fetched)
		assert.Equal(t, []string{"https://a.example/"}, pages, kind)
		assert.False(t, unsure)
	}
	pages, unsure := citedPages(anthropic.BetaTextCitationUnion{Type: "char_location", DocumentTitle: "Else", DocumentIndex: 0}, fetched)
	assert.Equal(t, []string{"https://a.example/", "https://b.example/"}, pages)
	assert.True(t, unsure)
	pages, _ = citedPages(anthropic.BetaTextCitationUnion{Type: "char_location"}, nil)
	assert.Empty(t, pages)
	pages, _ = citedPages(anthropic.BetaTextCitationUnion{Type: "search_result_location", Source: "x"}, fetched)
	assert.Empty(t, pages)
}
