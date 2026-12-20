package main

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-telegram/bot/models"
)

// Watching a single video (video Task 5). A user's video, GIF, round video
// or video file, sent on its own (not in an album, and not a sticker), in
// any chat the bot answers, Business chats among them, reaches the model as
// a timestamped sheet of its frames with a label, while the bot's video
// feature is on (videoOn): its row is stored aside at its arrival, as a
// photo's is, and prepareVideo downloads, probes, saves, links, renders and
// uploads it, checking at every step that its message is still wanted
// (mediaItemLive). A video the bot cannot watch gets a factual note on its
// message instead (MediaNote), from which the model answers in its own
// words: the bot itself says nothing new. Either goes onto the arrival row
// in one compare-and-set write (recordMedia), and the message is answered
// as a photo is, in a committed media turn (answerMedia). With video off,
// nothing here runs: a video is stored as it was before, aside, unanswered.
//
// A video in an album (video Task 6) is one of the album's items, buffered
// with its photos (albumVideo), and watched as a single video is, its own
// message the item throughout (prepareAlbumVideo). Every video item gets a
// picture (decision 1): its sheet when it is watched, else its
// not-watched picture (notWatchedPicture), labelled with what would have
// been its note; an album's row carries no notes. The album's job holds
// its conversation's video job until its record write ended, and its video
// items take a slot each, one at a time, in item order.
//
// A video sticker (Task 6) is prepared so too, before its turn
// (handleVideoSticker): its sheet of stickerSheetFrames frames, at most
// stickerSheetEdge px, its alpha kept on Linux (alphaDecoder), recorded
// on its row with its label (stickerLabel), or a note on its message; no
// video of it is kept. Then it is answered as any sticker is
// (runStickerTurn), from its row as stored.

// maxVideoDownloadBytes is the largest video the bot downloads: getFile's
// limit (telegramDownloadLimit). A video Telegram says is larger is never
// asked for (a smaller quality of it within the limit, when Telegram offers
// one, is asked for in its place: smallerQuality), and one whose download
// runs past it is refused.
const maxVideoDownloadBytes = telegramDownloadLimit

// maxVideoJobs is how many video jobs hold a download at once in the
// process, across its bots and chats: from before the download through the
// probe, the save and the render (prepareVideo), not the sheet's upload. A
// video sticker's job takes a slot of its own pool instead (stickerJobSlots).
// Each holds up to a download's bytes and runs ffmpeg (Ruling 12 bounds each
// run and each conversation; this bounds them all). A job waits for a slot
// with its update's context, for videoSlotWait at most, and takes one only
// once its conversation's earlier job ended (takeVideoJob). It is the
// host's count (videoJobsFor), read once as the process starts.
var maxVideoJobs = videoJobsFor(hostCPUs())

// videoJobSlots are the process's video job slots (maxVideoJobs).
var videoJobSlots = make(chan struct{}, maxVideoJobs)

// maxVideoJobsCap is the most video jobs the process runs at once on any
// host (videoJobsFor): toolSlots and the task cap are sized for it
// (jobRunsAtMost, maxToolConcurrency).
const maxVideoJobsCap = 2

// smallHostCPUs is the most CPUs a host has on which one video job runs at
// a time (videoJobsFor).
const smallHostCPUs = 3

// videoJobsFor is how many video jobs run at once on a host of cpus CPUs:
// one on a host of smallHostCPUs or fewer, else maxVideoJobsCap (the
// user's decision of 2026-11-26). A small host's CPUs cannot share
// themselves among more renders: on 2 CPUs, a 10-minute 1080p clip
// rendered in 13 s alone but in 33 s three at once, and the tools' worst
// memory tripled (Task 6 round 3's reviews). So there a second chat's video
// waits its turn, up to videoSlotWait, and is then "busy". A video
// sticker's job keeps its own slot (maxStickerJobs) on every host.
func videoJobsFor(cpus int) int {
	if cpus <= smallHostCPUs {
		return 1
	}
	return maxVideoJobsCap
}

// hostCPUs is how many CPUs the process may use: the fewer of the CPUs it
// may run on (runtime.NumCPU, its affinity mask: taskset, a container's
// --cpuset-cpus) and runtime.GOMAXPROCS. Go's GOMAXPROCS follows a cgroup
// CPU limit too (a container's --cpus, systemd's CPUQuota), which NumCPU
// does not; a GOMAXPROCS set in the environment is taken as it is.
func hostCPUs() int {
	return min(runtime.NumCPU(), runtime.GOMAXPROCS(0))
}

// videoSlotWait is the longest a video job waits for a slot (takeVideoSlot)
// before its video is not watched, as the bot was busy (decision 2 of
// 2026-11-26): a single video gets its note, an album's item its
// not-watched picture, and its turn goes ahead. A sender chat's post's wait
// for the sender chats' shared place in its line comes out of the same
// deadline, before its wait for the slot (takeLineSlot; HC2-14, ruling 1),
// and ends sooner, at once, when a job waits behind it for its
// conversation's video job (videoLine.takeShared; batch C1 round 2, R2-1).
// A variable, so tests can shorten it. The wait for the conversation's own
// earlier job has no such deadline (Ruling 12), but that job's own steps
// are each bounded, this wait among them: a job holds its conversation
// while it waits for a slot, up to this deadline, and no longer while it
// waits for the shared place than no other job of the conversation's waits.
var videoSlotWait = 5 * time.Minute

// errVideoBusy is a video job that got no slot (takeVideoSlot): its wait
// ran out, videoSlotWait after it began, its wait for a slot, and before
// that, for a sender chat's post, its wait for the sender chats' shared
// place in its line (videoLine.take), the two within the one deadline; or,
// a sender chat's post, it gave way at that place to a job that waits behind
// it for its conversation's video job. What takeVideoSlot returns is
// errVideoBusy to errors.Is, in the words of what was waited for
// (videoLine.sharedBusy, videoLine.slotBusy, videoLine.gaveWay).
var errVideoBusy = errors.New("no job slot came free in time")

// videoPlaces is the process's video line: the places of the people who
// have one in it. A person has a place while a video job of theirs waits
// for a video job slot or holds one
// (takeVideoSlot), across every chat and every bot of the process, as the
// slots are the process's. A person is the sender a message's rate limit
// keys on (limitKey.user: senderOf's id), a Telegram ID being the same
// person in every bot. Each holds one place at most (the user's decision of
// 2026-11-26, blind Task 6 r4 #1): the line is first come, first served by
// conversation, so without it one sender with a video in each of a few
// conversations (forum topics, groups, the process's other bots) held as
// many places ahead of everyone else's, and on a small host's one slot made
// the others' videos "busy". A video whose person's place is taken is not
// watched, as the bot was busy, at once (errVideoPlaceTaken).
//
// A sender chat's post (videoPerson.senderChat: an anonymous admin's, whose
// sender chat is the group itself; a channel's, posting as itself in a
// group or a forum topic; a linked channel's automatic forward) takes no
// place of its own: it takes one of the maxSenderChatPlaces places all such
// posts share (videoLine.shared), across every chat and every bot of the
// process (the user's decision of 2026-11-27, blind Task 6 r5 #1). Sender
// chats cost nothing to make, so keyed by their own IDs one human with K of
// them (an anonymous admin of K groups they made, or K channels posting in
// K topics of one forum) held K places, and on a small host's one slot kept
// everyone else's videos busy. When every shared place is taken, a sender
// chat's post waits for one, first come, first served, on its update's
// context and within its job's one deadline (videoSlotWait for the place and
// the slot together, counted from when it began to wait for the place:
// HC2-14, the controller's rulings 1 to 3; blind Task 6 r6 #1). Refused at
// once, as a person's second video is, one group's or channel's post cost
// every other's its video for as long as it was watched, and a few sender
// chats posting in turn kept every one of them busy. A post whose deadline
// runs out, at the place or at the slot, is not watched, as the bot was
// busy (errVideoBusy). Sender chats wait at the place before they enter the
// slot line, so together they still hold one position in it, and a person's
// video waits no longer than before.
//
// A post waits for the place only while no other job waits behind it for
// its conversation's video job, which it holds meanwhile (takeVideoJob; an
// album's item, its album's): once a video, a video sticker or an album
// with a video of that conversation comes to wait behind it, or when one
// waits there already as it finds the place taken, it stops waiting and is
// not watched, as the bot was busy (errVideoBusy, videoLine.gaveWay), as
// every such post was before the wait existed (batch C1 round 2, R2-1;
// blind C1 #1). So a waiting post holds no one of its own chat up. Held
// through the wait, a conversation's job was kept by a few such posts for
// 5 minutes each, one after another, with nothing fetched or rendered, and
// that chat's people's videos and stickers waited behind them. A post that
// holds its place and waits for a slot does not give way: there it holds
// its conversation as any job that waits for a slot does, a person's too.
//
// What the rule costs a real user. A person's two videos in two chats at
// the same moment: the one that reaches the slot line second is busy. A
// video waiting in its conversation's queue holds no place (takeVideoJob
// takes it once the conversation's job is its own): within one conversation
// a person's next video waits for the conversation's job, as ever, and
// their video elsewhere may take the place meanwhile, so the waiting one is
// busy when its turn comes; likewise an album's items take and free theirs
// one at a time, so their video elsewhere that arrives between two items
// makes the album's later ones busy. A real anonymous admin's or channel's
// video waits behind every other group's and channel's post, anywhere in
// the process, that asked for the shared place before it, and is busy when
// that takes longer than its deadline, while K real accounts still hold K
// places. It is busy sooner, with no deadline run out, in a chat where
// another video or video sticker comes while it waits for the place: the
// post gives way to it, as above, so first come, first served holds between
// groups and channels whose own chats are quiet meanwhile. And a group that
// two bots of the process are both in has its one video message watched by
// one bot: a person's is busy at once for the other bot, its sender's place
// taken by that same message (accepted, the user's decision of 2026-11-27
// on scoped Task 6 r5 F-c), and a sender chat's waits for the first bot's
// copy to be watched and is then watched a second time, unless that chat's
// next video or sticker comes meanwhile, to which the waiting copy gives
// way. Video stickers take no place in this line: they stand in one of
// their own, with the same two rules (stickerPlaces).
//
// Nothing in the line is per bot (HC2-25; batch D2's ruling 6, which
// documents it and changes nothing): a person's one place counts across
// the process's bots, and the slots are served first come, first served,
// whichever bot asked (videoJobsFor: 1 on a host of up to 3 CPUs, 2 from
// 4). A job of a video made to decode slowly holds its slot through its
// download (a few seconds as a rule) and about 80 s more (probeTimeout,
// keyframeTimeout and sheetTimeout: 10 s, 10 s and 60 s). By two
// simulations of the line (first come, first served, each waiter busy past
// videoSlotWait, 5 minutes; each account sending its next such video as its
// last one ends or goes busy; a job of its download and 80 s), about 5
// accounts on a 1-slot host, or about 10 on a 2-slot one, keep the line
// about 5 minutes deep, their own videos going busy at times too: nearly
// every other person's video, in every bot of the process, waits most of
// its 5 minutes, and about half of them (about two in five on 2 slots) are
// busy; about 8 accounts make about two in three to three in four busy
// (about 16 on 2 slots, about three in five to two in three), the two
// simulations' range. Each account sends about 11 an hour, within a
// sender's limits, and about 260 a day, its busy ones counted, past the
// template's 200 or so (the README's figures), so round the clock each
// needs two bots' daily budgets, or the 5 two more accounts. The plain case
// needs no one to mean it: a busy public bot makes a quiet bot's videos in
// the same process wait.
//
// A person's place is a try-take and adds no wait. The sender chats' wait
// is on the line's own queue (videoLine.waiting): the line's lock is a
// leaf, held for the places' and the queue's read and write alone, never
// across a wait, so no lock order and no deadlock reasoning changes. What
// tells a waiting post that a job waits behind it is asked of its bot with
// the line's lock not held (Bot.waiterBehind, under videoJobsMu, a leaf
// too): neither lock is taken while the other is held. A
// Telegram ID is never 0 (the handler drops a message with no sender), and
// 0 would be one person as any other ID is.
var videoPlaces = newVideoLine("video")

// videoLine is the places held in one of the process's two lines, the
// videos' (videoPlaces) and the video stickers' (stickerPlaces), with its
// two rules: each person's own place, one at most, a try-take; and
// the sender chats' shared ones, maxSenderChatPlaces at most, which a sender
// chat's post waits for, first come, first served (waiting), until its
// deadline, its update's end, or a job that waits behind its own (takeShared).
// take takes a place and returns what frees it; nothing else frees one. mu
// is a leaf.
//
// No place is lost, and none is held twice. A shared place is counted in
// shared from its take until its free, whoever holds it: a free with a post
// waiting gives the place to the oldest one under the lock, the count
// unchanged (handOnShared), so a post that comes at that moment finds every
// place taken and queues behind the rest, and one place never has two
// holders. A waiter leaves the queue under the lock too: either it is still
// queued, and no free can reach it afterwards, or a free reached it first,
// and then the place is its own and it frees it as any holder does
// (takeShared), so the place goes to the next waiter or back to the line.
// And each take's free runs once (freedOnce).
type videoLine struct {
	what    string // what its jobs watch, for its log lines and its errors' words: "video", "video sticker"
	mu      sync.Mutex
	people  map[int64]uint64 // each person's own place: the number of the take that holds it
	shared  int              // the sender chats' shared places taken, maxSenderChatPlaces at most
	waiting []chan struct{}  // the sender chats' posts waiting for a shared place, oldest first: each one's channel is closed as a place becomes its own
	takes   uint64           // how many takes of a person's place there were: the last one's number
}

// newVideoLine is a line with no place held, whose jobs watch what.
func newVideoLine(what string) *videoLine {
	return &videoLine{what: what, people: map[int64]uint64{}}
}

// maxSenderChatPlaces is how many places in a line (videoPlaces,
// stickerPlaces) every sender chat's post shares: one, so all groups' and
// channels' posts together hold one place in it, whoever posts them.
const maxSenderChatPlaces = 1

// videoPerson is whose place in its line a video's or a video sticker's
// job takes (videoLine.take): its sender's own, by id (senderOf's,
// limitKey.user), or, for a sender chat's post (senderChat: the message's
// sender_chat, which senderOf keys on), one of the sender chats' shared
// places.
type videoPerson struct {
	id         int64
	senderChat bool
}

// lookupPerson is the videoPerson of the sender with id, as a turn has its
// sender on record (turnLookupPerson) and a video's message's row its own
// (videoSender): for a frame lookup's shares of the lookup slot, its
// asker's and its video's sender's videos' share (HC2-7, R2-1, R3-1),
// keyed as a video's place in line is. The id is
// senderOf's: a sender chat's post has its chat's, which is negative, as
// every group's, supergroup's and channel's id is, and a person's own is
// positive (privateWithBot reads an id the same way). A watched video
// reads its message's sender_chat itself (watchable.SenderChat); a turn
// keeps only its sender's id, and a rerun reads that from a stored row
// (answerRestored, stopMediaForRemovalLocked), so the id has to tell.
func lookupPerson(id int64) videoPerson {
	return videoPerson{id: id, senderChat: id < 0}
}

// errVideoPlaceTaken is a video job whose person's own place in its line
// was taken (takeVideoSlot): its person's other video waits for a slot or
// holds one. What takeVideoSlot returns is errVideoPlaceTaken to errors.Is,
// in the line's words (videoLine.placeTaken). A sender chat's post never
// gets it: it waits for the shared place (errVideoBusy when that runs out,
// or when it gives way to a job behind it).
var errVideoPlaceTaken = errors.New("its sender's other job is waiting or at work")

// lineError is why a job got no slot, in the words of its line and of what
// it waited for, for its log line (metadata only): errVideoPlaceTaken or
// errVideoBusy to errors.Is (is), so it goes every way that one goes.
type lineError struct {
	is   error
	text string
}

