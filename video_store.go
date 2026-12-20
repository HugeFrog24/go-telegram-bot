package main

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"time"

	"gorm.io/gorm"
)

// The video store (Task 3) keeps the videos a conversation sent for lookups
// (view_frames, Task 7): each one's record (Video) and its file, in a
// directory of its own, <videoRoot>/<bot>/<conversation>/<ref>/video.<ext>,
// which holds that file alone, as the sandbox wants a tool's input
// directory (Ruling 16 item 4, Ruling 17). Every path component is the
// bot's own making: integers, a digest and the ref (videoRelDir), each
// directory made 0700 and the file 0600, and none is followed if it turns
// out to be a link (videoDirs, A2).
//
// A video is found by its conversation and ref alone (findVideo; Ruling 11,
// A1): the conversation from the update, never from the model; the ref
// checked as a string before anything is read.

// defaultVideoRoot is the video store's directory as the bot runs, beneath
// data/ with the database (Bot.videoRoot).
const defaultVideoRoot = "data/videos"

// maxVideoFileBytes is the largest video the store keeps (20 MiB, the Bot
// API's getFile limit, which the download enforces first: Task 5).
const maxVideoFileBytes = 20 << 20

// maxVideoStoreBytes is the store's cap: the most each bot keeps of video
// files, across its conversations (Ruling 9). A save past it evicts the
// bot's oldest videos first (evictForLocked).
const maxVideoStoreBytes int64 = 2 << 30

// videoStoreCap is b's cap: b.videoCap, or maxVideoStoreBytes.
func (b *Bot) videoStoreCap() int64 { return cmp.Or(b.videoCap, maxVideoStoreBytes) }

// videoSweepInterval is how often the video sweep runs (sweepVideos).
const videoSweepInterval = time.Hour

// videoUnlinkedAge is how long a video may stay linked to no row before the
// sweep deletes it: longer than any prepare takes, from its save to the
// link (A4).
const videoUnlinkedAge = time.Hour

// videoSweepChunks bounds how many chunks (deletionChunk videos each) one
// run of each of the sweep's steps takes; what is left goes to the next.
const videoSweepChunks = 20

// maxVideoRefNumber is the highest ref number (videoRefPattern's nine
// digits).
const maxVideoRefNumber = 999_999_999

// The store's modes: a directory is its owner's alone, and so is a file.
const (
	videoDirMode  fs.FileMode = 0o700
	videoFileMode fs.FileMode = 0o600
)

// videoFileBase is a stored video's file name, before its extension.
const videoFileBase = "video"

var (
	// errVideoNotFound: no video of the conversation has the ref, or the
	// ref is no ref at all.
	errVideoNotFound = errors.New("video not found")
	// errVideoExpired: the ref was a video of the conversation's, which no
	// lookup may read any more (findVideo, A5).
	errVideoExpired = errors.New("video expired")
	// errVideoTooLarge: a video the store does not keep for its size.
	errVideoTooLarge = errors.New("video too large to keep")
	// errVideoPathRefused: a component of a video's path that is not a
	// directory the store made: a link, or something else (A2).
	errVideoPathRefused = errors.New("not a directory of the video store's")
	// errRowLacksItem: a link refused because the row does not stand for
	// the video's item (linkVideoToMessage, standsForItem).
	errRowLacksItem = errors.New("the row does not stand for the video's item")
)

// videoRefPattern is every ref the store gives: v1 to v999999999, with no
// leading zero. A ref the model gives is checked against it before anything
// is read (Ruling 11).
var videoRefPattern = regexp.MustCompile(`^v[1-9][0-9]{0,8}$`)

// videoBotDirPattern and videoConvDirPattern are the names videoRelDir
// gives a video's bot directory and its conversation's (videoConvDir): a
// bot ID, an integer above 0; and the chat's and the topic's integers, with
// the hex SHA-256 of a Business connection's ID. The sandbox's guard
// allows an input directory beneath data/ only so named (E7).
var (
	videoBotDirPattern  = regexp.MustCompile(`^[1-9][0-9]{0,19}$`)
	videoConvDirPattern = regexp.MustCompile(`^(0|-?[1-9][0-9]{0,18})_(0|-?[1-9][0-9]{0,18})(_[0-9a-f]{64})?$`)
)

// storedVideoKinds are the kinds of Telegram media the store keeps; a video
// sticker's sheet keeps no video.
var storedVideoKinds = map[string]bool{"video": true, "animation": true, "video_note": true, "document": true}

// videoTombstoneTime is every time a tombstone holds (videoTombstone): none
// of the video's.
var videoTombstoneTime = time.Unix(0, 0).UTC()

// conv is the conversation v belongs to.
func (v Video) conv() convKey {
	return convKey{businessConnectionID: v.BusinessConnectionID, chatID: v.ChatID, threadID: v.ThreadID}
}

// videoConvDir is the directory name of conversation k's videos: its chat
// and topic, and, for a Business chat, the hex SHA-256 of its connection's
// ID, never the ID itself (A2).
func videoConvDir(k convKey) string {
	name := strconv.FormatInt(k.chatID, 10) + "_" + strconv.Itoa(k.threadID)
	if k.businessConnectionID != "" {
		sum := sha256.Sum256([]byte(k.businessConnectionID))
		name += "_" + hex.EncodeToString(sum[:])
	}
	return name
}

// videoRelDir is v's directory beneath the store's root, by its components:
// its bot, its conversation (videoConvDir) and its ref.
func videoRelDir(v Video) []string {
	return []string{strconv.FormatUint(uint64(v.BotID), 10), videoConvDir(v.conv()), v.Ref}
}

// videoScope is the database scope of conversation k's videos of b's,
// tombstones included where the query is unscoped.
func (b *Bot) videoScope(k convKey) (string, []any) {
	return "bot_id = ? AND business_connection_id = ? AND chat_id = ? AND thread_id = ?",
		[]any{b.botID, k.businessConnectionID, k.chatID, k.threadID}
}

// videoRootDir is the store's directory: b.videoRoot, or defaultVideoRoot.
func (b *Bot) videoRootDir() string { return cmp.Or(b.videoRoot, defaultVideoRoot) }

// openVideoStore opens the store's root, its links resolved (an operator
// may make it a link to another disk: a symbolic link, which
// filepath.EvalSymlinks resolves, or on Windows a junction too, which it
// leaves as it is since Go 1.23, though only as the root itself: one above
// it fails the resolve, resolveVideoStoreRoot), as an os.Root
// (openVideoStoreRoot), and returns its resolved path too. create makes it
// first, mode 0700, when it is missing, through a junction above it too
// (os.MkdirAll follows it), before the resolve fails there; a missing root
// is fs.ErrNotExist otherwise.
//
// Once open, the root must be what videoStoreRootAt found at the resolved
// path just before the open (os.SameFile), as openVideoJobsDir's must be
// what it checked. On Linux that is the directory an os.Lstat found; on
// Windows too, but for a junction, where it is the directory the junction
// led to then (os.Stat), as os.OpenRoot follows it (blind F1); on both,
// with its file ID read before the open (scoped L1). So a directory renamed
// into the root's place between the check and the open, or a link put
// there (which os.OpenRoot follows), or on Windows a junction root led
// elsewhere then, is refused with errVideoStoreChanged, which each caller
// treats as a store that will not open (a save fails, a sweep or a removal
// is left to the next) and logs once, with the bot's prefix (HC2-42). A
// root whose Stat fails once open (on Linux one its user may read but not
// search) is refused with that Stat's own error, not as changed (scoped
// L2, blind F2). What the check leaves open is the time between the resolve
// and the check: a directory renamed into the root's place then, or on
// Windows a junction put there, is taken as the root, as an operator's
// would be; a symbolic link put there is refused, as the check's os.Lstat
// sees the link itself. Only a writer of the resolved root's parent, or of
// a directory above it, can do either: data/ and the directories above it,
// the operator's own, or, where the root is a link, those above the
// directory it leads to.
func (b *Bot) openVideoStore(create bool) (*os.Root, string, error) {
	dir := b.videoRootDir()
	if create {
		if err := os.MkdirAll(dir, videoDirMode); err != nil {
			return nil, "", err
		}
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, "", err
	}
	resolved, err := resolveVideoStoreRoot(abs)
	if err != nil {
		return nil, "", err
	}
	want, err := videoStoreRootAt(resolved)
	if err != nil {
		return nil, "", err
	}
	root, err := openVideoStoreRoot(resolved)
	if err != nil {
		return nil, "", err
	}
	opened, err := root.Stat(".")
	if err != nil {
		_ = root.Close()
		return nil, "", fmt.Errorf("%s: checking it as opened: %w", resolved, err)
	}
	if !os.SameFile(want, opened) {
		_ = root.Close()
		return nil, "", fmt.Errorf("%s: %w", resolved, errVideoStoreChanged)
	}
	return root, resolved, nil
}

