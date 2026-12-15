package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// B1-4 (H3 carries): the reconcile lists the Files API, a bounded number of
// pages a run, and deletes the uploads of this bot's in this install (named
// tg-<install>-<bot id>-) older than an hour that no row of the database
// holds and no cleanup names: those an upload stored after the bot gave up
// on it.

// listedFile is one file of filesListing.
type listedFile struct {
	id, name string
	created  time.Time
}

// filesListing is a Files API stand-in that lists its files newest first, in
// pages of the limit asked (the cursor is the creation time of the last
// file listed, so deletes never shift a page), and deletes them, recording
// every list's cursor and every delete; a delete of a file it does not hold
// answers 404.
type filesListing struct {
	mu         sync.Mutex
	files      []listedFile // newest first
	lists      []string     // the cursor of each list call, "" for the first page
	deleted    []string
	deletedAt  []time.Time // when each delete of deleted arrived
	failDelete map[string]bool
	failList   bool
	// limitDeletes and limitList answer deletes, and lists, with a 429.
	limitDeletes, limitList bool
	// date, when set, is the Date its answers carry (otherwise the server's
	// own clock's; with noDate, none at all, as a proxy that strips it
	// serves).
	date   time.Time
	noDate bool
	// uploadedAt, when set, is when an upload it takes is created
	// (otherwise the server's own clock's); onUpload, when set, is told
	// each upload's name as it arrives, before it is stored.
	uploadedAt time.Time
	onUpload   func(name string)
	uploads    int
}

func (f *filesListing) add(id, name string, age time.Duration, now time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.files = append(f.files, listedFile{id: id, name: name, created: now.Add(-age)})
	slices.SortStableFunc(f.files, func(a, b listedFile) int { return b.created.Compare(a.created) })
}

func (f *filesListing) serve(t *testing.T) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/v1/files") {
			f.upload(w, r)
			return
		}
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		f.mu.Lock()
		defer f.mu.Unlock()
		if !f.date.IsZero() {
			w.Header().Set("Date", f.date.UTC().Format(http.TimeFormat))
		}
		if f.noDate {
			w.Header()["Date"] = nil
		}
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/v1/files"):
			f.list(w, r)
		case r.Method == http.MethodDelete && strings.Contains(r.URL.Path, "/v1/files/"):
			id := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
			f.deleted, f.deletedAt = append(f.deleted, id), append(f.deletedAt, time.Now())
			if f.failDelete[id] {
				http.Error(w, `{"type":"error","error":{"type":"api_error","message":"down"}}`, http.StatusInternalServerError)
				return
			}
			if f.limitDeletes {
				http.Error(w, `{"type":"error","error":{"type":"rate_limit_error","message":"slow down"}}`, http.StatusTooManyRequests)
				return
			}
			at := slices.IndexFunc(f.files, func(lf listedFile) bool { return lf.id == id })
			if at < 0 {
				http.Error(w, `{"type":"error","error":{"type":"not_found_error","message":"File not found"}}`, http.StatusNotFound)
				return
			}
			f.files = slices.Delete(f.files, at, at+1)
			_, _ = fmt.Fprintf(w, `{"id":%q,"type":"file_deleted"}`, id)
		default:
			http.Error(w, "not served", http.StatusTeapot)
		}
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// upload takes one upload: a file of its own, file_up_<n>, named as the
// upload names it.
func (f *filesListing) upload(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseMultipartForm(1 << 20); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	_, header, err := r.FormFile("file")
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	f.mu.Lock()
	onUpload := f.onUpload
	f.mu.Unlock()
	if onUpload != nil {
		onUpload(header.Filename)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.uploads++
	id := fmt.Sprintf("file_up_%d", f.uploads)
	created := f.uploadedAt
	if created.IsZero() {
		created = time.Now()
	}
	f.files = append(f.files, listedFile{id: id, name: header.Filename, created: created})
	slices.SortStableFunc(f.files, func(a, b listedFile) int { return b.created.Compare(a.created) })
	w.Header().Set("Content-Type", "application/json")
	_, _ = fmt.Fprintf(w, `{"id":%q,"type":"file","filename":%q,"mime_type":"image/jpeg","size_bytes":4,"created_at":%q,"downloadable":false}`,
		id, header.Filename, created.UTC().Format(time.RFC3339Nano))
}

// list answers one list call. The caller holds f.mu.
func (f *filesListing) list(w http.ResponseWriter, r *http.Request) {
	page := r.URL.Query().Get("page")
	f.lists = append(f.lists, page)
	if f.failList {
		http.Error(w, `{"type":"error","error":{"type":"api_error","message":"down"}}`, http.StatusInternalServerError)
		return
	}
	if f.limitList {
		http.Error(w, `{"type":"error","error":{"type":"rate_limit_error","message":"slow down"}}`, http.StatusTooManyRequests)
		return
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit <= 0 {
		limit = 20
	}
	var after time.Time
	if page != "" {
		nanos, _ := strconv.ParseInt(strings.TrimPrefix(page, "page_"), 10, 64)
		after = time.Unix(0, nanos)
	}
	type file struct {
		ID           string  `json:"id"`
		Type         string  `json:"type"`
		Filename     string  `json:"filename"`
		MimeType     string  `json:"mime_type"`
		SizeBytes    int     `json:"size_bytes"`
		CreatedAt    string  `json:"created_at"`
		Downloadable bool    `json:"downloadable"`
		ExpiresAt    *string `json:"expires_at"`
	}
	data := []file{}
	for _, lf := range f.files {
		if page != "" && !lf.created.Before(after) {
			continue
		}
		if len(data) == limit {
			break
		}
		data = append(data, file{ID: lf.id, Type: "file", Filename: lf.name, MimeType: "image/jpeg", SizeBytes: 4,
			CreatedAt: lf.created.UTC().Format(time.RFC3339Nano)})
	}
	var next *string
	if len(data) == limit {
		last := f.files[slices.IndexFunc(f.files, func(lf listedFile) bool { return lf.id == data[len(data)-1].ID })]
		if slices.ContainsFunc(f.files, func(lf listedFile) bool { return lf.created.Before(last.created) }) {
			cursor := "page_" + strconv.FormatInt(last.created.UnixNano(), 10)
			next = &cursor
		}
	}
	body, _ := json.Marshal(map[string]any{"data": data, "next_page": next})
	_, _ = w.Write(body)
}

func (f *filesListing) listCalls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.lists)
}