func (e *lineError) Error() string { return e.text }

// Is reports the error it stands for as its own (errors.Is).
func (e *lineError) Is(target error) bool { return target == e.is }

// placeTaken is errVideoPlaceTaken in the line's words: a person's own
// place was taken.
func (l *videoLine) placeTaken() error {
	return &lineError{is: errVideoPlaceTaken, text: "its sender's other " + l.what + " is waiting or being watched"}
}

// sharedBusy is errVideoBusy for a sender chat's post whose deadline ran
// out while it waited for a shared place of the line.
func (l *videoLine) sharedBusy() error {
	return &lineError{is: errVideoBusy, text: "the place every group's and channel's " + l.what + " shares did not come free within " + videoSlotWait.String()}
}

// slotBusy is errVideoBusy for person's job whose deadline ran out while it
// waited for a slot, its place in the line held: for a sender chat's post
// the deadline counted from when it began to wait for that place.
func (l *videoLine) slotBusy(person videoPerson) error {
	text := "no " + l.what + " job slot came free within " + videoSlotWait.String()
	if person.senderChat {
		text += ", its wait for the place every group's and channel's " + l.what + " shares included"
	}
	return &lineError{is: errVideoBusy, text: text}
}

// gaveWay is errVideoBusy for a sender chat's post that stopped waiting for
// a shared place of the line, waited after it began to, because a job waits
// behind it for its conversation's video job (takeShared; batch C1 round 2,
// R2-1). A duration and the line's name: metadata only.
func (l *videoLine) gaveWay(waited time.Duration) error {
	return &lineError{is: errVideoBusy, text: "it gave way to its conversation's next job after waiting " + waited.Round(time.Millisecond).String() +
		" for the place every group's and channel's " + l.what + " shares"}
}