// videoStoreRootAt is what the store's root, at resolved, must be once
// opened (openVideoStore): what an os.Lstat finds there, or, where that is a
// Windows mount point (videoStoreMountPoint: a junction), the directory it
// leads to, by os.Stat, which follows it as os.OpenRoot does. Its file ID
// is read here, before the open. On Windows os.SameFile reads an os.Lstat's
// ID by its path the first time it compares, and keeps it once read
// (fileStat.loadFileId, os/types_windows.go): so the os.SameFile below,
// which compares info with itself, reads it now; left to the compare after
// the open, it would read whatever lay at the path by then, a directory
// renamed into place among others (scoped L1). An os.Stat that follows a
// junction has its ID from the handle it opened, and on Linux an os.Lstat
// has its own at once: there the line does nothing. Should that read fail
// (the root gone from its path just after the os.Lstat), nothing is kept,
// and the compare reads the ID by the path then: a directory renamed into
// place by that time is taken as the root, as one renamed in before the
// check is (openVideoStore).
func videoStoreRootAt(resolved string) (fs.FileInfo, error) {
	info, err := os.Lstat(resolved)
	if err == nil && videoStoreMountPoint(info) {
		info, err = os.Stat(resolved)
	}
	if err != nil {
		return nil, err
	}
	_ = os.SameFile(info, info) // its file ID read now, before the open (see above)
	return info, nil
}

// errVideoStoreChanged is a video store's root that is not, as it is
// opened, what was resolved and checked (openVideoStore).
var errVideoStoreChanged = errors.New("it changed as it was opened")

// resolveVideoStoreRoot resolves the links of the video store's root's path
// (filepath.EvalSymlinks): a variable, so a test can put something at the
// resolved path just after, as a swap between the resolve and the check
// would (openVideoStore). On Windows, since Go 1.23, it leaves a junction
// as it is where the junction is the root itself, but fails where one is
// above the root (data/, or a directory above it): the path is then not
// found (ERROR_PATH_NOT_FOUND, an fs.ErrNotExist), so such a store never
// opens: every save fails, and the sweeps and removals, which open it
// without create, read it as missing. So a video stored before the junction
// was put there keeps its file when it is deleted: its removal finds no
// store and returns nil (removeVideoDirs), while its record is made a
// tombstone all the same (deleteVideos logs it deleted for good), and the
// file stays until the path resolves again and the sweep removes it
// (sweepVideoDirs).
var resolveVideoStoreRoot = filepath.EvalSymlinks

// openVideoStoreRoot opens the video store's root, once resolved and
// checked (os.OpenRoot): a variable, so a test can open another directory
// in its place, or put one there, as a swap between the check and the open
// would, and show that the check after the open (os.SameFile) refuses it
// (HC2-42).
var openVideoStoreRoot = os.OpenRoot

// videoDirs opens, beneath the store's root, the directories parts (at
// least one), one by one, each looked at with Lstat first and never
// followed: a link, or anything but a directory, is errVideoPathRefused
// (A2). With create a missing one is made, mode 0700; without, it is
// fs.ErrNotExist. The caller closes what it returns.
func videoDirs(root *os.Root, parts []string, create bool) (*os.Root, error) {
	cur := root
	for _, p := range parts {
		info, err := cur.Lstat(p)
		if create && errors.Is(err, fs.ErrNotExist) {
			if err = cur.Mkdir(p, videoDirMode); err == nil || errors.Is(err, fs.ErrExist) {
				info, err = cur.Lstat(p)
			}
		}
		if err == nil && info.Mode().Type() != fs.ModeDir {
			err = fmt.Errorf("%w: %s", errVideoPathRefused, p)
		}
		var next *os.Root
		if err == nil {
			next, err = cur.OpenRoot(p)
		}
		if cur != root {
			_ = cur.Close()
		}
		if err != nil {
			return nil, err
		}
		cur = next
	}
	return cur, nil
}

// removeVideoEntry removes name from dir, never following it: a directory
// with everything in it, or a link or a file as itself (a link where a
// video's directory should be goes, not what it points to). A missing one
// is no error.
func removeVideoEntry(dir *os.Root, name string) error {
	info, err := dir.Lstat(name)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil
	case err != nil:
		return err
	case info.Mode().Type() != fs.ModeDir:
		return dir.Remove(name)
	}
	return videoRemoveAll(dir, name)
}

// videoRemoveAll removes directory name from dir with all it holds; a
// variable so a test can make it fail, as an open file does on Windows.
var videoRemoveAll = func(dir *os.Root, name string) error { return dir.RemoveAll(name) }

// finiteVideo reports whether p's numbers can be stored: a duration and a
// keyframe gap that are each a finite number of seconds, at least 0, and
// sizes at least 0.
func finiteVideo(p mediaProbe) bool {
	return finiteIn(p.Duration, 0, math.MaxFloat64) && finiteIn(p.KeyframeGap, 0, math.MaxFloat64) && p.Width >= 0 && p.Height >= 0
}

// saveVideo keeps data, a video of kind from Telegram message tgMessageID
// of conversation k, which probeMedia probed: its record, with the next ref
// of k's (reserveVideo), and its file, named by the probed format
// (extForFormat), never by Telegram's file name or type (Ruling 2). It
// expires the video block's retention_hours on, from the later of the bot's
// clock and Telegram's (G1: a stamp that protects data). It is linked to no
// row until linkVideoToMessage; a video left unlinked goes with the sweep
// (A4). The file is written outside every lock. Once it reserves, its error
// names the video's ref ("saving video v3 of chat ..."), but for a reserve
// that failed before it gave one (the store would not open, its
// conversation's highest ref could not be read, or every ref is used),
// where the ref is empty. Its refusals before the reserve name none:
// "saving a video: ..." (video watching off, no stored extension, a kind
// the store does not keep, no data, numbers not finite), errVideoTooLarge's
// own text, or "saving a video of chat ..." for a message deleted already.
//
// A video of a message deleted is refused (E2), with an error wrapping
// errItemDeleted: one deleted already, before anything is reserved, so at
// the cap no other video is evicted for it (scoped r2 m-2); and one
// deleted meanwhile, once its record is stored, when the save looks again
// whether a deletion left the message's tombstone or owes its deletion
// (itemDeleted, the photo path's test of an item), and drops the video and
// its record if one did. It looks again whatever followed the record: its
// file written, or a step after the record failed, as the write does when
// the deletion removed the video's directory just before it (HC2-44: on
// Windows the directory, which the save holds open, is pending deletion,
// "Access is denied"; on Linux it is gone), so the error is the
// deletion's, never a failed save's alone: a failure that came first, the
// save's own (a full disk, an eviction's, a directory's) or the deletion's
// doing (that write's), is carried with it (blind F5), and keepVideo logs
// the video as deleted as it was saved, with the error's text
// (deletedAsSaved). Its record comes first, and a deletion lays its
// tombstones (and owes what it could not apply) before its drop of the
// messages' videos reads the store (dropVideosOfItems): so either that drop
// reads the record, and deletes the video, or the second look sees the
// tombstone, or the debt. Both looks run outside videoRefMu, which stays a
// leaf: each takes chatMemoriesMu, then tombstonesMu.
func (b *Bot) saveVideo(k convKey, tgMessageID int, kind string, data []byte, probe mediaProbe) (Video, error) {
	ext := extForFormat(probe.Format)
	switch {
	case b.video == nil:
		return Video{}, errors.New("saving a video: video watching is off")
	case ext == "":
		return Video{}, errors.New("saving a video: its probed format has no stored extension")
	case !storedVideoKinds[kind]:
		return Video{}, fmt.Errorf("saving a video: the store keeps no %q", kind)
	case len(data) == 0:
		return Video{}, errors.New("saving a video: it is empty")
	case len(data) > maxVideoFileBytes:
		return Video{}, fmt.Errorf("%w: %d bytes, over %d", errVideoTooLarge, len(data), maxVideoFileBytes)
	case int64(len(data)) > b.videoStoreCap():
		return Video{}, fmt.Errorf("%w: %d bytes, over the store's cap of %d", errVideoTooLarge, len(data), b.videoStoreCap())
	case !finiteVideo(probe):
		return Video{}, errors.New("saving a video: its probed numbers are not finite")
	case b.itemDeleted(k, tgMessageID):
		// Deleted already: refused before it reserves anything, so at the
		// cap it evicts no other video for one it would drop (scoped r2 m-2).
		return Video{}, fmt.Errorf("saving a video of chat %v: %w", k, errItemDeleted)
	}
	now, _ := b.laterNow()
	now = wallUTC(now)
	gap := probe.KeyframeGap
	v := Video{BotID: b.botID, BusinessConnectionID: k.businessConnectionID, ChatID: k.chatID, ThreadID: k.threadID,
		TelegramMessageID: tgMessageID, Kind: kind, Duration: probe.Duration, Width: probe.Width, Height: probe.Height,
		KeyframeGap: &gap, SizeBytes: int64(len(data)), ExpiresAt: now.Add(time.Duration(b.video.RetentionHours) * time.Hour)}
	v.CreatedAt, v.UpdatedAt = now, now
	dir, evicted, reserved, err := b.reserveVideo(&v, ext)
	if reserved {
		b.videosKept.Store(true)
	}
	b.evicted(evicted)
	why := "its save failed"
	if err == nil {
		err = writeStoredVideo(dir, filepath.Base(v.Path), data)
		_ = dir.Close()
	}
	if reserved && b.itemDeleted(k, tgMessageID) {
		err, why = deletedAsSaved(err), "its message was deleted as it was saved"
	}
	if err != nil {
		if reserved {
			b.dropVideos([]Video{v}, why)
		}
		return Video{}, fmt.Errorf("saving video %s of chat %v: %w", v.Ref, k, err)
	}
	return v, nil
}

