package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// C1 (blind H-B2 r5 #3, probe PB3): each item of an album is checked on its
// own, before its download and again before its upload (mediaItemLive): an
// item a deletion left its tombstone for, or whose deletion is owed (its
// rows' read failed), is never fetched, or once fetched never uploaded; that
// item alone is dropped, and the rest of the album goes on. C2: a single
// photo is checked before its download too.

// fileFetches counts, per Telegram file id, the GetFile calls made through
// b's mock and the downloads its file server served. A file in hold has its
// GetFile wait, after telling entered, until release is closed.
type fileFetches struct {
	mu        sync.Mutex
	gets      map[string]int
	downloads map[string]int
}

// heldFetch holds the GetFile of one file (fileFetches).
type heldFetch struct {
	entered chan struct{}
	release chan struct{}
}

func countFetches(t *testing.T, tg *MockTelegramClient, hold map[string]heldFetch) *fileFetches {
	t.Helper()
	f := &fileFetches{gets: map[string]int{}, downloads: map[string]int{}}
	files := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.downloads[strings.TrimPrefix(r.URL.Path, "/")]++
		f.mu.Unlock()
		_, _ = io.WriteString(w, "JPEG")
	}))
	t.Cleanup(files.Close)
	tg.GetFileFunc = func(ctx context.Context, p *bot.GetFileParams) (*models.File, error) {
		f.mu.Lock()
		f.gets[p.FileID]++
		f.mu.Unlock()
		if h, ok := hold[p.FileID]; ok {
			close(h.entered)
			select {
			case <-h.release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		return &models.File{FilePath: p.FileID}, nil
	}
	tg.FileDownloadLinkFunc = func(file *models.File) string { return files.URL + "/" + file.FilePath }
	return f
}

// fetched is how often file id was asked for (GetFile) and downloaded.
func (f *fileFetches) fetched(id string) (gets, downloads int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.gets[id], f.downloads[id]
}

// shopPhoto is a customer's photo message id in the Business chat, of
// album group when group is not "", with caption.
func shopPhoto(id int, group, caption string) *models.Message {
	return &models.Message{ID: id, From: customer, Chat: models.Chat{ID: customer.ID, Type: models.ChatTypePrivate},
		BusinessConnectionID: "bc1", MediaGroupID: group, Caption: caption,
		Photo: []models.PhotoSize{{FileID: fmt.Sprintf("p%d", id), Width: 1, Height: 1}}}
}

// shopTarget is where the Business chat's replies go.
var shopTarget = replyTarget{chatID: shopChat.chatID, businessConnectionID: shopChat.businessConnectionID}

// deleteItem takes album item id away as a deletion does, by how: its
// tombstone only (a deletion handled before the row named it), or its
// deletion owed (its rows' read failed, no tombstone: one expired, P1).
func deleteItem(b *Bot, how string, id int) {
	if how == "owed" {
		b.oweUnread(shopChat, map[int]bool{id: true}, []int{id}, id) // as the handler does when the rows' read fails
		return
	}
	b.buryMessages(shopChat, []int{id})
}

// PB3 inverted, both cases: the album's item 56, its deletion owed or its
// tombstone laid, is neither fetched nor uploaded; item 55, with the
// caption, is.
func TestAlbum_AnItemWhoseDeletionIsOwedIsNeitherFetchedNorUploaded(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, how := range []string{"owed", "tombstone"} {
		t.Run(how, func(t *testing.T) {
			stub := newAnthropicStub(t)
			stub.numberFiles = true
			b, _ := historyTestBot(t, stub)
			_ = captureInfo(t)
			_ = captureErrors(t)
			fetches := countFetches(t, b.tgBot.(*MockTelegramClient), nil)
			b.getOrCreateChatMemory(shopChat)
			items := []*models.Message{shopPhoto(55, "alb", "ALBUM"), shopPhoto(56, "alb", "")}
			row, err := b.storeMediaArrival(items[0], shopTarget, 55, []int{55, 56})
			require.NoError(t, err)
			deleteItem(b, how, 56)

			up, err := b.uploadPhotoItems(context.Background(), items, row, shopTarget)
			require.NoError(t, err)

			assert.Equal(t, 1, stub.uploadCount(), "only item 55 is uploaded")
			gets, downloads := fetches.fetched("p56")
			assert.Zero(t, gets, "item 56 is not asked for")
			assert.Zero(t, downloads, "nor downloaded")
			gets, downloads = fetches.fetched("p55")
			assert.Equal(t, []int{1, 1}, []int{gets, downloads}, "item 55 is")
			assert.Equal(t, []int{55}, up.messageIDs)
			assert.Equal(t, "ALBUM", up.caption)
			assert.Equal(t, 55, up.captionID)
		})
	}
}

// C1: item 56 is deleted while it downloads (its tombstone, or its deletion
// owed): it is downloaded, but not uploaded.
func TestAlbum_AnItemDeletedDuringItsDownloadIsNotUploaded(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, how := range []string{"owed", "tombstone"} {
		t.Run(how, func(t *testing.T) {
			stub := newAnthropicStub(t)
			stub.numberFiles = true
			b, _ := historyTestBot(t, stub)
			_ = captureInfo(t)
			_ = captureErrors(t)
			held := heldFetch{entered: make(chan struct{}), release: make(chan struct{})}
			fetches := countFetches(t, b.tgBot.(*MockTelegramClient), map[string]heldFetch{"p56": held})
			b.getOrCreateChatMemory(shopChat)
			items := []*models.Message{shopPhoto(55, "alb", "ALBUM"), shopPhoto(56, "alb", "")}
			row, err := b.storeMediaArrival(items[0], shopTarget, 55, []int{55, 56})
			require.NoError(t, err)
			go func() {
				<-held.entered // past its first check
				deleteItem(b, how, 56)
				close(held.release)
			}()

			up, err := b.uploadPhotoItems(context.Background(), items, row, shopTarget)
			require.NoError(t, err)

			gets, downloads := fetches.fetched("p56")
			assert.Equal(t, []int{1, 1}, []int{gets, downloads}, "item 56 was downloaded")
			assert.Equal(t, 1, stub.uploadCount(), "but not uploaded")
			assert.Equal(t, []int{55}, up.messageIDs)
			assert.Empty(t, stub.deletedFiles(), "nothing was uploaded to delete again")
		})
	}
}

// C1, end to end: the customer deletes an album item while the album
// downloads (its rows read, or their read failing). That item is not
// uploaded, and the turn answers the rest: the row holds their photos and
// messages alone, the caption with the photo it is on. A deleted captioned
// item takes the caption with it: it is neither recorded on the row nor
// sent to the model, and the row names a photo kept as its own message.
func TestAlbum_TheRestOfAnAlbumWhoseItemIsDeletedIsAnswered(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	const caption = "ALBUM-CAPTION: the crack on the left"
	for _, tc := range []struct {
		name    string
		deleted int
		unread  bool
		kept    []int
		own     int
	}{
		{name: "a plain item", deleted: 56, kept: []int{55, 57}, own: 55},
		{name: "a plain item, its rows' read failing", deleted: 56, unread: true, kept: []int{55, 57}, own: 55},
		{name: "the captioned item", deleted: 55, kept: []int{56, 57}, own: 56},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stub := newAnthropicStub(t, candleFarmStream())
			stub.numberFiles = true
			b, tg := historyTestBot(t, stub)
			_ = captureInfo(t)
			_ = captureErrors(t)
			b.config.MessagePerHour, b.config.MessagePerDay = 100, 100
			deleted := fmt.Sprintf("p%d", tc.deleted)
			held := heldFetch{entered: make(chan struct{}), release: make(chan struct{})}
			fetches := countFetches(t, b.tgBot.(*MockTelegramClient), map[string]heldFetch{deleted: held})
			for _, id := range []int{55, 56, 57} {
				text := ""
				if id == 55 {
					text = caption
				}
				b.handleUpdate(context.Background(), nil, &models.Update{BusinessMessage: shopPhoto(id, "alb", text)})
			}
			<-held.entered // flushed: the item downloads
			if tc.unread {
				reads := failRowsRead(t, b.db, "json_each")
				b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, tc.deleted))
				reads.Store(false)
				require.True(t, owes(b, shopChat), "its deletion is owed")
			} else {
				b.handleUpdate(context.Background(), nil, deletion("bc1", customer.ID, tc.deleted))
			}
			close(held.release)

			require.Eventually(t, func() bool { return len(stub.requestBetas()) == 1 }, 10*time.Second, 5*time.Millisecond,
				"the rest of the album is answered")
			waitAllIdle(t, b)
			gets, downloads := fetches.fetched(deleted)
			assert.Equal(t, []int{1, 1}, []int{gets, downloads}, "the deleted item was downloaded")
			assert.Equal(t, 2, stub.uploadCount(), "but not uploaded")
			assert.Empty(t, stub.deletedFiles(), "nothing uploaded had to go again")
			body := string(stub.body(t, 0))
			assert.Equal(t, 2, strings.Count(body, `"type":"image"`), "the model sees the two photos kept")
			assert.Equal(t, tc.deleted != 55, strings.Contains(body, caption), "the caption goes with its photo only")
			row := albumRow(t, b, rowOfAlbum(t, b))
			assert.Equal(t, tc.kept, row.TelegramMessageIDs, "the row names the photos kept")
			assert.Len(t, row.ImageFileIDs, 2)
			assert.Equal(t, tc.own, row.TelegramMessageID, "and as its own message one it keeps")
			assert.Equal(t, tc.deleted != 55, strings.Contains(row.Text, caption), "the deleted caption is not recorded")
			assert.NotEmpty(t, tg.sent(), "the turn answered")
		})
	}
}