// take takes person's place in the line and returns the place's free, which
// frees it once (freedOnce). A person's own place is a try-take: it never
// waits, and when the place is taken it returns errVideoPlaceTaken
// (placeTaken) at once. A sender chat's post takes one of the sender chats'
// shared places, waiting for it on ctx until deadline fires, or until a job
// waits behind its own, which behind tells (takeShared). A person's video
// never asks behind: it neither waits here nor gives way.
func (l *videoLine) take(ctx context.Context, person videoPerson, deadline <-chan time.Time, behind func() <-chan struct{}) (free func(), err error) {
	if person.senderChat {
		return l.takeShared(ctx, deadline, behind)
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.people[person.id] != 0 {
		return nil, l.placeTaken()
	}
	l.takes++
	take := l.takes
	l.people[person.id] = take
	return l.freedOnce(func() { l.freePerson(person.id, take) }), nil
}

// takeShared takes one of the sender chats' shared places: at once when one
// is free, else once every post that asked before this one has had a place
// or left the queue, and a holder freed one (freeShared hands it to the
// oldest waiter). It returns the place's free. When ctx ends first it
// returns ctx's error, and when deadline fires first errVideoBusy
// (sharedBusy), holding nothing and keeping no waiter behind it waiting: it
// leaves the queue, and a place handed to it just as it left it frees at
// once, so the place goes to the next waiter (HC2-14).
//
// It waits only while no job waits behind its own for its conversation's
// video job (batch C1 round 2, R2-1; blind C1 #1). behind, asked once it
// found every place taken, and with no lock held, returns what is closed
// when one does (Bot.waiterBehind: closed already when one waits now; nil
// behind, or a nil channel, never tells). It then stops waiting at once and
// returns errVideoBusy (gaveWay), leaving the queue by the way the deadline
// and ctx do, so a place handed to it as it left goes on too. A waiting
// post held its conversation's job for its whole wait before: a few such
// posts in one group kept every later video and video sticker there, its
// members' own included, waiting 5 minutes a post with nothing watched. A
// place that is free it takes, whoever waits behind.
func (l *videoLine) takeShared(ctx context.Context, deadline <-chan time.Time, behind func() <-chan struct{}) (free func(), err error) {
	l.mu.Lock()
	took := l.takeFreeShared()
	l.mu.Unlock()
	if took {
		return l.freedOnce(l.freeShared), nil
	}
	var giveWay <-chan struct{}
	if behind != nil {
		giveWay = behind() // made only now that the post would wait
	}
	began := time.Now()
	l.mu.Lock()
	if l.takeFreeShared() { // freed meanwhile
		l.mu.Unlock()
		return l.freedOnce(l.freeShared), nil
	}
	mine := make(chan struct{})
	l.waiting = append(l.waiting, mine)
	l.mu.Unlock()
	select {
	case <-mine:
		return l.freedOnce(l.freeShared), nil
	case <-ctx.Done():
		err = ctx.Err()
	case <-deadline:
		err = l.sharedBusy()
	case <-giveWay:
		err = l.gaveWay(time.Since(began))
	}
	l.mu.Lock()
	i := slices.Index(l.waiting, mine)
	if i >= 0 {
		l.waiting = slices.Delete(l.waiting, i, i+1)
	}
	l.mu.Unlock()
	if i < 0 {
		l.freeShared() // handed to it as it left: the place goes on
	}
	return nil, err
}

// takeFreeShared takes one of the sender chats' shared places if one is
// free, under the line's lock, which its caller holds, and reports whether
// it took one.
func (l *videoLine) takeFreeShared() bool {
	if l.shared >= maxSenderChatPlaces {
		return false
	}
	l.shared++
	return true
}

// freedOnce is free, a take's free of its place, made to run at most once,
// whoever calls it and however often (HC2-15; blind Task 6 r6 #2). No job
// frees its place twice (takeSlot's ways out with no slot; endWork, once),
// so a second call is a bug somewhere: it frees nothing and is logged.
// Unguarded, it would free the shared place that another sender chat's job
// took meanwhile, and two posts would then hold it at once.
func (l *videoLine) freedOnce(free func()) func() {
	var freed atomic.Bool
	return func() {
		if freed.Swap(true) {
			ErrorLogger.Printf("%s line: a place was freed a second time: nothing is freed", l.what)
			return
		}
		free()
	}
}

// freeShared frees one of the sender chats' shared places: it goes to the
// oldest post waiting for one, or back to the line (handOnShared). With
// none held it is refused and logged, and frees nothing (HC2-15; scoped
// Task 6 r6 F-4): the count never goes below 0, where one post more than
// maxSenderChatPlaces would hold a place until the process's restart.
func (l *videoLine) freeShared() {
	l.mu.Lock()
	held := l.handOnShared()
	l.mu.Unlock()
	if !held {
		ErrorLogger.Printf("%s line: a shared place was freed while none is held: nothing is freed", l.what)
	}
}

// handOnShared is freeShared's part under the line's lock, which its caller
// holds. It reports whether a shared place was held. The place goes to the
// oldest waiter as it is, still counted (takeShared): a post that comes
// meanwhile queues behind the other waiters, so the places go first come,
// first served. With no waiter it is free again.
func (l *videoLine) handOnShared() (held bool) {
	switch {
	case l.shared == 0:
		return false
	case len(l.waiting) > 0:
		next := l.waiting[0]
		l.waiting = l.waiting[1:]
		close(next)
	default:
		l.shared--
	}
	return true
}

// freePerson frees person id's own place, which the take numbered take
// holds. When that take does not hold it (it was freed already, or the
// person's next job took it since), it is refused and logged, and frees
// nothing: a job's free never removes the place of its person's next job.
func (l *videoLine) freePerson(id int64, take uint64) {
	l.mu.Lock()
	held := l.people[id] == take
	if held {
		delete(l.people, id)
	}
	l.mu.Unlock()
	if !held {
		ErrorLogger.Printf("%s line: a person's place was freed that its job does not hold: nothing is freed", l.what)
	}
}

// maxStickerJobs is how many video stickers' jobs hold a download at once
// in the process: a pool of their own (stickerJobSlots), apart from the
// video jobs' (videoJobSlots), so a sticker never waits behind the long
// videos that may hold every video slot (decision 2 of 2026-11-26; blind
// Task 6 #1). Its wait has the same deadline (videoSlotWait). A sticker's
// job is short: a download of at most maxStickerDownloadBytes, a probe,
// and a render of stickerSheetFrames frames of at most stickerSheetEdge
// px. Its probe and render each take a toolSlots slot, as every tool run
// does; toolSlots holds one for every job that can run at once on the
// host, the video jobs', this one and the frame lookups' (toolConcurrency,
// lookupSlots), so a sticker's runs never wait on the videos' or the
// lookups' renders for a slot either, and the tool processes at once stay
// at most maxToolConcurrency, which the task cap is sized for
// (toolThreadHeadroom). Its probe and render have an
// address-space cap of their own, a third of a video's
// (stickerToolMemoryLimit), and one malloc arena (stickerArenas), so a
// crafted sticker cannot take a video's share of memory beside the video
// jobs (blind Task 6 r3 #1).
const maxStickerJobs = 1

// stickerJobSlots are the process's video sticker job slots
// (maxStickerJobs).
var stickerJobSlots = make(chan struct{}, maxStickerJobs)

// stickerPlaces is the process's video sticker line: the video line's rule
// exactly (videoPlaces, videoLine), on a line of its own, for the jobs
// that wait for a sticker slot or hold one (takeStickerJob; HC2-17, the
// controller's ruling 5; blind Task 6 r6 #3). Each person has one place in
// it across every chat and every bot of the process, a try-take: a
// person's second video sticker while one of theirs waits for the slot or
// is watched is not watched, as the bot was busy, at once, and is answered
// from its emoji as any sticker is. Every sender chat's sticker takes the
// one place they all share in it (maxSenderChatPlaces), waiting for it
// first come, first served within its job's one deadline, as a sender
// chat's video does in the video line, and giving way as one does to a job
// that waits behind it for its conversation's video job, a video's as a
// sticker's: the conversation's job is one for both lines (batch C1 round
// 2, R2-1). Before it, a sticker took no place:
// one account's stickers in K forum topics, each topic a conversation, put
// K jobs on the one sticker slot ahead of everyone else's, whose stickers
// were then busy at their deadline. The two lines are apart: a sticker
// beside its sender's video that waits or is watched is watched, and a
// video beside the sender's sticker too.
var stickerPlaces = newVideoLine("video sticker")

// maxStickerDownloadBytes is the largest video sticker the bot downloads:
// Telegram's are at most 256 KB ("Video size should not exceed 256 KB",
// its sticker requirements), so twice that leaves room. A sticker Telegram
// says is larger is never asked for, and one whose download runs past it
// is refused (downloadLimit).
const maxStickerDownloadBytes = 512 << 10

// videoTempRoot is the temp directory the install's video jobs'
// directories lie in (videoJobsTemp): "" for the OS's, outside data/ and
// the video store, as the sandbox's input-directory guard wants
// (inputDirRefusal). Tests point it at their own.
var videoTempRoot = ""

// videoJobsDirMode is the mode of the install's video jobs' directories
// (os.MkdirTemp makes them so), as of each job's own: the bot's user's
// alone.
const videoJobsDirMode = 0o700

// videoJobDirPrefix begins the name of every video job's directory
// (newVideoJobDir).
const videoJobDirPrefix = "video-job-"

// videoProbe and videoSheet are probeMedia and renderSheet as a video job
// runs them: variables, so a test can hold a step or stand in for a tool.
var (
	videoProbe = probeMedia
	videoSheet = renderSheet
)

// videoKeyframeGap is keyframeGap as a video job runs it (keyframeGapOf): a
// variable, so a test can stand in for the scan.
var videoKeyframeGap = keyframeGap

// keyframeGapOf is the longest keyframe gap, in seconds, that the record of
// the video at path, probed as probe, is to keep (HC2-9): the scan's
// (videoKeyframeGap), or, when the scan failed, ran out of output or time,
// or found no keyframe, the video's whole length, which is logged. That
// is the most an ordinary video's gap can be, so a failed scan costs a
// video of maxLookupKeyframeGap seconds or less nothing, and a longer one
// its frame lookups.
func (b *Bot) keyframeGapOf(ctx context.Context, row Message, path string, probe mediaProbe) float64 {
	gap, err := videoKeyframeGap(ctx, path, probe)
	if err != nil {
		InfoLogger.Printf("[%s] video message %d in chat %v: its keyframes could not be scanned (%v): its whole length, %.1f s, counts as its keyframe gap",
			b.config.ID, row.ID, row.conv(), err, probe.Duration)
		return probe.Duration
	}
	return gap
}

// removeVideoJobDir removes a video job's temp directory, name in its
// jobs' directory parent, through parent's os.Root (Root.RemoveAll: a link
// there is removed as a link, never followed), never by its path: a
// variable so a test can make a removal fail.
var removeVideoJobDir = func(parent *os.Root, name string) error { return parent.RemoveAll(name) }

// videoJobsTemp is the temp directory the video jobs' directories lie in:
// the OS's (os.TempDir; videoTempRoot in tests), absolute: a relative
// TMPDIR is taken from the working directory (filepath.Abs), as each job's
// guard takes the paths it is given (inputDirSafe), so the startup check
// (videoJobsReady) refuses what the guard would refuse (scoped Task 5 r2
// F4). With no working directory to take it from, the guard finds none of
// the bot's directories either, and refuses every job directory, the
// startup check's among them.
func videoJobsTemp() string {
	tmp := cmp.Or(videoTempRoot, os.TempDir())
	if abs, err := filepath.Abs(tmp); err == nil {
		return abs
	}
	return tmp
}

// videoJobsName is what the names of the video jobs' directories of
// install (the database's install marker) begin with, each process's
// followed by "-" and a random suffix (videoJobsDir), so what deals with
// them never reaches into another install's, nor anything else of the
// temp directory's. An install before H-C2 batch D1 named its one
// directory videoJobsName alone; the sweep takes that one too
// (videoJobsSweep.candidates).
func videoJobsName(install string) string {
	return "tgbot-" + install + "-video-jobs"
}

// videoJobsParents holds the video jobs' directory this process made for
// each install, in each temp directory, by the path its name begins with
// (videoJobsDir): one an install, as every bot of a process shares its
// install.
var videoJobsParents = struct {
	sync.Mutex
	made map[string]string
}{made: make(map[string]string)}

// videoJobsParent is install's video jobs' directory that this process
// made in the temp directory and uses (videoJobsDir), or "" while it made
// none: the one the sweep leaves, however long it is empty
// (sweepStaleVideoJobs).
func videoJobsParent(install string) string {
	videoJobsParents.Lock()
	defer videoJobsParents.Unlock()
	return videoJobsParents.made[filepath.Join(videoJobsTemp(), videoJobsName(install))]
}

// videoJobsDir is install's video jobs' directory, this process's own,
// and its os.Lstat (no link followed), checked: a directory of the bot's
// own (ownVideoJobsDir). The process makes it once, mode 0700, under a
// random name in the temp directory (os.MkdirTemp:
// tgbot-<install>-video-jobs-<random>, HC2-26), and keeps it
// (videoJobsParents); one that went, or is no longer a directory of the
// bot's own, is made again under a new random name, the way the first was,
// never by reusing the name it had, which anyone who saw it in a shared
// temp directory could take first. Before anything, the temp directory
// itself must not be refused (videoTempRefused: on Unix, one whose path a
// user other than root and the bot's could change). It returns why the
// jobs cannot have one otherwise: they then refuse every video ("could not
// be processed"), and never fall back to the shared temp directory.
func videoJobsDir(install string) (string, fs.FileInfo, error) {
	tmp := videoJobsTemp()
	if err := videoTempRefused(tmp); err != nil {
		return "", nil, err
	}
	key := filepath.Join(tmp, videoJobsName(install))
	videoJobsParents.Lock()
	defer videoJobsParents.Unlock()
	if parent := videoJobsParents.made[key]; parent != "" {
		if info, err := os.Lstat(parent); err == nil && ownVideoJobsDir(info) == nil {
			return parent, info, nil
		}
		delete(videoJobsParents.made, key) // gone, or no longer the bot's own: never made again by its name
	}
	parent, err := os.MkdirTemp(tmp, videoJobsName(install)+"-")
	if err != nil {
		return "", nil, fmt.Errorf("making the video jobs' directory: %w", err)
	}
	info, err := os.Lstat(parent)
	if err == nil {
		err = ownVideoJobsDir(info)
	}
	if err != nil {
		return "", nil, fmt.Errorf("the video jobs' directory %s: %w", parent, err)
	}
	videoJobsParents.made[key] = parent
	return parent, info, nil
}

// errVideoJobsDirChanged is a video jobs' directory that is not, as it is
// opened, the one checked (openVideoJobsDir).
var errVideoJobsDirChanged = errors.New("it changed as it was opened")

// openVideoJobsDir opens the video jobs' directory parent, whose os.Lstat
// is info, checked, as an os.Root (openVideoJobsRoot), and returns it if
// it is the directory checked (os.SameFile): one swapped between the check
// and the open, for a link to another among others, is refused
// (errVideoJobsDirChanged). From then on what is made, written and removed
// in it goes through the Root: the directory opened, wherever it is moved.
// On Windows os.SameFile reads info's file ID by its path as it compares
// (an os.Lstat's is read lazily), so it compares what is at the path then,
// not what was checked: that is safe there, as the temp directory
// (%TEMP%) is the user's own. There a jobs' directory held by os.OpenRoot,
// as here, cannot be renamed; a job's own directory in it, held by
// Root.OpenRoot, can be (it shares delete), and a directory put in its
// place before the post-write check is caught by it (videoJobDir.write;
// D1 round 2's re-checks, their Windows probes SW1 and ZZR2W).
func openVideoJobsDir(parent string, info fs.FileInfo) (*os.Root, error) {
	dir, err := openVideoJobsRoot(parent)
	if err != nil {
		return nil, err
	}
	if opened, err := dir.Stat("."); err != nil || !os.SameFile(info, opened) {
		_ = dir.Close()
		return nil, errVideoJobsDirChanged
	}
	return dir, nil
}

// ownVideoJobsDir says why info, an Lstat of the install's video jobs'
// directory (videoJobsDir), is no directory the jobs may use, or returns
// nil: it must be a real directory, no link (nor, on Windows, a junction
// or a mount point) and no file, and one of the bot's own as its OS tells
// (ownedVideoJobsDir).
func ownVideoJobsDir(info fs.FileInfo) error {
	if info.Mode().Type() != fs.ModeDir {
		return errors.New("not a directory but a link or a file")
	}
	return ownedVideoJobsDir(info)
}

// videoJobDir is a video job's temp directory, open (newVideoJobDir): made,
// written and removed through the os.Root of its jobs' directory and its
// own, never by its path, so none of those resolves the path again after
// the check (blind Task 5 r2 M5).
type videoJobDir struct {
	parent *os.Root // its jobs' directory, as checked and opened (openVideoJobsDir)
	root   *os.Root // its own, opened through parent
	name   string   // its name in parent
	path   string   // its path, which the tools are given
}

// newVideoJobDirName is a new name for a video job's directory:
// videoJobDirPrefix and 26 random characters (crypto/rand.Text). A
// variable, so a test can give a name taken.
var newVideoJobDirName = func() string { return videoJobDirPrefix + rand.Text() }

// videoJobDirTries is how many names a video job's directory is tried
// under before it fails: one is taken only by chance, which 130 random
// bits make as good as never.
const videoJobDirTries = 8

// newVideoJobDir makes a video job's temp directory, mode 0700, in
// install's video jobs' directory (videoJobsDir) in the OS's temp
// directory: never beneath data/ or the video store, so the sandbox's
// input-directory guard lets the tools read it while it holds the download
// alone (inputDirSafe). The jobs' directory is opened as checked
// (openVideoJobsDir), and the job's is made in it under a random name
// (newVideoJobDirName; another name tried while one is taken) with
// Root.Mkdir, and opened with Root.OpenRoot (HC2-26).
func newVideoJobDir(install string) (*videoJobDir, error) {
	path, info, err := videoJobsDir(install)
	if err != nil {
		return nil, err
	}
	parent, err := openVideoJobsDir(path, info)
	if err != nil {
		return nil, fmt.Errorf("the video jobs' directory %s: %w", path, err)
	}
	for range videoJobDirTries {
		name := newVideoJobDirName()
		err = parent.Mkdir(name, videoJobsDirMode)
		if errors.Is(err, fs.ErrExist) {
			continue
		}
		if err != nil {
			break
		}
		root, err := parent.OpenRoot(name)
		if err != nil {
			_ = parent.Remove(name)
			_ = parent.Close()
			return nil, fmt.Errorf("opening a video job's directory: %w", err)
		}
		return &videoJobDir{parent: parent, root: root, name: name, path: filepath.Join(path, name)}, nil
	}
	_ = parent.Close()
	return nil, fmt.Errorf("making a video job's directory: %w", err)
}

// write writes data, a job's download, into d as a new file
// (videoDownloadName, extensionless), through d's os.Root: with O_EXCL, so
// one there already, a link among them, is an error (writeVideoFile), and
// into the directory made, wherever it was moved meanwhile. It returns the
// path the tools are given, once it checked that path names the file
// written (os.Lstat, os.SameFile): one that does not, as when the job's
// directory was swapped for another before the check, is an error, so the
// job fails as a failed download does. The tools are given that path, not
// the open file, and open it themselves: what it names could change after
// the check, but on Unix only by root or the bot's own user, as the temp
// directory's path lets no one else change it (videoTempRefused, D1 round
// 2's R2-2). On Windows os.SameFile reads the path's file ID as it compares
// (an os.Lstat's is read lazily, by path): it compares what is at the path
// then. There the job's directory, held by Root.OpenRoot, can be renamed
// while it is held (it shares delete; the jobs' directory, held by
// os.OpenRoot, cannot), and a directory put in its place before the check
// is caught by it; that is safe, as the temp directory (%TEMP%) is the
// user's own (D1 round 2's re-checks, their Windows probes SW1 and ZZR2W).
func (d *videoJobDir) write(data []byte) (string, error) {
	if err := writeVideoFile(d.root, videoDownloadName, data); err != nil {
		return "", err
	}
	written, err := d.root.Lstat(videoDownloadName)
	if err != nil {
		return "", err
	}
	path := filepath.Join(d.path, videoDownloadName)
	if at, err := os.Lstat(path); err != nil || !os.SameFile(written, at) {
		return "", errors.New("its path no longer names the file written")
	}
	return path, nil
}

// remove removes d through its jobs' directory's os.Root
// (removeVideoJobDir), its own Root closed first; once the removal
// succeeded, the jobs' directory's Root is closed too. One that failed
// keeps it, for the next try (close lets it go).
func (d *videoJobDir) remove() error {
	_ = d.root.Close()
	if err := removeVideoJobDir(d.parent, d.name); err != nil {
		return err
	}
	return d.parent.Close()
}

// close closes both of d's os.Roots, whatever became of its removal: a
// directory left is the sweep's (sweepStaleVideoJobs).
func (d *videoJobDir) close() {
	_ = d.root.Close()
	_ = d.parent.Close()
}

// videoJobsReady says why install's video jobs could not make their
// directories, or returns nil: the startup check of a bot with video on
// (resolveVideo). It makes their parent (videoJobsDir; on Unix, a temp
// directory whose path a user other than root and the bot's could change
// is refused there: videoTempRefused) and a job's directory in it, which
// must lie where the sandbox's input-directory guard lets the tools read
// it, as each job's directory is checked (inputDirPlaced: a TMPDIR beneath
// the bot's own directories is refused there), then removes that
// directory again. Without it, every video would be "could not be
// processed".
func videoJobsReady(install string) error {
	dir, err := newVideoJobDir(install)
	if err != nil {
		return err
	}
	defer func() {
		_ = dir.remove()
		dir.close()
	}()
	if err := inputDirPlaced(dir.path); err != nil {
		return fmt.Errorf("a video job's directory in %s: %w", filepath.Dir(dir.path), err)
	}
	return nil
}

// staleVideoJobAge is how long after it last changed a video job's
// directory counts as stale (sweepStaleVideoJobs): far past the longest a
// job keeps it, from just before its download through its render, each step
// bounded by its timeout (the download's, the probe's and the render's; the
// directory goes once the render returns), so the sweep never takes the
// directory of a job still running, in this process or in another of the
// install's that shares the temp directory, unless the host's clock, which
// the sweep goes by (videoJobsNow), steps more than this ahead, or back
// (videoJobYoung), while the job runs: its video is then not watched
// ("could not be processed"). It is the tolerance the other way too
// (videoJobYoung): a directory stamped more than this ahead of the clock
// counts as stale.
const staleVideoJobAge = 30 * time.Minute

// videoJobsNow is the time the sweep of stale video jobs' directories goes
// by: the host's clock, which stamps the directories it judges (time.Now),
// a variable so a test can age them.
var videoJobsNow = time.Now

// videoJobYoung reports whether a video job's directory that last changed
// at changed is young, so the sweep leaves it (sweepStaleVideoJobs): it
// changed at most staleVideoJobAge before the clock (videoJobsNow), or at
// most that far ahead of it (HC2-27, Task 5 r2's F6). One stamped further
// ahead, as after the clock stepped back that far, counts as stale and
// goes, rather than staying until the clock passes its stamp. A live job's
// directory is then swept only if the clock stepped back more than
// staleVideoJobAge during the job's own few minutes: that job is not
// watched ("could not be processed").
func videoJobYoung(changed time.Time) bool {
	age := videoJobsNow().Sub(changed)
	return -staleVideoJobAge <= age && age <= staleVideoJobAge
}

// openVideoJobsRoot opens a video jobs' directory as an os.Root, once it was
// checked by os.Lstat (os.OpenRoot): a variable, so a test can open another
// directory in its place, as a swap between the check and the open would,
// and show that the check after the open (os.SameFile) refuses it (E2m).
var openVideoJobsRoot = os.OpenRoot

// sweepStaleVideoJobs sweeps b's install's video jobs' directories in the
// temp directory (videoJobsSweep.candidates): this process's own, those
// earlier processes of the install made, each under a random name of its
// own (videoJobsDir), and the one an install before H-C2 batch D1 made
// under its fixed name. In each that is a directory of the bot's own
// (ownVideoJobsDir, by os.Lstat: no link followed) and, as it is opened,
// still the one checked (openVideoJobsDir), it removes the video jobs'
// directories that are not young by when each last changed (videoJobYoung:
// older than staleVideoJobAge, or stamped more than that ahead of the
// clock): those a process left as it stopped, or crashed, mid-job, each
// with a customer's download in it (E2). Then it removes the jobs'
// directory itself, if nothing is left in it, it is not this process's own
// (videoJobsParent), and it was not young as the sweep found it, by the
// same rule: so the directory of another of the install's processes that
// shares the temp directory stays while that process uses it. It runs once
// as the bot starts, whatever its video (Start), and with each hourly video
// sweep (sweepVideos). It never reaches into a jobs' directory but through
// the os.Root of the one it checked, takes only entries named as a job's
// directory is (videoJobDirPrefix), each looked at by Lstat: a link is
// removed as a link, never followed. It logs counts only, never a name, in
// one line at most however many directories it found (videoJobsSweep.log),
// so names planted in a shared temp directory cost no line each, and no
// memory each either: each name is looked at as it is read, and only the
// bot's own directories are kept (videoJobsSweep.candidates, D1 round 2's
// R2-5). A bot of no install, the stand-in for a bot no process runs
// (orphan), sweeps nothing (blind Task 5 r2 M3): no install's jobs'
// directory is its own, and the bots its install runs sweep theirs.
//
// The race it leaves: another of the install's processes, whose jobs'
// directory went idle (empty, and not young), loses the job that begins
// just as the sweep removes it, between that job's check of the directory
// and its making of its own in it: that video is "could not be processed",
// and the process's next job makes a new jobs' directory (videoJobsDir).
func (b *Bot) sweepStaleVideoJobs() {
	if b.install == "" {
		return
	}
	var s videoJobsSweep
	found, err := s.candidates(videoJobsTemp(), b.install)
	if err != nil {
		ErrorLogger.Printf("[%s] video sweep: reading the temp directory: %v", b.config.ID, err)
		return
	}
	own := videoJobsParent(b.install)
	for _, c := range found {
		s.sweep(c.path, c.info, c.path == own)
	}
	s.log(b.config.ID)
}

// videoJobsCandidate is a video jobs' directory of the install's that the
// sweep found in the temp directory, a directory of the bot's own, and its
// os.Lstat as found (videoJobsSweep.candidates).
type videoJobsCandidate struct {
	path string
	info fs.FileInfo
}

// videoJobsBatch is how many of the temp directory's names the sweep reads
// at a time (videoJobsNames).
const videoJobsBatch = 256

// videoJobsNames reads the next batch of the temp directory's names from f,
// videoJobsBatch at most (os.File.Readdirnames): a variable, so a test can
// see what the sweep looked at before each batch.
var videoJobsNames = func(f *os.File) ([]string, error) { return f.Readdirnames(videoJobsBatch) }

// candidates is the video jobs' directories of install's in tmp that are
// directories of the bot's own. A name such a directory may have is
// videoJobsName followed by "-" and anything (each process's, videoJobsDir)
// or videoJobsName alone (an install's before H-C2 batch D1). It reads
// tmp's names a batch at a time (videoJobsNames) and looks at each such
// name as it is read (candidate), keeping only directories of the bot's
// own and counting the rest without keeping them (D1 round 2's R2-5), so
// names planted in a shared temp directory cost the sweep no memory each,
// and hide none of the install's.
func (s *videoJobsSweep) candidates(tmp, install string) ([]videoJobsCandidate, error) {
	f, err := os.Open(tmp) // #nosec G304 -- the temp directory (os.TempDir, or the test's), read for its names alone
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	name := videoJobsName(install)
	var found []videoJobsCandidate
	for {
		batch, err := videoJobsNames(f)
		for _, n := range batch {
			if n == name || strings.HasPrefix(n, name+"-") {
				found = s.candidate(found, filepath.Join(tmp, n))
			}
		}
		if errors.Is(err, io.EOF) {
			return found, nil
		}
		if err != nil {
			return nil, err
		}
	}
}

// candidate looks at path, a name in the temp directory a video jobs'
// directory of the install's may have, by os.Lstat (no link followed),
// and returns found with it added if it is a directory of the bot's own
// (ownVideoJobsDir); one that is not (another user's, one of another
// mode, a link, a file) is counted (planted), one gone meanwhile passed
// over, and one that cannot be looked at counted as one that could not be
// removed.
func (s *videoJobsSweep) candidate(found []videoJobsCandidate, path string) []videoJobsCandidate {
	info, err := os.Lstat(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return found // gone meanwhile
	case err != nil:
		s.parentsFailed++
		return found
	case ownVideoJobsDir(info) != nil:
		s.planted++
		return found
	}
	return append(found, videoJobsCandidate{path: path, info: info})
}

// videoJobsSweep counts what a sweep of the video jobs' directories did
// (sweepStaleVideoJobs), for its one line.
type videoJobsSweep struct {
	removed, failed        int // stale video jobs' directories removed, and those that could not be
	parents, parentsFailed int // earlier jobs' directories removed, emptied, and those that could not be: removed, opened or looked at
	planted                int // names a jobs' directory may have that are not the bot's own: another user's, of another mode, a link, a file
	changed                int // jobs' directories of the bot's own that changed as they were opened (errVideoJobsDirChanged): not swept
}

// sweep sweeps the video jobs' directory at path, a candidate whose
// os.Lstat as found is info (candidates), unless, as it is opened, it is
// not the directory found (openVideoJobsDir's errVideoJobsDirChanged):
// changed meanwhile, a race with whoever changed it, counted as changed;
// or it cannot be opened at all (a permission error, too many files open,
// among others), counted as one that could not be (D1 round 3's R3-2).
// own: it is this process's, which stays however empty.
func (s *videoJobsSweep) sweep(path string, info fs.FileInfo, own bool) {
	dir, err := openVideoJobsDir(path, info)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return // gone meanwhile
	case errors.Is(err, errVideoJobsDirChanged):
		s.changed++
		return
	case err != nil:
		s.parentsFailed++
		return
	}
	empty := s.sweepJobs(dir)
	_ = dir.Close()
	if own || !empty || videoJobYoung(info.ModTime()) {
		return
	}
	// By its path, which is safe: os.Remove never follows a link (one put
	// there is removed as a link) and removes a directory only if it is
	// empty, and whoever could put an entry at that path could remove it.
	switch err := os.Remove(path); {
	case err == nil:
		s.parents++
	case !errors.Is(err, fs.ErrNotExist):
		s.parentsFailed++ // a job began in it meanwhile, among others: it stays
	}
}

