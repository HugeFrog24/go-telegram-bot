package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
)

// A reply that cites web pages is followed by one more message that names
// them, sourcesHeader and then a URL a line (sendSources): Anthropic's docs
// of the web search and web fetch tools say that an answer shown to end
// users must include citations to the original source. The message is no part
// of the reply: no row stands for it and no request carries it.
//
// The assembler notes which passage of the answer cites which pages as the
// model writes it (replyAssembler.cites), the turn keeps the last call's
// notes (citedSink), and once the reply is out they are held against the
// text that reached the chat (citedReply.pages), so a page is named only for
// a passage the user got.
const (
	sourcesHeader = "Sources:"
	// maxSourceURL is the longest URL, in bytes, the message shows whole; of
	// a longer one it shows the scheme and host (sourceURL). It keeps every
	// line well within a message, so a list is only ever split between
	// lines (telegramChunks).
	maxSourceURL = 2000
)

// citedText is a text of an answer and its passages that cite web pages. The
// text is solid (solid), and the passages' offsets are into it, so they hold
// however the answer was split, trimmed and joined on its way to the chat.
type citedText struct {
	text     string
	passages []citedPassage
}

// citedPassage is a text block that cites web pages: where its text starts
// and ends, and the pages' URLs as the API gave them, in order.
type citedPassage struct {
	start, end int
	pages      []string
}

// citedReply is what one call of the model cited: its answer, and the answer
// up to where its last cut stream stopped, with the text block that was still
// streaming there, which is no part of the answer but may be on screen in a
// draft the user stopped.
type citedReply struct{ answer, cut citedText }

// solid is s without the characters Telegram counts as blank
// (telegramBlank): all that differs between an answer and the messages it
// went out as.
func solid(s string) string {
	return strings.Map(func(r rune) rune {
		if telegramBlank(r) {
			return -1
		}
		return r
	}, s)
}

// commonPrefix is how many bytes a and b start with alike.
func commonPrefix(a, b string) int {
	n := 0
	for n < len(a) && n < len(b) && a[n] == b[n] {
		n++
	}
	return n
}

// pages is the URLs the passages within sent cite, in order: sent is what of
// the answer reached the chat. The text sent is the start of the answer, or,
// for a stopped draft, of the cut one: the one it agrees with further, the
// answer when they tie. A passage is within sent when some of it is, cut
// short by nothing but sent's end.
func (c citedReply) pages(sent string) []string {
	sent = solid(sent)
	from, n := c.answer, commonPrefix(sent, c.answer.text)
	if m := commonPrefix(sent, c.cut.text); m > n {
		from, n = c.cut, m
	}
	var pages []string
	for _, p := range from.passages {
		if n > p.start && n >= min(p.end, len(sent)) {
			pages = append(pages, p.pages...)
		}
	}
	return pages
}

// fetchedPage is a page a web fetch got: its URL and its document's title,
// "" for none.
type fetchedPage struct{ url, title string }

// fetchedPageOf is the page of a web fetch's result, and whether the fetch
// succeeded.
func fetchedPageOf(result anthropic.BetaWebFetchToolResultBlockContentUnion) (fetchedPage, bool) {
	return fetchedPage{url: result.URL, title: result.Content.Title}, result.Type == "web_fetch_result" && result.URL != ""
}

// fetchedPagesIn is the pages of the web fetches that succeeded in messages,
// the paused responses and tool steps a request sends back, in order.
func fetchedPagesIn(messages []anthropic.BetaMessageParam) []fetchedPage {
	var pages []fetchedPage
	for _, m := range messages {
		if m.OfAssistant == nil {
			continue
		}
		for _, block := range m.OfAssistant.Content {
			if block.OfWebFetchToolResult == nil {
				continue
			}
			// The SDK sends a response's result back as the raw JSON it came
			// as, which only its JSON tells.
			raw, err := json.Marshal(block.OfWebFetchToolResult.Content)
			if err != nil {
				continue
			}
			var result anthropic.BetaWebFetchToolResultBlockContentUnion
			if err := json.Unmarshal(raw, &result); err != nil {
				continue
			}
			if page, ok := fetchedPageOf(result); ok {
				pages = append(pages, page)
			}
		}
	}
	return pages
}