func (f *filesListing) deletes() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.deleted)
}

// reconcileBot is a bot whose Files API is files, its background calls
// unpaced.
func reconcileBot(t *testing.T, files *filesListing) *Bot {
	t.Helper()
	b, _ := historyTestBot(t, nil)
	b.anthropicClient = anthropic.NewClient(option.WithBaseURL(files.serve(t)), option.WithAPIKey("test"), option.WithMaxRetries(0))
	liftFilesPace(b)
	return b
}

// upload names a file as this bot names an upload (formatUploadFilename),
// with a nonce made of msgID: one name for each chat and message, the same
// for each call, as a test needs it twice.
func upload(b *Bot, chatID int64, msgID int) string {
	return formatUploadFilename(b.install, b.botID, chatID, msgID, fmt.Sprintf("%016x", uint32(msgID)), "jpg")
}

// journalListed records, for each file files lists, an open entry of b's
// upload journal naming it, made as its upload started, at its creation:
// an upload b started and never learned the outcome of (D10). Every name is
// journaled, whatever bot or install it is of, so the reconcile's other
// rules are what keeps a file.
func journalListed(t *testing.T, b *Bot, files *filesListing) {
	t.Helper()
	files.mu.Lock()
	listed := slices.Clone(files.files)
	files.mu.Unlock()
	for _, f := range listed {
		require.NoError(t, b.db.Create(&UploadJournal{BotID: b.botID, Name: f.name, MadeAt: wallUTC(f.created)}).Error)
	}
}

// journaled records an open entry of b's upload journal for each of names,
// made ago before b's clock.
func journaled(t *testing.T, b *Bot, ago time.Duration, names ...string) {
	t.Helper()
	for _, name := range names {
		require.NoError(t, b.db.Create(&UploadJournal{BotID: b.botID, Name: name, MadeAt: wallUTC(b.clock.Now().Add(-ago))}).Error)
	}
}

// journalNames is the names b's upload journal holds open entries of.
func journalNames(t *testing.T, b *Bot) []string {
	t.Helper()
	var names []string
	require.NoError(t, b.db.Model(&UploadJournal{}).Where("bot_id = ?", b.botID).Order("name").Pluck("name", &names).Error)
	return names
}