// sweepJobs removes the video jobs' directories in dir, a jobs' directory
// opened, that are not young (videoJobYoung), and reports whether nothing
// is left in dir.
func (s *videoJobsSweep) sweepJobs(dir *os.Root) bool {
	names, err := dirNames(dir)
	if err != nil {
		s.failed++
		return false
	}
	left := len(names)
	for _, name := range names {
		if !strings.HasPrefix(name, videoJobDirPrefix) {
			continue
		}
		entry, err := dir.Lstat(name)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			left--
			continue // its job removed it meanwhile
		case err != nil:
			s.failed++
			continue
		case videoJobYoung(entry.ModTime()):
			continue // a job may still use it
		}
		if entry.Mode().Type() == fs.ModeDir {
			err = dir.RemoveAll(name)
		} else {
			err = dir.Remove(name) // a link, removed as a link; or a file
		}
		if err != nil {
			s.failed++
		} else {
			s.removed++
			left--
		}
	}
	return left == 0
}

// log logs what the sweep did, in one line, counts only, if it did or
// found anything: as an error if anything could not be removed, opened
// or looked at, or a directory of the bot's own changed as it was opened
// (a race); as information otherwise, names not the bot's own among it,
// which anyone may plant in a shared temp directory (D1 round 2's R2-5).
func (s videoJobsSweep) log(bot string) {
	if s == (videoJobsSweep{}) {
		return
	}
	logger := InfoLogger
	if s.failed > 0 || s.parentsFailed > 0 || s.changed > 0 {
		logger = ErrorLogger
	}
	logger.Printf("[%s] video sweep: %d stale video job directories removed, %d could not be; %d earlier video jobs' directories removed, %d could not be; %d names not the bot's own, not swept; %d of the bot's own changed as they were opened, not swept",
		bot, s.removed, s.failed, s.parents, s.parentsFailed, s.planted, s.changed)
}

// dirNames is the names of the entries of dir itself.
func dirNames(dir *os.Root) ([]string, error) {
	f, err := dir.Open(".")
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	return f.Readdirnames(-1)
}

// videoJob is a video job of conversation k's, for its message row row
// (takeVideoJob). It holds its conversation's job from then until it ends
// (end: once its record write ended, written or not), so one conversation's
// videos are watched and recorded one at a time, in the order they asked
// (Ruling 12, E4). It holds one of the process's slots (of its pool: the
// video jobs', takeVideoJob, or the video stickers', takeStickerJob), and
// its temp directory with the download in it, only until its work with the
// download is done (workDone): once its render returned, whatever it
// returned; on every earlier way out; or once its update's context ended,
// wherever the job then is, whichever comes first (E1). A shutdown cancels
// it, and its bot's stop waits for that work to end, within the shutdown's
// deadline (videoJobsAtWork). The sheet's upload needs the JPEG alone, so neither
// the download nor the slot waits for it. An album's video item's job holds
// a slot alone (takeVideoSlot): its album holds the conversation's job, for
// all its items, until its record write ended (handleAlbumMessage).
type videoJob struct {
	b   *Bot
	k   convKey
	row uint
	// slots is the pool its slot is of (takeSlot).
	slots chan struct{}
	// freePlace frees its person's place in its line with its slot
	// (takeLineSlot): the video line's (videoPlaces), or the video
	// stickers' for a sticker's job (stickerPlaces).
	freePlace func()
	// conversation is whether the conversation's job is the job's own to
	// hand on at its end (takeVideoJob), not its album's.
	conversation bool
	// noUploadWait and uploadWaitRanOut are batch D2's ruling 4's, each
	// touched only by the goroutine that runs the job. noUploadWait is set
	// only for an album's video item, by its album's goroutine before the
	// item's watch (prepareAlbumVideo), and has its sheet only try for an
	// upload token, with no wait (uploadLimited), as an earlier item's
	// sheet's wait ran out. uploadWaitRanOut is written on every job by its
	// sheet's upload (sheetOf), and read only for an album's item, by its
	// album's goroutine: whether its sheet got no token in time
	// (errSheetUploadWait), not a failed upload nor its update's end.
	noUploadWait, uploadWaitRanOut bool
	// mu guards the rest: a leaf, held for the directory's making, the
	// download's write and the directory's removal, never across a wait.
	mu         sync.Mutex
	dir        *videoJobDir // its temp directory, open; nil before it is made, and once removed or let go (end)
	done       bool         // its work with the download is done: no directory is made or written any more
	slotFreed  bool
	stopWatch  func() bool // the watch of its update's context (context.AfterFunc)
	conversing sync.Once   // its conversation's job handed on
}

// errVideoJobDone is a video job's directory asked for, or written, once
// its work with the download is done: its update's context ended.
var errVideoJobDone = errors.New("the video job's work with its download is done")

// makeDir makes the job's temp directory (newVideoJobDir), unless its work
// with the download is done already.
func (j *videoJob) makeDir() error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.done {
		return errVideoJobDone
	}
	dir, err := newVideoJobDir(j.b.install)
	if err != nil {
		return err
	}
	j.dir = dir
	return nil
}

// writeDownload writes data, the job's download, into its temp directory
// (videoJobDir.write: through its os.Root, a new file, extensionless), and
// returns its path; unless the job's work with the download is done
// already, so nothing is ever written into a directory removed, or being
// removed.
func (j *videoJob) writeDownload(data []byte) (string, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.done || j.dir == nil {
		return "", errVideoJobDone
	}
	return j.dir.write(data)
}

// workDone ends the job's work with its download: its temp directory, the
// download in it, is removed, and its slot is freed (once), with its
// person's place in its line (videoPlaces; a sticker's job's,
// stickerPlaces). A removal that
// fails is logged by the row's id and its cause, and tried again at the
// job's next call (end calls it too), as one may fail while a tool killed
// with its update's context still holds the file open. Safe to call any
// number of times, from any goroutine: the watch of the job's update's
// context calls it when that ends. Once the removal was tried and the slot
// freed, its bot's shutdown waits no longer for it (videoJobsAtWork).
//
// That watch is its one caller that does not know the job's tools have
// exited (F9, scoped Task 5 r2): the context's end kills a running tool
// and, here, frees the slot and the place at once, while the killed tool
// still exits. Only the process's shutdown ends an update's context today,
// and after it no job begins, so no one takes the slot meanwhile (takeSlot
// has the reasons). Every other caller comes after the job's last tool run
// returned, which a run does only once its tool has exited (runToolCmd). A
// later cancel of one job must free the slot only after the tool has
// exited.
func (j *videoJob) workDone() {
	if j == nil {
		return
	}
	if j.endWork() {
		j.b.videoJobsAtWork.done()
	}
}

// endWork is workDone's part under the job's lock. It reports whether it
// freed the job's slot, which it does once.
func (j *videoJob) endWork() (freed bool) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.done = true
	if j.dir != nil {
		if err := j.dir.remove(); err != nil {
			ErrorLogger.Printf("[%s] removing the temp directory of video message %d: %v", j.b.config.ID, j.row, err)
		} else {
			j.dir = nil
		}
	}
	if !j.slotFreed {
		j.slotFreed = true
		j.freePlace() // first, so its slot is never seen free while its place is held
		<-j.slots
		freed = true
	}
	if j.stopWatch != nil {
		j.stopWatch()
	}
	return freed
}

// end ends the job: its work with the download (workDone), then its hold on
// its conversation, if it is its own (takeVideoJob), which goes to the
// conversation's oldest waiter (handOnConversationJob). A temp directory
// whose removal failed at every try is let go: its os.Roots are closed,
// and the directory is left to the sweep (sweepStaleVideoJobs). Once
// however often it is called; nil is no job.
func (j *videoJob) end() {
	if j == nil {
		return
	}
	j.workDone()
	j.letGoOfDir()
	if j.conversation {
		j.conversing.Do(func() { j.b.handOnConversationJob(j.k) })
	}
}

// letGoOfDir closes the os.Roots of the job's temp directory if it is
// still there, its removal having failed (end).
func (j *videoJob) letGoOfDir() {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.dir != nil {
		j.dir.close()
		j.dir = nil
	}
}

// videoDownloadName is a video's file name in its job's temp directory:
// extensionless (Ruling 2), so nothing of Telegram's file name or type
// reaches ffprobe.
const videoDownloadName = "media"

// watchable is a Telegram message's media the bot can watch
// (watchableMedia): its kind, which picks the probe's formats (Ruling 8),
// its file, and the size and duration Telegram gives (0 when unknown); for
// a video watched from a smaller quality, that quality's file and size
// (Original).
type watchable struct {
	Kind     string // "video", "animation", "video_note", "document" or "sticker"
	FileID   string
	FileSize int64
	Duration int // seconds
	// SenderChat: a sender chat posted it (its message's sender_chat, which
	// senderOf keys on: an anonymous admin, a channel, a linked channel's
	// automatic forward), so its job takes one of the sender chats' shared
	// places in its line, not one of its own: the video line's
	// (videoPlaces), or for a video sticker the stickers' (stickerPlaces).
	// Set by watched.
	SenderChat bool
	// Original is the video's own size when FileID and FileSize are a
	// smaller quality's of it, which the bot watches in its place
	// (smallerQuality, HC2-22); 0 otherwise. Its log line reads it, and
	// every note on it gives it (noteSize, R2-2); everything else goes by
	// the quality's file and size.
	Original int64
	// GIF: a video file (a document) whose MIME type is image/gif
	// (gifMIME), which a note on it names a "GIF file" (noteKind, HC2-29).
	GIF bool
}

// watchableMedia is msg's media the bot can watch: a video, an animation (a
// GIF, sent as one), a round video (video_note), a video file (a document
// whose MIME type is video/* or image/gif), or a video sticker. An
// animation's message carries the same file as a document too (Telegram,
// for backward compatibility), so it is an animation. Nothing else is. A
// video Telegram says is over the download limit is its smaller quality
// within it, when Telegram offers one (smallerQuality, HC2-22): its file
// and size, the video's own duration.
func watchableMedia(msg *models.Message) (watchable, bool) {
	switch {
	case msg.Video != nil:
		v := msg.Video
		w := watchable{Kind: "video", FileID: v.FileID, FileSize: v.FileSize, Duration: v.Duration}
		if q, ok := smallerQuality(v); ok {
			w.FileID, w.FileSize, w.Original = q.FileID, q.FileSize, v.FileSize
		}
		return w, true
	case msg.Animation != nil:
		a := msg.Animation
		return watchable{Kind: "animation", FileID: a.FileID, FileSize: a.FileSize, Duration: a.Duration}, true
	case msg.VideoNote != nil:
		n := msg.VideoNote
		return watchable{Kind: "video_note", FileID: n.FileID, FileSize: int64(n.FileSize), Duration: n.Duration}, true
	case msg.Sticker != nil:
		s := msg.Sticker
		return watchable{Kind: "sticker", FileID: s.FileID, FileSize: int64(s.FileSize)}, s.IsVideo
	case msg.Document != nil && videoMIME(msg.Document.MimeType):
		d := msg.Document
		return watchable{Kind: "document", FileID: d.FileID, FileSize: d.FileSize, GIF: gifMIME(d.MimeType)}, true
	}
	return watchable{}, false
}

// smallerQuality is the quality of video v the bot watches in v's place
// (HC2-22): only when Telegram says v itself is over the download limit
// (maxVideoDownloadBytes), the largest of v's qualities (Video.qualities,
// Bot API 9.4) whose size Telegram gives and is within that limit. A quality
// with no size given is skipped. With none, false: v is watched as it is,
// and so, over the limit, never asked for (notAskedFor). A video within the
// limit, or whose size Telegram does not give, is its own file, whatever
// qualities it carries. One quality at most is ever tried: one that cannot
// be downloaded or decoded is noted as any video is.
func smallerQuality(v *models.Video) (models.VideoQuality, bool) {
	if v.FileSize <= maxVideoDownloadBytes {
		return models.VideoQuality{}, false
	}
	var best models.VideoQuality
	found := false
	for _, q := range v.Qualities {
		if q.FileSize <= 0 || q.FileSize > maxVideoDownloadBytes {
			continue // no size given, or over the limit too
		}
		if !found || q.FileSize > best.FileSize {
			best, found = q, true
		}
	}
	return best, found
}

// noteSize is the size a note on w gives (videoNote), where the note would
// give size, Telegram's or the bytes downloaded: for a video a smaller
// quality of it stood in for (Original, HC2-22), the video's own size as
// Telegram gave it, so the model is told the size of the video its sender
// sent (batch C2 round 2, R2-2); size otherwise. The sheet's label gives no
// size, and the log line both.
func (w watchable) noteSize(size int64) int64 {
	if w.Original > 0 {
		return w.Original
	}
	return size
}

// videoMIME reports whether a document's MIME type (as the sender's client
// gave it) is a video's or a GIF's, its parameters aside.
func videoMIME(mimeType string) bool {
	t, _, _ := strings.Cut(mimeType, ";")
	t = strings.ToLower(strings.TrimSpace(t))
	return strings.HasPrefix(t, "video/") || t == "image/gif"
}

// gifMIME reports whether a document's MIME type (as the sender's client
// gave it) is a GIF's, image/gif, its parameters aside.
func gifMIME(mimeType string) bool {
	t, _, _ := strings.Cut(mimeType, ";")
	return strings.EqualFold(strings.TrimSpace(t), "image/gif")
}

// noteKind is the kind a note on w names (videoNote): a video file (a
// document) whose MIME type is image/gif (GIF) is a "GIF file"
// (gifFileKind, HC2-29); w's own kind otherwise. Most notes are made with
// no probe, and have nothing else to tell a GIF by. Some are made after
// one (sheetFailed's, keepVideo's on a failed save or link, and a probed
// duration over the limit's), and their kind still follows the MIME type
// (ruling 7), not the probe's format.
func (w watchable) noteKind() string {
	if w.Kind == "document" && w.GIF {
		return gifFileKind
	}
	return w.Kind
}

// watched is msg's media the bot can watch (watchableMedia) while its
// video feature is on, with whether a sender chat posted it
// (watchable.SenderChat); nothing with video off.
func (b *Bot) watched(msg *models.Message) (watchable, bool) {
	if !b.videoOn() {
		return watchable{}, false
	}
	w, ok := watchableMedia(msg)
	w.SenderChat = msg.SenderChat != nil
	return w, ok
}

// watchesVideo is msg's media when the bot watches it as a single video
// (Task 5): its video feature is on, and msg is a watchable video, GIF,
// round video or video file outside any album. A video sticker, and a video
// in an album, are not (Task 6: albumVideo, watchesSticker).
func (b *Bot) watchesVideo(msg *models.Message) (watchable, bool) {
	w, ok := b.watched(msg)
	return w, ok && msg.MediaGroupID == "" && w.Kind != "sticker"
}

