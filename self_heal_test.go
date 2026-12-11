package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// selfHealStub fails its first deadFiles requests with the 404 the Files API
// gives for a file it no longer has (its message message, "File not found:
// <deadFile>" when unset; or rawBody, as it is, when set), running hook before
// the first, then answers every later request with candleFarmStream. A
// file's delete is answered as done (or, with deleteGone, with a 404: the
// file is gone already), and not counted.
type selfHealStub struct {
	deadFile   string
	deadFiles  int
	message    string
	rawBody    string
	deleteGone bool
	hook       func()

	mu     sync.Mutex
	bodies [][]byte
}

func (s *selfHealStub) serve(t *testing.T) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if r.Method == http.MethodDelete && strings.Contains(r.URL.Path, "/v1/files/") {
			w.Header().Set("Content-Type", "application/json")
			if s.deleteGone {
				w.WriteHeader(http.StatusNotFound)
				_, _ = io.WriteString(w, `{"type":"error","error":{"type":"not_found_error","message":"File not found"}}`)
				return
			}
			_, _ = io.WriteString(w, `{"id":"`+r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]+`","type":"file_deleted"}`)
			return
		}
		s.mu.Lock()
		n := len(s.bodies)
		s.bodies = append(s.bodies, body)
		s.mu.Unlock()
		if n < s.deadFiles {
			if n == 0 && s.hook != nil {
				s.hook()
			}
			message := s.message
			if message == "" {
				message = "File not found: " + s.deadFile
			}
			body := s.rawBody
			if body == "" {
				body = `{"type":"error","error":{"type":"not_found_error","message":` + jsonString(message) + `},"request_id":"req_011CQFYcrRp7mCHLDsAYT8Qt"}`
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, body)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, sseFrames(candleFarmStream()))
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func (s *selfHealStub) body(t *testing.T, i int) string {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	require.Less(t, i, len(s.bodies), "request %d was never made", i)
	return string(s.bodies[i])
}

func (s *selfHealStub) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.bodies)
}

// Blind r5 #2 inverted (L2): Mallory's photo row, whose file the Files API
// no longer has, is in a group's memory. Alice's turn hits the 404 and
// self-heals; the cleanup reads the row, then Mallory's /clear or
// /clear_hard deletes it, then the cleanup writes. Its write touches only a
// live row: the cleared row is not brought back, nor inserted again.
func TestSelfHeal_CleanupDoesNotBringBackAClearedRow(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, command := range []string{"/clear", "/clear_hard"} {
		t.Run(command, func(t *testing.T) {
			stub := &selfHealStub{deadFile: "file_dead", deadFiles: 1}
			b, tg := setupBotForTest(t, 123)
			b.config.MessagePerHour, b.config.MessagePerDay = 1000, 10000
			b.anthropicClient = anthropic.NewClient(option.WithBaseURL(stub.serve(t)), option.WithAPIKey("test"), option.WithMaxRetries(0))
			oneConnection(t, b)
			sent := recordSends(tg)

			b.getOrCreateChatMemory(chatKey(groupChatID))
			photo := b.createMessage(chatKey(groupChatID), mallory.ID, mallory.Username, "user", "MALLORY-SECRET-CAPTION", true)
			photo.ImageFileIDs = []string{"file_dead"}
			require.NoError(t, b.storeMessage(&photo))
			_, ok := b.joinConversation(photo)
			require.True(t, ok)
			answerInTurn(t, b, groupChatID, "nice photo")

			var fired atomic.Bool
			// The cleanup's write, before its transaction takes the one connection.
			require.NoError(t, b.db.Callback().Update().Before("gorm:begin_transaction").Register("test:clear_mid_cleanup", func(db *gorm.DB) {
				if m, isMessage := db.Statement.Dest.(*Message); isMessage && m.FilesCleanedAt != nil && fired.CompareAndSwap(false, true) {
					b.handleUpdate(context.Background(), nil, commandUpdate(groupChatID, 999, mallory, command))
				}
			}))
			b.handleUpdate(context.Background(), nil, textUpdate(groupChatID, 1000, alice, "what was in that photo?"))
			waitIdle(t, b, groupChatID)
			require.True(t, fired.Load(), "the clear ran between the cleanup's read and its write")
			require.Contains(t, sentTexts(sent), ownClearedNotice)

			var rows []Message
			require.NoError(t, b.db.Unscoped().Where("id = ?", photo.ID).Find(&rows).Error)
			if command == "/clear_hard" {
				assert.Empty(t, rows, "the hard-deleted row is not inserted again")
			} else if assert.Len(t, rows, 1) {
				assert.True(t, rows[0].DeletedAt.Valid, "the cleared row stays deleted")
				assert.Nil(t, rows[0].FilesCleanedAt, "and is not written: the cleanup touches only a live row")
			}
			dropChatMemory(b, groupChatID) // a reload, as after a restart
			assert.NotContains(t, memoryTexts(b, groupChatID), "MALLORY-SECRET-CAPTION", "the cleared caption does not come back")
		})
	}
}