// holdUpload stores a row of conversation k holding upload fileID.
func holdUpload(t *testing.T, b *Bot, k convKey, text, fileID string) Message {
	t.Helper()
	m := b.createMessage(k, customer.ID, customer.Username, "user", text, true)
	m.ImageFileIDs = []string{fileID}
	require.NoError(t, b.storeMessage(&m))
	return m
}

// Only an old upload of this bot's that nothing records is deleted:
// another bot's, a file of other software's, one whose name only starts
// like this bot's, a recent one, and one any row holds (live, soft-deleted,
// aside, kept for its uploads, another bot's) or a cleanup names are kept.
// Rows are matched by the file id they store, not by the name: a private
// chat and a Business chat with the same customer share the name's chat ID.
func TestReconcile_DeletesOnlyThisBotsOldUnrecordedUploads(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	files := &filesListing{}
	b := reconcileBot(t, files)
	now := b.clock.Now()
	old := 2 * time.Hour
	mine := func(id string, msgID int, age time.Duration) { files.add(id, upload(b, customer.ID, msgID), age, now) }

	mine("file_orphan", 1, old)
	mine("file_label_collides", 40, old) // a direct chat's message 40 holds another file
	files.add("file_other_bot", formatUploadFilename(b.install, b.botID+1, customer.ID, 2, "0000000000000002", "jpg"), old, now)
	files.add("file_other_install", formatUploadFilename("0123456789abcdef", b.botID, customer.ID, 2, "0000000000000002", "jpg"), old, now)
	files.add("file_legacy", fmt.Sprintf("tg-%d-%d-2.jpg", b.botID, customer.ID), old, now) // named before installs were
	files.add("file_foreign", "quarterly-report.pdf", old, now)
	files.add("file_lookalike", fmt.Sprintf("tg-%s-%d0-%d-3.jpg", b.install, b.botID, customer.ID), old, now)
	files.add("file_no_chat", uploadPrefix(b.install, b.botID)+"x-3.jpg", old, now) // no chat to look in
	mine("file_recent", 4, 10*time.Minute)
	mine("file_live", 5, old)
	mine("file_soft", 6, old)
	mine("file_aside", 7, old)
	mine("file_kept", 8, old)
	mine("file_queued", 9, old)
	mine("file_other_bots_row", 10, old)
	mine("file_business", 40, old) // the Business chat's message 40, with the same label
	// another chat, on the same page
	files.add("file_second_chat", upload(b, customer.ID+1, 7), old, now)

	holdUpload(t, b, chatKey(customer.ID), "direct chat's message 40", "file_direct_40")
	holdUpload(t, b, chatKey(customer.ID+1), "another chat's photo", "file_second_chat")
	holdUpload(t, b, shopChat, "Business chat's message 40", "file_business")
	holdUpload(t, b, shopChat, "live", "file_live")
	soft := holdUpload(t, b, shopChat, "soft", "file_soft")
	require.NoError(t, b.db.Delete(&Message{}, soft.ID).Error)
	aside := holdUpload(t, b, shopChat, "aside", "file_aside")
	require.NoError(t, b.db.Model(&Message{}).Where("id = ?", aside.ID).Update("aside", true).Error)
	kept := holdUpload(t, b, shopChat, "", "file_kept")
	require.NoError(t, b.db.Delete(&Message{}, kept.ID).Error)
	require.NoError(t, b.queueFileCleanups([]FileCleanup{{FileID: "file_kept", MessageID: kept.ID, KeptRow: true,
		NextAttemptAt: now.Add(time.Hour)}, {FileID: "file_queued", NextAttemptAt: now.Add(time.Hour)}}))
	others := holdUpload(t, b, shopChat, "another bot's", "file_other_bots_row")
	require.NoError(t, b.db.Model(&Message{}).Where("id = ?", others.ID).Update("bot_id", b.botID+1).Error)
	journalListed(t, b, files)

	deleted := b.reconcileUploads(context.Background())

	assert.Equal(t, 2, deleted)
	assert.ElementsMatch(t, []string{"file_orphan", "file_label_collides"}, files.deletes())
}