// watchesSticker is msg's video sticker when the bot watches it (Task 6):
// its video feature is on, and msg is a video sticker.
func (b *Bot) watchesSticker(msg *models.Message) (watchable, bool) {
	w, ok := b.watched(msg)
	return w, ok && w.Kind == "sticker"
}

// gifFileKind names a video file (a document) that is a GIF in the
// model-facing labels and notes alone (probedVideoLabel, noteKind;
// HC2-29): no record is ever of it, as the store keeps such a video's kind
// "document".
const gifFileKind = "gif_file"

// videoKindNames are the kinds' names in the model-facing labels and notes.
var videoKindNames = map[string]string{
	"video": "Video", "animation": "GIF", "video_note": "Round video", "document": "Video file", "sticker": "Video sticker",
	gifFileKind: "GIF file",
}

// The reasons a not-watched note gives (the plan's Global Constraints).
var (
	videoTooLarge    = fmt.Sprintf("over the %d MB limit", maxVideoDownloadBytes>>20)
	stickerTooLarge  = "over the " + videoSizeMB(maxStickerDownloadBytes) + " MB limit"
	videoUndecodable = "could not be decoded"
	videoFailed      = "could not be processed"
	// videoBusy: a video that got no slot is not watched. Its job waited
	// videoSlotWait for one (decision 2, round 2); or its sender's own
	// place in the line was taken (errVideoPlaceTaken); or it is a sender
	// chat's post that waited for the line's shared place till that
	// deadline ran out there (HC2-14), or that gave way there to its
	// conversation's next job (batch C1 round 2, R2-1). An album's video
	// items after one of those have it too (albumVideoItems.busy).
	videoBusy = "the bot was busy"
	// videoRateLimited: an album's video item over its sender's rate limit
	// (decision 1, round 2), which the album's own admission did not pay
	// for, is not watched.
	videoRateLimited = "rate limit reached"
)

// videoTooLong is the reason a video longer than limit seconds is not
// watched.
func videoTooLong(limit int) string {
	return "longer than the " + videoDuration(float64(limit)) + " limit"
}

// videoDuration formats seconds, rounded to whole ones, as m:ss, or as
// h:mm:ss from one hour.
func videoDuration(seconds float64) string {
	s := int(math.Round(math.Max(seconds, 0)))
	if s >= 3600 {
		return fmt.Sprintf("%d:%02d:%02d", s/3600, s/60%60, s%60)
	}
	return fmt.Sprintf("%d:%02d", s/60, s%60)
}

// videoSizeMB formats a size in MB (2^20 bytes, as the download limit
// counts them), rounded up to a tenth, so a video over the limit never
// reads as at it.
func videoSizeMB(size int64) string {
	mb := math.Ceil(float64(size)/(1<<20)*10) / 10
	return strconv.FormatFloat(mb, 'f', -1, 64)
}

// videoNote is the note on a video of kind the bot did not watch, for
// reason: "[<Kind> <dur>, <size> MB: not watched — <reason>]", a duration or
// size of 0 (unknown) left out. Bot-made text only: Go-formatted numbers,
// the kind's name and a fixed reason, never anything of the file's.
func videoNote(kind string, duration float64, size int64, reason string) string {
	var parts []string
	if duration > 0 {
		parts = append(parts, videoDuration(duration))
	}
	if size > 0 {
		parts = append(parts, videoSizeMB(size)+" MB")
	}
	head := videoKindNames[kind]
	if len(parts) > 0 {
		head += " " + strings.Join(parts, ", ")
	}
	return "[" + head + ": not watched — " + reason + "]"
}

// videoLabel is the label of v's sheet of frames frames, from v as saved
// alone (its kind, ref, probed duration and size, its keyframe gap and its
// expiry), never from ffprobe's tags (Ruling 6): "<Kind> v<N> (<dur>,
// <W>×<H>, <n> frames every <step> s)", and, when the bot offers lookups of
// a video's frames (offersVideoLookups), "; lookups until <YYYY-MM-DD
// HH:MM> UTC" before the closing parenthesis. Lookups end at v's own
// expiry, the one saveVideo stored (G1), in UTC. A video whose recorded
// keyframe gap is over maxLookupKeyframeGap gets none: every lookup of it
// is refused (lookup, whose own check this one repeats), so its label
// ends "; no lookups" instead, as a video sticker's does (stickerLabel),
// and promises none (batch B2b round 2, R2-4). A video with no gap on
// record, stored before the column was or by an older binary after a
// rollback, keeps "lookups until": its lookups are let through. The ref
// is there either way: a lookup names it.
func videoLabel(v Video, frames int, lookups bool) string {
	step := v.Duration / float64(frames)
	label := fmt.Sprintf("%s %s (%s, %d×%d, %d frames every %s s",
		videoKindNames[v.Kind], v.Ref, videoDuration(v.Duration), v.Width, v.Height, frames,
		strconv.FormatFloat(step, 'f', 1, 64))
	switch {
	case !lookups:
	case v.KeyframeGap != nil && *v.KeyframeGap > maxLookupKeyframeGap:
		label += "; no lookups"
	default:
		label += "; lookups until " + v.ExpiresAt.UTC().Format("2006-01-02 15:04") + " UTC"
	}
	return label + ")"
}

// probedVideoLabel is the label of v's sheet (videoLabel), its kind's
// name from what the probe found: a video file (a document) whose bytes
// pinned the gif demuxer (containerFor's, of probe.Format) is a "GIF file"
// (gifFileKind, HC2-29), whatever MIME type its sender's client gave it. v
// itself, and its record, keep the kind "document".
func probedVideoLabel(v Video, probe mediaProbe, frames int, lookups bool) string {
	if demuxer, _, _ := containerFor(probe.Format); v.Kind == "document" && demuxer == "gif" {
		v.Kind = gifFileKind
	}
	return videoLabel(v, frames, lookups)
}

// stickerLabel is the label of a video sticker's sheet of
// stickerSheetFrames frames, from its probed duration alone: "Video sticker
// (<dur>, 6 frames)", and, once the bot offers lookups of a video's frames
// (offersVideoLookups, Task 7), "; no lookups" before the closing
// parenthesis, as a sticker keeps no video to look closer at (E3).
func stickerLabel(duration float64, lookups bool) string {
	label := fmt.Sprintf("%s (%s, %d frames", videoKindNames["sticker"], videoDuration(duration), stickerSheetFrames)
	if lookups {
		label += "; no lookups"
	}
	return label + ")"
}

// offersVideoLookups reports whether the bot offers a closer look at a
// watched video's frames: whether the lookup tool is on its requests
// (view_frames, video_tool.go), which it is exactly while its video feature
// is on (R7-9, C14). Only then does a video's label say until when its
// lookups last (videoLabel), and a video sticker's that it has none
// (stickerLabel), so no label tells the model of a look it cannot take.
// A row labelled before the tool existed keeps its label as it was.
func (b *Bot) offersVideoLookups() bool { return b.videoOn() }

// videoJobQueue is one conversation's video jobs while one runs (Ruling
// 12): those waiting for it, in the order they asked (takeVideoJob), each
// told by its channel's close that the job is its own now. behind is what
// the job that runs was given to tell it that one came to wait behind it
// (waiterBehind): made when it asks with none waiting, closed and forgotten
// as the first one queues (takeConversationJob). So it is there only while
// no job has queued since it was made, and a job that takes the
// conversation over never reads an earlier holder's: with a waiter the
// earlier one's is forgotten already, and with none the queue itself goes
// (handOnConversationJob).
type videoJobQueue struct {
	waiting []chan struct{}
	behind  chan struct{}
}

// takeVideoJob waits until no other video job of conversation k's runs, then
// for one of the process's job slots (videoJobSlots), and returns the job,
// for message row row, holding both (videoJob): its work with the download
// done (workDone) frees the slot, its end the conversation. It waits on ctx:
// when ctx ends first it returns ctx's error, holding neither; once it
// holds them, ctx's end frees its slot and its temp directory at once, by
// itself (context.AfterFunc), wherever the job is; and none begins once ctx
// ended, so none begins while a shutdown waits for the bot's jobs at work
// (videoJobsAtWork), or after it stopped waiting. A waiting job holds no
// slot, so one conversation's queue never starves another's (Ruling 12: one
// video job per conversation). A conversation's job goes to its waiters in
// the order they asked (takeConversationJob). When no slot came free within
// videoSlotWait it returns errVideoBusy with a job that holds its
// conversation and no slot (heldConversation), so the video's note is
// recorded in its conversation's order before that job goes on (E4). Its
// slot is takeVideoSlot's, so it takes person's place in the video line
// first, once it holds its conversation's job: when a person's own place is
// taken it returns errVideoPlaceTaken at once, with such a job too; a sender
// chat's post waits there for the sender chats' shared place, within the
// same videoSlotWait, holding its conversation's job meanwhile, and so only
// while no other job waits behind it for that job: when one does it gives
// way (errVideoBusy when the wait runs out or it gives way, with such a job
// too, which hands the conversation on once its note is recorded).
func (b *Bot) takeVideoJob(ctx context.Context, k convKey, row uint, person videoPerson) (*videoJob, error) {
	return b.takeJob(ctx, k, row, func() (*videoJob, error) { return b.takeVideoSlot(ctx, k, row, true, person) })
}

// takeStickerJob is takeVideoJob for a video sticker: its conversation's
// job, then a slot of the stickers' own pool (stickerJobSlots), so a
// sticker never waits behind the videos that hold the video jobs' slots
// (decision 2, round 2). Its conversation's job is the conversation's one,
// shared with its videos: one conversation's media are watched and recorded
// in the order they asked (Ruling 12, E4). It takes person's place in the
// video stickers' own line first (stickerPlaces), by the video line's rule:
// errVideoPlaceTaken at once when a person's own place there is taken, and
// a wait for the sender chats' shared place there for a sender chat's
// sticker, which gives way, as a video's post does, to a job that waits
// behind it for the conversation's job, a video's or a sticker's. It takes
// none in the video line (videoPlaces), nor does a video take one in the
// stickers'.
func (b *Bot) takeStickerJob(ctx context.Context, k convKey, row uint, person videoPerson) (*videoJob, error) {
	return b.takeJob(ctx, k, row, func() (*videoJob, error) {
		return b.takeLineSlot(ctx, k, row, true, stickerPlaces, stickerJobSlots, person)
	})
}

// takeJob is takeVideoJob with its slot taken by slot (takeVideoSlot's, or
// takeLineSlot's in the stickers' line and pool) once it holds its
// conversation's job.
func (b *Bot) takeJob(ctx context.Context, k convKey, row uint, slot func() (*videoJob, error)) (*videoJob, error) {
	if err := b.takeConversationJob(ctx, k); err != nil {
		return nil, err
	}
	j, err := slot()
	switch {
	case errors.Is(err, errVideoBusy), errors.Is(err, errVideoPlaceTaken):
		return b.heldConversation(k, row), err
	case err != nil:
		b.handOnConversationJob(k)
		return nil, err
	}
	return j, nil
}

// heldConversation is a job of conversation k's, for message row row, that
// holds its conversation's job and no slot, nor a temp directory (its work
// with a download done before it began): a video, or a video sticker,
// whose wait for a slot, or for the sender chats' shared place before it,
// ran out, whose person's own place in its line was taken, or, a sender
// chat's post, that gave way at the shared place to a job waiting behind it
// (takeVideoJob, takeStickerJob). It holds no place either. Its end hands
// the conversation on, as any job's does: to the job it gave way to, once
// its own note is recorded.
func (b *Bot) heldConversation(k convKey, row uint) *videoJob {
	return &videoJob{b: b, k: k, row: row, conversation: true, done: true, slotFreed: true}
}

// takeVideoSlot waits for one of the process's job slots (videoJobSlots)
// for a video job of conversation k's, for message row row, whose
// conversation's job its caller holds, and returns the job holding the
// slot (takeVideoJob's second step): its conversation's job its own to hand
// on at its end with conversation, else its album's (prepareAlbumVideo).
// When ctx ends first it returns ctx's error, holding no slot; once it
// holds one, ctx's end frees the slot and the job's temp directory at once,
// by itself (context.AfterFunc), wherever the job is; and none begins once
// ctx ended. When no slot came free within videoSlotWait it returns
// errVideoBusy, holding none (decision 2, round 2). The waiters take the
// slots in the order they came, up to their deadlines (a channel's senders
// are served first come, first served), so a waiter whose deadline passed
// leaves its place to the next.
//
// Before it waits for the slot it takes person's place in the video line
// (videoPlaces, takeLineSlot). Its sender's own (limitKey.user) it never
// waits for: when that person's other video job waits for a slot or holds
// one, it returns errVideoPlaceTaken at once, holding nothing. A sender
// chat's post waits for one of the sender chats' shared places, first come,
// first served, on ctx and within the same videoSlotWait, which so covers
// its wait for the place and then for the slot (HC2-14): errVideoBusy when
// it runs out, at either. It waits for the place only while no job waits
// behind its caller's for conversation k's video job (waiterBehind): when
// one does, it returns errVideoBusy at once, holding nothing (batch C1 round
// 2, R2-1). Its wait for the slot, its place held, ends for no such job.
// The place is held while the job waits for the
// slot and while it holds it, and freed however that ends: with the slot
// (workDone: its render returned, its update's context ended, or a panic's
// way out ended the job), or as its wait ends with no slot, at the deadline
// or with ctx. So no place outlives its job.
func (b *Bot) takeVideoSlot(ctx context.Context, k convKey, row uint, conversation bool, person videoPerson) (*videoJob, error) {
	return b.takeLineSlot(ctx, k, row, conversation, videoPlaces, videoJobSlots, person)
}

// takeLineSlot is takeVideoSlot in the line line with a slot of the pool
// slots, the videos' (videoPlaces, videoJobSlots) or the video stickers'
// (stickerPlaces, stickerJobSlots): person's place in line first, then a
// slot (takeSlot), within one deadline for the two, videoSlotWait from now
// (the controller's ruling 1: a sender chat's post that waited for the
// shared place has only the rest of it for the slot). What it returns when
// the deadline ran out is errVideoBusy in the words of what the job waited
// for (videoLine.sharedBusy, videoLine.slotBusy). The line is told how to
// learn that a job waits behind this one for conversation k's video job,
// which its caller holds (waiterBehind): a sender chat's post that would
// wait for the shared place gives way to it (errVideoBusy,
// videoLine.gaveWay). The wait for the slot is told nothing of it.
func (b *Bot) takeLineSlot(ctx context.Context, k convKey, row uint, conversation bool, line *videoLine, slots chan struct{}, person videoPerson) (*videoJob, error) {
	deadline := time.NewTimer(videoSlotWait)
	defer deadline.Stop()
	freePlace, err := line.take(ctx, person, deadline.C, func() <-chan struct{} { return b.waiterBehind(k) })
	if err != nil {
		return nil, err
	}
	j, err := b.takeSlot(ctx, k, row, conversation, slots, freePlace, deadline.C)
	if errors.Is(err, errVideoBusy) {
		err = line.slotBusy(person)
	}
	return j, err
}