// rowOfAlbum is the id of the one customer photo row of the Business chat.
func rowOfAlbum(t *testing.T, b *Bot) uint {
	t.Helper()
	var rows []Message
	require.NoError(t, b.db.Unscoped().Where("chat_id = ? AND is_user = ? AND image_file_ids IS NOT NULL", customer.ID, true).Find(&rows).Error)
	require.Len(t, rows, 1)
	return rows[0].ID
}

// C1: every item of an album deleted while it downloads leaves nothing
// uploaded, and the deletions are applied to the album's row: it goes,
// its caption with it.
func TestAlbum_AnAlbumWhoseItemsAreAllDeletedDuringTheirDownloadGoes(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	const caption = "ALBUM-CAPTION: my passport, both pages"
	stub := newAnthropicStub(t, candleFarmStream())
	b, _ := historyTestBot(t, stub)
	_ = captureInfo(t)
	_ = captureErrors(t)
	held := heldFetch{entered: make(chan struct{}), release: make(chan struct{})}
	countFetches(t, b.tgBot.(*MockTelegramClient), map[string]heldFetch{"p55": held})
	b.getOrCreateChatMemory(shopChat)
	items := []*models.Message{shopPhoto(55, "alb", caption), shopPhoto(56, "alb", "")}
	row, err := b.storeMediaArrival(items[0], shopTarget, 55, []int{55, 56})
	require.NoError(t, err)
	b.buryMessages(shopChat, []int{56}) // deleted before its download
	go func() {
		<-held.entered
		b.buryMessages(shopChat, []int{55}) // a deletion whose lookup missed the row, during the download
		close(held.release)
	}()

	b.handleAlbumMessage(context.Background(), items, row, shopTarget, mediaRequest(context.Background(), shopTarget, customer.ID, customer.Username, "", "", false, "", 0), nil)
	waitAllIdle(t, b)

	assert.Zero(t, stub.uploadCount())
	assert.Empty(t, stub.requestBetas(), "nothing to answer")
	assert.False(t, storedAnywhere(t, b, caption), "the deleted caption goes with its row")
	stored, _ := rowExists(t, b, row.ID)
	assert.False(t, stored, "the row of an album deleted whole goes for good")
}

