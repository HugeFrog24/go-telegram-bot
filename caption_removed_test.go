package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// An edit that takes a message's caption away takes it out of the row and
// out of memory, so the model never reads it again, and otherwise acts as
// any edit does. An edit that has no text for another reason (a voice
// note's, a sticker's, a location's) changes nothing.

// uncaptioned is from's edit, in shopChat, of their message id, of the kind
// media sets, that leaves it with no text and no caption.
func uncaptioned(from *models.User, id int, media func(*models.Message)) *models.Update {
	u := textEdited(from, id, "")
	media(u.EditedBusinessMessage)
	return u
}

// asPhoto makes m a photo's message.
func asPhoto(m *models.Message) { m.Photo = []models.PhotoSize{{FileID: "p", Width: 1, Height: 1}} }

// captionedKinds are the kinds of message whose stored text is their
// caption, whoever sent them.
var captionedKinds = map[string]func(*models.Message){
	"a photo": asPhoto,
	"a video": func(m *models.Message) { m.Video = &models.Video{FileID: "v"} },
	"a GIF": func(m *models.Message) {
		m.Animation, m.Document = &models.Animation{FileID: "a"}, &models.Document{FileID: "a"}
	},
	"a file":     func(m *models.Message) { m.Document = &models.Document{FileID: "d", MimeType: "application/pdf"} },
	"audio":      func(m *models.Message) { m.Audio = &models.Audio{FileID: "s"} },
	"paid media": func(m *models.Message) { m.PaidMedia = &models.PaidMediaInfo{StarCount: 1} },
}

// uncaptionedKinds are kinds whose stored text, if any, is no caption.
var uncaptionedKinds = map[string]func(*models.Message){
	"a sticker":     func(m *models.Message) { m.Sticker = &models.Sticker{FileID: "s", Emoji: "😀"} },
	"a live place":  func(m *models.Message) { m.Location = &models.Location{Latitude: 1, Longitude: 2} },
	"a poll":        func(m *models.Message) { m.Poll = &models.Poll{ID: "1", Question: "q"} },
	"a round video": func(m *models.Message) { m.VideoNote = &models.VideoNote{FileID: "n"} },
	"nothing known": func(*models.Message) {},
}

// asVoice makes m a voice note's message.
func asVoice(m *models.Message) { m.Voice = &models.Voice{FileID: "voice-file"} }

// storedCaption stores in shopChat from's message 30, of role, whose text is
// "CAPTION", with memory in the state memory names.
func storedCaption(t *testing.T, b *Bot, from *models.User, role, memory string) Message {
	t.Helper()
	row := b.createMessage(shopChat, from.ID, from.Username, role, "CAPTION", role != roleBusinessOwner)
	row.UserID, row.Username, row.TelegramMessageID = from.ID, from.Username, 30
	require.NoError(t, b.storeMessage(&row))
	if memory != "not loaded" {
		b.getOrCreateChatMemory(shopChat)
	}
	if memory == "loaded without it" {
		forgetCopy(b, shopChat, row.ID)
	}
	return row
}

// Whoever sent the message, whatever its kind, and whether memory holds it
// or not, a caption taken away is gone from the row and from memory, and
// marked erased. Every other kind keeps its text, a voice note its
// transcript.
func TestCaptionRemoved_ByKind(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	run := func(name string, from *models.User, role string, media func(*models.Message), gone bool) {
		for _, memory := range []string{"holding it", "not loaded", "loaded without it"} {
			t.Run(fmt.Sprintf("%s, %s, memory %s", name, role, memory), func(t *testing.T) {
				b, _ := historyTestBot(t, nil)
				_ = captureInfo(t)
				row := storedCaption(t, b, from, role, memory)
				b.walErased().Store(false)

				b.handleUpdate(context.Background(), nil, uncaptioned(from, 30, media))
				waitAllIdle(t, b)

				want := "CAPTION"
				if gone {
					want = ""
				}
				assert.Equal(t, want, albumRow(t, b, row.ID).Text, "the row")
				if held, ok := heldCopy(b, row.ID); ok {
					assert.Equal(t, want, held.Text, "memory's copy")
				}
				assert.Equal(t, gone, b.walErased().Load(), "marked erased")
			})
		}
	}
	peer := &models.User{ID: 9009, Username: "peer"}
	senders := map[string]*models.User{"user": customer, roleBusinessOwner: shop, rolePeerBusiness: peer}
	for role, from := range senders {
		for name, media := range captionedKinds {
			run(name, from, role, media, true)
		}
		for name, media := range uncaptionedKinds {
			run(name, from, role, media, false)
		}
		run("a voice note", from, role, asVoice, role != "user") // a user's is stored as its transcript
	}
}