// selfHealBot is a bot whose Anthropic client talks to stub.
func selfHealBot(t *testing.T, stub *selfHealStub) *Bot {
	t.Helper()
	b, _ := historyTestBot(t, nil)
	b.anthropicClient = anthropic.NewClient(option.WithBaseURL(stub.serve(t)), option.WithAPIKey("test"), option.WithMaxRetries(0))
	return b
}

// storePhoto puts a user photo whose file the Files API has since dropped
// into the chat, with caption as its text.
func storePhoto(t *testing.T, b *Bot, chatID int64, caption string) Message {
	t.Helper()
	b.getOrCreateChatMemory(chatKey(chatID))
	m := b.createMessage(chatKey(chatID), 555, "tester", "user", caption, true)
	m.ImageFileIDs = []string{"file_dead"}
	require.NoError(t, b.storeMessage(&m))
	joined, ok := b.joinConversation(m)
	require.True(t, ok)
	return joined
}

// R4 inverted: the retry after a dead file id sends the request the turn
// built, with the image swapped for a note, not live memory. A message that
// landed meanwhile is not read, so the turn neither answers it nor files its
// reply before it, and its own flush answers it once.
func TestGetAnthropicResponse_SelfHealRetryKeepsTheSnapshot(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for name, landed := range map[string]func(t *testing.T, b *Bot, chatID int64){
		"a user message": func(t *testing.T, b *Bot, chatID int64) {
			storeUserText(t, b, chatID, "and is it still there?")
		},
		"a bot message": func(_ *testing.T, b *Bot, chatID int64) {
			b.joinConversation(Message{ChatID: chatID, Text: "a bot message filed meanwhile"})
		},
	} {
		t.Run(name, func(t *testing.T) {
			stub := &selfHealStub{deadFile: "file_dead", deadFiles: 1}
			b := selfHealBot(t, stub)
			const chatID = int64(783)
			storePhoto(t, b, chatID, "old photo")
			answerInTurn(t, b, chatID, "nice photo")
			storeUserText(t, b, chatID, "what was in that photo?")
			stub.hook = func() { landed(t, b, chatID) }

			b.respondToChat(textReq(chatID)) // 404, self-heal, retry, answer

			require.Equal(t, 2, stub.count())
			retried := stub.body(t, 1)
			role, text := lastRoleText(t, []byte(retried))
			assert.Equal(t, "user", role, "the retry ends with the user's message")
			assert.Equal(t, "what was in that photo?", text, "the one the turn read")
			assert.NotContains(t, retried, "and is it still there?", "a message that landed meanwhile is not read")
			assert.NotContains(t, retried, "a bot message filed meanwhile")
			assert.NotContains(t, retried, "file_dead", "the dead image is gone from the request")
			assert.Contains(t, retried, imageGoneText, "and a note stands in for it")
			for _, m := range b.getOrCreateChatMemory(chatKey(chatID)).Messages {
				assert.NotContains(t, m.ImageFileIDs, "file_dead", "later turns do not send it either")
			}
		})
	}
}

// The landed message's flush answers it once, after the healed turn.
func TestGetAnthropicResponse_SelfHealLeavesLateMessageToItsOwnTurn(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := &selfHealStub{deadFile: "file_dead", deadFiles: 1}
	b := selfHealBot(t, stub)
	const chatID = int64(784)
	storePhoto(t, b, chatID, "old photo")
	answerInTurn(t, b, chatID, "nice photo")
	storeUserText(t, b, chatID, "what was in that photo?")
	stub.hook = func() { storeUserText(t, b, chatID, "and is it still there?") }

	b.respondToChat(textReq(chatID))
	b.respondToChat(textReq(chatID)) // the late message's own flush

	require.Equal(t, 3, stub.count())
	role, text := lastRoleText(t, []byte(stub.body(t, 2)))
	assert.Equal(t, "user", role)
	assert.Equal(t, "and is it still there?", text)
	answered := 0
	for i := 0; i < stub.count(); i++ {
		if r, last := lastRoleText(t, []byte(stub.body(t, i))); r == "user" && last == "and is it still there?" {
			answered++
		}
	}
	assert.Equal(t, 1, answered, "the late message is answered once")
}