// citedPages is the URLs of the pages citation c points at. A web search's
// citation carries its URL. A web fetch's names a document by its title and
// its index alone, and fetched is the pages the call fetched before it: the
// one page with that title; else the page at that index, unless both have a
// title and they differ; else every page fetched, unsure true, as a source
// too many is better than none. The index is taken as counting the fetches
// that succeeded, which alone return a document; Anthropic's docs do not say
// how it counts a fetch's result, or a failed one's.
func citedPages(c anthropic.BetaTextCitationUnion, fetched []fetchedPage) (pages []string, unsure bool) {
	switch c.Type {
	case "web_search_result_location":
		return []string{c.URL}, false
	case "char_location", "page_location", "content_block_location":
	default:
		return nil, false
	}
	var titled, all []string
	for _, page := range fetched {
		if !slices.Contains(all, page.url) {
			all = append(all, page.url)
		}
		if c.DocumentTitle != "" && page.title == c.DocumentTitle && !slices.Contains(titled, page.url) {
			titled = append(titled, page.url)
		}
	}
	if len(titled) == 1 {
		return titled, false
	}
	if i := c.DocumentIndex; i >= 0 && i < int64(len(fetched)) {
		if page := fetched[i]; page.title == "" || c.DocumentTitle == "" || page.title == c.DocumentTitle {
			return []string{page.url}, false
		}
	}
	return all, true
}

// sourceURL is raw, a page's URL, as the bot shows it, or why it does not.
// The page chose it, so only an http or https URL with a host is shown, with
// no userinfo and no fragment, in ASCII that Telegram takes whole as one link
// (escapeURL). One longer than maxSourceURL is shown as its scheme and host.
func sourceURL(raw string) (string, error) {
	u, err := url.Parse(escapeStrayPercents(strings.TrimSpace(raw)))
	if err != nil {
		// Its error quotes the URL.
		return "", errors.New("it does not parse")
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", errors.New("it is neither http nor https")
	}
	host, err := sourceHost(u.Hostname())
	if err != nil {
		return "", err
	}
	if port := u.Port(); port != "" {
		host += ":" + port
	}
	site := u.Scheme + "://" + host
	// RawPath is the path as it came, unless net/url escapes it the same.
	// EscapedPath, for a path not wholly escaped, escapes the decoded one
	// instead, in which an escaped slash is one that parts the path.
	path := u.RawPath
	if path == "" {
		path = u.EscapedPath()
	}
	shown := site + escapeURL(path)
	if u.RawQuery != "" {
		shown += "?" + escapeURL(u.RawQuery)
	}
	// Telegram leaves such a character out of a link it ends.
	if last := len(shown) - 1; strings.IndexByte(".,:;?", shown[last]) >= 0 {
		shown = shown[:last] + percentEncoded(shown[last])
	}
	if len(shown) > maxSourceURL {
		return site + "/", nil
	}
	return shown, nil
}

// sourceHost is host, a URL's, as the bot shows it: an IP address, or a name
// of ASCII letters, digits, hyphens and underscores, lowercased, with no dot
// at its end. A name in another script is refused, as no module of the bot's
// turns it into its ASCII form.
func sourceHost(host string) (string, error) {
	if strings.Contains(host, ":") {
		addr, err := netip.ParseAddr(host)
		if err != nil || addr.Zone() != "" {
			return "", errors.New("its host is no address")
		}
		return "[" + addr.String() + "]", nil
	}
	host = strings.TrimSuffix(host, ".")
	if host == "" {
		return "", errors.New("it has no host")
	}
	if len(host) > 253 {
		return "", errors.New("its host is too long")
	}
	for label := range strings.SplitSeq(host, ".") {
		if label == "" || len(label) > 63 {
			return "", errors.New("its host is no name")
		}
		for i := range len(label) {
			if c := label[i]; !asciiAlnum(c) && c != '-' && c != '_' {
				return "", errors.New("its host is not an ASCII name")
			}
		}
	}
	// Only now: lowercasing can make another script's letter an ASCII one.
	return strings.ToLower(host), nil
}