// The reconcile follows the list's pages, newest first, and stops at its
// bounds: reconcilePages pages and reconcileDeletes deletes a run. The next
// run goes on where it stopped; one that reached the end starts over.
func TestReconcile_FollowsPagesWithinItsBounds(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	t.Run("pages", func(t *testing.T) {
		files := &filesListing{}
		b := reconcileBot(t, files)
		now := b.clock.Now()
		total := reconcilePageSize*(reconcilePages+2) - 1
		for i := range total {
			name := "foreign-" + strconv.Itoa(i)
			if i == 5 || i == total-1 { // one on the first page, one on the last
				name = upload(b, customer.ID, i)
			}
			files.add("file_"+strconv.Itoa(i), name, 2*time.Hour+time.Duration(i)*time.Second, now)
		}
		journalListed(t, b, files)

		assert.Equal(t, 1, b.reconcileUploads(context.Background()), "the first run deletes the orphan on its pages")
		assert.Len(t, files.listCalls(), reconcilePages, "and lists no more pages than its bound")
		assert.Equal(t, 1, b.reconcileUploads(context.Background()), "the next goes on, to the last page")
		calls := files.listCalls()
		require.Len(t, calls, reconcilePages+2)
		assert.Empty(t, calls[0], "the first run starts at the newest page")
		assert.NotEmpty(t, calls[reconcilePages], "the second goes on from where the first stopped")
		assert.Equal(t, []string{"file_5", "file_" + strconv.Itoa(total-1)}, files.deletes())
		b.reconcileUploads(context.Background())
		assert.Empty(t, files.listCalls()[reconcilePages+2], "a run after the last page starts over")
	})
	t.Run("deletes", func(t *testing.T) {
		files := &filesListing{}
		b := reconcileBot(t, files)
		now := b.clock.Now()
		total := reconcilePageSize + reconcileDeletes // a full first page, and a second
		for i := range total {
			files.add("file_"+strconv.Itoa(i), upload(b, customer.ID, i), 2*time.Hour+time.Duration(i)*time.Second, now)
		}
		journalListed(t, b, files)

		assert.Equal(t, reconcileDeletes, b.reconcileUploads(context.Background()), "a run deletes no more than its bound")
		assert.Equal(t, reconcileDeletes, b.reconcileUploads(context.Background()), "the next run deletes the rest of that page")
		assert.Equal(t, total-2*reconcileDeletes, b.reconcileUploads(context.Background()), "and the next what came after it")
		assert.Len(t, files.deletes(), total)
		assert.Equal(t, []string{"", "", ""}, files.listCalls(), "the page a run stopped in is listed again")
	})
}

// A delete the reconcile cannot make is recorded for the cleanup job, which
// makes it later; the reconcile meanwhile leaves the file to it.
func TestReconcile_AFailedDeleteGoesToTheCleanupJob(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	files := &filesListing{failDelete: map[string]bool{"file_orphan": true}}
	b := reconcileBot(t, files)
	_ = captureErrors(t)
	files.add("file_orphan", upload(b, customer.ID, 1), 2*time.Hour, b.clock.Now())
	journalListed(t, b, files)

	assert.Zero(t, b.reconcileUploads(context.Background()))
	due := pendingDeletes(t, b)
	require.Len(t, due, 1)
	assert.Equal(t, "file_orphan", due[0].FileID)
	b.reconcileUploads(context.Background())
	assert.Len(t, files.deletes(), 1, "the reconcile leaves a pending delete to the cleanup job")

	files.mu.Lock()
	files.failDelete = nil
	files.mu.Unlock()
	advance(b, cleanupBackoffMin)
	done, _ := b.runFileCleanup(context.Background())
	assert.Equal(t, 1, done)
}

// A list that fails deletes nothing, and the next run starts at the newest
// page.
func TestReconcile_AFailedListDeletesNothing(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	files := &filesListing{failList: true}
	b := reconcileBot(t, files)
	_ = captureErrors(t)
	files.add("file_orphan", upload(b, customer.ID, 1), 2*time.Hour, b.clock.Now())
	journalListed(t, b, files)
	b.reconcilePage = "page_1"

	assert.Zero(t, b.reconcileUploads(context.Background()))
	assert.Empty(t, files.deletes())
	assert.Empty(t, b.reconcilePage)
}

// Start runs the reconcile with the hourly jobs.
func TestMaintenance_StartRunsTheReconcile(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	files := &filesListing{}
	b := reconcileBot(t, files)
	b.jobs = jobSchedule{cleanup: time.Hour, hourly: time.Hour, catchUp: 10 * time.Millisecond}
	files.add("file_orphan", upload(b, customer.ID, 1), 2*time.Hour, b.clock.Now())
	journalListed(t, b, files)
	b.tgBot.(*MockTelegramClient).StartFunc = func(context.Context) {}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() { cancel(); b.maintaining.Wait() }) // before the database closes

	b.Start(ctx)

	require.Eventually(t, func() bool { return len(files.deletes()) == 1 }, 5*time.Second, 5*time.Millisecond)
	assert.Equal(t, []string{"file_orphan"}, files.deletes())
}