// What the business owner sends with a caption is stored by it, a voice note
// too: taken away, it is in no later request.
func TestCaptionRemoved_FromWhatTheOwnerSent(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	kinds := map[string]func(*models.Message){"a voice note": asVoice}
	for name, media := range captionedKinds {
		kinds[name] = media
	}
	for name, media := range kinds {
		t.Run(name, func(t *testing.T) {
			stub := newAnthropicStub(t, answer("At 9."))
			b, _ := historyTestBot(t, stub)
			_ = captureInfo(t)
			sent := ownerText(70, "")
			sent.BusinessMessage.Caption = "SECRET caption"
			media(sent.BusinessMessage)
			b.handleUpdate(context.Background(), nil, sent)
			require.Equal(t, []string{"SECRET caption"}, memoryIn(b, shopChat))

			b.handleUpdate(context.Background(), nil, uncaptioned(shop, 70, media))
			b.handleUpdate(context.Background(), nil, businessText("bc1", 71, customer, "when do you open?"))
			waitAllIdle(t, b)

			require.Len(t, stub.requestBetas(), 1)
			assert.False(t, requestHas(t, stub, 0, "SECRET"))
			assert.False(t, storedAnywhere(t, b, "SECRET caption"))
			assertNoEmptyText(t, stub.body(t, 0))
		})
	}
}

// assertNoEmptyText checks that no message of request body has no content,
// and no text block of it is empty, both of which the API refuses.
func assertNoEmptyText(t *testing.T, body []byte) {
	t.Helper()
	var req struct {
		Messages []struct {
			Role    string
			Content []struct{ Type, Text string }
		}
	}
	require.NoError(t, json.Unmarshal(body, &req))
	require.NotEmpty(t, req.Messages)
	for i, m := range req.Messages {
		assert.NotEmpty(t, m.Content, "message %d", i)
		for _, c := range m.Content {
			assert.False(t, c.Type == "text" && strings.TrimSpace(c.Text) == "", "message %d holds an empty text block", i)
		}
	}
	assert.Equal(t, "user", req.Messages[len(req.Messages)-1].Role, "the request ends with a user's message")
}

// With no caption stored there is nothing to take away: nothing is written,
// no window is re-armed, no turn restarted, and no rate token spent.
func TestCaptionRemoved_WhereNoneIsStoredItDoesNothing(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, memory := range []string{"holding it", "loaded without it"} {
		t.Run("memory "+memory, func(t *testing.T) {
			b, _ := historyTestBot(t, nil)
			b.config.DebounceMs = int(bufferOnly / time.Millisecond)
			logged := captureInfo(t)
			row := storedCaption(t, b, customer, "user", memory)
			require.NoError(t, b.db.Model(&Message{}).Where("id = ?", row.ID).Update("text", "").Error)
			b.chatMemoriesMu.Lock()
			for i := range b.chatMemories[shopChat].Messages {
				b.chatMemories[shopChat].Messages[i].Text = ""
			}
			b.chatMemoriesMu.Unlock()
			b.handleUpdate(context.Background(), nil, businessText("bc1", 31, customer, "a question"))
			b.intakeBuffersMu.Lock()
			timer := b.intakeBuffers[shopChat].timer
			b.intakeBuffersMu.Unlock()
			b.walErased().Store(false)
			before := tokensLeft(b, customer.ID)
			writes := atEditWrite(t, b, "", nil)

			b.handleUpdate(context.Background(), nil, uncaptioned(customer, 30, asPhoto))

			if memory == "holding it" {
				assert.Zero(t, writes.Load(), "no write is tried")
			}
			assert.False(t, b.walErased().Load(), "nothing was written")
			assert.InDelta(t, before, tokensLeft(b, customer.ID), 0.5)
			b.intakeBuffersMu.Lock()
			defer b.intakeBuffersMu.Unlock()
			assert.Same(t, timer, b.intakeBuffers[shopChat].timer)
			assert.NotContains(t, logged.String(), "edit to")
		})
	}
}