// A photo sent without a caption is all its message holds. Its dead file
// becomes a note, so the message keeps content, and its cache breakpoint.
func TestGetAnthropicResponse_SelfHealKeepsAPhotoOnlyMessage(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := &selfHealStub{deadFile: "file_dead", deadFiles: 1}
	b := selfHealBot(t, stub)
	const chatID = int64(794)
	storePhoto(t, b, chatID, "")

	b.respondToChat(textReq(chatID))

	require.Equal(t, 2, stub.count())
	retried := stub.body(t, 1)
	role, text := lastRoleText(t, []byte(retried))
	assert.Equal(t, "user", role)
	assert.Equal(t, imageGoneText, text)
	assert.Contains(t, retried, `"cache_control"`, "the breakpoint moved to the note")
}

// A 404 for a file the request does not hold cannot be healed by retrying.
func TestGetAnthropicResponse_SelfHealGivesUpOnAFileNotInTheRequest(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := &selfHealStub{deadFile: "file_elsewhere", deadFiles: maxSelfHealRetries + 1}
	b := selfHealBot(t, stub)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	messages := []anthropic.BetaMessageParam{anthropic.NewBetaUserMessage(anthropic.NewBetaTextBlock("hi"))}

	_, err := b.getAnthropicResponse(ctx, chatKey(795), messages, false, "alice", "", "", false, "en", 0, replySinks{})

	require.Error(t, err)
	assert.True(t, strings.Contains(err.Error(), "file_elsewhere"), err.Error())
	assert.Equal(t, 1, stub.count(), "no retry")
}

// G8 (the open half of blind H-B1 r2 #4): the Files API's docs give the 404
// of a file it no longer has as "File `<id>` not found." (not_found_error),
// not as today's "File not found: <id>". The self-heal matches the
// request's own file ID in a not-found 404, whatever the sentence: either
// form is healed, as is any other naming it, the image becoming a note,
// and the request retried once.
func TestGetAnthropicResponse_SelfHealHealsEitherNotFoundForm(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for name, message := range map[string]string{
		"the documented form":              "File `file_dead` not found.",
		"today's form":                     "File not found: file_dead",
		"another sentence naming the file": "The file 'file_dead' has expired and is no longer available.",
	} {
		t.Run(name, func(t *testing.T) {
			stub := &selfHealStub{deadFile: "file_dead", deadFiles: 1, message: message}
			b := selfHealBot(t, stub)
			_ = captureErrors(t)
			const chatID = int64(796)
			photo := storePhoto(t, b, chatID, "the receipt")
			storeUserText(t, b, chatID, "what does it say?")

			b.respondToChat(textReq(chatID))

			require.Equal(t, 2, stub.count(), "healed, and retried once")
			retried := stub.body(t, 1)
			assert.NotContains(t, retried, "file_dead", "the dead image is gone from the request")
			assert.Contains(t, retried, imageGoneText, "a note stands in for it")
			var row Message
			require.NoError(t, b.db.First(&row, photo.ID).Error)
			assert.Empty(t, row.ImageFileIDs, "its row no longer names it")
		})
	}
}