// The Files API's rate limit (a 429) ends a run at once: the delete it
// refused goes to the cleanup job, the rest of the page waits for the next
// run, which starts at the same page; a list it refuses keeps the page.
func TestReconcile_TheRateLimitEndsARun(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	files := &filesListing{limitDeletes: true}
	b := reconcileBot(t, files)
	_ = captureErrors(t)
	now := b.clock.Now()
	for i := range 3 {
		files.add("file_"+strconv.Itoa(i), upload(b, customer.ID, i), 2*time.Hour+time.Duration(i)*time.Second, now)
	}
	journalListed(t, b, files)

	assert.Zero(t, b.reconcileUploads(context.Background()))
	assert.Len(t, files.deletes(), 1, "no delete after the 429")
	assert.Len(t, pendingDeletes(t, b), 1, "the refused one goes to the cleanup job")

	b.reconcilePage = "page_kept"
	files.mu.Lock()
	files.limitDeletes, files.limitList = false, true
	files.mu.Unlock()
	b.reconcileUploads(context.Background())
	assert.Equal(t, "page_kept", b.reconcilePage, "a list the rate limit refused keeps its page")
}

// Blind HB1 #1 and scoped F2 inverted: two installs of the bot, each with
// its own database, share one Anthropic workspace, and both number their
// first bot 1. Each names its uploads with its own install's marker, and
// reconciles only those: neither deletes the other's live upload, and each
// still deletes its own orphan.
func TestReconcile_AnotherInstallsUploadsAreNeverTaken(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	files := &filesListing{}
	a := reconcileBot(t, files)
	other := reconcileBot(t, files) // its own database: another install
	require.Equal(t, a.botID, other.botID, "separate databases number their first bot alike")
	require.NotEqual(t, a.install, other.install, "each install has its own marker")
	now := a.clock.Now()
	holdUpload(t, a, shopChat, "A's customer photo", "file_A_live")
	files.add("file_A_live", upload(a, customer.ID, 1), 2*time.Hour, now)
	files.add("file_A_orphan", upload(a, customer.ID, 2), 2*time.Hour, now)
	holdUpload(t, other, shopChat, "B's customer photo", "file_B_live")
	files.add("file_B_live", upload(other, customer.ID, 1), 2*time.Hour, now)
	files.add("file_B_orphan", upload(other, customer.ID, 2), 2*time.Hour, now)
	journalListed(t, a, files)
	journalListed(t, other, files)

	assert.Equal(t, 1, other.reconcileUploads(context.Background()))
	assert.Equal(t, 1, a.reconcileUploads(context.Background()))

	assert.ElementsMatch(t, []string{"file_B_orphan", "file_A_orphan"}, files.deletes(), "each deletes its own orphan, and nothing of the other's")
}

// An upload named as the bot named them before installs had a marker
// (tg-<bot id>-<chat>-<message>) is never reconciled: another install of
// the bot may hold it, and nothing tells whose it is.
func TestReconcile_LegacyNamedUploadsAreNeverTaken(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	files := &filesListing{}
	b := reconcileBot(t, files)
	now := b.clock.Now()
	for i := range 3 {
		files.add(fmt.Sprintf("file_legacy_%d", i), fmt.Sprintf("tg-%d-%d-%d.jpg", b.botID, customer.ID, i), 2*time.Hour, now)
	}
	journalListed(t, b, files)

	assert.Zero(t, b.reconcileUploads(context.Background()))
	assert.Empty(t, files.deletes())
}