// C2: a single photo deleted (its tombstone, or its deletion owed), or
// cleared, before its download is never asked for nor downloaded, nor
// uploaded, nor answered.
func TestPhoto_APhotoGoneBeforeItsDownloadIsNeverFetched(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, how := range []string{"owed", "tombstone", "cleared"} {
		t.Run(how, func(t *testing.T) {
			stub := newAnthropicStub(t, candleFarmStream())
			b, _ := historyTestBot(t, stub)
			_ = captureInfo(t)
			_ = captureErrors(t)
			fetches := countFetches(t, b.tgBot.(*MockTelegramClient), nil)
			b.getOrCreateChatMemory(shopChat)
			photo := shopPhoto(70, "", "PHOTO: my card, front side")
			row, err := b.storePhotoArrival(photo, shopTarget)
			require.NoError(t, err)
			switch how {
			case "cleared":
				_, err := b.beginClear(shopChat) // a clear of the conversation whose rows' delete is still to run
				require.NoError(t, err)
			default:
				deleteItem(b, how, 70)
			}

			b.handlePhotoMessage(context.Background(), []*models.Message{photo}, row, shopTarget,
				customer.ID, customer.Username, "", "", false, "", 0)
			waitAllIdle(t, b)

			gets, downloads := fetches.fetched("p70")
			assert.Zero(t, gets, "never asked for")
			assert.Zero(t, downloads, "nor downloaded")
			assert.Zero(t, stub.uploadCount(), "nor uploaded")
			assert.Empty(t, stub.requestBetas(), "nor answered")
		})
	}
}