// A caption taken away while its photo, or its album, is being prepared,
// whichever item was handled first, on a bot with video on or off, is not on
// the row as recorded, nor in the request.
func TestCaptionRemoved_DuringItsUpload(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, video := range []bool{true, false} {
		for _, first := range []bool{true, false} {
			t.Run(fmt.Sprintf("an album, video on %v, the captioned item handled first %v", video, first), func(t *testing.T) {
				b, stub, logged := earlyEditBot(t, video)
				started, release := stub.holdUploads(t)
				photosOfAlbum(b, map[int]string{21: "OLD caption"}, handledOrder(first)...)
				await(t, started, "the album's uploads")

				b.handleUpdate(context.Background(), nil, uncaptioned(customer, 21, asPhoto))
				release()
				albumAnswered(t, b, stub)

				row := albumRow(t, b, rowOfAlbum(t, b))
				assert.Empty(t, row.Text)
				assert.Equal(t, 21, row.TelegramMessageID)
				assert.Equal(t, []int{20, 21}, row.TelegramMessageIDs)
				assert.Len(t, row.ImageFileIDs, 2, "both photos stay")
				assert.False(t, requestHas(t, stub, 0, "OLD caption"))
				assertNoEmptyText(t, stub.body(t, 0))
				assert.NotContains(t, logged.String(), "not applied")
			})
		}
	}
	t.Run("a photo", func(t *testing.T) {
		b, stub, _ := earlyEditBot(t, false)
		started, release := stub.holdUploads(t)
		done := make(chan struct{})
		go func() {
			defer close(done)
			b.handleUpdate(context.Background(), nil, &models.Update{BusinessMessage: shopPhoto(20, "", "OLD caption")})
		}()
		await(t, started, "the photo's upload")

		b.handleUpdate(context.Background(), nil, uncaptioned(customer, 20, asPhoto))
		release()
		await(t, done, "the photo's turn")
		waitAllIdle(t, b)

		assert.Empty(t, albumRow(t, b, rowOfAlbum(t, b)).Text)
		require.Len(t, stub.requestBetas(), 1)
		assert.False(t, requestHas(t, stub, 0, "OLD caption"))
		assertNoEmptyText(t, stub.body(t, 0))
	})
}

// The turn that reads the caption and has shown nothing restarts without it,
// once, unless its sender is over the rate limit; the rerun is no emoji
// answer. An answered message's removal only corrects the record.
func TestCaptionRemoved_ActsAsAnEdit(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	start := func(t *testing.T) (b *Bot, row Message, turn *chatTurn, turnCtx context.Context) {
		b, _ = historyTestBot(t, nil)
		_ = captureInfo(t)
		row = storePhotoFrom(t, b, shopChat, customer, 30, "f30")
		req := turnRequest{ctx: context.Background(), userID: customer.ID}.to(shopTarget)
		turn, turnCtx, ok := b.beginTextTurn(req, row.Seq)
		require.True(t, ok)
		return b, row, turn, turnCtx
	}
	t.Run("the turn reading it restarts", func(t *testing.T) {
		b, row, turn, turnCtx := start(t)
		before := tokensLeft(b, customer.ID)
		b.handleUpdate(context.Background(), nil, uncaptioned(customer, 30, asPhoto))
		assert.ErrorIs(t, turnCtx.Err(), context.Canceled)
		assert.InDelta(t, before-1, tokensLeft(b, customer.ID), 0.5, "it costs what an edit does")
		assert.Empty(t, albumRow(t, b, row.ID).Text)
		next := b.finishTurn(turn)
		require.NotNil(t, next)
		assert.False(t, next.isEmojiOnly)
	})
	t.Run("not over the rate limit", func(t *testing.T) {
		b, row, turn, turnCtx := start(t)
		for b.editToken(profile{id: customer.ID}.limitIn(shopTarget)) {
		}
		b.handleUpdate(context.Background(), nil, uncaptioned(customer, 30, asPhoto))
		assert.NoError(t, turnCtx.Err())
		assert.Empty(t, albumRow(t, b, row.ID).Text, "the record is corrected all the same")
		b.finishTurn(turn)
	})
	t.Run("a quiet window is re-armed", func(t *testing.T) {
		b, _ := historyTestBot(t, nil)
		b.config.DebounceMs = int(bufferOnly / time.Millisecond)
		_ = captureInfo(t)
		storePhotoFrom(t, b, shopChat, customer, 30, "f30")
		b.handleUpdate(context.Background(), nil, businessText("bc1", 31, customer, "a question"))
		b.intakeBuffersMu.Lock()
		timer := b.intakeBuffers[shopChat].timer
		b.intakeBuffersMu.Unlock()
		b.handleUpdate(context.Background(), nil, uncaptioned(customer, 30, asPhoto))
		b.intakeBuffersMu.Lock()
		defer b.intakeBuffersMu.Unlock()
		assert.NotSame(t, timer, b.intakeBuffers[shopChat].timer)
	})
	t.Run("answered", func(t *testing.T) {
		b, _ := historyTestBot(t, nil)
		logged := captureInfo(t)
		row := storePhotoFrom(t, b, chatKey(customer.ID), customer, 30, "f30")
		answerInTurn(t, b, customer.ID, "A photo.")
		before := tokensLeft(b, customer.ID)
		u := uncaptioned(customer, 30, asPhoto)
		u.EditedMessage, u.EditedBusinessMessage = u.EditedBusinessMessage, nil
		u.EditedMessage.BusinessConnectionID = ""
		b.handleUpdate(context.Background(), nil, u)
		assert.Empty(t, albumRow(t, b, row.ID).Text)
		assert.InDelta(t, before, tokensLeft(b, customer.ID), 0.5)
		assert.NotContains(t, logged.String(), "restarted")
	})
}