// The install's marker is made once, at random, on the first start against
// a database, stored there, and read back on every start after it: a
// restart keeps naming and reconciling the same uploads. A new database is
// a new install, with a marker of its own, whatever the config says.
func TestInstall_TheMarkerSurvivesARestart(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	path := filepath.Join(t.TempDir(), "bot.db")
	start := func() string {
		db, err := openDB(path)
		require.NoError(t, err)
		defer func() { s, _ := db.DB(); _ = s.Close() }()
		require.NoError(t, db.AutoMigrate(schemaModels()...))
		marker, err := installMarker(db)
		require.NoError(t, err)
		return marker
	}
	first := start()
	assert.Regexp(t, `^[0-9a-f]{16}$`, first, "8 random bytes, in hex")
	assert.Equal(t, first, start(), "a restart reads the same marker")

	b1, _ := setupBotForTest(t, 123)
	b2, _ := setupBotForTest(t, 123) // the same config, another database
	assert.NotEqual(t, b1.install, b2.install)
	again, err := NewBot(context.Background(), b1.db, b1.config, b1.clock, &MockTelegramClient{})
	require.NoError(t, err)
	assert.Equal(t, b1.install, again.install, "a bot started again on its database keeps its install's marker")
}

// Scoped M1 inverted: the reconcile runs on a timer of its own, hourly, a
// minute after the start; a retention sweep catching up, a run a minute,
// does not take it along.
func TestMaintenance_TheReconcileKeepsItsOwnHour(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	files := &filesListing{}
	b := reconcileBot(t, files)
	b.jobs = jobSchedule{cleanup: time.Hour, hourly: time.Hour, catchUp: 10 * time.Millisecond}
	old := b.clock.Now().Add(-100 * day).UTC()
	storeRowsInBulk(t, b, 2*sweepChunk*sweepChunks+1, func(int) Message {
		m := b.createMessage(shopChat, customer.ID, customer.Username, "user", "OLD", true)
		m.Timestamp, m.CreatedAt = old, old
		return m
	})
	b.tgBot.(*MockTelegramClient).StartFunc = func(context.Context) {}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() { cancel(); b.maintaining.Wait() })

	b.Start(ctx)

	require.Eventually(t, func() bool {
		var left int64
		require.NoError(t, b.db.Unscoped().Model(&Message{}).Count(&left).Error)
		return left == 0
	}, 30*time.Second, 5*time.Millisecond, "the sweep catches up, three runs a catch-up apart")
	assert.Len(t, files.listCalls(), 1, "the reconcile ran once, on its own timer")
}

// Scoped M2 inverted: the bound on a run's deletes counts every delete it
// tries, not only those that go through: with every delete failing, a run
// still makes no more than reconcileDeletes calls.
func TestReconcile_TheBoundCountsFailedDeletes(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	files := &filesListing{failDelete: map[string]bool{}}
	b := reconcileBot(t, files)
	_ = captureErrors(t)
	now := b.clock.Now()
	for i := range 2 * reconcilePageSize {
		id := "file_" + strconv.Itoa(i)
		files.failDelete[id] = true
		files.add(id, upload(b, customer.ID, i), 2*time.Hour+time.Duration(i)*time.Second, now)
	}
	journalListed(t, b, files)

	assert.Zero(t, b.reconcileUploads(context.Background()))

	assert.Equal(t, reconcileDeletes, len(files.deletes()), "a run tries no more deletes than its bound")
	assert.Equal(t, reconcileDeletes, len(pendingDeletes(t, b)), "each failed one goes to the cleanup job")
}

// Scoped M3 and blind HB1 #6: the lookup of which listed uploads a row
// holds reads only the uploads of the chats their names carry (any bot's
// rows, any connection's, deleted or not, through a partial index of the
// uploads of the rows that hold any), never every row: an upload is only ever held by a row of
// the chat it was named for (formatUploadFilename, uploadPhotoFromItem).
func TestReconcile_TheLookupReadsOnlyTheNamedChats(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	var plan []struct{ Detail string }
	require.NoError(t, b.db.Raw("EXPLAIN QUERY PLAN "+heldUploadsQuery, []int64{1, 2}, []string{"a", "b"}).Scan(&plan).Error)
	var details []string
	for _, p := range plan {
		details = append(details, p.Detail)
	}
	t.Logf("plan: %q", details)
	require.NotEmpty(t, details)
	assert.True(t, slices.ContainsFunc(details, func(d string) bool {
		return strings.Contains(d, "SEARCH messages USING COVERING INDEX idx_messages_uploads (chat_id=?")
	}), "it searches the chats' uploads, in the index alone")
	for _, d := range details {
		assert.NotContains(t, d, "SCAN messages", "and reads no other row")
	}

	chat, ok := uploadChat("tg-i-1--1001234567890-4.jpg", "tg-i-1-")
	assert.True(t, ok)
	assert.Equal(t, int64(-1001234567890), chat, "a group's chat, negative")
	for _, bad := range []string{"tg-i-1-x-4.jpg", "tg-i-1-123.jpg", "tg-i-1-123-4", "tg-i-1-123-x.jpg", "tg-i-2-123-4.jpg"} {
		_, ok := uploadChat(bad, "tg-i-1-")
		assert.False(t, ok, bad)
	}
}