// deletedAsSaved is the error of a save whose second look found its message
// deleted (saveVideo): errItemDeleted, with failed, the failure that came
// first, carried too where there was one, as "its save had failed too":
// that failure may be the deletion's own doing (a write into the video's
// directory the deletion had just removed) as well as the save's.
func deletedAsSaved(failed error) error {
	if failed == nil {
		return errItemDeleted
	}
	return fmt.Errorf("%w; its save had failed too: %w", errItemDeleted, failed)
}

// writeVideoFile writes data as a new file name in dir, mode 0600: one that
// is there already, a link among them, is an error.
func writeVideoFile(dir *os.Root, name string, data []byte) error {
	f, err := dir.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, videoFileMode)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	return errors.Join(err, f.Close())
}

// writeStoredVideo is saveVideo's write of a video's file: writeVideoFile,
// a variable that the save alone calls, so a test can land a deletion just
// before the write (HC2-44); the video job's own write (videoJobDir.write)
// calls writeVideoFile.
var writeStoredVideo = writeVideoFile

// reserveVideo gives v the next ref of its conversation's and stores its
// record, with its path; evicts the oldest videos of b's its size puts past
// the store's cap (evictForLocked); then makes its directory, and returns
// that directory, open, and the videos evicted, whose directories the
// caller removes (evicted) once the lock is released. reserved reports that
// v's record was stored, which the caller deletes again if anything after
// fails. All of it under videoRefMu, a leaf (A3): the ref is one past the
// highest its conversation was given, tombstones counted, so none is given
// twice and no deleted video's directory is ever made again; and the cap
// counts every video being saved meanwhile, as each holds its size from its
// reservation on.
func (b *Bot) reserveVideo(v *Video, ext string) (dir *os.Root, evicted []Video, reserved bool, err error) {
	root, resolved, err := b.openVideoStore(true)
	if err != nil {
		return nil, nil, false, fmt.Errorf("opening the video store: %w", err)
	}
	defer func() { _ = root.Close() }()
	b.videoRefMu.Lock()
	defer b.videoRefMu.Unlock()
	n, err := b.highestVideoRef(v.conv())
	if err != nil {
		return nil, nil, false, err
	}
	if n >= maxVideoRefNumber {
		return nil, nil, false, errors.New("the conversation has used every ref")
	}
	v.Ref = "v" + strconv.Itoa(n+1)
	rel := videoRelDir(*v)
	v.Path = filepath.Join(append(append([]string{resolved}, rel...), videoFileBase+"."+ext)...)
	if err := b.db.Create(v).Error; err != nil {
		return nil, nil, false, err
	}
	if evicted, err = b.evictForLocked(v.ID); err != nil {
		return nil, evicted, true, err
	}
	dir, err = makeVideoDir(root, rel)
	return dir, evicted, true, err
}

// videoEvictChunk is how many videos evictForLocked reads at a time.
const videoEvictChunk = 256

// evictForLocked evicts, for the video just reserved (id), the oldest of
// b's other videos that have a file, until the bot's videos fit its cap
// (Ruling 9): no other bot's. An evicted video's record loses its path, so
// a lookup reads it as expired (findVideo), as one past retention; its
// record stays, linked to its row. It returns those evicted, whose
// directories the caller removes once videoRefMu is released; those whose
// eviction failed are not among them, and the error is returned. The caller
// holds videoRefMu.
//
// Its cost under that lock (HC2-40, measured at 9c807ec with SQLite
// 3.54.1), among 100,000 live videos of the bot: 1 eviction 8-18 ms (8 in
// memory, 18 on a WAL file), 1,000 evictions 12-24 ms, 20,000 evictions
// 114-141 ms; among 1,000 to 5,000, 1 eviction 2-5 ms, so most of the 8-18
// ms is the SUM, which reads every live video. A save's evictions are
// bounded by bytes, not by count: the store is within its cap before a
// save, as each one evicts down to it or fails and drops its video, unless
// a drop failed too or a save was cut short between its record and its
// eviction (the process stopped or crashed then), either of which leaves an
// excess for the next save to evict besides its own. Short of those, the
// excess is at most the save's own size, at most maxVideoFileBytes
// (20 MiB), and the last victim may take the eviction past it by less than
// its own size: a save evicts less than its size plus one video, under
// 40 MiB. Their count is what that holds: 20,000 evictions take a 20 MiB
// save after about 20,000 videos of about 1 KiB each, the oldest (the blind
// review's probe evicted 20,002 so, in 126 ms under videoRefMu), and 1,000
// take videos of about 21 KiB; 100,000 live videos within the cap means
// about 21 KiB each on average. Only a flood of tiny clips reaches either,
// and then a save of that size costs what is measured above (20,000
// evictions, 114-141 ms). So the reads stay as they are: no index, no
// running total.
func (b *Bot) evictForLocked(id uint) ([]Video, error) {
	var total int64
	if err := b.db.Model(&Video{}).Where("bot_id = ? AND path != ''", b.botID).
		Select("COALESCE(SUM(size_bytes), 0)").Scan(&total).Error; err != nil {
		return nil, fmt.Errorf("counting the video store's bytes: %w", err)
	}
	over := total - b.videoStoreCap()
	var victims []Video
	for after := uint(0); over > 0; {
		var batch []Video
		if err := b.db.Where("bot_id = ? AND path != '' AND id != ? AND id > ?", b.botID, id, after).
			Order("id").Limit(videoEvictChunk).Find(&batch).Error; err != nil {
			return nil, fmt.Errorf("reading the oldest videos: %w", err)
		}
		if len(batch) == 0 {
			break // v alone, which fits the cap
		}
		for _, c := range batch {
			if over <= 0 {
				break
			}
			victims, over = append(victims, c), over-c.SizeBytes
		}
		after = batch[len(batch)-1].ID
	}
	var evicted []Video
	for chunk := range slices.Chunk(victims, deletionChunk) {
		ids := make([]uint, 0, len(chunk))
		for _, c := range chunk {
			ids = append(ids, c.ID)
		}
		if err := b.db.Model(&Video{}).Where("id IN ?", ids).UpdateColumn("path", "").Error; err != nil {
			return evicted, fmt.Errorf("evicting %d video(s): %w", len(ids), err)
		}
		evicted = append(evicted, chunk...)
	}
	return evicted, nil
}

// evicted removes the directories of the videos the cap evicted, logged;
// one that stays is the sweep's (A4).
func (b *Bot) evicted(videos []Video) {
	if len(videos) == 0 {
		return
	}
	var size int64
	for _, v := range videos {
		size += v.SizeBytes
	}
	InfoLogger.Printf("[%s] video store at its cap of %d bytes: %d video(s), %d bytes, evicted, the oldest first",
		b.config.ID, b.videoStoreCap(), len(videos), size)
	if err := b.removeVideoDirs(videos); err != nil {
		ErrorLogger.Printf("[%s] removing %d evicted video(s), left to the sweep: %v", b.config.ID, len(videos), err)
	}
}

// makeVideoDir makes the directory rel of a video's beneath the store's
// root, its parents too where missing (videoDirs), and returns it open. A
// directory already at a new ref's place (one a database reset left) is
// removed first: a video's directory holds its file alone.
func makeVideoDir(root *os.Root, rel []string) (*os.Root, error) {
	conv, err := videoDirs(root, rel[:len(rel)-1], true)
	if err != nil {
		return nil, err
	}
	defer func() { _ = conv.Close() }()
	ref := rel[len(rel)-1]
	if err := removeVideoEntry(conv, ref); err != nil {
		return nil, err
	}
	if err := conv.Mkdir(ref, videoDirMode); err != nil {
		return nil, err
	}
	return videoDirs(conv, []string{ref}, false)
}

// highestVideoRef is the number of the highest ref conversation k was
// given, tombstones counted; 0 for none.
func (b *Bot) highestVideoRef(k convKey) (int, error) {
	scope, args := b.videoScope(k)
	var n int
	err := b.db.Unscoped().Model(&Video{}).Where(scope, args...).
		Select("COALESCE(MAX(CAST(SUBSTR(ref, 2) AS INTEGER)), 0)").Scan(&n).Error
	return n, err
}

