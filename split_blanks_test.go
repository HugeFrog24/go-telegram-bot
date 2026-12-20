package main

import (
	"context"
	"fmt"
	"math/rand"
	"slices"
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"

	"github.com/go-telegram/bot"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Blind H-A #2 and r2 #3: a run of Unicode blanks (U+3000, U+00A0 and the
// like), or of what Telegram counts as empty (U+200B, U+2800, U+FEFF and
// the like), longer than one message never makes an empty message, which
// Telegram refuses and which would cut the reply short: the splitter skips
// blanks (telegramBlank) on both sides of a piece, as it trims them.

// unicodeBlanks are blanks strings.TrimSpace trims that are not ASCII.
var unicodeBlanks = []string{"\u3000", "\u00a0", "\u2003", "\u0085", "\u2028"}

// A reply with a run of blanks longer than a message, then text, goes out
// whole: no message is empty, and the text after the run reaches the user.
func TestDelivery_ARunOfUnicodeBlanksNeverCutsAReplyShort(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, blank := range unicodeBlanks {
		t.Run(fmt.Sprintf("U+%04X", []rune(blank)[0]), func(t *testing.T) {
			b, tg := setupBotForTest(t, 123)
			sends := installSends(tg, func(_ int, text string) error {
				if strings.TrimSpace(text) == "" {
					return fmt.Errorf("%w, Bad Request: message text is empty", bot.ErrorBadRequest)
				}
				return nil
			})
			text := "Intro.\n\n" + strings.Repeat(blank, 5000) + " the tail words."

			got, err := b.deliverTurnText(context.Background(), nil, nil, replyTarget{chatID: customer.ID}, text, newFloodBudget())

			require.NoError(t, err, "every message is taken")
			calls, sent := sends.snapshot()
			assert.Equal(t, []string{"Intro.", "the tail words."}, sent, "the run of blanks is no message")
			assert.Equal(t, calls, sent)
			assert.Equal(t, strings.TrimSpace(text), got.text, "the whole reply went out")
		})
	}
}

// The text-to-speech pieces skip such a run the same way: no piece is
// spoken empty, and the text after it is spoken; a run of what Telegram
// counts as empty as well, whose last characters, next to that text, go
// with it (blind H-A r3 #2).
func TestMedia_ARunOfUnicodeBlanksIsNeverSpoken(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, blank := range append(unicodeBlanks, "\u200b", "\u2800", "\ufeff", "\u180e", "\ufffc", "\U000e0020") {
		text := "Intro.\n\n" + strings.Repeat(blank, 6000) + " tail."
		var pieces []string
		for _, c := range splitText(text, ttsSmallestCharLimit, oneUnit) {
			pieces = append(pieces, c.text)
		}
		require.Len(t, pieces, 2, "U+%04X", []rune(blank)[0])
		assert.Equal(t, "Intro.", pieces[0], "U+%04X", []rune(blank)[0])
		assertBlanksThen(t, pieces[1], "tail.")
	}
}

// assertBlanksThen asserts that piece is tail, after nothing but blanks
// (tdlibBlank).
func assertBlanksThen(t *testing.T, piece, tail string) {
	t.Helper()
	head, ok := strings.CutSuffix(piece, tail)
	assert.True(t, ok, "%+q ends with %q", piece, tail)
	assert.Empty(t, strings.TrimFunc(head, tdlibBlank), "%+q: only blanks before %q", piece, tail)
}

// splitText, over random texts of ASCII, every separator, Unicode blanks,
// zero-width characters, combining marks, astral emoji and CJK, at limits
// from one unit up, counted both ways: no piece is empty to Telegram or over
// its limit (but for a single rune over it), every piece is valid UTF-8,
// edged by no whitespace, and ends where its end says, ends only grow, and
// nothing but blanks is left out; and its pieces are cutPieces' but those
// of blanks alone, which leave out nothing but whitespace (blind H-A r2
// P4a, r3 #2).
func TestSplitText_PropertiesOverRandomTexts(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	alphabet := []string{
		"a", "Z", "0", " ", "\n", "\n\n", "\t", "\r\n",
		"\u3000", "\u00a0", "\u2003", "\u0085", "\u2028", "\u200b", "\u200d", "\ufeff",
		"e\u0301", "\U0001f600", "\U0001f468\u200d\U0001f469\u200d\U0001f467", "\u4e2d",
		strings.Repeat("\u3000", 40), strings.Repeat("\u00a0", 40),
		// What TDLib counts as empty, which unicode.IsSpace does not (blind
		// H-A r2 #3), alone and in runs.
		"\u200c", "\u200e", "\u200f", "\u202e", "\u2800", "\u180e", "\ufffc", "\U000e0001", "\U000e007f", "\x00",
		strings.Repeat("\u200b", 40), strings.Repeat("\u2800", 40), strings.Repeat("\ufeff ", 20),
		// What clean_input_string drops or makes a space before that test
		// (blind H-A r3 #1), alone and in runs.
		"\x01", "\x1f", "\u202a", "\u202d", "\u0333", "a\u030a", strings.Repeat("\x07\u202b", 20),
		// A subdivision flag, its tags at its end.
		"\U0001F3F4\U000E0067\U000E0062\U000E0065\U000E006E\U000E0067\U000E007F",
	}
	counters := []struct {
		name string
		size func(rune) int
	}{{"utf16", utf16Units}, {"chars", oneUnit}}
	r := rand.New(rand.NewSource(20261118))
	for n := 0; n < 1500; n++ {
		var sb strings.Builder
		for i, k := 0, r.Intn(300); i < k; i++ {
			sb.WriteString(alphabet[r.Intn(len(alphabet))])
		}
		text := sb.String()
		for _, limit := range []int{1, 2, 3, 7, 40} {
			for _, c := range counters {
				if bad := splitFault(text, limit, c.size); bad != "" {
					t.Fatalf("text %d (%q), limit %d %s: %s", n, text, limit, c.name, bad)
				}
			}
		}
	}
}

// splitFault is what is wrong with splitText's pieces of text, or "".
func splitFault(text string, limit int, size func(rune) int) string {
	if bad := cutFault(text, limit, size); bad != "" {
		return bad
	}
	chunks := splitText(text, limit, size)
	if want := slices.DeleteFunc(cutPieces(text, limit, size), func(c textChunk) bool { return stripBlanks(c.text) == "" }); !slices.Equal(chunks, want) {
		return fmt.Sprintf("pieces %+v are not cutPieces' but those of blanks alone, %+v", chunks, want)
	}
	prevEnd := 0
	var joined strings.Builder
	for i, c := range chunks {
		units := 0
		for _, r := range c.text {
			units += size(r)
		}
		begin := c.end - len(c.text)
		switch {
		case tdlibEmpty(c.text):
			return fmt.Sprintf("piece %d is empty to Telegram", i)
		case !utf8.ValidString(c.text):
			return fmt.Sprintf("piece %d is not valid UTF-8", i)
		case units > limit && utf8.RuneCountInString(c.text) != 1:
			return fmt.Sprintf("piece %d has %d units, over %d", i, units, limit)
		case c.end <= prevEnd || begin < prevEnd:
			return fmt.Sprintf("piece %d ends at %d, not past %d", i, c.end, prevEnd)
		case text[begin:c.end] != c.text || strings.TrimSpace(c.text) != c.text:
			return fmt.Sprintf("piece %d does not end where its end says, or is edged by whitespace", i)
		case strings.TrimFunc(text[prevEnd:begin], tdlibBlank) != "":
			return fmt.Sprintf("piece %d: text other than blanks before it was left out", i)
		}
		prevEnd = c.end
		joined.WriteString(c.text)
	}
	if stripBlanks(text) != stripBlanks(joined.String()) {
		return "text other than blanks was lost"
	}
	if strings.TrimFunc(text[prevEnd:], tdlibBlank) != "" {
		return "text follows the last piece"
	}
	return ""
}

// cutFault is what is wrong with cutPieces' pieces of text, or "": blind
// H-A r2 P4a's checks, its "content lost" among them. No piece is "" or
// edged by whitespace, each ends where its end says, ends only grow, and
// between and around them is whitespace alone (unicode.IsSpace): nothing
// else of the text is left out, whatever it is.
func cutFault(text string, limit int, size func(rune) int) string {
	prevEnd := 0
	for i, c := range cutPieces(text, limit, size) {
		begin := c.end - len(c.text)
		switch {
		case c.text == "" || strings.TrimSpace(c.text) != c.text:
			return fmt.Sprintf("cut piece %d is empty or edged by whitespace", i)
		case c.end > len(text) || begin < prevEnd || text[begin:c.end] != c.text:
			return fmt.Sprintf("cut piece %d does not end where its end says, past %d", i, prevEnd)
		case strings.TrimSpace(text[prevEnd:begin]) != "":
			return fmt.Sprintf("cut piece %d: content before it was lost", i)
		}
		prevEnd = c.end
	}
	if strings.TrimSpace(text[prevEnd:]) != "" {
		return "content after the last cut piece was lost"
	}
	return ""
}

// stripBlanks is s without its blanks (tdlibBlank).
func stripBlanks(s string) string {
	return strings.Map(func(r rune) rune {
		if tdlibBlank(r) {
			return -1
		}
		return r
	}, s)
}

// tdlibBlank reports whether r is a blank to the splitter's tests: one
// unicode.IsSpace knows, or one TDLib counts as empty alone (tdlibEmpty).
func tdlibBlank(r rune) bool {
	return unicode.IsSpace(r) || tdlibEmpty(string(r))
}

// Blind H-A r2 #3 inverted (probe P4b): a run of what TDLib counts as empty
// longer than one message never makes a message Telegram refuses as empty,
// which would cut the reply short: the text after it goes out.
func TestDelivery_ARunOfWhatTelegramCountsAsEmptyNeverCutsAReplyShort(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	runs := []rune{0x200B, 0x200C, 0x200D, 0x200E, 0x200F, 0x202E, 0xFEFF, 0x2800, 0x180E, 0xFFFC, 0xE0001, 0xE0020, 0xE007F, 0}
	for _, r := range runs {
		t.Run(fmt.Sprintf("U+%04X", r), func(t *testing.T) {
			b, tg := setupBotForTest(t, 123)
			sends := installSends(tg, func(_ int, text string) error {
				if tdlibEmpty(text) {
					return fmt.Errorf("%w, Bad Request: message text is empty", bot.ErrorBadRequest)
				}
				return nil
			})
			text := "Answer one.\n\n" + strings.Repeat(string(r)+" ", 2100) + strings.Repeat(string(r), 5000) + "\n\nAnswer two."

			got, err := b.deliverTurnText(context.Background(), nil, nil, replyTarget{chatID: customer.ID}, text, newFloodBudget())

			require.NoError(t, err, "every message is taken")
			calls, sent := sends.snapshot()
			require.Len(t, sent, 2, "the run is no message")
			assert.Equal(t, "Answer one.", sent[0])
			assertBlanksThen(t, sent[1], "Answer two.") // the run's last characters go with it (blind H-A r3 #2)
			assert.Equal(t, calls, sent)
			assert.False(t, got.lost)
		})
	}
}

// Every character TDLib counts as empty is a blank to the splitter
// (telegramBlank), and every other one is not, but ordinary whitespace. A
// piece of such characters alone, as a run of them longer than a message
// makes, is never sent: no piece is empty to Telegram, whatever the text,
// and the text after the run goes out; next to other text they stay, at a
// piece's edge too (blind H-A r3 #1, #2).
func TestSplitText_EveryCharacterTelegramCountsAsEmptyIsABlank(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	var wrong, missed []string
	for r := rune(0); r <= unicode.MaxRune; r++ {
		if r >= 0xD800 && r <= 0xDFFF {
			continue
		}
		empty := tdlibEmpty(string(r))
		if telegramBlank(r) != (empty || unicode.IsSpace(r)) {
			wrong = append(wrong, fmt.Sprintf("U+%04X", r))
		}
		if !empty {
			continue
		}
		edged := "x" + string(r) + "\n\n" + string(r) + "y"
		want := []string{strings.TrimRightFunc("x"+string(r), unicode.IsSpace), strings.TrimLeftFunc(string(r)+"y", unicode.IsSpace)}
		bad := !slices.Equal(chunkTexts(edged, 2), want)
		for _, run := range []string{strings.Repeat(string(r)+" ", 2100), strings.Repeat(string(r), 5000)} {
			pieces := telegramChunks("Answer one.\n\n" + run + "\n\nAnswer two.")
			bad = bad || len(pieces) != 2 || pieces[0].text != "Answer one." || !strings.HasSuffix(pieces[1].text, "Answer two.")
			for _, p := range pieces {
				bad = bad || tdlibEmpty(p.text)
			}
		}
		if bad {
			missed = append(missed, fmt.Sprintf("U+%04X", r))
		}
	}
	assert.Empty(t, wrong, "characters telegramBlank is wrong about")
	assert.Empty(t, missed, "characters Telegram counts as empty that the splitter mishandles")
}

// Scoped H-A r3 S1 and S1b, blind r3 #2 inverted: a piece is trimmed of
// ordinary whitespace alone (unicode.IsSpace), so what Telegram would count
// as empty on its own, but that means something next to other text, stays
// at a piece's edge: a subdivision flag's tag characters, a leading
// right-to-left or left-to-right mark, a trailing joiner or non-joiner, a
// bidi embedding. What is recorded as sent keeps them too.
func TestSplitText_KeepsWhatIsInvisibleAtAPiecesEdges(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	england := "\U0001F3F4\U000E0067\U000E0062\U000E0065\U000E006E\U000E0067\U000E007F"
	for _, text := range []string{
		"Good luck tonight! " + england,
		england + " wins",
		"Go " + england,
		"\u200fiPhone 15 \u05d6\u05de\u05d9\u05df \u05d1\u05de\u05dc\u05d0\u05d9",
		"\u200eabc",
		"abc\u200d",
		"abc\u200c",
		"\u202b\u05e9\u05dc\u05d5\u05dd\u202c",
		"\ufeffabc\u2060",
	} {
		chunks := telegramChunks(text)
		require.Len(t, chunks, 1, "%+q", text)
		assert.Equal(t, text, chunks[0].text, "%+q goes out whole", text)
		assert.Equal(t, len(text), chunks[0].end, "%+q", text)
	}

	// Where a piece ends at a cut, too.
	pieces := chunkTexts("Go "+england+"\n\nNext one.", 12)
	assert.Equal(t, []string{"Go " + england, "Next one."}, pieces)

	// And what is recorded as sent.
	b, tg := setupBotForTest(t, 123)
	sends := installSends(tg, nil)
	text := "Good luck tonight! " + england
	got, err := b.deliverTurnText(context.Background(), nil, nil, replyTarget{chatID: customer.ID}, text, newFloodBudget())
	require.NoError(t, err)
	_, sent := sends.snapshot()
	assert.Equal(t, []string{text}, sent, "the flag goes out whole")
	assert.Equal(t, text, got.text, "and is recorded whole")
}

// Blind H-A r2 P4a, over its own random texts (blanks of every kind, astral
// runes, invalid UTF-8; at small limits and at Telegram's): cutPieces makes
// no empty piece, none edged by whitespace or over its limit (but for a
// single rune over it), with consistent ends, and loses no content but
// whitespace (its "content lost" check); splitText leaves out of them only
// the pieces of blanks alone (blind H-A r3 #2), which Telegram would refuse.
func TestSplitText_LosesNothingButWhitespaceAndPiecesOfBlanks(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	alphabet := []string{"a", "Z", " ", "\n", "\n\n", "\t", "\r", "\u00A0", "\u3000", "\u2028", "\u2029", "\u0085", "\u1680",
		"\u200B", "\u2800", "\uFEFF", "\U0001F600", "\U0001F9E0", "\xff", "\xe2\x80", "\u00E9", "\u202F", "\u205F", "\u180E"}
	strip := func(s string) string {
		return strings.Map(func(r rune) rune {
			if unicode.IsSpace(r) {
				return -1
			}
			return r
		}, s)
	}
	rng := rand.New(rand.NewSource(42))
	for iter := 0; iter < 3000; iter++ {
		var sb strings.Builder
		n, limit := rng.Intn(400), 1+rng.Intn(40)
		if iter%10 == 0 {
			n, limit = 3000+rng.Intn(9000), telegramMessageLimit
		}
		for range n {
			sb.WriteString(alphabet[rng.Intn(len(alphabet))])
		}
		text := sb.String()
		for _, size := range []func(rune) int{utf16Units, oneUnit} {
			pieces := cutPieces(text, limit, size)
			prev := 0
			var kept strings.Builder
			for _, c := range pieces {
				require.NotEmpty(t, c.text)
				first, _ := utf8.DecodeRuneInString(c.text)
				last, _ := utf8.DecodeLastRuneInString(c.text)
				require.False(t, unicode.IsSpace(first) || unicode.IsSpace(last), "piece edged by a blank: %q", c.text)
				require.Greater(t, c.end, prev)
				require.LessOrEqual(t, c.end, len(text))
				require.True(t, strings.HasSuffix(text[:c.end], c.text))
				units := 0
				for _, r := range c.text {
					units += size(r)
				}
				if utf8.RuneCountInString(c.text) > 1 {
					require.LessOrEqual(t, units, limit, "piece over the limit")
				}
				kept.WriteString(c.text)
				prev = c.end
			}
			require.Equal(t, strip(text), strip(kept.String()), "content lost")
			blankOnly := func(c textChunk) bool { return strings.TrimFunc(c.text, tdlibBlank) == "" }
			require.Equal(t, slices.DeleteFunc(slices.Clone(pieces), blankOnly), splitText(text, limit, size), "only pieces of blanks are left out")
		}
	}
}

// Blind H-A r3 #1 inverted: what clean_input_string drops or makes a space
// before TDLib's emptiness test, the C0 controls, U+2028-U+202E and the
// vertical lines U+030A, U+0333 and U+033F, is empty to Telegram as well
// (the 33 characters the blind check found): a run of any of them longer
// than a message never makes a message Telegram refuses, so the reply after
// it goes out.
func TestDelivery_ARunOfWhatTelegramCleansAwayNeverCutsAReplyShort(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	var runs []rune
	for r := rune(0x01); r <= 0x1F; r++ {
		if r < 0x09 || r > 0x0D {
			runs = append(runs, r) // U+0009-U+000D are ordinary whitespace
		}
	}
	runs = append(runs, 0x030A, 0x0333, 0x033F, 0x202A, 0x202B, 0x202C, 0x202D)
	require.Len(t, runs, 33)
	for _, r := range runs {
		t.Run(fmt.Sprintf("U+%04X", r), func(t *testing.T) {
			b, tg := setupBotForTest(t, 123)
			sends := installSends(tg, func(_ int, text string) error {
				if tdlibEmpty(text) {
					return fmt.Errorf("%w, Bad Request: message text is empty", bot.ErrorBadRequest)
				}
				return nil
			})
			text := "Answer one.\n\n" + strings.Repeat(string(r)+" ", 2100) + "\n\nAnswer two."

			got, err := b.deliverTurnText(context.Background(), nil, nil, replyTarget{chatID: customer.ID}, text, newFloodBudget())

			require.NoError(t, err, "every message is taken")
			_, sent := sends.snapshot()
			require.Len(t, sent, 2, "the run is no message")
			assert.Equal(t, "Answer one.", sent[0])
			assertBlanksThen(t, sent[1], "Answer two.")
			assert.Equal(t, "Answer two.", tdlibShown(sent[1]), "what Telegram shows of it")
			assert.False(t, got.lost)
		})
	}
}