// Blind HB1 #7 inverted: the reconcile's grace is measured against the
// Files API's own time (its answer's Date), not only the host's clock: a
// host clock an hour or two fast never takes an upload still in flight,
// and an upload old by the server's time still goes.
func TestReconcile_AFastClockKeepsTheGrace(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	t.Run("a fast host clock", func(t *testing.T) {
		files := &filesListing{}
		b := reconcileBot(t, files)
		server := b.clock.Now().Truncate(time.Second)
		files.date = server
		files.add("file_in_flight", upload(b, customer.ID, 1), 30*time.Minute, server)
		files.add("file_orphan", upload(b, customer.ID, 2), 2*time.Hour, server)
		journalListed(t, b, files)
		advance(b, 2*time.Hour) // the host's clock runs two hours fast

		assert.Equal(t, 1, b.reconcileUploads(context.Background()))
		assert.Equal(t, []string{"file_orphan"}, files.deletes(), "the upload half an hour old by the server's time is kept")
	})
	// An answer dated later than the host's clock (a proxy's clock, say)
	// does not shorten it either: the earlier of the two counts.
	t.Run("an answer dated late", func(t *testing.T) {
		files := &filesListing{}
		b := reconcileBot(t, files)
		now := b.clock.Now()
		files.date = now.Add(3 * time.Hour)
		files.add("file_in_flight", upload(b, customer.ID, 1), 30*time.Minute, now)
		files.add("file_orphan", upload(b, customer.ID, 2), 2*time.Hour, now)
		journalListed(t, b, files)

		assert.Equal(t, 1, b.reconcileUploads(context.Background()))
		assert.Equal(t, []string{"file_orphan"}, files.deletes())
	})
}

// J3 (scoped H-B1 r4 F2, TestRV4_ShowsAFastHostClockWithNoFilesDateTakes-
// AnInFlightUpload, and blind r4 P3, TestProbeR4_ShowsNoDateAndAFastHost-
// ClockTakeAnUploadInFlight, inverted): with no Date on the Files API's
// answer, the grace goes by the earlier of the host's clock and Telegram's
// time (the clock rule): a host clock two hours fast, Telegram's time
// honest, never takes an upload a minute or half a minute old, its entry
// open and its file on its way to its row; one two hours old by Telegram's
// time still goes.
func TestReconcile_NoFilesDateAndAFastHostClockKeepTheGrace(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	files := &filesListing{noDate: true}
	b := reconcileBot(t, files)
	_ = captureInfo(t)
	_ = captureErrors(t)
	truly := b.clock.Now()
	files.add("file_a_minute_old", upload(b, customer.ID, 41), time.Minute, truly)
	files.add("file_half_a_minute_old", upload(b, customer.ID, 3), 30*time.Second, truly)
	files.add("file_orphan", upload(b, customer.ID, 5), 2*time.Hour, truly)
	journalListed(t, b, files)
	b.clock.(*MockClock).Jump(2 * time.Hour) // the host clock jumps two hours ahead
	earlier, known := b.earlierNow()
	require.True(t, known)
	require.WithinDuration(t, truly, earlier, time.Second, "Telegram's time, known and right")

	assert.Equal(t, 1, b.reconcileUploads(context.Background()))
	assert.Equal(t, []string{"file_orphan"}, files.deletes(), "the uploads in flight are kept")
}