// linkVideoToMessage links video videoID to message row messageID, the row
// that shows its sheet: a row of its own bot and conversation that stands
// for the video's item, by the rule the lookup and the sweep go by
// (standsForItem, rowLeavesItem; any such row for a video with no item),
// once. A video already linked to that row stays so. A refused link
// changes nothing; one refused because the row does not stand for the
// video's item says so (errRowLacksItem): a writer that broke the contract
// standsForItem rests on fails here, rather than having the sweep delete
// the video later (blind r3 #1).
func (b *Bot) linkVideoToMessage(videoID, messageID uint) error {
	result := b.db.Exec(`UPDATE videos SET message_id = ? WHERE `+linkableVideo+` AND EXISTS (SELECT 1 FROM messages WHERE `+linkableRow+`
		AND (videos.telegram_message_id = 0 OR NOT (`+rowLeavesItem+`)))`, messageID, videoID, b.botID, messageID, messageID)
	if result.Error != nil {
		return fmt.Errorf("linking video %d to message row %d: %w", videoID, messageID, result.Error)
	}
	if result.RowsAffected > 0 {
		return nil
	}
	var items []int
	if err := b.db.Raw(`SELECT telegram_message_id FROM videos WHERE `+linkableVideo+` AND telegram_message_id != 0
		AND EXISTS (SELECT 1 FROM messages WHERE `+linkableRow+` AND `+rowLeavesItem+`)`, videoID, b.botID, messageID, messageID).
		Scan(&items).Error; err == nil && len(items) > 0 {
		return fmt.Errorf("video %d cannot be linked to message row %d, which does not stand for its item, message %d: %w",
			videoID, messageID, items[0], errRowLacksItem)
	}
	return fmt.Errorf("video %d cannot be linked to message row %d", videoID, messageID)
}

// linkableVideo is the video linkVideoToMessage may link (its id, its
// bot's, and the row it may be linked to already): a live one, not linked
// to another row.
const linkableVideo = `id = ? AND bot_id = ? AND deleted_at IS NULL AND message_id IN (0, ?)`

// linkableRow is the row, by its id, that linkVideoToMessage may link the
// video to: one of the video's bot and conversation.
const linkableRow = `messages.id = ? AND messages.bot_id = videos.bot_id AND messages.business_connection_id = videos.business_connection_id
	AND messages.chat_id = videos.chat_id AND messages.thread_id = videos.thread_id`

// findVideo is conversation k's video ref, of b's, for a lookup. A ref no
// video of k's has, or no ref at all (videoRefPattern, checked before
// anything is read), is errVideoNotFound; one no lookup may read is
// errVideoExpired (A5): deleted (a tombstone), its file gone (expired, or
// evicted for the cap), never linked, its row soft-deleted (a /clear) or
// gone, or past its expiry by the later of the bot's clock and Telegram's:
// a refusal deletes nothing, so the clock that protects the video is the
// later one (blind #6), while the sweep, which deletes, goes by the earlier
// (G1). A row that no longer stands for the video's item (standsForItem)
// refuses it too: an album video item whose sheet a strip took (m-1,
// accepted: Task 6's decision 2) is refused from that strip on.
func (b *Bot) findVideo(k convKey, ref string) (Video, error) {
	if !videoRefPattern.MatchString(ref) {
		return Video{}, errVideoNotFound
	}
	scope, args := b.videoScope(k)
	var found []Video
	if err := b.db.Unscoped().Where(scope, args...).Where("ref = ?", ref).Limit(1).Find(&found).Error; err != nil {
		return Video{}, fmt.Errorf("looking up video %s of chat %v: %w", ref, k, err)
	}
	if len(found) == 0 {
		return Video{}, errVideoNotFound
	}
	v := found[0]
	now, _ := b.laterNow()
	if v.DeletedAt.Valid || v.Path == "" || v.MessageID == 0 || !now.Before(v.ExpiresAt) {
		return Video{}, errVideoExpired
	}
	var rows []Message
	if err := b.db.Unscoped().Select("id", "deleted_at", "bot_id", "business_connection_id", "chat_id", "thread_id",
		"telegram_message_id", "telegram_message_ids").
		Where("id = ?", v.MessageID).Limit(1).Find(&rows).Error; err != nil {
		return Video{}, fmt.Errorf("looking up the row of video %s of chat %v: %w", ref, k, err)
	}
	if len(rows) == 0 || rows[0].DeletedAt.Valid || rows[0].BotID != b.botID || rows[0].conv() != k ||
		!standsForItem(rows[0], v.TelegramMessageID) {
		return Video{}, errVideoExpired
	}
	return v, nil
}

// standsForItem reports whether row, the row a video is linked to, still
// stands for the video's item, Telegram message item (E2). A row that names
// items (TelegramMessageIDs) goes by them alone; its own message
// (TelegramMessageID) decides only for a row that names none. That rests
// on a contract the list's writers keep, not on anything the store checks
// for itself: a non-empty list names every message the row still stands
// for, its own among them. They keep it because every item an album keeps
// has its picture, so its record write's list (recordAlbum, keptUploads)
// names every item it keeps, the captioned one included, its own message
// always among them.
// There is one known exception, the sheet strips (withoutImages): a strip
// takes its item out of the list though nothing deleted that message, the
// captioned one's too, so that item's video goes: a lookup refuses it at
// once, and the hourly sweep removes it (scoped r2 m-1, accepted by the
// user as video Task 6's decision 2: a strip comes of a lost or expired
// upload, and the label goes with the sheet, so the model no longer sees
// that video either), and its note too (noteCounts). A mixed album keeps
// every video item in the list, each with its picture (blind r3 #1, Task
// 6's decision 1);
// linkVideoToMessage refuses a link by this same rule, so a writer that
// breaks the contract fails at the link, rather than losing the video to
// the sweep. So an album row trimmed of the item, once a delete of its
// video failed (scoped F2, blind #1), no longer stands for it, the
// captioned item too, which the trim keeps as the row's own message while
// it drops its caption and its photo (cutRow; blind r2 #1). A video with no
// item (0), or a row that names no message, tells nothing, and stands.
// rowLeavesItem is its SQL, for the sweep and the link. A media note counts
// on a row by this same rule (noteCounts, J1 for notes), without those two
// cases: a note names an item, and a row that names no message stands for
// none.
func standsForItem(row Message, item int) bool {
	switch {
	case item == 0:
		return true
	case len(row.TelegramMessageIDs) > 0:
		return slices.Contains(row.TelegramMessageIDs, item)
	}
	return row.TelegramMessageID == 0 || row.TelegramMessageID == item
}

// holdsVideos reports whether b may hold videos the store keeps a file or a
// directory of (E4): its directory in the store is there (an Lstat, which
// follows no link at its place), as a database reset or restore leaves it
// with no record, or it has a video record, a tombstone among them, whose
// directory's removal may have failed. A failed read counts as holding some.
// It reads one row at most.
func (b *Bot) holdsVideos() bool {
	if _, err := os.Lstat(filepath.Join(b.videoRootDir(), strconv.FormatUint(uint64(b.botID), 10))); err == nil {
		return true
	}
	var found []Video
	if err := b.db.Unscoped().Where("bot_id = ?", b.botID).Limit(1).Find(&found).Error; err != nil {
		ErrorLogger.Printf("[%s] reading whether the bot holds videos: %v", b.config.ID, err)
		return true
	}
	return len(found) > 0
}

// videoHolders is what the steward reads once a run (readVideoHolders) to
// tell which bots it does not run may hold videos, where each stand-in
// once read its own (holdsVideos: an Lstat and a query each; HC2-46): the
// bot IDs the videos table names (botIDsIn: tombstones, and records whose
// file is gone, among them) and the names in the store's root
// (videoStoreNames), each with why it could not be read.
type videoHolders struct {
	root      string          // the store's directory (videoRootDir), as holdsVideos looks in it
	recorded  []uint          // the bot IDs the videos table names
	byRecord  map[uint]bool   // recorded, as a set
	recordErr error           // why the table could not be read
	names     map[string]bool // the names in the store's root; none for a store with no root
	listErr   error           // why the store could not be listed
}

// readVideoHolders reads the steward's videoHolders: one read of the bot
// IDs the videos table names, and one listing of the store's root.
func (b *Bot) readVideoHolders() *videoHolders {
	h := &videoHolders{root: b.videoRootDir()}
	h.recorded, h.recordErr = b.botIDsIn("videos")
	h.byRecord = make(map[uint]bool, len(h.recorded))
	for _, id := range h.recorded {
		h.byRecord[id] = true
	}
	h.names, h.listErr = b.videoStoreNames()
	return h
}

