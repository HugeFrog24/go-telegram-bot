package main

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// maxSheetUploads is how many uploads of pictures the bot makes of videos
// the process has in flight at once, across its bots and chats (HC2-23,
// batch C3's rulings 1 to 3): a video's or a video sticker's sheet
// (sheetOf), and an album video's picture when the video is not watched
// (notWatchedPicture). One more waits for one of them to end
// (uploadLimited). It is above the most sheets the job slots turn out at
// once (maxVideoJobsCap and maxStickerJobs), so a sheet waits while the
// Files API is slow to take them, and also behind album videos' not-watched
// pictures, which take tokens holding no job slot and no place in the video
// line (prepareAlbumVideo: the item's job, if it had one, ended first). The
// waiters are bounded by the conversations with a video job in flight, on
// every bot of the process: one each, as each holds its conversation's video
// job through its wait (uploadLimited). A photo's upload
// (uploadPhotoFromItem) never waits for it, on any bot, video on or off.
//
// The residual: the tokens are one pool for every bot and every API key of
// the process, as ruled. A bot whose Files API is slow (429s, and the
// retries the client makes within an upload's photoUploadTimeout) can hold
// all 4, for up to 2 minutes each; the other bots' sheets and album
// pictures wait meanwhile, and may fail so (errSheetUploadWait: "could not
// be processed", or an album failing whole). A pool per bot or per key, or
// a hold shorter than the wait, is batch D's, with HC2-25's per-bot
// fairness (batch C3's scoped F6, blind F1).
const maxSheetUploads = 4

// sheetUploadTokens are the process's sheet upload tokens (maxSheetUploads).
var sheetUploadTokens = make(chan struct{}, maxSheetUploads)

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
// picture), as uploadItemImage does, holding one of the process's sheet
// upload tokens (sheetUploadTokens) from before the upload until it
// returns, however it returns. live is the check made before the upload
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
// an upload does. How many wait is not bounded here, only by the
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
	defer func() { <-sheetUploadTokens }()
	if waited {
		if err := ready(); err != nil {
			return "", err
		}
	}
	return b.uploadItemImage(ctx, row, itemID, data)
}

// takeSheetUpload takes one of the process's sheet upload tokens for item
// itemID of row, waiting for one when every token is held, with ctx and
// for sheetUploadWait at most, and reports whether it waited. On an error
// it holds no token.
func (b *Bot) takeSheetUpload(ctx context.Context, row Message, itemID int) (waited bool, err error) {
	select {
	case sheetUploadTokens <- struct{}{}:
		return false, nil
	default:
	}
	InfoLogger.Printf("[%s] item %d of message row %d in chat %v waits for an upload: %d pictures of videos are being uploaded",
		b.config.ID, itemID, row.ID, row.conv(), maxSheetUploads)
	bound := time.NewTimer(sheetUploadWait)
	defer bound.Stop()
	select {
	case sheetUploadTokens <- struct{}{}:
		return true, nil
	case <-ctx.Done():
		return true, ctx.Err()
	case <-bound.C:
		return true, fmt.Errorf("%w (%v)", errSheetUploadWait, sheetUploadWait)
	}
}