// J2 (blind H-B1 r4 #4, P4 TestProbeR4_ShowsAHealedFileIsNeverQueued-
// ForDeletion, inverted): a file the self-heal takes out of the request,
// its row and memory is also handed to the cleanup job, so a 404 that named
// it wrongly (a gateway's, echoing the request in its message) leaves no
// live upload with no row: the job deletes it, and a 404 on that delete
// (the file was gone indeed) counts as done.
func TestSelfHeal_AHealedFileIsQueuedAndItsCleanupFinishesOnA404(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := &selfHealStub{deadFile: "file_dead", deadFiles: 1, deleteGone: true,
		message: `upstream returned 404 for POST /v1/messages {"messages":[{"content":[{"source":{"file_id":"file_dead"}}]}]}`}
	b := selfHealBot(t, stub)
	liftFilesPace(b)
	_ = captureErrors(t)
	_ = captureInfo(t)
	const chatID = int64(7977)
	photo := storePhoto(t, b, chatID, "the receipt")
	storeUserText(t, b, chatID, "what does it say?")

	b.respondToChat(textReq(chatID))

	require.Equal(t, 2, stub.count(), "healed and retried")
	var row Message
	require.NoError(t, b.db.First(&row, photo.ID).Error)
	assert.Empty(t, row.ImageFileIDs, "the row no longer names it")
	var queued []FileCleanup
	require.NoError(t, b.db.Where("file_id = ?", "file_dead").Find(&queued).Error)
	require.Len(t, queued, 1, "its delete is queued")
	assert.Equal(t, b.botID, queued[0].BotID)

	done, failed := b.runFileCleanup(context.Background())

	assert.Equal(t, 1, done, "a 404 on its delete counts as done")
	assert.Zero(t, failed)
	assert.Empty(t, pendingDeletes(t, b))
}

// J2 (blind H-B1 r4 #4): only the Anthropic API's own not-found error heals:
// a 404 whose body is JSON with error.type not_found_error and one of the
// request's files, a whole ID, in error.message. A file ID elsewhere in the
// body (a gateway echoing the request), another error type, or a body that
// is not JSON is the model's 404, as any other: no retry, and the photo,
// its row and memory keep the file.
func TestSelfHeal_OnlyTheAPIsNotFoundNamingTheFileHeals(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for name, body := range map[string]string{
		"the ID outside error.message": `{"type":"error","error":{"type":"not_found_error","message":"Not found."},"request":{"messages":[{"content":[{"source":{"file_id":"file_dead"}}]}]}}`,
		"another error type":           `{"type":"error","error":{"type":"invalid_request_error","message":"File not found: file_dead"}}`,
		"a body that is not JSON":      `File not found: file_dead`,
		"no error object":              `{"detail":"File not found: file_dead"}`,
	} {
		t.Run(name, func(t *testing.T) {
			stub := &selfHealStub{deadFile: "file_dead", deadFiles: 1, rawBody: body}
			b := selfHealBot(t, stub)
			_ = captureErrors(t)
			_ = captureInfo(t)
			const chatID = int64(7978)
			photo := storePhoto(t, b, chatID, "the receipt")
			storeUserText(t, b, chatID, "what does it say?")

			b.respondToChat(textReq(chatID))

			assert.Equal(t, 1, stub.count(), "no retry")
			var row Message
			require.NoError(t, b.db.First(&row, photo.ID).Error)
			assert.Equal(t, []string{"file_dead"}, row.ImageFileIDs, "its row keeps it")
			assert.Empty(t, pendingDeletes(t, b), "and no delete of it is queued")
			for _, m := range b.getOrCreateChatMemory(chatKey(chatID)).Messages {
				if m.ID == photo.ID {
					assert.Equal(t, []string{"file_dead"}, m.ImageFileIDs, "nor does memory lose it")
				}
			}
		})
	}
}

// selfHealAlbum stores, in the Business chat, the customer's album row of
// photos 20 (captioned "ALBUM"), 21 and 22, each with its upload f<id>,
// aligned, as its record write (recordAlbum) writes it.
func selfHealAlbum(t *testing.T, b *Bot) Message {
	t.Helper()
	row := b.createMessage(shopChat, customer.ID, customer.Username, "user", "ALBUM", true)
	row.ImageFileIDs, row.TelegramMessageIDs, row.TelegramMessageID = []string{"f20", "f21", "f22"}, []int{20, 21, 22}, 20
	require.NoError(t, b.storeMessage(&row))
	return row
}

// afterStripRead runs also, once, right after the dead-upload strip
// (markFilesPendingCleanup) has read the conversation's rows, and before it
// writes; it returns whether it ran.
func afterStripRead(t *testing.T, b *Bot, also func()) *atomic.Bool {
	t.Helper()
	var fired atomic.Bool
	require.NoError(t, b.db.Callback().Query().After("gorm:query").Register("test:after_strip_read", func(db *gorm.DB) {
		if db.Statement.Table == "messages" && strings.Contains(db.Statement.SQL.String(), "image_file_ids IS NOT NULL") &&
			fired.CompareAndSwap(false, true) {
			also()
		}
	}))
	t.Cleanup(func() { _ = b.db.Callback().Query().Remove("test:after_strip_read") })
	return &fired
}