// holds is what holdsVideos would say of a stand-in for bot id, from the
// run's reads: its directory in the store is there, by an os.Lstat that
// follows no link at its place, as holdsVideos's, made as the stand-in is
// made and only where the listing names it or could not be made (the
// listing alone does not count: what it named may have gone since, as
// holdsVideos, looking then, would see); or the table names it, or could
// not be read (a failed read counts as holding some). The table is as the
// run read it: a record another process stores since counts from the next
// run.
func (h *videoHolders) holds(id uint) bool {
	if name := strconv.FormatUint(uint64(id), 10); h.listErr != nil || h.names[name] {
		if _, err := os.Lstat(filepath.Join(h.root, name)); err == nil {
			return true
		}
	}
	return h.recordErr != nil || h.byRecord[id]
}

// mayHoldVideos reports whether b may hold videos: video is on, or it
// kept some from when it was (videosKept). Only then do the paths that
// delete rows look for their videos (dropVideosOf, dropVideosOfItems): a
// bot that never watched a video makes the statements it made before.
func (b *Bot) mayHoldVideos() bool {
	return b.videoOn() || b.videosKept.Load()
}

// sweepVideos is one run of the video sweep (A4), each step on its own so
// one that panics skips none of the others: the videos past their expiry
// (sweepExpiredVideos), then, as a backstop for any delete that missed one,
// those whose row is deleted for good (sweepGoneVideos), those never linked
// to a row (sweepUnlinkedVideos), and the directories of the bot's beneath
// the store's root that no live video holds (sweepVideoDirs); and the stale
// directories of its install's video jobs (sweepStaleVideoJobs, E2).
func (b *Bot) sweepVideos() {
	b.maintenanceStep("expired videos", func() {
		if _, err := b.sweepExpiredVideos(); err != nil {
			ErrorLogger.Printf("[%s] video sweep: expired videos: %v", b.config.ID, err)
		}
	})
	b.maintenanceStep("videos of deleted rows", b.sweepGoneVideos)
	b.maintenanceStep("unlinked videos", b.sweepUnlinkedVideos)
	b.maintenanceStep("video directories", b.sweepVideoDirs)
	b.maintenanceStep("video tombstones", b.sweepVideoTombstones)
	b.maintenanceStep("stale video jobs", b.sweepStaleVideoJobs)
}

// videoTombstoneChunk is how many tombstones a chunk of the tombstones'
// sweep reads and deletes (sweepVideoTombstones); a variable so a test can
// shrink it.
var videoTombstoneChunk = deletionChunk

// sweepVideoTombstones deletes for good the tombstones of b's
// conversations that have no message row left in any state (a row a
// /clear soft-deleted, or one kept for its uploads, counts) and no video
// record but tombstones (E3, ruling R2): with no row left, nothing can
// name an old ref of theirs, so Ruling 11 still holds where it matters,
// and a conversation that starts again starts at v1. It walks b's
// tombstones by rowid (scoped r2 m-3), videoTombstoneChunk at a time,
// each read taking those after the last one it read off
// idx_videos_bot_message (a tombstone links to no row: message_id 0), so
// no read scans or sorts the bot's other videos; videoSweepChunks chunks
// a pass at most, the next pass going on after them
// (videoTombstoneAfter), and once the walk passes b's last tombstone the
// next pass starts again from its first. Each chunk's delete reads by
// index too, the conversation's videos by idx_video_ref, its rows by
// idx_messages_reload, under videoRefMu, so no save in such a
// conversation reads its highest ref between the check and the delete,
// and no hold covers more than a chunk. A read or a delete that fails
// leaves the walk where it was, for the next pass.
func (b *Bot) sweepVideoTombstones() {
	after := uint(b.videoTombstoneAfter.Load())
	removed := int64(0)
	for range videoSweepChunks {
		var ids []uint
		if err := b.db.Unscoped().Model(&Video{}).Where("bot_id = ? AND message_id = 0 AND deleted_at IS NOT NULL AND id > ?", b.botID, after).
			Order("id").Limit(videoTombstoneChunk).Pluck("id", &ids).Error; err != nil {
			ErrorLogger.Printf("[%s] video sweep: reading the video tombstones: %v", b.config.ID, err)
			break
		}
		if len(ids) > 0 {
			n, err := b.deleteVideoTombstonesLocked(ids)
			if err != nil {
				ErrorLogger.Printf("[%s] video sweep: deleting the tombstones of conversations with no row left: %v", b.config.ID, err)
				break
			}
			removed += n
		}
		if len(ids) < videoTombstoneChunk {
			after = 0 // past the last: the next pass starts again from the first
			break
		}
		after = ids[len(ids)-1]
	}
	b.videoTombstoneAfter.Store(uint64(after))
	if removed > 0 {
		InfoLogger.Printf("[%s] video sweep: %d video tombstone(s) of conversations with no row left deleted", b.config.ID, removed)
	}
}

// deleteVideoTombstonesLocked is sweepVideoTombstones' delete of those of
// the tombstones ids whose conversation has no row and no live video, under
// videoRefMu, which it takes. It returns how many it deleted.
func (b *Bot) deleteVideoTombstonesLocked(ids []uint) (int64, error) {
	b.videoRefMu.Lock()
	defer b.videoRefMu.Unlock()
	result := b.db.Exec(`DELETE FROM videos WHERE id IN ? AND bot_id = ? AND deleted_at IS NOT NULL
		AND NOT EXISTS (SELECT 1 FROM videos AS live WHERE live.bot_id = videos.bot_id
			AND live.business_connection_id = videos.business_connection_id AND live.chat_id = videos.chat_id
			AND live.thread_id = videos.thread_id AND live.deleted_at IS NULL)
		AND NOT EXISTS (SELECT 1 FROM messages WHERE messages.bot_id = videos.bot_id
			AND messages.business_connection_id = videos.business_connection_id AND messages.chat_id = videos.chat_id
			AND messages.thread_id = videos.thread_id)`, ids, b.botID)
	return result.RowsAffected, result.Error
}

// sweepExpiredVideos deletes the files of b's videos past their expiry,
// deletionChunk at a time, videoSweepChunks chunks at most, and returns how
// many: each record loses its path first, so no lookup reads it from then
// on (errVideoExpired), then its directory goes. The record stays, linked to
// its row, holding its ref. Expiry goes by the earlier of the bot's clock and
// Telegram's, and waits for Telegram's (G1).
//
// Its read has no index on the expiry (none has julianday(expires_at) in
// its key): with 100,000 records, all the bot's, SQLite 3.54.1 plans it as
// a search of idx_videos_deleted_at with no statistics, and a scan of the
// table after ANALYZE (which nothing here runs), either way reading the
// records in id order until it has deletionChunk expired. Measured so at
// 9c807ec (HC2-41): 1.6-2.7 ms when the oldest 500 have expired, 12-25 ms
// when the newest have, 10-44 ms when none has (it reads to the end; 34-44
// ms on a WAL file); a whole run of 500, their paths cleared too, 26-77 ms.
// It runs hourly, and the read holds no lock. julianday stays: it compares
// the instants, whatever zone each was written in, where the text would
// not; an index on (bot_id, julianday(expires_at)) is left for a store far
// larger than 100,000 videos.
func (b *Bot) sweepExpiredVideos() (int, error) {
	now, known := b.earlierNow()
	if !known {
		return 0, nil
	}
	swept := 0
	for range videoSweepChunks {
		var expired []Video
		if err := b.db.Where("bot_id = ? AND path != '' AND julianday(expires_at) <= julianday(?)", b.botID, wallUTC(now)).
			Order("id").Limit(deletionChunk).Find(&expired).Error; err != nil {
			return swept, fmt.Errorf("reading the expired videos: %w", err)
		}
		if len(expired) == 0 {
			break
		}
		ids := make([]uint, 0, len(expired))
		for _, v := range expired {
			ids = append(ids, v.ID)
		}
		if err := b.db.Model(&Video{}).Where("id IN ?", ids).UpdateColumn("path", "").Error; err != nil {
			return swept, fmt.Errorf("expiring %d video(s): %w", len(ids), err)
		}
		if err := b.removeVideoDirs(expired); err != nil {
			ErrorLogger.Printf("[%s] video sweep: removing %d expired video(s), left to the next: %v", b.config.ID, len(expired), err)
		}
		swept += len(expired)
		if len(expired) < deletionChunk {
			break
		}
	}
	if swept > 0 {
		InfoLogger.Printf("[%s] video sweep: %d expired video(s) deleted", b.config.ID, swept)
	}
	return swept, nil
}