// takeSlot is takeLineSlot's second step: a slot of the pool slots, the
// video jobs' (videoJobSlots) or the video stickers' (stickerJobSlots),
// waited for on ctx until deadline fires (errVideoBusy). freePlace frees
// the place in line its caller took for the job: takeSlot frees it on its
// way out with no slot, else hands it to the job, which frees it with its
// slot (workDone).
func (b *Bot) takeSlot(ctx context.Context, k convKey, row uint, conversation bool, slots chan struct{}, freePlace func(), deadline <-chan time.Time) (*videoJob, error) {
	select {
	case slots <- struct{}{}:
	case <-ctx.Done():
		freePlace()
		return nil, ctx.Err()
	case <-deadline:
		freePlace()
		return nil, errVideoBusy
	}
	b.videoJobsAtWork.add()
	if err := ctx.Err(); err != nil {
		// Both were ready and the select took the slot, or ctx ended just
		// after: no job begins once its update ended. It was counted first,
		// so a shutdown's wait, which starts once the update's context
		// ended, either waits for it or ended before, and then it begins
		// no work.
		freePlace()
		<-slots
		b.videoJobsAtWork.done()
		return nil, err
	}
	j := &videoJob{b: b, k: k, row: row, slots: slots, freePlace: freePlace, conversation: conversation}
	j.mu.Lock()
	// F9 (scoped Task 5 r2), out of reach today. This watch frees the job's
	// place and slot the moment ctx ends (workDone), while a tool of the
	// job's that the same end kills may still be exiting: a run returns only
	// once its tool has exited (runToolCmd), and nothing here waits for
	// that. For that while the slot is free though its job's tool is not
	// gone, and a next job could take it and begin: one job more at work
	// than the slots allow (not one tool more: the dying tool keeps its
	// tool slot until it has exited, toolSlots).
	//
	// Only the process's shutdown reaches it: ctx is an update's context,
	// which is the process's (main's signal context, the one every bot is
	// started with), and nothing derives one that ends sooner for a video
	// job (an album's video items run on their album's update's context,
	// not on the one its photos' downloads are called off with,
	// uploadPhotoItems; connectionWork serves voice notes alone). And once
	// it ended no job begins, in any bot (the check above, and the select
	// before it), so no one takes the slot that was freed early.
	//
	// A later per-job cancel (a Stop or a clear that ends one video's job,
	// a deadline of a job's own) makes it reachable. It must not end the job
	// through this watch as it stands: it must free the slot only after the
	// tool has exited, as every other way out does (workDone once the
	// job's last run returned).
	j.stopWatch = context.AfterFunc(ctx, j.workDone)
	j.mu.Unlock()
	return j, nil
}

// takeConversationJob takes conversation k's video job: at once when none
// runs, else once every job that asked for it before this one has had it
// and handed it on (handOnConversationJob), oldest first, whichever wakes
// first. When ctx ends first it leaves the queue, holding nothing and
// keeping no waiter behind it waiting, and returns ctx's error; a job
// handed to it just as ctx ended it hands on at once. As it queues it tells
// the job that runs, if that one asked to be told (waiterBehind: a sender
// chat's post waiting for the shared place in its line, which then gives
// way), that one waits behind it now; its own wait has no deadline, as
// before. videoJobsMu is a leaf, held for no wait.
func (b *Bot) takeConversationJob(ctx context.Context, k convKey) error {
	b.videoJobsMu.Lock()
	q := b.videoJobs[k]
	if q == nil {
		if b.videoJobs == nil {
			b.videoJobs = make(map[convKey]*videoJobQueue)
		}
		b.videoJobs[k] = &videoJobQueue{}
		b.videoJobsMu.Unlock()
		return nil
	}
	mine := make(chan struct{})
	q.waiting = append(q.waiting, mine)
	if q.behind != nil { // the job that runs is told that one waits behind it, once
		close(q.behind)
		q.behind = nil
	}
	b.videoJobsMu.Unlock()
	select {
	case <-mine:
		return nil
	case <-ctx.Done():
	}
	b.videoJobsMu.Lock()
	i := slices.Index(q.waiting, mine)
	if i >= 0 {
		q.waiting = slices.Delete(q.waiting, i, i+1)
	}
	b.videoJobsMu.Unlock()
	if i < 0 {
		b.handOnConversationJob(k) // handed to it as its context ended
	}
	return ctx.Err()
}

// waiterBehind is, for the job that holds conversation k's video job, what
// is closed once a job waits behind it for that job: any waiter of
// takeConversationJob's for k in this bot (a video, a video sticker, an
// album with a video). It is closed already when one waits now, and nil,
// which never tells, when no job of k's runs. A sender chat's post that
// would wait for the shared place in its line asks for it, and stops
// waiting when it is closed (videoLine.takeShared; batch C1 round 2, R2-1).
// One holder's askings get the same channel while none has queued (an
// album's items, one after another), and a later holder never an earlier
// one's (videoJobQueue). Another bot's conversation of the same chat is
// another queue. videoJobsMu is a leaf here too: the line's lock is never
// held with it.
func (b *Bot) waiterBehind(k convKey) <-chan struct{} {
	b.videoJobsMu.Lock()
	defer b.videoJobsMu.Unlock()
	q := b.videoJobs[k]
	switch {
	case q == nil:
		return nil
	case len(q.waiting) > 0:
		closed := make(chan struct{})
		close(closed)
		return closed
	case q.behind == nil:
		q.behind = make(chan struct{})
	}
	return q.behind
}

// handOnConversationJob ends the running video job of conversation k's: the
// job goes to the oldest waiter, if there is one (takeConversationJob).
func (b *Bot) handOnConversationJob(k convKey) {
	b.videoJobsMu.Lock()
	defer b.videoJobsMu.Unlock()
	q := b.videoJobs[k]
	switch {
	case q == nil:
		return
	case len(q.waiting) == 0:
		delete(b.videoJobs, k)
		return
	}
	next := q.waiting[0]
	q.waiting = q.waiting[1:]
	close(next)
}

// videoPrep is what preparing a video came to: its sheet's upload, with its
// label and the video saved for its lookups, or a note when it was not
// watched. An item gets one or the other, never both. stopped is why a
// preparation that stopped did (its ok false): errItemDeleted, its item's
// message deleted; errPhotoCleared, its row cleared, deleted whole or its
// connection disabled; or its update's context's error.
type videoPrep struct {
	sheet, label, note string
	video              Video
	stopped            error
}

// prepareVideo prepares video w of message row, stored aside at its
// arrival (its own message the item), for its turn, and reports whether it
// is still wanted: false when its message was deleted or cleared, or its
// update ended, on the way (no note then, nor anything kept). In order:
//
//  1. A video Telegram says is over the download limit (with no smaller
//     quality of it within the limit: smallerQuality), or longer than
//     max_duration_seconds, is not asked for: a note, and no job.
//  2. It waits for its conversation's earlier video job, then for a job
//     slot (takeVideoJob). One that waited videoSlotWait for the slot is
//     not watched, as the bot was busy: a note, and nothing downloaded. So
//     is one whose sender's own place in the video line (videoPlaces) is
//     taken, at once, with no wait: its sender's other video waits for a
//     slot or holds one. A sender chat's post waits for the sender chats'
//     shared place first, out of the same videoSlotWait, and is busy when
//     that runs out, there or at the slot; and busy at once, at the place,
//     when another job of its conversation's waits behind it or comes to:
//     it gives way, so its conversation's next video or sticker is not held
//     up by its wait. Its log line says what it waited for, or that it gave
//     way and after how long. A video sticker's place is in the stickers' own line,
//     by the same rules (takeStickerJob): one refused there gets the same
//     note, and is then answered from its emoji as always.
//  3. Then watchVideo, with the typing indicator on; its work with the
//     download is done once it returns, if not before (workDone).
//
// It returns the job, still holding its conversation, for the caller to
// end once the record write ended (E4), nil for none; on its way out
// otherwise (a panic) it ends the job itself.
func (b *Bot) prepareVideo(ctx context.Context, row Message, w watchable, to replyTarget) (_ videoPrep, _ *videoJob, ok bool) {
	if prep, refused := b.notAskedFor(row, w); refused {
		return prep, nil, true
	}
	// row.UserID is its sender as its arrival stored it: senderOf's id, its
	// limits' key (limitKey.user); w.SenderChat, whether a sender chat
	// posted it. A video sticker's too: its line has the same rule.
	person := videoPerson{id: row.UserID, senderChat: w.SenderChat}
	var job *videoJob
	var err error
	if w.Kind == "sticker" {
		job, err = b.takeStickerJob(ctx, row.conv(), row.ID, person)
	} else {
		job, err = b.takeVideoJob(ctx, row.conv(), row.ID, person)
	}
	switch {
	case errors.Is(err, errVideoPlaceTaken), errors.Is(err, errVideoBusy):
		b.notWatched(row, err.Error()) // what it waited for, or whose place was taken
		return videoPrep{note: videoNote(w.noteKind(), float64(w.Duration), w.noteSize(w.FileSize), videoBusy)}, job, true
	case err != nil:
		InfoLogger.Printf("[%s] video message %d in chat %v not watched: its update ended while it waited for its job", b.config.ID, row.ID, row.conv())
		return videoPrep{stopped: err}, nil, false
	}
	handed := false
	defer func() {
		if !handed {
			job.end()
		}
	}()
	var prep videoPrep
	_, _ = b.withTyping(ctx, to, func() (string, error) {
		defer job.workDone() // whichever way the job went, the download is done with
		prep, ok = b.watchVideo(ctx, job, row, row.TelegramMessageID, w)
		return "", nil
	})
	handed = true
	return prep, job, ok
}

// notAskedFor is the note on video w of message row, and true, when it is
// never asked for: Telegram says it is over the download limit (a video
// sticker's own, maxStickerDownloadBytes, for one; for a video watched from
// a smaller quality, that quality's size: smallerQuality), or longer than
// max_duration_seconds. Neither its job nor its download is begun. Its note,
// as every note on a video, gives the size noteSize says.
func (b *Bot) notAskedFor(row Message, w watchable) (videoPrep, bool) {
	limit := b.video.MaxDurationSeconds
	switch {
	case w.Kind == "sticker" && w.FileSize > maxStickerDownloadBytes:
		b.notWatched(row, "Telegram's size is over the sticker download limit")
		return videoPrep{note: videoNote(w.noteKind(), float64(w.Duration), w.noteSize(w.FileSize), stickerTooLarge)}, true
	case w.FileSize > maxVideoDownloadBytes:
		b.notWatched(row, "Telegram's size is over the download limit")
		return videoPrep{note: videoNote(w.noteKind(), float64(w.Duration), w.noteSize(w.FileSize), videoTooLarge)}, true
	case w.Duration > limit:
		b.notWatched(row, "Telegram's duration is over the limit")
		return videoPrep{note: videoNote(w.noteKind(), float64(w.Duration), w.noteSize(w.FileSize), videoTooLong(limit))}, true
	}
	return videoPrep{}, false
}

// notWatched logs, by row alone, why video message row gets a note: cause
// is the bot's own words, never the note's.
func (b *Bot) notWatched(row Message, cause string) {
	InfoLogger.Printf("[%s] video message %d in chat %v not watched: %s", b.config.ID, row.ID, row.conv(), cause)
}

// videoStopped reports why, and logs, by row alone, video item item of
// message row (a single video's own message; an album's item) is no longer
// wanted at step at (mediaItemLive, the row read from the database): its
// message deleted (errItemDeleted, tested first, as it wraps
// errPhotoCleared), or the row cleared, deleted whole or its connection
// disabled (errPhotoCleared); nil while it is wanted. Its work then stops:
// no note, no retry.
func (b *Bot) videoStopped(row Message, item int, at string) error {
	err := b.mediaItemLive(row, item, beforeUpload)
	if err == nil {
		return nil
	}
	what := "cleared"
	if errors.Is(err, errItemDeleted) {
		what = "deleted"
	}
	InfoLogger.Printf("[%s] video message %d in chat %v not watched: it was %s %s", b.config.ID, row.ID, row.conv(), what, at)
	return err
}

// watchVideo is prepareVideo's job, holding its conversation's job and a
// slot, for video item item of message row (row's own message, or an
// album's item: its own message throughout, prepareAlbumVideo). Its message
// is checked before the download, after it, after the
// probe (before the save), after the save and the link, and after the
// render, before the upload (videoStopped). It downloads the file, bounded
// at maxVideoDownloadBytes, into a temp directory of its own (outside
// data/, mode 0700, extensionless; removed once the render returned, or on
// any way out before: job.workDone), probes it (probeMedia, by its kind),
// checks the probed duration, saves it (saveVideo, no lock held) and links
// it to row at once (linkVideoToMessage), renders its sheet over [0,
// duration] and uploads that as a photo's upload is (uploadItemImage). A
// refusal is a note: "could not be decoded" for media the bot's checks or a
// render refused, "could not be processed" for anything else, worded so as
// it may be transient, the sandbox's refusal among them, for that file
// alone. A video saved and then not watched, or stopped, is deleted again
// (dropVideos); none is kept but with its sheet. Its update's context
// ended stops it, with no note, at whichever step it is. A preparation that
// stopped says why (videoPrep.stopped).
func (b *Bot) watchVideo(ctx context.Context, job *videoJob, row Message, item int, w watchable) (videoPrep, bool) {
	noted := func(duration float64, size int64, reason, cause string) (videoPrep, bool) {
		b.notWatched(row, cause)
		return videoPrep{note: videoNote(w.noteKind(), duration, size, reason)}, true
	}
	ended := func(during string) (videoPrep, bool) {
		InfoLogger.Printf("[%s] video message %d in chat %v not watched: its update ended during its %s", b.config.ID, row.ID, row.conv(), during)
		return videoPrep{stopped: ctx.Err()}, false
	}
	if err := b.videoStopped(row, item, "before its download"); err != nil {
		return videoPrep{stopped: err}, false
	}
	if w.Original > 0 { // its sizes alone, as Telegram gives them
		InfoLogger.Printf("[%s] video message %d in chat %v is watched from a smaller quality of it, of %d bytes: the video itself, of %d bytes, is over the download limit",
			b.config.ID, row.ID, row.conv(), w.FileSize, w.Original)
	}
	switch err := job.makeDir(); {
	case ctx.Err() != nil:
		return ended("download")
	case err != nil:
		return noted(float64(w.Duration), w.noteSize(w.FileSize), videoFailed, "its temp directory: "+err.Error())
	}
	limit, tooLarge := b.downloadLimit(w.Kind)
	data, err := b.downloadTelegramFileUpTo(ctx, w.FileID, limit)
	switch {
	case ctx.Err() != nil:
		return ended("download")
	case errors.Is(err, errTooLarge):
		return noted(float64(w.Duration), w.noteSize(w.FileSize), tooLarge, "its download is over the limit")
	case err != nil:
		return noted(float64(w.Duration), w.noteSize(w.FileSize), videoFailed, "its download failed: "+loggedError(err))
	}
	size := int64(len(data))
	if err := b.videoStopped(row, item, "during its download"); err != nil {
		return videoPrep{stopped: err}, false
	}
	path, err := job.writeDownload(data)
	switch {
	case ctx.Err() != nil:
		return ended("download")
	case err != nil:
		return noted(float64(w.Duration), w.noteSize(size), videoFailed, "writing its download: "+err.Error())
	}
	probe, err := videoProbe(ctx, path, w.Kind)
	switch {
	case ctx.Err() != nil:
		return ended("probe")
	case errors.Is(err, errUnsupportedMedia):
		return noted(float64(w.Duration), w.noteSize(size), videoUndecodable, "the probe refused it: "+err.Error())
	case errors.Is(err, errSandboxRefused):
		// For this file alone: a tool can forge the helper's exit status, so
		// it never turns video off or backs off for the bot (Ruling 21).
		return noted(float64(w.Duration), w.noteSize(size), videoFailed, "the sandbox refused its probe")
	case err != nil:
		return noted(float64(w.Duration), w.noteSize(size), videoFailed, "its probe failed: "+err.Error())
	case math.Round(probe.Duration) > float64(b.video.MaxDurationSeconds):
		return noted(probe.Duration, w.noteSize(size), videoTooLong(b.video.MaxDurationSeconds), "its probed duration is over the limit")
	}
	if err := b.videoStopped(row, item, "during its probe"); err != nil {
		return videoPrep{stopped: err}, false // never saved
	}
	if w.Kind == "sticker" {
		return b.stickerSheet(ctx, job, row, item, w, path, size, probe)
	}
	return b.keepVideo(ctx, job, row, item, w, path, data, probe)
}