// J3: a run whose answer has no Date while Telegram's time is not known yet
// has no time but the host's to go by: it deletes nothing, logged once,
// and the next run with a time to go by goes on from the same page (K5,
// scoped H-B1 r5 F2: the list has a page after it, and the run keeps its
// own). Scoped H-B1 r5b F-E: nor does such a run list a page, a Files API
// call spent on nothing it could delete.
func TestReconcile_NoDateAndNoTelegramTimeDeleteNothing(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	files := &filesListing{noDate: true}
	b := reconcileBot(t, files)
	logs := captureInfo(t)
	_ = captureErrors(t)
	now := b.clock.Now()
	files.add("file_orphan", upload(b, customer.ID, 5), 2*time.Hour, now)
	journalListed(t, b, files)
	listOfTwoPages(files, now)
	known := b.serverTime
	b.serverTime = &serverTime{} // no Telegram time yet

	assert.Zero(t, b.reconcileUploads(context.Background()))
	assert.Zero(t, b.reconcileUploads(context.Background()))
	assert.Empty(t, files.deletes(), "nothing is deleted")
	assert.Equal(t, 1, strings.Count(logs.String(), "no time to check its uploads' age by"), "logged once")
	assert.Equal(t, []string{upload(b, customer.ID, 5)}, journalNames(t, b), "its entry stays open")
	assert.Empty(t, b.reconcilePage, "the run keeps its page")
	assert.Empty(t, files.listCalls(), "no run lists a page while it can delete nothing")

	b.serverTime = known
	assert.Equal(t, 1, b.reconcileUploads(context.Background()))
	assert.Equal(t, []string{"file_orphan"}, files.deletes())
	calls := files.listCalls()
	require.NotEmpty(t, calls)
	assert.Empty(t, calls[0], "once the time is known, a run lists from the first page")
}

// listOfTwoPages adds to files 100 uploads older than the others, of no
// entry's, so the list has a second page.
func listOfTwoPages(files *filesListing, now time.Time) {
	for i := range reconcilePageSize {
		files.add(fmt.Sprintf("file_filler_%d", i), fmt.Sprintf("someone else's %d.jpg", i), 3*time.Hour+time.Duration(i)*time.Minute, now)
	}
}

// K4 (blind H-B1 r5's check note: two clocks wrong the same way; G1's
// rule): while Telegram's time is not known, a run deletes nothing even
// when the Files API's answer has a Date: the host clock and that Date both
// two hours fast would take an upload a minute old, in flight. It logs once
// and keeps its page, and lists none (scoped H-B1 r5b F-E); once
// Telegram's time is known, and right, the upload in flight is still kept
// and the orphan goes. The Date only ever lowers the time.
func TestReconcile_ADateWithNoTelegramTimeDeletesNothing(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	files := &filesListing{}
	b := reconcileBot(t, files)
	logs := captureInfo(t)
	_ = captureErrors(t)
	truly := b.clock.Now()
	files.add("file_in_flight", upload(b, customer.ID, 41), time.Minute, truly)
	files.add("file_orphan", upload(b, customer.ID, 5), 2*time.Hour, truly)
	journalListed(t, b, files)
	listOfTwoPages(files, truly)
	files.mu.Lock()
	files.date = truly.Add(2 * time.Hour) // the Files API's answer two hours fast
	files.mu.Unlock()
	b.clock.(*MockClock).Jump(2 * time.Hour) // and the host clock with it
	known := b.serverTime
	b.serverTime = &serverTime{} // no Telegram time yet

	assert.Zero(t, b.reconcileUploads(context.Background()))
	assert.Zero(t, b.reconcileUploads(context.Background()))
	assert.Empty(t, files.deletes(), "nothing is deleted")
	assert.Equal(t, 1, strings.Count(logs.String(), "no time to check its uploads' age by"), "logged once")
	assert.Len(t, journalNames(t, b), 2, "their entries stay open")
	assert.Empty(t, b.reconcilePage, "the run keeps its page")
	assert.Empty(t, files.listCalls(), "no run lists a page while it can delete nothing")

	b.serverTime = known // Telegram's time, right
	assert.Equal(t, 1, b.reconcileUploads(context.Background()))
	assert.Equal(t, []string{"file_orphan"}, files.deletes(), "the upload in flight is kept")
}

// Blind HB1 #9 inverted: a list answered with a JSON null, or no list at
// all, is a failed list: the run logs it and ends, deleting nothing, with
// no panic.
func TestReconcile_ANullListIsAFailedList(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := historyTestBot(t, nil)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte("null"))
	}))
	t.Cleanup(srv.Close)
	b.anthropicClient = anthropic.NewClient(option.WithBaseURL(srv.URL), option.WithAPIKey("test"), option.WithMaxRetries(0))
	liftFilesPace(b)
	errs := captureErrors(t)
	b.reconcilePage = "page_1"

	assert.NotPanics(t, func() { assert.Zero(t, b.reconcileUploads(context.Background())) })
	assert.Contains(t, errs.String(), "reconcile: listing the Files API: the Files API answered no list")
	assert.Empty(t, b.reconcilePage)
}