// goneVideoRow is a video whose row is deleted for good: gone from the
// database, or kept, deleted, only for its uploads (a kept_row cleanup
// names it, keepForFileCleanup); or whose item is (itemGoneVideo). A row a
// /clear soft-deleted is neither: its videos stay to expire.
const goneVideoRow = `message_id != 0 AND (NOT EXISTS (SELECT 1 FROM messages WHERE messages.id = videos.message_id)
	OR EXISTS (SELECT 1 FROM messages CROSS JOIN file_cleanups ON file_cleanups.message_id = messages.id AND file_cleanups.kept_row
		WHERE messages.id = videos.message_id AND messages.deleted_at IS NOT NULL)
	OR ` + itemGoneVideo + `)`

// itemGoneVideo is a video whose row no longer stands for its item
// (standsForItem): it has an item, and its row leaves it (rowLeavesItem).
const itemGoneVideo = `(videos.telegram_message_id != 0 AND EXISTS (SELECT 1 FROM messages WHERE messages.id = videos.message_id
		AND ` + rowLeavesItem + `))`

// rowLeavesItem is standsForItem's negation in SQL, for a video with an
// item (videos.telegram_message_id, not 0) and a row (messages): the row
// names items (telegram_message_ids), none of them the item, or names none
// and has a message of its own (telegram_message_id, NULL on old rows)
// that is not the item. The sweep (itemGoneVideo) and the link
// (linkVideoToMessage) go by it.
const rowLeavesItem = `CASE WHEN EXISTS (SELECT 1 FROM json_each(` + rowItemsJSON + `))
			THEN NOT EXISTS (SELECT 1 FROM json_each(` + rowItemsJSON + `) WHERE json_each.value = videos.telegram_message_id)
			ELSE COALESCE(messages.telegram_message_id, 0) NOT IN (0, videos.telegram_message_id) END`

// rowListsItem is the J1 guard of an edit's write (editRow, editHeldRow),
// rowLeavesItem's twin for a message row (messages) whose own message is
// the edited one, Telegram message ?, its one argument: standsForItem in
// SQL, the row listing no items, or listing that one.
const rowListsItem = `(NOT EXISTS (SELECT 1 FROM json_each(` + rowItemsJSON + `))
			OR EXISTS (SELECT 1 FROM json_each(` + rowItemsJSON + `) WHERE json_each.value = ?))`

// rowItemsJSON is a message row's telegram_message_ids as a JSON array: an
// empty one for NULL, JSON null (a nil list), the empty text (not JSON, on
// which json_each and json_insert fail) or anything but an array, of which
// json_each would make rows of its own (the value, or an object's members).
// json_valid with one argument takes RFC 8259 text alone, so a list SQLite's
// JSON functions read as an array, stored as JSONB, as JSON5, or with a raw
// control character in a string, which no writer here makes, counts as none
// too: a read that takes it apart finds none of its items, and
// recordAlbumItem's append keeps none of them, so they are lost. Every read
// that takes the list apart, and the write that appends to it
// (recordAlbumItem), goes through it or its twin (rowUploadsJSON; HC2-31's
// ruling 2). It is no lenient serializer: a value gorm's json serializer
// cannot parse still fails the read of its row, as it always has (the empty
// text it reads as none); no writer here makes one (ruling 3).
const rowItemsJSON = `CASE WHEN json_valid(messages.telegram_message_ids) AND json_type(messages.telegram_message_ids) = 'array'
		THEN messages.telegram_message_ids ELSE '[]' END`

// rowUploadsJSON is rowItemsJSON for a message row's image_file_ids.
const rowUploadsJSON = `CASE WHEN json_valid(messages.image_file_ids) AND json_type(messages.image_file_ids) = 'array'
		THEN messages.image_file_ids ELSE '[]' END`

// sweepGoneVideos deletes for good b's videos whose row is deleted for good
// (goneVideoRow): the backstop of every path that deletes a row for good
// (A3, A4), whose own delete of them failed or missed them.
func (b *Bot) sweepGoneVideos() {
	b.sweepVideosWhere("of deleted rows", goneVideoRow)
}

// sweepUnlinkedVideos deletes for good b's videos linked to no row
// videoUnlinkedAge after their save, by the earlier of the bot's clock and
// Telegram's, once Telegram's is known (G1): a prepare that failed, or a
// crash, before the link.
func (b *Bot) sweepUnlinkedVideos() {
	now, known := b.earlierNow()
	if !known {
		return
	}
	b.sweepVideosWhere("never linked", "message_id = 0 AND julianday(created_at) < julianday(?)", wallUTC(now.Add(-videoUnlinkedAge)))
}

// sweepVideosWhere deletes for good b's videos matching query,
// deletionChunk at a time, videoSweepChunks chunks at most, logged as what.
func (b *Bot) sweepVideosWhere(what, query string, args ...any) {
	swept := 0
	for range videoSweepChunks {
		var videos []Video
		if err := b.db.Where("bot_id = ?", b.botID).Where(query, args...).Order("id").Limit(deletionChunk).Find(&videos).Error; err != nil {
			ErrorLogger.Printf("[%s] video sweep: reading the videos %s: %v", b.config.ID, what, err)
			return
		}
		if len(videos) == 0 {
			break
		}
		if err := b.deleteVideos(videos); err != nil {
			ErrorLogger.Printf("[%s] video sweep: deleting %d video(s) %s, left to the next: %v", b.config.ID, len(videos), what, err)
			return // a record that stays would be read again at once
		}
		swept += len(videos)
		if len(videos) < deletionChunk {
			break
		}
	}
	if swept > 0 {
		InfoLogger.Printf("[%s] video sweep: %d video(s) %s deleted", b.config.ID, swept, what)
	}
}

// sweepVideoDirs removes what lies beneath the bot's directory of the
// store's root that no live video of b's holds: a video's directory left
// by a crash between its file and its record, or by a delete, an expiry or
// an eviction whose removal failed; and anything there the store did not
// make, a link going as a link (removeVideoEntry), never followed (A2).
// Each conversation's directory left empty goes too. The directories are
// listed before the live videos are read; then each conversation with
// something to remove is dealt with under videoRefMu, its own hold, which
// looks again at what it removes (sweepConvDir, E5).
func (b *Bot) sweepVideoDirs() {
	root := b.openSweptVideoStore()
	if root == nil {
		return
	}
	defer func() { _ = root.Close() }()
	botDir, err := videoDirs(root, []string{strconv.FormatUint(uint64(b.botID), 10)}, false)
	if errors.Is(err, fs.ErrNotExist) {
		return
	}
	if err != nil {
		ErrorLogger.Printf("[%s] video sweep: the bot's video directory: %v", b.config.ID, err)
		return
	}
	defer func() { _ = botDir.Close() }()
	listed, err := listVideoDirs(botDir)
	if err != nil {
		ErrorLogger.Printf("[%s] video sweep: listing the bot's video directories: %v", b.config.ID, err)
		return
	}
	kept := keptVideoDirs{dirs: make(map[string]map[string]bool)}
	if err := b.readKeptVideoDirs(&kept, false); err != nil {
		ErrorLogger.Printf("[%s] video sweep: reading the live videos: %v", b.config.ID, err)
		return
	}
	removed := 0
	for conv, refs := range listed {
		removed += b.sweepConvDir(botDir, conv, refs, &kept)
	}
	if removed > 0 {
		InfoLogger.Printf("[%s] video sweep: %d video director(ies) no live video holds removed", b.config.ID, removed)
	}
}

// openSweptVideoStore is the store's root, opened for a step of the video
// sweep (openVideoStore), or nil: a store with no root has nothing to
// sweep, and one that will not open is logged, for the next sweep. Each
// step that opens the store logs its own failure, so a store that will not
// open can be logged several times a sweep: here, for sweepVideoDirs and
// removeUnownedVideoDir; by the steps that remove videos' directories
// (removeVideoDirs: the expired videos', those of deleted rows, the
// unlinked), each time one has videos to remove; and again for each
// stand-in bot the sweep of orphans runs those steps for
// (sweepOrphanVideos).
func (b *Bot) openSweptVideoStore() *os.Root {
	root, _, err := b.openVideoStore(false)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			ErrorLogger.Printf("[%s] video sweep: opening the video store: %v", b.config.ID, err)
		}
		return nil
	}
	return root
}

// keptVideoDirs is what the live videos of a bot's hold, the ref
// directories by conversation directory (videoRelDir), as read
// (readKeptVideoDirs), and the newest of those records' id: a record
// stored since has a higher one.
type keptVideoDirs struct {
	dirs   map[string]map[string]bool
	newest uint
}

// readKeptVideoDirs adds to kept the live videos of b's (a record with a
// path) stored after kept.newest. since reads them by the table's rowid
// (NOT INDEXED, which leaves the rowid's own lookup), the few stored since
// the last read, under videoRefMu; otherwise by the bot's index, all of
// them.
func (b *Bot) readKeptVideoDirs(kept *keptVideoDirs, since bool) error {
	var live []Video
	var err error
	if since {
		err = b.db.Raw("SELECT id, business_connection_id, chat_id, thread_id, ref FROM videos NOT INDEXED WHERE id > ? AND bot_id = ? AND path != ''",
			kept.newest, b.botID).Scan(&live).Error
	} else {
		err = b.db.Select("id", "business_connection_id", "chat_id", "thread_id", "ref").
			Where("bot_id = ? AND path != ''", b.botID).Find(&live).Error
	}
	if err != nil {
		return err
	}
	for _, v := range live {
		conv := videoConvDir(v.conv())
		if kept.dirs[conv] == nil {
			kept.dirs[conv] = make(map[string]bool)
		}
		kept.dirs[conv][v.Ref] = true
		kept.newest = max(kept.newest, v.ID)
	}
	return nil
}