// contendStrips makes the next misses writes of an upload strip to row
// miss their compare-and-set: before each, another write gives the row one
// more upload, f_meanwhile_<n>, and its message, 1000+n (misses < 0: every
// write). It returns how many it made miss.
func contendStrips(t *testing.T, b *Bot, row uint, misses int32) *atomic.Int32 {
	t.Helper()
	var n atomic.Int32
	require.NoError(t, b.db.Callback().Update().Before("gorm:begin_transaction").Register("test:contend_strip", func(db *gorm.DB) {
		m, ok := db.Statement.Dest.(*Message)
		if !ok || m == nil || !slices.Contains(db.Statement.Selects, "ImageFileIDs") || slices.Contains(db.Statement.Selects, "Text") {
			return // not a strip (a trim and a recording write the text too)
		}
		if misses >= 0 && n.Load() >= misses {
			return
		}
		i := n.Add(1)
		assert.NoError(t, b.db.Session(&gorm.Session{NewDB: true, SkipHooks: true}).Exec(`UPDATE messages SET
			image_file_ids = json_insert(image_file_ids, '$[#]', ?), telegram_message_ids = json_insert(COALESCE(telegram_message_ids, '[]'), '$[#]', ?)
			WHERE id = ?`, fmt.Sprintf("f_meanwhile_%d", i), 1000+i, row).Error) // another write, meanwhile
	}))
	t.Cleanup(func() { _ = b.db.Callback().Update().Remove("test:contend_strip") })
	return &n
}

// meanwhile is what contendStrips gave a row in n writes: its uploads and
// their messages.
func meanwhile(n int) (files []string, ids []int) {
	for i := 1; i <= n; i++ {
		files, ids = append(files, fmt.Sprintf("f_meanwhile_%d", i)), append(ids, 1000+i)
	}
	return files, ids
}

// Scoped r3 I-1 (SX1, for photos; live since 8c59dd6): a Business
// deletion's trim of photo 21 that lands between the dead-upload strip's
// read of the conversation's rows and its write is never undone: the strip
// writes only while the row is as it read it (a compare-and-set), and
// otherwise reads it again and strips that. Photo 21 and its upload stay
// out of the row, so no reload sends them to the model while their paced
// delete is pending (D4), and the dead upload's strip still lands.
func TestSelfHeal_AStripRacingABusinessTrimNeverUndoesIt(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, stub := businessVideoBot(t)
	_ = captureInfo(t)
	_ = captureErrors(t)
	row := selfHealAlbum(t, b)
	fired := afterStripRead(t, b, func() {
		b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 21)) // the customer deletes photo 21, meanwhile
	})

	updated, err := b.markFilesPendingCleanup(context.Background(), shopChat, []string{"f22"})

	require.NoError(t, err)
	require.True(t, fired.Load(), "the trim landed between the strip's read and its write")
	assert.Equal(t, 1, updated)
	left := albumRow(t, b, row.ID)
	assert.Equal(t, []int{20}, left.TelegramMessageIDs, "the deleted photo's message stays out, and the dead upload's goes")
	assert.Equal(t, []string{"f20"}, left.ImageFileIDs, "the deleted photo's upload stays out, and the dead one goes")
	assert.Equal(t, 20, left.TelegramMessageID)
	assert.Equal(t, "ALBUM", left.Text)
	assert.Contains(t, stub.deletedFiles(), "/v1/files/f21", "the trim deleted its upload")
}