func asciiAlnum(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

func percentEncoded(c byte) string { return fmt.Sprintf("%%%02X", c) }

// escapeURL is s, a URL's path or its query as it came, with every byte
// percent-encoded that is not a letter, a digit, a percent sign, or one of
// the marks Telegram keeps within a link: left out are brackets, which end a
// link when they do not pair, quotes, and what starts a mention, a hashtag or
// a cashtag.
func escapeURL(s string) string {
	var out strings.Builder
	for i := range len(s) {
		if c := s[i]; asciiAlnum(c) || strings.IndexByte("%/-._~=&+:;,?", c) >= 0 {
			out.WriteByte(c)
		} else {
			out.WriteString(percentEncoded(c))
		}
	}
	return out.String()
}

// escapeStrayPercents is s with every percent sign that starts no escape
// percent-encoded, as net/url refuses a path that holds one.
func escapeStrayPercents(s string) string {
	isHex := func(i int) bool { return i < len(s) && strings.IndexByte("0123456789abcdefABCDEF", s[i]) >= 0 }
	var out strings.Builder
	for i := range len(s) {
		out.WriteByte(s[i])
		if s[i] == '%' && (!isHex(i+1) || !isHex(i+2)) {
			out.WriteString("25")
		}
	}
	return out.String()
}

// sourcesText is the message that names pages, each once, in order, "" when
// none can be shown. One that cannot is logged, its URL only with
// debug_screening.
func (b *Bot) sourcesText(pages []string) string {
	var lines, seen []string
	for _, page := range pages {
		if slices.Contains(seen, page) {
			continue
		}
		seen = append(seen, page)
		line, err := sourceURL(page)
		if err != nil {
			WarnLogger.Printf("[%s] a cited source is not shown, %v: %s", b.config.ID, err, shown(b.config.DebugScreening, strconv.Quote(page), 500))
			continue
		}
		if !slices.Contains(lines, line) {
			lines = append(lines, line)
		}
	}
	if len(lines) == 0 {
		return ""
	}
	return sourcesHeader + "\n" + strings.Join(lines, "\n")
}

// citedSink is where a call of the model of turn hands what it cited
// (replySinks.onCited): the turn keeps the last call's. nil, so that nothing
// is noted, with web_search.show_sources off.
func (b *Bot) citedSink(turn *chatTurn) func(citedReply) {
	if !b.config.WebSearch.ShowSourcesEnabled() {
		return nil
	}
	return func(cited citedReply) {
		b.turnsMu.Lock()
		defer b.turnsMu.Unlock()
		turn.cited = cited
	}
}

// forgetCited drops what turn's last call cited: its text is not what goes
// out.
func (b *Bot) forgetCited(turn *chatTurn) {
	b.turnsMu.Lock()
	defer b.turnsMu.Unlock()
	turn.cited = citedReply{}
}

// turnPages is the pages cited in what of turn's answer reached the chat, in
// order. None for a turn a clear or a disable stopped, or a restart
// abandoned, nor once a part of its reply was lost: nothing more of it goes
// out then (claimReply).
func (b *Bot) turnPages(turn *chatTurn) []string {
	b.turnsMu.Lock()
	defer b.turnsMu.Unlock()
	if turn.reason == cancelClear || turn.reason == cancelRestart || turn.broken {
		return nil
	}
	return turn.cited.pages(turn.sentAnswer)
}

// sendSources names the web pages turn's reply cites, in a message of its own
// after the reply's last (sourcesText), once the reply is filed: a send that
// is slow or fails costs the reply nothing. dropStatus, which ends the turn's
// status line, is called first when there is a message to send. Nothing is
// sent when nothing cited reached the chat (turnPages).
//
// The message goes where the reply went, as plain text with no link preview,
// and waits out flood control within what the reply left of the turn's
// budget. A clear or a disable that stops the turn meanwhile stops it too. It
// is no part of the reply (noteSent), so its ids are noted as the bot's own
// messages that no row stands for. A failed send is logged, and nothing after
// it is sent.
func (b *Bot) sendSources(ctx context.Context, turn *chatTurn, to replyTarget, dropStatus func()) {
	text := b.sourcesText(b.turnPages(turn))
	if text == "" {
		return
	}
	dropStatus()
	for _, chunk := range telegramChunks(text) {
		_, maybe, err := b.withFloodRetries(ctx, &turn.flood, func(ctx context.Context) (int, error) {
			if b.clearedTurn(turn) {
				return 0, errStaleReply
			}
			id, err := b.sendText(ctx, to, chunk.text, &models.LinkPreviewOptions{IsDisabled: bot.True()})
			if id != 0 {
				b.noteOwnMessages(to, id) // no row stands for it: its deletion is not of a reply
			}
			return id, err
		})
		// A media turn's clear ends ctx, and with it the wait, whose 429 comes
		// back.
		if errors.Is(err, errStaleReply) || err != nil && !maybe && ctx.Err() != nil && b.clearedTurn(turn) {
			InfoLogger.Printf("[%s] turn %d for chat %v: its sources not sent, the turn was stopped", b.config.ID, turn.seq, to.conv())
			return
		}
		if err != nil {
			ErrorLogger.Printf("[%s] turn %d for chat %v: sending its sources: %s", b.config.ID, turn.seq, to.conv(), loggedError(err))
			return
		}
	}
}
