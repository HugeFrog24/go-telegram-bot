package main

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// maxSheetUploads is how many uploads of its videos' sheets each bot has in
// flight at once, across its chats (HC2-23, batch C3's rulings 1 to 3; a
// pool per bot since batch D2, its rulings 1 and 2): a video's or a video
// sticker's sheet (sheetOf). One more waits for one of them to end
// (uploadLimited). It is above the most sheets the job slots turn out at
// once (maxVideoJobsCap and maxStickerJobs), so a sheet waits while its
// bot's Files API is slow to take them. An album video's not-watched
// picture is uploaded outside it, as a photo is (notWatchedPicture; batch
// D2's ruling 3), so no sheet waits behind one. A bot's waiters are bounded
// by its conversations with a video job in flight: one each, as each holds
// its conversation's video job through its wait (uploadLimited). A photo's
// upload (uploadPhotoFromItem) never waits for it, on any bot, video on or
// off.
//
// Each limit is shared at the scope of what it protects (batch D2's ruling
// 1, its premise corrected in its round 2). The CPU is the process's, so
// the video job slots, the places in the video line and in the video
// sticker line, and the frame lookups' slot and shares are the process's,
// shared by its bots (videoJobSlots, stickerJobSlots, videoPlaces,
// stickerPlaces, lookupSlots, lookupShares). The Files API's limit is the
// organization's (about 500 requests a minute, its uploads, lists and
// deletes together), and the process cannot tell which of its bots' keys
// are of one organization: so its deletes, and the reconcile's lists, are
// paced for the whole process (inlineFilesPace, backgroundFilesPace; ruling
// 9.2), and its sheet uploads in flight are bounded per bot, by these
// tokens (sheetUploadPool), as each bot's uploads are its own: a process of
// N bots has up to 4 × N such uploads in flight.
//
// The residual: bots whose keys are of one organization, or that share a
// key (a bot with no anthropic_api_key uses the environment's), share that
// limit, so one bot's uploads can make another bot's slow, or fail (429s
// past the bot's resends within an upload's 2 minutes, uploadItemImage):
// that bot's sheets are then "could not be processed", and when the
// not-watched picture of one of its album videos fails to upload so, that
// album fails whole. What no bot does is wait for, or run out waiting for,
// another bot's tokens. Within a bot the wait (sheetUploadWait) equals the
// hold (an upload's photoUploadTimeout), 2 minutes each: while its Files
// API is slow (429s, and the bot's resends within an upload's 2 minutes),
// its 4 uploads can each hold their token that long, so its uploads go out
// at about 4 every 2 minutes, each to the same slow API, and nearly every
// one of its sheets that comes to wait in that window fails: its wait runs
// out (errSheetUploadWait), or its upload fails, both "could not be
// processed". An album video's sheet then gives way to its not-watched
// picture, whose upload goes to the same slow API, and fails its album, as
// a photo's would, if it fails too. An album's sheets wait out
// sheetUploadWait once at most: once one of its sheets' waits ran out, its
// later video items' sheets only try for a token, with no wait
// (prepareAlbumVideo; batch D2's ruling 4). Each such item still takes its
// job slot and is downloaded and rendered first, and while other sheets of
// the bot wait, a token given back goes to them first (a full channel hands
// the freed place to a waiting send), so its try seldom finds one free then.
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
// (sheetUploadWait), or, for an album video item's sheet that only tries
// for one (noWait: an earlier item's wait ran out; batch D2's ruling 4),
// no token free at once. It fails as a failed upload does: a video's or a
// video sticker's note, or an album video's label, says "could not be
// processed" (sheetFailed), and an album video then gets its not-watched
// picture (notWatchedPicture), which waits for no token.
var errSheetUploadWait = errors.New("no upload of a video's picture ended in time to make room for this one")

// uploadLimited uploads data, the JPEG of item itemID of media row row (a
// video's or a video sticker's sheet), as uploadItemImage does, holding one
// of the bot's sheet upload tokens (sheetUploadPool) from before the upload
// until it returns, however it returns. With noWait (an album video item's
// sheet once an earlier item's wait ran out, prepareAlbumVideo; batch D2's
// ruling 4) it only tries for a token: with none free it uploads nothing
// (errSheetUploadWait), at once. live is the check made before the
// upload (videoStopped): it and ctx are asked first, again once a wait
// for a token ends with one, and once more as the upload's journal entry is
// written (uploadItemImage), so an item deleted or cleared, or whose update
// ended, while it waited or while that entry was written is not uploaded,
// and its token goes back at once.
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
// one at a time); and each waiter's JPEG is at most toolOutputLimit, the
// render's output bound.
func (b *Bot) uploadLimited(ctx context.Context, row Message, itemID int, data []byte, noWait bool, live func() error) (string, error) {
	ready := func() error {
		if err := live(); err != nil {
			return err
		}
		return ctx.Err()
	}
	if err := ready(); err != nil {
		return "", err
	}
	waited, err := b.takeSheetUpload(ctx, row, itemID, noWait)
	if err != nil {
		return "", err
	}
	defer func() { <-b.sheetUploadPool() }()
	if waited {
		if err := ready(); err != nil {
			return "", err
		}
	}
	return b.uploadItemImage(ctx, row, itemID, data, ready)
}

// takeSheetUpload takes one of the bot's sheet upload tokens
// (sheetUploadPool) for item itemID of row, waiting for one when every
// token is held, with ctx and for sheetUploadWait at most, and reports
// whether it waited; with noWait it never waits (errSheetUploadWait when
// none is free). On an error it holds no token.
func (b *Bot) takeSheetUpload(ctx context.Context, row Message, itemID int, noWait bool) (waited bool, err error) {
	tokens := b.sheetUploadPool()
	select {
	case tokens <- struct{}{}:
		return false, nil
	default:
	}
	if noWait {
		return false, fmt.Errorf("%w: none was free, and an earlier item of its album waited for one in vain", errSheetUploadWait)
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