// An album whose captioned photo a strip took no longer lists it: its
// caption can be taken away all the same, by an edit of that photo alone.
func TestCaptionRemoved_OfAnAlbumThatNoLongerListsItsItem(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, memory := range []string{"holding it", "not loaded", "loaded without it"} {
		t.Run("memory "+memory, func(t *testing.T) {
			b, _ := historyTestBot(t, nil)
			_ = captureInfo(t)
			_ = captureErrors(t)
			row := editedAlbum(t, b)
			_, err := b.stripUploads(row.ID, map[string]bool{"f20": true})
			require.NoError(t, err)
			if memory != "not loaded" {
				b.getOrCreateChatMemory(shopChat)
			}
			if memory == "loaded without it" {
				forgetCopy(b, shopChat, row.ID)
			}

			for _, other := range []int{21, 22} {
				b.handleUpdate(context.Background(), nil, uncaptioned(customer, other, asPhoto))
				require.Equal(t, "ALBUM", albumRow(t, b, row.ID).Text, "item %d's caption is not the album's", other)
			}
			b.handleUpdate(context.Background(), nil, uncaptioned(customer, 20, asPhoto))
			waitAllIdle(t, b)

			left := albumRow(t, b, row.ID)
			assert.Empty(t, left.Text)
			assert.Equal(t, []int{21, 22}, left.TelegramMessageIDs, "the other photos stay")
			assert.Equal(t, []string{"f21", "f22"}, left.ImageFileIDs)
			if held, ok := heldCopy(b, row.ID); ok {
				assert.Empty(t, held.Text)
				assert.Len(t, held.ImageFileIDs, 2)
			}
		})
	}
}

// A message deleted, by a deletion handled before the edit, at its write, or
// still owed past its tombstone, is not edited, and nothing acts on it.
func TestCaptionRemoved_FromADeletedMessageActsOnNothing(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, when := range []string{"before", "at its write", "owed past its tombstone"} {
		t.Run(when, func(t *testing.T) {
			b, _ := businessVideoBot(t)
			logged := captureInfo(t)
			_ = captureErrors(t)
			row := editedAlbum(t, b)
			b.getOrCreateChatMemory(shopChat)
			held, ok := heldCopy(b, row.ID)
			require.True(t, ok)
			req := turnRequest{ctx: context.Background(), userID: customer.ID}.to(shopTarget)
			turn, turnCtx, ok := b.beginTextTurn(req, held.Seq)
			require.True(t, ok)
			failing := failTrims(t, b.db)
			remove := func() { b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, 20)) }
			var also func()
			switch when {
			case "before":
				failing.Store(false)
				remove()
			case "at its write":
				failing.Store(false)
				also = remove
			default:
				remove()
				failing.Store(false)
				b.clock.(*MockClock).Advance(tombstoneTTL + time.Minute)
				b.chatMemoriesMu.Lock()
				for i := range b.chatMemories[shopChat].Messages {
					b.chatMemories[shopChat].Messages[i].Text = "ALBUM" // a copy the owed trim was not applied to
				}
				b.chatMemoriesMu.Unlock()
			}
			atEditWrite(t, b, "", also)
			before := tokensLeft(b, customer.ID)
			hadEnded := turnCtx.Err() != nil

			b.handleUpdate(context.Background(), nil, uncaptioned(customer, 20, asPhoto))

			assert.Equal(t, hadEnded, turnCtx.Err() != nil, "the edit restarted nothing")
			assert.NotContains(t, logged.String(), "restarted the running turn")
			assert.InDelta(t, before, tokensLeft(b, customer.ID), 0.5)
			b.finishTurn(turn)
		})
	}
}