// K1: the strip touches only a live row: a /clear (soft) or a /clear_hard
// of the conversation that lands between its read and its write leaves
// the row as the clear left it, and nothing of it is written.
func TestSelfHeal_AStripNeverWritesARowClearedMeanwhile(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, command := range []string{"/clear", "/clear_hard"} {
		t.Run(command, func(t *testing.T) {
			b, _ := businessVideoBot(t)
			_ = captureInfo(t)
			_ = captureErrors(t)
			row := selfHealAlbum(t, b)
			fired := afterStripRead(t, b, func() {
				b.handleUpdate(context.Background(), nil, businessCommand(customer.ID, 99, customer, command))
			})

			updated, err := b.markFilesPendingCleanup(context.Background(), shopChat, []string{"f22"})

			require.NoError(t, err)
			require.True(t, fired.Load(), "the clear landed between the strip's read and its write")
			assert.Zero(t, updated)
			left := albumRow(t, b, row.ID)
			if command == "/clear_hard" {
				assert.Zero(t, left.ID, "deleted for good, and not written again")
				return
			}
			require.NotZero(t, left.ID)
			assert.True(t, left.DeletedAt.Valid, "the cleared row stays deleted")
			assert.Equal(t, []string{"f20", "f21", "f22"}, left.ImageFileIDs, "and is not written")
			assert.Equal(t, []int{20, 21, 22}, left.TelegramMessageIDs)
			assert.Nil(t, left.FilesCleanedAt)
		})
	}
}

// K1: the strip's compare-and-set tries trimAttempts times at most, as an
// album's trim does: it strips a row another write changed 63 times under
// it, and gives up on one changed 64 times (errAlbumRowContended), having
// written no copy it read: the row is as the last other write left it,
// its dead upload with it, which a later request heals again (selfHeal).
func TestSelfHeal_AStripTriesSixtyFourTimesAndWritesNoStaleCopy(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for misses, gives := range map[int32]bool{63: false, 64: true} {
		t.Run(fmt.Sprintf("%d misses", misses), func(t *testing.T) {
			b, _ := businessVideoBot(t)
			row := selfHealAlbum(t, b)
			n := contendStrips(t, b, row.ID, misses)

			updated, err := b.markFilesPendingCleanup(context.Background(), shopChat, []string{"f22"})

			assert.EqualValues(t, misses, n.Load())
			files, ids := meanwhile(int(misses))
			left := albumRow(t, b, row.ID)
			if gives {
				require.ErrorIs(t, err, errAlbumRowContended, "it gives up")
				assert.Zero(t, updated)
				assert.Equal(t, append([]string{"f20", "f21", "f22"}, files...), left.ImageFileIDs, "no stale copy is written")
				assert.Equal(t, append([]int{20, 21, 22}, ids...), left.TelegramMessageIDs)
				assert.Nil(t, left.FilesCleanedAt)
				return
			}
			require.NoError(t, err, "it strips the row as it is now")
			assert.Equal(t, 1, updated)
			assert.Equal(t, append([]string{"f20", "f21"}, files...), left.ImageFileIDs, "the other writes all stay")
			assert.Equal(t, append([]int{20, 21}, ids...), left.TelegramMessageIDs)
		})
	}
}

// K1: what the self-heal does when its strip gives up: the turn is healed
// all the same (the image a note, the request retried once), memory loses
// the dead upload, its delete is queued, and the failure is logged; the
// row keeps the dead upload (no stale copy is written over the other
// writes), so a request that reads it later 404s and heals again, bounded
// as every heal is (selfHealBound).
func TestSelfHeal_AStripThatGivesUpStillHealsTheTurn(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := &selfHealStub{deadFile: "file_dead", deadFiles: 1}
	b := selfHealBot(t, stub)
	logged := captureErrors(t)
	_ = captureInfo(t)
	const chatID = int64(7979)
	photo := storePhoto(t, b, chatID, "the receipt")
	storeUserText(t, b, chatID, "what does it say?")
	n := contendStrips(t, b, photo.ID, -1)

	b.respondToChat(textReq(chatID))

	require.Equal(t, 2, stub.count(), "healed and retried")
	assert.NotContains(t, stub.body(t, 1), "file_dead", "the retry leaves the dead image out")
	assert.EqualValues(t, trimAttempts, n.Load(), "the strip tried trimAttempts times")
	assert.Contains(t, logged.String(), fmt.Sprintf("[test_bot] stripping dead uploads from message row %d: %v", photo.ID, errAlbumRowContended))
	assert.Equal(t, 1, strings.Count(logged.String(), errAlbumRowContended.Error()), "logged once, by its row (HC2-35)")
	assert.NotContains(t, logged.String(), "mark files pending cleanup", "and not again by the self-heal")
	files, _ := meanwhile(trimAttempts)
	assert.Equal(t, append([]string{"file_dead"}, files...), albumRow(t, b, photo.ID).ImageFileIDs, "the row is as the other writes left it")
	for _, m := range b.getOrCreateChatMemory(chatKey(chatID)).Messages {
		if m.ID == photo.ID {
			assert.Empty(t, m.ImageFileIDs, "memory lost the dead upload")
		}
	}
	var queued []FileCleanup
	require.NoError(t, b.db.Where("file_id = ?", "file_dead").Find(&queued).Error)
	assert.Len(t, queued, 1, "its delete is queued")
}

