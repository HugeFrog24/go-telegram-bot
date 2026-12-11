package main

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// maxSheetUploads is how many uploads of pictures of its videos each bot
// has in flight at once, across its chats (HC2-23, batch C3's rulings 1 to
// 3; a pool per bot since batch D2, its rulings 1 and 2): a video's or a
// video sticker's sheet (sheetOf), and an album video's picture when the
// video is not watched (notWatchedPicture). One more waits for one of them
// to end (uploadLimited). It is above the most sheets the job slots turn
// out at once (maxVideoJobsCap and maxStickerJobs), so a sheet waits while
// its bot's Files API is slow to take them, and also behind its bot's album
// videos' not-watched pictures, which take tokens holding no job slot and
// no place in the video line (prepareAlbumVideo: the item's job, if it had
// one, ended first). A bot's waiters are bounded by its conversations with
// a video job in flight: one each, as each holds its conversation's video
// job through its wait (uploadLimited). A photo's upload
// (uploadPhotoFromItem) never waits for it, on any bot, video on or off.
//
// Each limit is shared at the scope of what it protects (batch D2's ruling
// 1). The CPU is the process's, so the video job slots, the places in the
// video line and in the video sticker line, and the frame lookups' slot and
// shares are the process's, shared by its bots (videoJobSlots,
// stickerJobSlots, videoPlaces, stickerPlaces, lookupSlots, lookupShares).
// A Files API key's capacity is a bot's, so these tokens are each bot's own
// (sheetUploadPool): a process of N bots has up to 4 × N such uploads in
// flight.
//
// The residual: bots on one API key can still be rate limited (429) by the
// Files API together, but no waiter of one bot fails for another bot's
// uploads. Within a bot the wait (sheetUploadWait) equals the hold (an
// upload's photoUploadTimeout), 2 minutes each: while its Files API is slow
// (429s, and the retries the client makes within an upload's 2 minutes),
// its 4 uploads can each hold their token that long, so its uploads go out
// at about 4 every 2 minutes, each to the same slow API, and nearly every
// one of its sheets and album pictures that comes to wait in that window
// fails: its wait runs out (errSheetUploadWait), or its upload fails, both
// "could not be processed", or an album failing whole.
const maxSheetUploads = 4

// sheetUploadPool is the bot's sheet upload tokens (maxSheetUploads), made
// on their first use under sheetUploadsOnce, so every Bot has its own
// however it was made (NewBot, orphan, a test's), and none is left with a
// nil pool, on which a take would block for ever.
func (b *Bot) sheetUploadPool() chan struct{} {
	b.sheetUploadsOnce.Do(func() { b.sheetUploadTokens = make(chan struct{}, maxSheetUploads) })
	return b.sheetUploadTokens
}

// sheetUploadWait bounds a wait for a sheet upload token: photoUploadTimeout,
// what the upload itself may take. A variable, so tests can shorten it.
var sheetUploadWait = photoUploadTimeout

// errSheetUploadWait is a wait for a sheet upload token that ran out
// (sheetUploadWait). It fails as a failed upload does: a video's or a video
// sticker's note says "could not be processed" (sheetFailed), and an album
// whose picture it was fails as one whose photo's upload failed does.
var errSheetUploadWait = errors.New("no upload of a video's picture ended in time to make room for this one")

// uploadLimited uploads data, the JPEG of item itemID of media row row (a
// video's or a video sticker's sheet; an album video's not-watched
// picture), as uploadItemImage does, holding one of the bot's sheet upload
// tokens (sheetUploadPool) from before the upload until it returns, however
// it returns. live is the check made before the upload
// (videoStopped; mediaItemLive, beforeUpload): it and ctx are asked first,
// and again once a wait for a token ends with one, so an item deleted or
// cleared, or whose update ended, while it waited is not uploaded, and its
// token goes back at once.
//
// The wait ends with ctx, or once sheetUploadWait has run out
// (errSheetUploadWait): either way no token was taken, and none goes back.
// It bounds the uploads in flight, not memory: the token is asked for once
// the render returned (sheetOf, after workDone), so a waiting sheet holds
// no job slot, but it holds its JPEG, and its conversation's video job, as
// an upload does. How many wait is not bounded here, only by the bot's
// conversations with a video job in flight: one waiter each, as each holds
// that job through its wait (a single video's or sticker's, takeJob, until
// its record write ends; an album's, handleMediaItems, whose video items go
// one at a time); and each waiter's JPEG is at most toolOutputLimit (a
// sheet's, the render's output bound; a preview frame's is far less).
func (b *Bot) uploadLimited(ctx context.Context, row Message, itemID int, data []byte, live func() error) (string, error) {
	ready := func() error {
		if err := live(); err != nil {
			return err
		}
		return ctx.Err()
	}
	if err := ready(); err != nil {
		return "", err
	}
	waited, err := b.takeSheetUpload(ctx, row, itemID)
	if err != nil {
		return "", err
	}
	defer func() { <-b.sheetUploadPool() }()
	if waited {
		if err := ready(); err != nil {
			return "", err
		}
	}
	return b.uploadItemImage(ctx, row, itemID, data)
}

// takeSheetUpload takes one of the bot's sheet upload tokens
// (sheetUploadPool) for item itemID of row, waiting for one when every
// token is held, with ctx and for sheetUploadWait at most, and reports
// whether it waited. On an error it holds no token.
func (b *Bot) takeSheetUpload(ctx context.Context, row Message, itemID int) (waited bool, err error) {
	tokens := b.sheetUploadPool()
	select {
	case tokens <- struct{}{}:
		return false, nil
	default:
	}
	InfoLogger.Printf("[%s] item %d of message row %d in chat %v waits for an upload: %d pictures of the bot's videos are being uploaded",
		b.config.ID, itemID, row.ID, row.conv(), maxSheetUploads)
	bound := time.NewTimer(sheetUploadWait)
	defer bound.Stop()
	select {
	case tokens <- struct{}{}:
		return true, nil
	case <-ctx.Done():
		return true, ctx.Err()
	case <-bound.C:
		return true, fmt.Errorf("%w (%v)", errSheetUploadWait, sheetUploadWait)
	}
}