// Scoped H-C1 r1 F4 (S-M9): the customer's /clear, sent after the album's
// items, was handled after the album's row was stored past its cutoff, and
// after the album's flush looked (a sibling of the clear, siblingCleared):
// each item's check before its download sees it, nothing is fetched, and
// the row is deleted as the clear deleted the rest, soft for a /clear and
// for good for a /clear_hard.
func TestAlbum_ASiblingOfAClearSeenBeforeItsDownloadIsDeletedWithIt(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, command := range []string{"/clear", "/clear_hard"} {
		t.Run(command, func(t *testing.T) {
			stub := newAnthropicStub(t, candleFarmStream())
			b, _ := historyTestBot(t, stub)
			_ = captureInfo(t)
			fetches := countFetches(t, b.tgBot.(*MockTelegramClient), nil)
			b.handleUpdate(context.Background(), nil, businessCommand(customer.ID, 60, customer, command))
			items := []*models.Message{shopPhoto(55, "alb", "ALBUM"), shopPhoto(56, "alb", "")}
			row, err := b.storeMediaArrival(items[0], shopTarget, 55, []int{55, 56})
			require.NoError(t, err)

			b.handleAlbumMessage(context.Background(), items, row, shopTarget, mediaRequest(context.Background(), shopTarget, customer.ID, customer.Username, "", "", false, "", 0), nil)
			waitAllIdle(t, b)

			stored, live := rowExists(t, b, row.ID)
			assert.False(t, live, "the album's row goes with the clear")
			assert.Equal(t, command == "/clear", stored, "soft for a /clear, for good for a /clear_hard")
			for _, id := range []string{"p55", "p56"} {
				gets, downloads := fetches.fetched(id)
				assert.Zero(t, gets+downloads, "%s is not fetched", id)
			}
			assert.Zero(t, stub.uploadCount())
			assert.Empty(t, stub.requestBetas())
		})
	}
}