// HC2-35: a self-heal whose read of the rows to strip fails heals the turn
// all the same, and the failure is logged once, with the bot's prefix.
func TestSelfHeal_AFailedReadOfTheRowsToStripIsLoggedOnce(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := &selfHealStub{deadFile: "file_dead", deadFiles: 1}
	b := selfHealBot(t, stub)
	logged := captureErrors(t)
	_ = captureInfo(t)
	const chatID = int64(7980)
	photo := storePhoto(t, b, chatID, "the receipt")
	storeUserText(t, b, chatID, "what does it say?")
	require.NoError(t, b.db.Callback().Query().Before("gorm:query").Register("test:fail_strip_scan", func(db *gorm.DB) {
		if db.Statement.Table == "messages" && strings.Contains(fmt.Sprint(db.Statement.Clauses["WHERE"].Expression), "image_file_ids IS NOT NULL") {
			_ = db.AddError(errors.New("disk I/O error"))
		}
	}))
	t.Cleanup(func() { _ = b.db.Callback().Query().Remove("test:fail_strip_scan") })

	b.respondToChat(textReq(chatID))

	require.Equal(t, 2, stub.count(), "healed and retried")
	assert.Equal(t, 1, strings.Count(logged.String(), "scan rows for cleanup"), "logged once")
	assert.Contains(t, logged.String(), "[test_bot] mark files pending cleanup: scan rows for cleanup: disk I/O error")
	assert.Equal(t, []string{"file_dead"}, albumRow(t, b, photo.ID).ImageFileIDs, "the row, unread, keeps its dead upload")
}

// Batch E1's fresh pass over markFilesPendingCleanup (r5_mark_no_empty_guard):
// a strip of no dead upload reads nothing, so a read that would fail fails
// nothing: no error, no log, no row written.
func TestSelfHeal_AStripOfNoDeadUploadReadsNothing(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	logged := captureErrors(t)
	k := chatKey(9300)
	row := b.createMessage(k, 555, "tester", "user", "a", true)
	row.ImageFileIDs = []string{"f_ok"}
	require.NoError(t, b.storeMessage(&row))
	require.NoError(t, b.db.Callback().Query().Before("gorm:query").Register("test:fail_reads", func(db *gorm.DB) {
		_ = db.AddError(errors.New("disk I/O error"))
	}))
	t.Cleanup(func() { _ = b.db.Callback().Query().Remove("test:fail_reads") })
	writes := countStatements(t, b, "update", "messages")

	for _, none := range [][]string{nil, {}} {
		updated, err := b.markFilesPendingCleanup(context.Background(), k, none)
		require.NoError(t, err)
		assert.Zero(t, updated)
	}

	assert.Empty(t, logged.String())
	assert.Zero(t, writes.Load())
}

// Batch E1's fresh pass over markFilesPendingCleanup
// (r5_mark_cleaned_at_zero): a self-heal's strip that takes a row's last
// upload records when it went (FilesCleanedAt): the time of the strip.
func TestSelfHeal_AStripOfARowsLastUploadRecordsWhenItWent(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	_ = captureErrors(t)
	k := chatKey(9301)
	row := b.createMessage(k, 555, "tester", "user", "a", true)
	row.ImageFileIDs = []string{"f_dead"}
	require.NoError(t, b.storeMessage(&row))
	before := time.Now()

	updated, err := b.markFilesPendingCleanup(context.Background(), k, []string{"f_dead"})

	require.NoError(t, err)
	assert.Equal(t, 1, updated)
	left := albumRow(t, b, row.ID)
	assert.Nil(t, left.ImageFileIDs, "its last upload went")
	require.NotNil(t, left.FilesCleanedAt)
	assert.WithinRange(t, *left.FilesCleanedAt, before.Add(-time.Second), time.Now().Add(time.Second), "when it went")
}