// sweepConvDir removes what conversation directory conv of botDir holds
// that no live video holds (kept), refs as listed, or conv itself where
// it was listed as no directory (refs nil), and conv once it holds nothing;
// it returns how many entries it removed (sweepVideoDirs). A conversation
// whose every entry a live video holds is left without a lock. Otherwise
// it takes videoRefMu for this conversation alone (E5): it reads the
// records stored since kept was, then looks at each entry again (Lstat)
// and removes it only while it is what it was listed as and no live record
// holds it, skipping it on any doubt; so it never removes a directory a
// save made meanwhile, nor one a live record holds (no RemoveAll of
// one).
func (b *Bot) sweepConvDir(botDir *os.Root, conv string, refs []string, kept *keptVideoDirs) int {
	stale := staleVideoRefs(botDir, conv, refs, kept.dirs[conv])
	if len(refs) > 0 && len(stale) == 0 {
		return 0
	}
	b.videoRefMu.Lock()
	defer b.videoRefMu.Unlock()
	if err := b.readKeptVideoDirs(kept, true); err != nil {
		ErrorLogger.Printf("[%s] video sweep: reading the videos stored since, left to the next: %v", b.config.ID, err)
		return 0
	}
	if refs == nil {
		return b.removeStrayVideoEntry(botDir, conv, kept)
	}
	return b.removeStaleVideoRefs(botDir, conv, stale, kept)
}

// staleVideoRefs is those of the entries refs of conversation directory
// conv of botDir that held, the refs the conversation's live videos hold,
// does not hold, or that are no directory: a link, or a file, at a live
// video's place goes. It looks without videoRefMu; sweepConvDir looks
// again under it.
func staleVideoRefs(botDir *os.Root, conv string, refs []string, held map[string]bool) []string {
	var stale, live []string
	for _, ref := range refs {
		if held[ref] {
			live = append(live, ref)
		} else {
			stale = append(stale, ref)
		}
	}
	if len(live) == 0 {
		return stale
	}
	dir, err := videoDirs(botDir, []string{conv}, false)
	if err != nil {
		return stale // no longer a directory, or gone: the next sweep finds out
	}
	defer func() { _ = dir.Close() }()
	for _, ref := range live {
		if info, err := dir.Lstat(ref); err == nil && info.Mode().Type() != fs.ModeDir {
			stale = append(stale, ref)
		}
	}
	return stale
}

// removeStrayVideoEntry removes entry conv of botDir, listed as no
// directory, as itself, while it still is none and no live video of b's
// (kept) is of that conversation; and reports 1 if it did. The caller holds
// videoRefMu.
func (b *Bot) removeStrayVideoEntry(botDir *os.Root, conv string, kept *keptVideoDirs) int {
	info, err := botDir.Lstat(conv)
	if err != nil || info.Mode().Type() == fs.ModeDir || kept.dirs[conv] != nil {
		return 0 // gone, a directory now (a save made it), or a live video's conversation: left
	}
	if err := botDir.Remove(conv); err != nil {
		ErrorLogger.Printf("[%s] video sweep: removing an entry the store did not make, left to the next: %v", b.config.ID, err)
		return 0
	}
	return 1
}

// removeStaleVideoRefs removes the entries stale of conversation directory
// conv of botDir that are still there and that no live video of b's holds
// as its directory (kept), never following a link (removeVideoEntry), then
// conv if it holds nothing; it returns how many entries it removed. The
// caller holds videoRefMu. So its RemoveAll of a stale directory holds that
// lock while it runs (as makeVideoDir's of one a database reset left does),
// unlike a deletion's, which runs outside it (removeVideoDirs); stale
// directories are rare, and the sweep takes them one conversation at a
// time, so that hold is left as it is (HC2-44's tail, closed as moot).
func (b *Bot) removeStaleVideoRefs(botDir *os.Root, conv string, stale []string, kept *keptVideoDirs) int {
	dir, err := videoDirs(botDir, []string{conv}, false)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			ErrorLogger.Printf("[%s] video sweep: a conversation's video directory, left to the next: %v", b.config.ID, err)
		}
		return 0
	}
	removed := 0
	for _, ref := range stale {
		info, err := dir.Lstat(ref)
		if err != nil || (kept.dirs[conv][ref] && info.Mode().Type() == fs.ModeDir) {
			continue // gone, or a live video's own directory (one stored since among them)
		}
		if err := removeVideoEntry(dir, ref); err != nil {
			ErrorLogger.Printf("[%s] video sweep: removing a video directory no live video holds, left to the next: %v", b.config.ID, err)
			continue
		}
		removed++
	}
	_ = dir.Close()
	if info, err := botDir.Lstat(conv); err == nil && info.Mode().Type() == fs.ModeDir {
		_ = botDir.Remove(conv) // fails, harmlessly, while it holds anything
	}
	return removed
}

// listVideoDirs is what lies in botDir: each conversation directory's
// entries by its name, nil for an entry its Lstat shows is no directory (a
// link, a file), which no conversation of the store's is. An entry that
// cannot be looked at or read (gone meanwhile, as a delete removes a
// conversation's empty directory; too many files open) is not listed: the
// next sweep finds it.
func listVideoDirs(botDir *os.Root) (map[string][]string, error) {
	convs, err := readVideoDir(botDir, ".")
	if err != nil {
		return nil, err
	}
	listed := make(map[string][]string, len(convs))
	for _, e := range convs {
		info, err := botDir.Lstat(e.Name())
		if err != nil {
			continue
		}
		if info.Mode().Type() != fs.ModeDir {
			listed[e.Name()] = nil
			continue
		}
		dir, err := videoDirs(botDir, []string{e.Name()}, false)
		if err != nil {
			continue
		}
		refs, err := readVideoDir(dir, ".")
		_ = dir.Close()
		if err != nil {
			continue
		}
		names := make([]string, 0, len(refs))
		for _, r := range refs {
			names = append(names, r.Name())
		}
		listed[e.Name()] = names
	}
	return listed, nil
}

// videoStoreNames is the names in the video store's root, its every
// entry's, as one listing reads them (the steward's, once a run:
// readVideoHolders). A store with no root has none.
func (b *Bot) videoStoreNames() (map[string]bool, error) {
	root, _, err := b.openVideoStore(false)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	entries, err := readVideoDir(root, ".")
	if err != nil {
		return nil, err
	}
	names := make(map[string]bool, len(entries))
	for _, e := range entries {
		names[e.Name()] = true
	}
	return names, nil
}

// storeBotIDs is the bot IDs among names, the store root's
// (videoStoreNames): the names that are bot IDs as videoRelDir writes them
// (integers above 0, with no sign and no leading zero); anything else
// there is not the store's to judge.
func storeBotIDs(names map[string]bool) []uint {
	var ids []uint
	for name := range names {
		if id, err := strconv.ParseUint(name, 10, strconv.IntSize); err == nil && id > 0 && strconv.FormatUint(id, 10) == name {
			ids = append(ids, uint(id))
		}
	}
	return ids
}

// removeUnownedVideoDir removes b's directory in the store, with all it
// holds, b standing in for a bot no bot record names, whose directory a
// database reset left (E1): once no live video of b's holds it (its sweep
// has run: sweepOrphanVideos), and while still no record names b. It never
// follows a link at the directory's place: a link goes as itself
// (removeVideoEntry).
func (b *Bot) removeUnownedVideoDir() {
	var live, owners int64
	if err := b.db.Model(&Video{}).Where("bot_id = ? AND path != ''", b.botID).Count(&live).Error; err != nil {
		ErrorLogger.Printf("[%s] video sweep: reading whether a live video holds the bot's directory: %v", b.config.ID, err)
		return
	}
	if err := b.db.Unscoped().Model(&BotModel{}).Where("id = ?", b.botID).Count(&owners).Error; err != nil {
		ErrorLogger.Printf("[%s] video sweep: reading whether a bot record names the bot: %v", b.config.ID, err)
		return
	}
	if live > 0 || owners > 0 {
		return
	}
	root := b.openSweptVideoStore()
	if root == nil {
		return
	}
	defer func() { _ = root.Close() }()
	if err := removeVideoEntry(root, strconv.FormatUint(uint64(b.botID), 10)); err != nil {
		ErrorLogger.Printf("[%s] video sweep: removing the directory of a bot no record names, left to the next: %v", b.config.ID, err)
		return
	}
	InfoLogger.Printf("[%s] video sweep: the directory of a bot no record names removed", b.config.ID)
}