// downloadLimit is the most a video job of kind downloads, with the reason
// a note on one over it gives: a video sticker's own bound
// (maxStickerDownloadBytes), or getFile's (maxVideoDownloadBytes), within
// the bot's media budget.
func (b *Bot) downloadLimit(kind string) (int64, string) {
	if kind == "sticker" {
		return maxStickerDownloadBytes, stickerTooLarge
	}
	return min(b.media.downloadBytes, maxVideoDownloadBytes), videoTooLarge
}

// stickerSheet is watchVideo for a video sticker once it is probed: its
// sheet of stickerSheetFrames frames over its whole length, at most
// stickerSheetEdge px, its alpha kept on Linux (the probe's HasAlpha:
// libvpx, under the sticker's memory cap; elsewhere dropped, alphaDecoder),
// rendered within stickerSheetTimeout and uploaded as a video's is
// (sheetOf), with its label (stickerLabel). No video of it is kept, so
// there is nothing to save, link or drop again.
func (b *Bot) stickerSheet(ctx context.Context, job *videoJob, row Message, item int, w watchable, path string, size int64, probe mediaProbe) (videoPrep, bool) {
	sheet, err := b.sheetOf(ctx, job, row, item, path, probe, sheetSize{frames: stickerSheetFrames, maxEdge: stickerSheetEdge, timeout: stickerSheetTimeout})
	if err == nil {
		return videoPrep{sheet: sheet, label: stickerLabel(probe.Duration, b.offersVideoLookups())}, true
	}
	return b.sheetFailed(ctx, row, w, probe.Duration, size, err)
}

// keepVideo is watchVideo once the video is probed: it scans its keyframes
// for its longest keyframe gap (keyframeGapOf; HC2-9), saves it, as item's,
// links it to row at once (which must stand for the item: an album's row
// lists it from its arrival, recordAlbumItem), and renders and uploads its
// sheet. Every way out but the sheet's deletes the video again.
func (b *Bot) keepVideo(ctx context.Context, job *videoJob, row Message, item int, w watchable, path string, data []byte, probe mediaProbe) (videoPrep, bool) {
	size := int64(len(data))
	probe.KeyframeGap = b.keyframeGapOf(ctx, row, path, probe) // before the save: its record is stored with it
	v, err := b.saveVideo(row.conv(), item, w.Kind, data, probe)
	switch {
	case errors.Is(err, errItemDeleted):
		InfoLogger.Printf("[%s] video message %d in chat %v not watched: it was deleted as it was saved: %v", b.config.ID, row.ID, row.conv(), err)
		return videoPrep{stopped: errItemDeleted}, false
	case err != nil:
		b.notWatched(row, "its save failed: "+err.Error())
		return videoPrep{note: videoNote(w.noteKind(), probe.Duration, w.noteSize(size), videoFailed)}, true
	}
	drop := func(why string) { b.dropVideos([]Video{v}, why) }
	if err := b.linkVideoToMessage(v.ID, row.ID); err != nil {
		drop("its link failed")
		if errors.Is(err, errRowLacksItem) {
			ErrorLogger.Printf("[%s] video %d of message row %d: the row does not stand for its message, a writer's bug: the video is dropped", b.config.ID, v.ID, row.ID)
		}
		if stopped := b.videoStopped(row, item, "as it was linked"); stopped != nil {
			return videoPrep{stopped: stopped}, false
		}
		b.notWatched(row, "its link failed: "+err.Error())
		return videoPrep{note: videoNote(w.noteKind(), probe.Duration, w.noteSize(size), videoFailed)}, true
	}
	if err := b.videoStopped(row, item, "as it was saved"); err != nil {
		drop("its message was deleted or cleared as it was saved")
		return videoPrep{stopped: err}, false
	}
	sheet, err := b.sheetOf(ctx, job, row, item, path, probe, sheetSize{frames: b.video.SheetFrames, maxEdge: maxImageEdge, timeout: sheetTimeout})
	if err == nil {
		return videoPrep{sheet: sheet, label: probedVideoLabel(v, probe, b.video.SheetFrames, b.offersVideoLookups()), video: v}, true
	}
	drop("its sheet was not sent")
	return b.sheetFailed(ctx, row, w, probe.Duration, size, err)
}

// sheetFailed is what a video's preparation came to when its sheet was not
// sent (sheetOf's err): stopped when its item was no longer wanted
// (errPhotoCleared, or errItemDeleted, its videoPrep.stopped) or its
// update ended; else a note, "could not be decoded" for a render that found
// nothing to show, "could not be processed" for any other failure.
func (b *Bot) sheetFailed(ctx context.Context, row Message, w watchable, duration float64, size int64, err error) (videoPrep, bool) {
	switch {
	case errors.Is(err, errPhotoCleared):
		return videoPrep{stopped: err}, false
	case ctx.Err() != nil:
		return videoPrep{stopped: ctx.Err()}, false
	case errors.Is(err, errUnsupportedMedia):
		b.notWatched(row, "its render found nothing to show: "+err.Error())
		return videoPrep{note: videoNote(w.noteKind(), duration, w.noteSize(size), videoUndecodable)}, true
	}
	b.notWatched(row, "its sheet failed: "+loggedError(err)) // its upload's error quotes the Files API's answer
	return videoPrep{note: videoNote(w.noteKind(), duration, w.noteSize(size), videoFailed)}, true
}

// sheetSize is how a job's sheet is rendered (sheetOf): its frames, its
// long edge at most maxEdge, within timeout.
type sheetSize struct {
	frames, maxEdge int
	timeout         time.Duration
}

// stickerSheetTimeout bounds a video sticker's render (stickerSheet), where
// a video's has sheetTimeout: its job holds the process's one sticker slot
// (maxStickerJobs), and a sticker within the bot's bounds (512 KB, 512 px)
// renders well within it, so a crafted one holds the slot for this long at
// most, not a video's minute (blind Task 6 r2 #3, scoped F6). Measured on
// 2 CPUs (round 3): Telegram's shape in 0.1 s; the costliest within the
// cap, 7,000 frames at 1,000 fps, in 1.7 s alone and 3.9 s beside two
// renders of a 10-minute 1080p video. Its probe keeps probeTimeout, its
// download the media budget's. A variable, so tests can shorten it.
var stickerSheetTimeout = 15 * time.Second

// sheetOf renders the sheet of the probed video at path (renderSheet over
// [0, its duration], size.frames frames, sized by the rule every image the
// bot builds keeps, its long edge at most size.maxEdge, within
// size.timeout: a video's sheet_frames, maxImageEdge and sheetTimeout, a
// sticker's stickerSheetFrames, stickerSheetEdge and stickerSheetTimeout)
// and uploads it as a photo of item item of row is, within the bot's
// limit on such uploads (uploadLimited, HC2-23), once its message is
// checked again after the render, and again after a wait for the limit:
// errItemDeleted or errPhotoCleared when it is no longer wanted then. A
// render past its timeout is a failure (sheetFailed: "could not be
// processed"), and so is a wait for the limit that runs out, or an album
// item's try for it, with no wait, that finds none free (the job's
// noUploadWait, prepareAlbumVideo): either is the job's uploadWaitRanOut,
// and a failed upload or its update's end is not. The job's
// work with the download is done once the render returned, whatever it
// returned (workDone): the download goes, and the slot frees, before the
// check, the wait and the upload, which need the JPEG alone (E1).
func (b *Bot) sheetOf(ctx context.Context, job *videoJob, row Message, item int, path string, probe mediaProbe, size sheetSize) (string, error) {
	render, cancel := context.WithTimeout(ctx, size.timeout)
	jpeg, _, err := videoSheet(render, path, probe, sheetSpec{
		Start: 0, End: probe.Duration, Frames: size.frames, MaxEdge: size.maxEdge, FontFile: b.video.FontFile,
	})
	cancel()
	job.workDone()
	if err != nil {
		return "", err
	}
	fileID, err := b.uploadLimited(ctx, row, item, jpeg, job.noUploadWait, func() error { return b.videoStopped(row, item, "before its sheet was sent") })
	job.uploadWaitRanOut = errors.Is(err, errSheetUploadWait)
	return fileID, err
}

// handleVideoMessage answers video w, a single message's (Task 5), stored
// aside at its arrival as row, as a photo is answered (handlePhotoMessage):
// its sheet and label, or its note, are recorded on row (recordWatched),
// and its turn runs as a committed media turn (answerMedia), once the
// conversation's next video may go on.
func (b *Bot) handleVideoMessage(ctx context.Context, w watchable, row Message, to replyTarget, req turnRequest) {
	if kept, ok := b.recordWatched(ctx, w, row, to, "video"); ok {
		b.answerMedia(ctx, kept, to, req, "video")
	}
}

// handleVideoSticker answers video sticker w (Task 6), stored aside at its
// arrival as row, as every sticker is answered (runStickerTurn: its emoji
// text, respond_with_emojis and its fallbacks), once its sheet and label,
// or its note, are recorded on row (recordWatched), before its turn as a
// video's are: its turn reads the row as stored (joinMedia). One whose
// preparation stopped (deleted, cleared, its update ended), or whose record
// is not written, is not answered.
func (b *Bot) handleVideoSticker(ctx context.Context, w watchable, row Message, to replyTarget, message *models.Message) {
	if kept, ok := b.recordWatched(ctx, w, row, to, "sticker"); ok {
		b.runStickerTurn(ctx, to, kept, message)
	}
}

// recordWatched prepares watchable w of a single message, a video or a
// video sticker, stored aside at its arrival as row (prepareVideo), and
// records what it came to on row (recordMediaRow, the single message's
// compare-and-set): its sheet and label, or its note. Its video job holds
// its conversation until the record write ended, written or not, then
// hands it on (E4), so the conversation's videos are recorded in the order
// they took their jobs. It returns the row as kept; false when nothing of
// it is left to answer: its preparation stopped (deleted, cleared, its
// update ended), or its record was not written, which loses its saved
// video and its upload. what names the media in its logs.
func (b *Bot) recordWatched(ctx context.Context, w watchable, row Message, to replyTarget, what string) (Message, bool) {
	if b.connectionDropped(to, what) {
		return Message{}, false
	}
	started := b.guardedNow() // its sheet's upload expires no sooner than counted from now
	prep, job, ok := b.prepareVideo(ctx, row, w, to)
	defer job.end()
	if !ok {
		return Message{}, false
	}
	var rec mediaRecord // its caption and own message are its row's, as the record write reads them
	if prep.sheet != "" {
		rec.images, rec.items, rec.labels = []string{prep.sheet}, []int{row.TelegramMessageID}, []string{prep.label}
		rec.expire = b.uploadsExpireAt(started)
	} else {
		rec.notes = []MediaNote{{TelegramMessageID: row.TelegramMessageID, Note: prep.note}}
	}
	kept, ok := b.recordMediaRow(ctx, row, rec, to, what)
	job.end() // the record write ended: the conversation's next video goes on
	if !ok {
		if prep.video.ID != 0 {
			b.dropVideos([]Video{prep.video}, "its message's record was not written")
		}
		return Message{}, false
	}
	return kept, true
}

// albumVideo is album item msg's video the bot watches (video Task 6): its
// video feature is on, and msg, an album's item, is a watchable video, GIF
// or video file. A video sticker is never one: an album groups photos,
// videos, documents or audio files (the Bot API's sendMediaGroup), a
// document only with documents. With video off, an album buffers photos
// alone, as it always did.
func (b *Bot) albumVideo(msg *models.Message) (watchable, bool) {
	w, ok := b.watched(msg)
	return w, ok && msg.MediaGroupID != "" && w.Kind != "sticker"
}

// albumPicture is what an album's video item came to (prepareAlbumVideo):
// its picture's upload with its label, and its video, saved and linked to
// the album's row, when it was watched.
type albumPicture struct {
	fileID, label string
	video         Video
}

// albumVideoItems is what an album's video items share as they are
// prepared, one at a time, in item order (uploadPhotoItems,
// prepareAlbumVideo).
type albumVideoItems struct {
	// paid: the album's own admission paid for its first video item (the
	// album has no photo), which takes no message of its own: the first
	// video item that goes on, past its live check (prepareAlbumVideo).
	paid bool
	// busy: an item's wait for a video job slot ran out (videoSlotWait: a
	// sender chat's post's wait for the shared place in the video line
	// comes out of it), its sender's own place in the video line was taken
	// (videoPlaces), or, a sender chat's album's, it gave way at the shared
	// place to a job waiting behind its album: every item after it is busy
	// at once.
	busy bool
	// uploadWaitRanOut: an item's sheet's wait for one of the bot's upload
	// tokens ran out (errSheetUploadWait; not its upload failing, nor its
	// update ending): every item after it still takes its slot and is
	// rendered, but its sheet only tries for a token, with no wait, and is
	// "could not be processed" when none is free (batch D2's ruling 4). A
	// token found free later does not clear it.
	uploadWaitRanOut bool
}