// emptiedPhoto stores from's photo msgID in k, whose upload then dies and
// whose caption is then taken away: a row with neither text nor media.
func emptiedPhoto(t *testing.T, b *Bot, k convKey, from *models.User, msgID int) Message {
	t.Helper()
	row := storePhotoFrom(t, b, k, from, msgID, fmt.Sprintf("dead%d", msgID))
	dropUpload(t, b, row)
	takeCaption(b, k, from, msgID)
	left := albumRow(t, b, row.ID)
	require.Empty(t, left.Text)
	require.Empty(t, left.ImageFileIDs)
	return row
}

// dropUpload takes photo row's upload, found dead, out of its row and memory.
func dropUpload(t *testing.T, b *Bot, row Message) {
	t.Helper()
	dead := row.ImageFileIDs[0]
	b.stripDeadFileIDFromMemory(row.conv(), dead)
	_, err := b.stripUploads(row.ID, map[string]bool{dead: true})
	require.NoError(t, err)
}

// takeCaption is from's removal of the caption of their photo msgID in k.
func takeCaption(b *Bot, k convKey, from *models.User, msgID int) {
	m := &models.Message{ID: msgID, Chat: models.Chat{ID: k.chatID, Type: models.ChatTypePrivate}, From: from, BusinessConnectionID: k.businessConnectionID}
	asPhoto(m)
	b.handleEditedMessage(context.Background(), m)
}

// A message left with neither text nor media is left out of the request,
// wherever it stands, and is not answered.
func TestCaptionRemoved_AMessageLeftWithNothing(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	t.Run("before a question", func(t *testing.T) {
		stub := newAnthropicStub(t, answer("At 9."))
		b, _ := historyTestBot(t, stub)
		_ = captureInfo(t)
		sends := logSends(b)
		emptiedPhoto(t, b, shopChat, customer, 30)
		b.handleUpdate(context.Background(), nil, businessText("bc1", 31, customer, "when do you open?"))
		waitAllIdle(t, b)
		assert.Equal(t, []string{"At 9."}, sends.texts())
		assert.False(t, requestHas(t, stub, 0, "PHOTO of"))
		assertNoEmptyText(t, stub.body(t, 0))
	})
	t.Run("after a question and the owner's message", func(t *testing.T) {
		stub := newAnthropicStub(t, answer("At 9."))
		b, _ := historyTestBot(t, stub)
		_ = captureInfo(t)
		errs := captureErrorsLocked(t)
		sends := logSends(b)
		storeTextIn(t, b, shopChat, customer, "when do you open?")
		owner := b.createMessage(shopChat, shop.ID, shop.Username, roleBusinessOwner, "One moment.", false)
		require.NoError(t, b.storeMessage(&owner))
		b.joinConversation(owner)
		emptiedPhoto(t, b, shopChat, customer, 33)
		b.respondToChat(turnRequest{ctx: context.Background(), userID: customer.ID}.to(shopTarget))
		waitAllIdle(t, b)
		assert.Equal(t, []string{"At 9."}, sends.texts())
		assert.Empty(t, errs.String())
		require.Len(t, stub.requestBetas(), 1)
		assertNoEmptyText(t, stub.body(t, 0))
	})
	t.Run("while the turn it is all of runs", func(t *testing.T) {
		stub, open := newGatedAnthropicStub(t, answer("A photo."), 1)
		b, _ := historyTestBot(t, stub)
		_ = captureInfo(t)
		errs := captureErrorsLocked(t)
		sends := logSends(b)
		row := storePhotoFrom(t, b, shopChat, customer, 30, "dead30")
		dropUpload(t, b, row)
		done := make(chan struct{})
		go func() {
			defer close(done)
			b.respondToChat(turnRequest{ctx: context.Background(), userID: customer.ID}.to(shopTarget))
		}()
		stub.awaitHeld(t)
		takeCaption(b, shopChat, customer, 30)
		open()
		await(t, done, "the turn")
		waitAllIdle(t, b)
		assert.Len(t, stub.requestBetas(), 1, "the rerun has nothing to ask")
		assert.Empty(t, sends.texts())
		assert.Empty(t, errs.String())
	})
	t.Run("before its own media turn reads it again", func(t *testing.T) {
		b, _ := historyTestBot(t, nil)
		_ = captureInfo(t)
		storeTextIn(t, b, shopChat, customer, "hello")
		row := emptiedPhoto(t, b, shopChat, customer, 30)
		turn, _, ok := b.beginTextTurn(turnRequest{ctx: context.Background(), userID: customer.ID}.to(shopTarget), row.Seq)
		require.True(t, ok)
		defer b.endTurn(turn)
		_, unanswered := b.snapshotForMedia(turn, b.getOrCreateChatMemory(shopChat), row.Seq)
		assert.False(t, unanswered)
	})
}