// readVideoDir is the entries of directory name of dir.
func readVideoDir(dir *os.Root, name string) ([]fs.DirEntry, error) {
	f, err := dir.Open(name)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	return f.ReadDir(-1)
}

// deleteVideosForMessage deletes for good the videos of message row
// messageID (deleteVideos).
func (b *Bot) deleteVideosForMessage(messageID uint) error {
	return b.deleteVideosForMessages([]uint{messageID})
}

// deleteVideosForMessages deletes for good the videos of b's linked to the
// message rows ids, deletionChunk rows a statement (deleteVideos).
func (b *Bot) deleteVideosForMessages(ids []uint) error {
	var errs []error
	for chunk := range slices.Chunk(ids, deletionChunk) {
		var videos []Video
		if err := b.videosOfRows(chunk).Find(&videos).Error; err != nil {
			errs = append(errs, fmt.Errorf("reading the videos of %d message row(s): %w", len(chunk), err))
			continue
		}
		errs = append(errs, b.deleteVideos(videos))
	}
	return errors.Join(errs...)
}

// videosOfRows is the query of b's videos linked to the message rows ids,
// which idx_videos_bot_message serves (E10).
func (b *Bot) videosOfRows(ids []uint) *gorm.DB {
	return b.db.Where("bot_id = ? AND message_id IN ?", b.botID, ids)
}

// deleteVideos deletes videos for good: their records first, each made a
// tombstone of its ref (tombstoneVideos), so no lookup finds them from then
// on, then their directories (removeVideoDirs), each step whatever became
// of the other. Its error joins both steps': a record left is deleted by
// the sweep once its row is gone, a directory left once it has no live
// record (A4). It logs how many records it made tombstones, and no line
// for none: a video an earlier drop deleted already, as the N-b path's
// second drop finds it (recordWatched), is not counted again (HC2-29).
func (b *Bot) deleteVideos(videos []Video) error {
	if len(videos) == 0 {
		return nil
	}
	deleted, err := b.tombstoneVideos(videos)
	err = errors.Join(err, b.removeVideoDirs(videos))
	if deleted > 0 {
		InfoLogger.Printf("[%s] %d video(s) deleted for good", b.config.ID, deleted)
	}
	return err
}

// dropVideosOf deletes for good the videos of the message rows ids, as a
// path that deletes those rows for good does (A3): best effort, its failure
// logged (why: what deleted them) and left to the sweep (A4), never failing
// what deleted them. A bot that may hold no video (mayHoldVideos) has none
// to look for.
func (b *Bot) dropVideosOf(ids []uint, why string) {
	if len(ids) == 0 || !b.mayHoldVideos() {
		return
	}
	if err := b.deleteVideosForMessages(ids); err != nil {
		ErrorLogger.Printf("[%s] deleting the videos of %d message row(s) (%s), left to the sweep: %v", b.config.ID, len(ids), why, err)
	}
}

// dropVideosOfItems deletes for good conversation k's videos that came in
// the Telegram messages gone, linked to a row or not (A3): best effort, as
// dropVideosOf. A Telegram message ID names one message of a chat, so these
// are those messages' videos and no others.
func (b *Bot) dropVideosOfItems(k convKey, gone map[int]bool, why string) {
	if !b.mayHoldVideos() {
		return
	}
	ids := make([]int, 0, len(gone))
	for id, ok := range gone {
		if ok && id > 0 {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return
	}
	slices.Sort(ids)
	scope, args := b.videoScope(k)
	var errs []error
	for chunk := range slices.Chunk(ids, deletionChunk) {
		var videos []Video
		if err := b.db.Where(scope, args...).Where("telegram_message_id IN ?", chunk).Find(&videos).Error; err != nil {
			errs = append(errs, fmt.Errorf("reading the videos of %d deleted message(s): %w", len(chunk), err))
			continue
		}
		errs = append(errs, b.deleteVideos(videos))
	}
	if err := errors.Join(errs...); err != nil {
		ErrorLogger.Printf("[%s] deleting the videos of %d message(s) in chat %v (%s), left to the sweep: %v", b.config.ID, len(ids), k, why, err)
	}
}

// idsOfRows is the IDs of rows.
func idsOfRows(rows []Message) []uint {
	ids := make([]uint, 0, len(rows))
	for _, row := range rows {
		ids = append(ids, row.ID)
	}
	return ids
}

// dropVideos is deleteVideos, its failure logged (why: what deleted them)
// and left to the sweep (A4): it never fails what deleted them.
func (b *Bot) dropVideos(videos []Video, why string) {
	if err := b.deleteVideos(videos); err != nil {
		ErrorLogger.Printf("[%s] deleting %d video(s) (%s), left to the sweep: %v", b.config.ID, len(videos), why, err)
	}
}

// videoTombstone is what a deleted video's record becomes: soft-deleted,
// keeping its bot, conversation and ref alone, which no ref of the
// conversation's is given again past; every time it held is
// videoTombstoneTime.
func videoTombstone() map[string]any {
	return map[string]any{
		"deleted_at": videoTombstoneTime, "created_at": videoTombstoneTime, "updated_at": videoTombstoneTime, "expires_at": videoTombstoneTime,
		"message_id": 0, "telegram_message_id": 0, "kind": "", "path": "", "duration": 0, "width": 0, "height": 0, "size_bytes": 0,
		"keyframe_gap": nil,
	}
}

// tombstoneVideos makes the records of videos tombstones, deletionChunk a
// statement, then deletes for good the tombstones of their conversations
// below the highest ref each was given: at most one stays a conversation,
// and only while no newer record holds its highest ref. It returns how
// many records it made tombstones: a record that is one already is not
// changed (the soft-delete scope), nor counted.
func (b *Bot) tombstoneVideos(videos []Video) (int64, error) {
	ids := make([]uint, 0, len(videos))
	convs := make(map[convKey]bool)
	for _, v := range videos {
		ids = append(ids, v.ID)
		convs[v.conv()] = true
	}
	var errs []error
	var deleted int64
	for chunk := range slices.Chunk(ids, deletionChunk) {
		made := b.db.Model(&Video{}).Where("id IN ?", chunk).UpdateColumns(videoTombstone())
		deleted += made.RowsAffected
		if made.Error != nil {
			errs = append(errs, fmt.Errorf("deleting %d video record(s): %w", len(chunk), made.Error))
		}
	}
	for k := range convs {
		scope, args := b.videoScope(k)
		if err := b.db.Exec(`DELETE FROM videos WHERE `+scope+` AND deleted_at IS NOT NULL AND CAST(SUBSTR(ref, 2) AS INTEGER) <
			(SELECT MAX(CAST(SUBSTR(ref, 2) AS INTEGER)) FROM videos WHERE `+scope+`)`, append(args, args...)...).Error; err != nil {
			errs = append(errs, fmt.Errorf("deleting the older video tombstones of chat %v: %w", k, err))
		}
	}
	b.markErased()
	return deleted, errors.Join(errs...)
}

// removeVideoDirs removes the directories of videos beneath the store's
// root, never following a link (removeVideoEntry beneath videoDirs), then
// each conversation's directory they leave empty, under videoRefMu so no
// save is making a video's directory in it meanwhile. A store with no root
// has nothing to remove.
func (b *Bot) removeVideoDirs(videos []Video) error {
	if len(videos) == 0 {
		return nil
	}
	root, _, err := b.openVideoStore(false)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("opening the video store: %w", err)
	}
	defer func() { _ = root.Close() }()
	var errs []error
	convs := make(map[[2]string]bool)
	for _, v := range videos {
		rel := videoRelDir(v)
		convs[[2]string{rel[0], rel[1]}] = true
		conv, err := videoDirs(root, rel[:2], false)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err == nil {
			err = removeVideoEntry(conv, rel[2])
			_ = conv.Close()
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("removing video %d (%s): %w", v.ID, v.Ref, err))
		}
	}
	b.videoRefMu.Lock()
	defer b.videoRefMu.Unlock()
	for c := range convs {
		removeEmptyVideoDir(root, c[0], c[1])
	}
	return errors.Join(errs...)
}

// removeEmptyVideoDir removes conversation directory conv of bot directory
// bot beneath the store's root if it holds nothing, so no directory names a
// conversation that has no video left; one that holds anything stays. The
// caller holds videoRefMu.
func removeEmptyVideoDir(root *os.Root, bot, conv string) {
	dir, err := videoDirs(root, []string{bot}, false)
	if err != nil {
		return
	}
	defer func() { _ = dir.Close() }()
	if info, err := dir.Lstat(conv); err == nil && info.Mode().Type() == fs.ModeDir {
		_ = dir.Remove(conv) // fails, harmlessly, while it holds anything
	}
}