// prepareAlbumVideo prepares video w of item item of album row row
// (decision 1: every video item has a picture). The album holds its
// conversation's video job (handleMediaItems), so the item takes a slot
// alone (takeVideoSlot), freed once its render returned (workDone). It is
// watched as a single video is (watchVideo), its own message the item
// throughout: its sheet, labelled as a single video's is (videoLabel). One
// the bot does not watch (too large or too long by Telegram's numbers, so
// never asked for, a format it refuses, or a failure: the reasons and
// words of a single video's note) gets its not-watched picture
// (notWatchedPicture), with the note as its label. errItemDeleted: the item
// was deleted on the way, and leaves the album as a deleted photo does;
// errPhotoCleared: the album was cleared, deleted whole or its connection
// disabled; its update's context's error: it ended. Any other error (its
// picture's upload failed) fails the album as a photo's does. Nothing
// cancels the item's job but its update's context (no per-item
// cancellation: scoped Task 5 r2 F9 stays out of reach).
//
// An item's sheet waits for the bot's limit on such uploads as a single
// video's does (uploadLimited, HC2-23), until one item's sheet's wait runs
// out (errSheetUploadWait): from then on every later video item of the
// album still takes its slot and is rendered, but its sheet only tries for
// a token, with no wait (av.uploadWaitRanOut, the job's noUploadWait; batch
// D2's ruling 4), and is "could not be processed" when none is free. While
// other sheets of the bot wait, a token given back goes to them first (a
// full channel hands the freed place to a waiting send), so such a try
// seldom finds one free then, and the item's slot, download and render go
// to a sheet that is not sent (blind D2's F3: the shape ruling 4 chose). So
// an album's sheets wait out sheetUploadWait once at most, not once for each
// item. Only a wait that runs out counts, not a failed upload nor its
// update's end; and a wait that ends with a token is not counted, so while
// the bot's uploads are slow but still end, each item's sheet may still
// wait up to sheetUploadWait. One whose sheet is not sent, its wait run out
// or no token free, or its upload failed, is labelled "could not be
// processed", as a single video's note says (sheetFailed), and gets its
// not-watched picture, whose upload is outside the limit and never waits
// (notWatchedPicture; batch D2's ruling 3).
// Past its render, an item so holds its album's conversation's video job
// for up to 7 minutes: its sheet's wait and upload (sheetUploadWait and
// photoUploadTimeout, 2 minutes each), its picture's download (the media
// budget's downloadTimeout, a minute) and its picture's upload (2
// minutes). That is for each video item: an album of N of them holds the
// job for N items' waits for a slot, renders and those minutes.
//
// Its picture's upload fails only where a photo's would (uploadItemImage:
// the bot's own Files API, or the upload's journal entry, failing it), and
// the album then fails, as one whose photo did not upload: under the same
// condition the album's photos fail, and fail it, by the rule older than
// video watching, so an album fails on a video's picture as it would for a
// photo (batch D2's ruling 5).
//
// The item is one message to its sender's limits, as a single video is
// (decision 1, round 2), unless it is the one the album's own admission
// paid for (av.paid, uploadPhotoItems): taken by key, before anything of
// it is fetched, as an edit takes one (albumItemToken: no ban, no
// notice). Over the limit, it is not watched, nor its file asked for: its
// not-watched picture, labelled "rate limit reached". An item a deletion
// or a clear took already costs nothing, as a message gone on arrival
// does; and what the admission paid for is used up only once its item
// goes on, so a first video item deleted before its turn leaves it to the
// next (round 3, P; scoped Task 6 r2 F5).
//
// One whose wait for a slot ran out (videoSlotWait, decision 2) is not
// watched either, as the bot was busy: its not-watched picture, so
// labelled; and then every video item after it in the album is busy at
// once (av.busy), never waiting for a slot, so an album waits out one
// deadline, not one for each item (round 3, A). Those never wait, so they
// are not charged: only the item that waited took its message. One of
// them Telegram says is too large or too long keeps that reason, as it
// would never wait.
//
// An item takes its sender's place in the video line (videoPlaces, by
// key.user; for a sender chat's post, w.SenderChat, one of the sender
// chats' shared places) as it asks for its slot (takeVideoSlot), and frees
// it with the slot, so the album's items never stand in each other's way.
// One whose sender's own place is taken, by that sender's video elsewhere
// that waits for a slot or is being watched, is busy at once, with no wait:
// its not-watched picture, so labelled, and the album's later items busy at
// once, as after an item whose wait ran out. It asked for its place, so it
// is charged as such an item is. A sender chat's album's item waits for the
// shared place instead, each item with a deadline of its own, behind every
// other group's and channel's post that asked before it: another chat's
// post that came while one item was watched takes the place before the
// album's next item (HC2-14). One whose deadline runs out there is busy as
// one whose wait for the slot ran out, the album's later items with it. And
// an item waits there only while no job waits behind its album for the
// conversation's video job, which the album holds: when one comes, or one
// waits already as the item finds the place taken, the item gives way and
// is busy at once, the album's later items with it, at no message, so the
// album goes on to its answer and the job behind it is served (batch C1
// round 2, R2-1).
func (b *Bot) prepareAlbumVideo(ctx context.Context, row Message, item *models.Message, w watchable, key limitKey, av *albumVideoItems) (albumPicture, error) {
	if err := b.mediaItemLive(row, item.ID, beforeFetch); err != nil {
		return albumPicture{}, err // gone before its turn: it costs nothing, and what the admission paid goes to the next item
	}
	var prep videoPrep
	refused := false
	paid := av.paid
	av.paid = false // used up: this item goes on (round 3, P)
	switch {
	case av.busy:
		if prep, refused = b.notAskedFor(row, w); !refused {
			InfoLogger.Printf("[%s] video item %d of album row %d in chat %v not watched: an earlier item of its album was not watched, as the bot was busy",
				b.config.ID, item.ID, row.ID, row.conv())
			prep, refused = videoPrep{note: videoNote(w.noteKind(), float64(w.Duration), w.noteSize(w.FileSize), videoBusy)}, true
		}
	case !paid:
		if !b.albumItemToken(key) {
			InfoLogger.Printf("[%s] video item %d of album row %d in chat %v not watched: over its sender's rate limit",
				b.config.ID, item.ID, row.ID, row.conv())
			prep, refused = videoPrep{note: videoNote(w.noteKind(), float64(w.Duration), w.noteSize(w.FileSize), videoRateLimited)}, true
		}
	}
	if !refused {
		prep, refused = b.notAskedFor(row, w)
	}
	if !refused {
		job, err := b.takeVideoSlot(ctx, row.conv(), row.ID, false, videoPerson{id: key.user, senderChat: w.SenderChat})
		switch {
		case errors.Is(err, errVideoPlaceTaken), errors.Is(err, errVideoBusy):
			// err says what it waited for, or whose place was taken
			InfoLogger.Printf("[%s] video item %d of album row %d in chat %v not watched: %v",
				b.config.ID, item.ID, row.ID, row.conv(), err)
			prep = videoPrep{note: videoNote(w.noteKind(), float64(w.Duration), w.noteSize(w.FileSize), videoBusy)}
			av.busy = true // the album's next items are busy at once
		case err != nil:
			InfoLogger.Printf("[%s] video item %d of album row %d in chat %v not watched: its update ended while it waited for its place in line or a slot",
				b.config.ID, item.ID, row.ID, row.conv())
			return albumPicture{}, err
		default:
			job.noUploadWait = av.uploadWaitRanOut // its sheet only tries for a token (batch D2's ruling 4)
			var ok bool
			func() {
				defer job.end() // whichever way the job went, the download is done with
				prep, ok = b.watchVideo(ctx, job, row, item.ID, w)
			}()
			if job.uploadWaitRanOut {
				av.uploadWaitRanOut = true // the album's later items' sheets only try for a token
			}
			if !ok {
				return albumPicture{}, prep.stopped
			}
		}
	}
	if prep.sheet != "" {
		return albumPicture{fileID: prep.sheet, label: prep.label, video: prep.video}, nil
	}
	fileID, err := b.notWatchedPicture(ctx, row, item)
	return albumPicture{fileID: fileID, label: prep.note}, err
}

// previewDownloadBytes bounds the download of a video's preview frame
// (notWatchedPicture): Telegram's documented bound for a thumbnail, "less
// than 200 kB" (the Bot API's thumbnail parameters), read as 200,000 bytes,
// the stricter reading.
const previewDownloadBytes = 200_000

// previewEdge is the most a preview frame may measure on either side, the
// Bot API's own: "A thumbnail's width and height should not exceed 320."
// It is within the sizing rule of every image the bot sends the model
// (fitImageSize to maxImageEdge leaves it as it is).
const previewEdge = 320

// previewMaxScans is the most scans a preview frame may have: a baseline
// JPEG's one, or one for each of its three components when they are not
// interleaved.
const previewMaxScans = 3

// previewQuality is the quality of a preview frame's re-encode (previewOf).
const previewQuality = 85

// notWatchedPicture uploads the picture of album item item, a video the bot
// did not watch (decision 1), through the photo path's live checks
// (mediaItemLive before its download, beforeFetch, and before its upload,
// beforeUpload, asked again as its upload's journal entry is written) and
// its upload (uploadItemImage), asked its update's end (ctx) with that
// check, and never within the limit on the bot's sheet uploads
// (uploadLimited; batch D2's ruling 3, which took these pictures out of
// it): Telegram's preview frame of it (its thumbnail), re-encoded
// (previewFrame), or, with none, or one whose download fails or that is no
// baseline JPEG of at most previewEdge px a side, the bot's own
// placeholder, which says nothing: the label says what it is.
// errItemDeleted or errPhotoCleared when the item, or its album, is no
// longer wanted. Its ctx is its update's (prepareAlbumVideo's), not the
// album's downloads' context a photo's upload asks (uploadPhotoFromItem),
// which the album's failure ends: so a picture whose item had begun when
// its album failed is still uploaded, and deleted again with the album's
// other uploads (uploadPhotoItems). A preview frame is at most
// previewDownloadBytes (200 kB) and the placeholder under 1 kB (553 bytes),
// and an album's video items are prepared one at a time, so outside the
// limit the uploads in flight grow by at most one for each album being
// prepared. So an item whose sheet's wait for the limit ran out, or whose
// sheet's upload failed, gets its picture with no second wait, and no sheet
// waits behind an album's picture.
func (b *Bot) notWatchedPicture(ctx context.Context, row Message, item *models.Message) (string, error) {
	if err := b.mediaItemLive(row, item.ID, beforeFetch); err != nil {
		return "", err
	}
	data := b.previewFrame(ctx, row, item)
	live := func() error {
		if err := b.mediaItemLive(row, item.ID, beforeUpload); err != nil {
			return err
		}
		return ctx.Err()
	}
	if err := live(); err != nil {
		return "", err
	}
	return b.uploadItemImage(ctx, row, item.ID, data, live)
}

// previewFrame is album item item's preview frame, its video's thumbnail
// as Telegram gives it (a sender's document may carry one of its own), when
// it downloads within previewDownloadBytes and passes previewOf's checks,
// re-encoded there: never its bytes as downloaded. Else it is the
// placeholder (placeholderJPEG), its cause logged by the row and the item
// alone.
func (b *Bot) previewFrame(ctx context.Context, row Message, item *models.Message) []byte {
	thumb := videoThumbnail(item)
	if thumb == nil {
		return placeholderJPEG()
	}
	data, err := b.downloadTelegramFileUpTo(ctx, thumb.FileID, previewDownloadBytes)
	if err == nil {
		data, err = previewOf(data)
	}
	if err != nil {
		InfoLogger.Printf("[%s] video item %d of album row %d in chat %v: its preview frame is not used (%s): the placeholder instead",
			b.config.ID, item.ID, row.ID, row.conv(), loggedError(err))
		return placeholderJPEG()
	}
	return data
}

// videoThumbnail is msg's video's thumbnail, Telegram's preview frame of it
// (optional in the Bot API), or nil.
func videoThumbnail(msg *models.Message) *models.PhotoSize {
	switch {
	case msg.Video != nil:
		return msg.Video.Thumbnail
	case msg.Animation != nil:
		return msg.Animation.Thumbnail
	case msg.VideoNote != nil:
		return msg.VideoNote.Thumbnail
	case msg.Document != nil:
		return msg.Document.Thumbnail
	}
	return nil
}

// errPreviewRefused is a preview frame the bot does not send on.
var errPreviewRefused = errors.New("not a baseline JPEG of at most 320 px a side")

// previewOf is data, a preview frame as downloaded, re-encoded: a baseline
// JPEG of its pixels alone (YCbCr, or one gray component for a gray one, as
// the placeholder is), so nothing else of the file is sent on (what follows
// its end, its application data and comments, a CMYK or an odd
// subsampling: blind Task 6 #3). It is decoded only once its markers
// passed (previewMarkers), then its header (jpeg.DecodeConfig), so no
// decode is of more than one baseline frame of at most previewEdge px a
// side in at most previewMaxScans scans (blind Task 6 #2). Any refusal is
// errPreviewRefused.
func previewOf(data []byte) ([]byte, error) {
	if err := previewMarkers(data); err != nil {
		return nil, err
	}
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(data))
	switch {
	case err != nil:
		return nil, fmt.Errorf("%w: %w", errPreviewRefused, err)
	case cfg.Width < 1 || cfg.Height < 1 || cfg.Width > previewEdge || cfg.Height > previewEdge:
		return nil, fmt.Errorf("%w: %d×%d", errPreviewRefused, cfg.Width, cfg.Height)
	}
	img, err := jpeg.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errPreviewRefused, err)
	}
	var out bytes.Buffer
	if err := jpeg.Encode(&out, img, &jpeg.Options{Quality: previewQuality}); err != nil {
		return nil, fmt.Errorf("%w: re-encoding it: %w", errPreviewRefused, err)
	}
	return out.Bytes(), nil
}

// The JPEG markers previewMarkers reads.
const (
	jpegSOI  = 0xD8
	jpegEOI  = 0xD9
	jpegSOF0 = 0xC0 // a baseline frame
	jpegDHT  = 0xC4
	jpegSOS  = 0xDA
	jpegDQT  = 0xDB
	jpegDRI  = 0xDD
	jpegCOM  = 0xFE
	jpegAPP0 = 0xE0
	jpegAPPF = 0xEF
	jpegRST0 = 0xD0
	jpegRST7 = 0xD7
)

// previewMarkers checks the markers of data, a preview frame as downloaded,
// before anything decodes it: a JPEG, its SOI first, whose every segment is
// of a kind a baseline file holds (baselineSegment), with exactly one
// frame, a baseline one (SOF0: 8-bit samples, Huffman, sequential) of at
// most previewEdge px a side, and at most previewMaxScans scans, ended by
// its EOI. A progressive frame (SOF2), whose scans may each walk every
// block again, any number of times (blind Task 6 #2), and every other kind
// of frame are refused, as is any other marker. It reads each segment's
// length and skips each scan's entropy-coded data, so it is linear in data;
// what follows the EOI it never reads.
func previewMarkers(data []byte) error {
	if len(data) < 2 || data[0] != 0xFF || data[1] != jpegSOI {
		return fmt.Errorf("%w: no JPEG", errPreviewRefused)
	}
	frames, scans := 0, 0
	for i := 2; ; {
		if i >= len(data) || data[i] != 0xFF {
			return fmt.Errorf("%w: no marker at byte %d", errPreviewRefused, i)
		}
		for i < len(data) && data[i] == 0xFF {
			i++ // a marker's fill bytes
		}
		if i >= len(data) {
			return fmt.Errorf("%w: cut short", errPreviewRefused)
		}
		code := data[i]
		i++
		if code == jpegEOI {
			if scans == 0 { // and so no frame: every scan comes after the one frame
				return fmt.Errorf("%w: no scan", errPreviewRefused)
			}
			return nil
		}
		if !baselineSegment(code) {
			return fmt.Errorf("%w: marker 0x%02X", errPreviewRefused, code)
		}
		if i+2 > len(data) {
			return fmt.Errorf("%w: cut short", errPreviewRefused)
		}
		n := int(data[i])<<8 | int(data[i+1])
		if n < 2 || i+n > len(data) {
			return fmt.Errorf("%w: a segment of %d bytes", errPreviewRefused, n)
		}
		segment := data[i+2 : i+n]
		i += n
		switch code {
		case jpegSOF0:
			frames++
			if frames > 1 || len(segment) < 6 {
				return fmt.Errorf("%w: a second frame, or one cut short", errPreviewRefused)
			}
			precision := segment[0]
			height, width := int(segment[1])<<8|int(segment[2]), int(segment[3])<<8|int(segment[4])
			if precision != 8 || width < 1 || height < 1 || width > previewEdge || height > previewEdge {
				return fmt.Errorf("%w: a frame of %d×%d, %d-bit", errPreviewRefused, width, height, precision)
			}
		case jpegSOS:
			scans++
			if frames == 0 || scans > previewMaxScans {
				return fmt.Errorf("%w: scan %d, after %d frames", errPreviewRefused, scans, frames)
			}
			i = scanEnd(data, i)
		}
	}
}

// baselineSegment reports whether code is the marker of a segment a
// baseline JPEG holds: its frame (SOF0), its Huffman and quantization
// tables (DHT, DQT), its restart interval (DRI), a scan's header (SOS),
// application data (APPn) or a comment (COM).
func baselineSegment(code byte) bool {
	switch code {
	case jpegSOF0, jpegDHT, jpegDQT, jpegDRI, jpegSOS, jpegCOM:
		return true
	}
	return code >= jpegAPP0 && code <= jpegAPPF
}

// scanEnd is where the entropy-coded data of a scan, begun at i in data,
// ends: at the next marker, the first 0xFF that is neither a stuffed byte
// (0xFF00) nor a restart marker (RSTn); len(data) when none follows.
func scanEnd(data []byte, i int) int {
	for i+1 < len(data) {
		if data[i] != 0xFF {
			i++
			continue
		}
		if next := data[i+1]; next != 0x00 && (next < jpegRST0 || next > jpegRST7) {
			return i
		}
		i += 2
	}
	return len(data)
}

// The placeholder picture's size (placeholderJPEG): small, a few visual
// tokens, and within the sizing rule of every image the bot builds.
const placeholderWidth, placeholderHeight = 160, 90

// placeholderJPEG is the picture of a video the bot did not watch and has
// no preview frame of (notWatchedPicture): a plain gray JPEG made once,
// which carries no text; the item's label says what it stands for.
var placeholderJPEG = sync.OnceValue(func() []byte {
	img := image.NewGray(image.Rect(0, 0, placeholderWidth, placeholderHeight))
	for i := range img.Pix {
		img.Pix[i] = 0x80
	}
	var out bytes.Buffer
	if err := jpeg.Encode(&out, img, &jpeg.Options{Quality: 75}); err != nil {
		panic(err) // an in-memory encode of a fixed image does not fail
	}
	return out.Bytes()
})