// Blind r4 Minor 1 (P1b inverted; scoped r4 finding 4): the request-time
// strip goes on past a row it cannot strip. Two rows hold the dead upload;
// another write changes the first before each of its strip's tries
// (contendStrips), so its strip gives up: the second is stripped all the
// same, the first keeps its dead upload (a later request that reads it
// heals it again), and the error names the first, as the log does. (Until
// HC2-31 the first one's list held the JSON text null, which the
// compare-and-set never matched; it now matches as read.)
func TestSelfHeal_AStripGoesOnPastARowItCannotStrip(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	logged := captureErrors(t)
	_ = captureInfo(t)
	k := chatKey(9200)
	first := b.createMessage(k, 555, "tester", "user", "a", true)
	first.ImageFileIDs = []string{"f_dead"}
	require.NoError(t, b.storeMessage(&first))
	second := b.createMessage(k, 555, "tester", "user", "b", true)
	second.ImageFileIDs = []string{"f_dead", "f_ok"}
	require.NoError(t, b.storeMessage(&second))
	contendStrips(t, b, first.ID, trimAttempts)

	updated, err := b.markFilesPendingCleanup(context.Background(), k, []string{"f_dead"})

	assert.Equal(t, 1, updated, "the second row is written")
	assert.Equal(t, []string{"f_ok"}, albumRow(t, b, second.ID).ImageFileIDs, "and stripped, though the first one's strip failed")
	assert.Equal(t, "f_dead", albumRow(t, b, first.ID).ImageFileIDs[0], "the first keeps its dead upload")
	require.ErrorIs(t, err, errAlbumRowContended)
	assert.Contains(t, err.Error(), fmt.Sprintf("update row %d: ", first.ID))
	assert.Contains(t, logged.String(), fmt.Sprintf("message row %d: %v", first.ID, errAlbumRowContended), "logged by its row")
}

// L2, flipped by HC2-31 (option B): a row whose message list is the JSON
// text null or the empty text, among other rows holding the same dead
// upload. The strip compares the columns as read, byte for byte (col IS ?),
// so that row is stripped with the others, each on its first try: until
// HC2-31 its compare missed on null every time (errAlbumRowContended), and
// SQLite's json() refused the empty text ("malformed JSON"). The odd list,
// which gorm reads as none, is written as none: NULL.
func TestSelfHeal_AStripOfAnOddListLeavesTheOtherRowsStripped(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, shape := range []string{"null", ""} {
		t.Run(fmt.Sprintf("telegram_message_ids %q", shape), func(t *testing.T) {
			b, _ := historyTestBot(t, nil)
			logged := captureErrors(t)
			_ = captureInfo(t)
			k := chatKey(9300)
			var rows []Message
			for i := range 3 {
				row := b.createMessage(k, 555, "tester", "user", fmt.Sprintf("photo %d", i), true)
				row.ImageFileIDs, row.TelegramMessageIDs = []string{"f_dead", fmt.Sprintf("f_%d", i)}, []int{100 + i, 200 + i}
				require.NoError(t, b.storeMessage(&row))
				rows = append(rows, row)
			}
			odd := rows[1]
			require.NoError(t, b.db.Exec("UPDATE messages SET telegram_message_ids = ? WHERE id = ?", shape, odd.ID).Error)

			writes := countStatements(t, b, "update", "messages")

			updated, err := b.markFilesPendingCleanup(context.Background(), k, []string{"f_dead"})

			require.NoError(t, err)
			assert.Equal(t, 3, updated, "every row is written")
			assert.EqualValues(t, 3, writes.Load(), "each on its first try")
			for _, i := range []int{0, 2} {
				left := albumRow(t, b, rows[i].ID)
				assert.Equal(t, []string{fmt.Sprintf("f_%d", i)}, left.ImageFileIDs, "row %d is stripped", i)
				assert.Equal(t, []int{200 + i}, left.TelegramMessageIDs, "with its photo's message")
			}
			var raw struct{ Files, Items *string }
			require.NoError(t, b.db.Raw("SELECT image_file_ids AS files, telegram_message_ids AS items FROM messages WHERE id = ?", odd.ID).Scan(&raw).Error)
			require.NotNil(t, raw.Files)
			assert.Equal(t, `["f_1"]`, *raw.Files, "the odd row is stripped of its dead upload")
			assert.Nil(t, raw.Items, "its list, none as gorm reads it, written as none")
			assert.NotContains(t, logged.String(), errAlbumRowContended.Error())
			assert.NotContains(t, logged.String(), "malformed JSON")
		})
	}
}
