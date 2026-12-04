package main

// H-C2 batch B2b, HC2-7: a person's shares of the one lookup slot: 300
// slot-seconds each, refilling at 300 an hour; a lookup is charged the
// time it held the slot, never its wait, to its asker's share
// (lookupShares) and, when the video is another bucket's, to the videos'
// share of its video's sender (lookupVideoShares; batch B2b round 2,
// R2-1, and round 3, R3-1); refused before the slot once either is used
// up, with a text that names no person, the call's tools left on (batch
// B2b round 2, R2-2); keyed across every bot as a video's place in line
// is.

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// shareClock is the test binary's lookupShareClock (init): a mock clock
// that stands still unless a test of the shares moves it. So no other
// test's lookup is ever charged anything, whatever it does with its bot's
// own clock (expire moves that by a day inside a render), and no test
// finds a share another left used: the ledger is the process's.
var shareClock = &MockClock{}

// processShareClock is production's lookupShareClock, kept for its test.
var processShareClock = lookupShareClock

func init() { lookupShareClock = shareClock.Monotonic }

// freshLookupShares gives the test every person's two shares full, the
// asker's and the videos', and leaves them so.
func freshLookupShares(t *testing.T) {
	t.Helper()
	reset := func() {
		for _, l := range []*lookupShareLedger{lookupShares, lookupVideoShares} {
			l.mu.Lock()
			clear(l.of)
			l.mu.Unlock()
		}
	}
	reset()
	t.Cleanup(reset)
}

// useUpShare leaves the person with id 0, whose asker's share the lookups
// of a turn with no sender on record are charged to (inTurnReadingAll's),
// none of it, for a test that began with freshLookupShares.
func useUpShare(*testing.T, *Bot, Video) {
	lookupShares.charge(lookupPerson(0), lookupShareSize*time.Second, lookupShareClock())
}

// useUpSendersShare leaves the customer, whose message a stand-in video's
// is (lookupVideo), none of their videos' share: the video's sender's.
func useUpSendersShare(*testing.T, *Bot, Video) {
	lookupVideoShares.charge(lookupPerson(customer.ID), lookupShareSize*time.Second, lookupShareClock())
}

// shareLeft is person's asker's share now, in slot-seconds.
func shareLeft(person videoPerson) float64 {
	return lookupShares.left(person, lookupShareClock())
}

// videoShareLeft is person's videos' share now, in slot-seconds.
func videoShareLeft(person videoPerson) float64 {
	return lookupVideoShares.left(person, lookupShareClock())
}

// sharesHeld is how many askers' shares their ledger holds: those not
// full.
func sharesHeld() int {
	lookupShares.mu.Lock()
	defer lookupShares.mu.Unlock()
	return len(lookupShares.of)
}

// videoSharesHeld is how many videos' shares their ledger holds: those
// not full.
func videoSharesHeld() int {
	lookupVideoShares.mu.Lock()
	defer lookupVideoShares.mu.Unlock()
	return len(lookupVideoShares.of)
}

// inTurnOf is ctx as the context of a turn that answers the sender with id
// (a text turn's request's sender, as beginTextTurnLocked records it) and
// read every message row b holds (inTurnReadingAll).
func inTurnOf(ctx context.Context, t *testing.T, b *Bot, id int64) context.Context {
	t.Helper()
	var rows []Message
	require.NoError(t, b.db.Find(&rows).Error)
	return context.WithValue(ctx, turnKey{}, &chatTurn{lookupScope: lookupScopeOf(rows), req: turnRequest{userID: id}})
}

// holdsSlot makes every render of tools hold the lookup slot for d, by the
// shares' clock.
func holdsSlot(tools *lookupTools, d time.Duration) {
	tools.set(nil, nil, func(context.Context, string, sheetSpec) error {
		shareClock.Advance(d)
		return nil
	})
}

// lookAs runs one single-frame lookup of v1 in conversation k as a turn of
// the sender with id, through b, and returns its text and its budget.
func lookAs(t *testing.T, b *Bot, k convKey, id int64) (string, *lookupBudget) {
	t.Helper()
	return lookAt(t, b, k, id, "v1")
}

// lookAt is lookAs of the video ref.
func lookAt(t *testing.T, b *Bot, k convKey, id int64, ref string) (string, *lookupBudget) {
	t.Helper()
	budget := b.newLookupBudget()
	text, _, _ := b.viewFrames(inTurnOf(t.Context(), t, b, id), k, viewFramesInput{Video: ref, Start: 1, End: 1, Count: 1}, budget)
	return text, budget
}

const lookedAt = "frame at 0:01.0, lookups left: 5"

// lookUntilRefused looks at v1 of conversation k as a turn of the sender
// with id, through b, until a lookup is refused, 40 times at most. It
// returns how many ran and the refusal's text; no refusal here turns the
// tools off.
func lookUntilRefused(t *testing.T, b *Bot, k convKey, id int64) (ran int, refusal string) {
	t.Helper()
	for range 40 {
		text, budget := lookAs(t, b, k, id)
		if text != lookedAt {
			require.False(t, budget.refused, "a share refusal leaves the tools on")
			return ran, text
		}
		ran++
	}
	return ran, ""
}

// The ruling's numbers, and the ledger's arithmetic on a clock of its own:
// a full share for a person never charged; a charge of what a lookup held;
// a continuous refill of 300 slot-seconds an hour, up to 300; a balance
// below 0 after a lookup that started with a little left; no share while
// the balance is 0 or less; and an entry dropped once it is full again.
func TestLookupShares_ChargeRefillAndDrop(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	assert.Equal(t, 300.0, lookupShareSize, "the controller's ruling: 300 slot-seconds")
	assert.Equal(t, 300.0, lookupSharePerHour, "refilling at 300 slot-seconds an hour")
	l := &lookupShareLedger{of: map[videoPerson]lookupShare{}}
	ann, ben := videoPerson{id: 1}, videoPerson{id: 2}
	at := func(seconds float64) time.Duration { return time.Duration(seconds * float64(time.Second)) }

	assert.True(t, l.has(ann, at(0)))
	assert.Equal(t, 300.0, l.left(ann, at(0)), "never charged: a full share")
	assert.Empty(t, l.of, "and no entry")

	l.charge(ann, 20*time.Second, at(100))
	assert.Equal(t, 280.0, l.left(ann, at(100)))
	assert.Equal(t, 300.0, l.left(ben, at(100)), "another person's is their own")
	assert.Equal(t, 281.0, l.left(ann, at(112)), "a slot-second every 12 seconds")
	assert.Equal(t, 281.0, l.left(ann, at(50)), "a reading that is not later changes nothing")

	l.charge(ann, 280*time.Second, at(112))
	assert.Equal(t, 1.0, l.left(ann, at(112)))
	assert.True(t, l.has(ann, at(112)), "a little left: the next lookup starts")
	l.charge(ann, 20*time.Second, at(112))
	assert.Equal(t, -19.0, l.left(ann, at(112)), "and may take the balance below 0")
	assert.False(t, l.has(ann, at(112)))
	assert.False(t, l.has(ann, at(112+19*12)), "0 is no share either")
	assert.True(t, l.has(ann, at(112+19*12+1)))

	l.charge(ann, -5*time.Second, at(400))
	assert.InDelta(t, -19+(400-112)/12.0, l.left(ann, at(400)), 1e-9, "a hold is never negative")

	l.charge(ben, 6*time.Second, at(400))
	require.Len(t, l.of, 2)
	l.charge(ann, 0, at(400+72)) // ben's is full again as ann is charged
	assert.Len(t, l.of, 1, "a share that is full again is dropped")
	assert.Equal(t, 300.0, l.left(ann, at(400+2*3600)), "refilled to 300, never past it")
	assert.Empty(t, l.of, "and dropped")

	l.charge(ben, 50*time.Second, at(10000))
	l.charge(ben, 30*time.Second, at(10000+2*3600)) // an entry no one read in two hours
	assert.Equal(t, 270.0, l.left(ben, at(10000+2*3600)), "it had refilled to 300, never past it, when it was charged")
}

// The shares are read off the process's monotonic clock in production: it
// only moves on, with real time.
func TestLookupShareClock_IsTheProcesssMonotonicClock(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	before := processShareClock()
	time.Sleep(20 * time.Millisecond)
	after := processShareClock()
	assert.GreaterOrEqual(t, after-before, 20*time.Millisecond)
	assert.Less(t, after-before, 10*time.Second)
	assert.Positive(t, before, "since the process started")
}

// A sender is keyed for its lookups as its videos are for their place in
// line (prepareVideo: the row's sender id, and whether the message has a
// sender_chat): a person by their own id, a sender chat's post as a sender
// chat's. Every sender chat's lookups are charged to one bucket, as every
// sender chat's videos share one place; a person's to their own.
func TestLookupPerson_KeysASenderAsItsVideosAre(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for name, msg := range map[string]*models.Message{
		"a person, in private":        directText(1, customer, "hi").Message,
		"a person, in a group":        textUpdate(groupChatID, 2, alice, "hi").Message,
		"a channel's post in a group": asChannel(textUpdate(groupChatID, 3, channelBot, "hi"), channelA).Message,
		"an anonymous admin's":        asAnonymousAdmin(textUpdate(groupChatID, 4, anonymousAdmin, "hi")).Message,
	} {
		id := senderOf(msg).id
		assert.Equal(t, videoPerson{id: id, senderChat: msg.SenderChat != nil}, lookupPerson(id), name)
	}
	chats := shareKey(lookupPerson(channelA.ID))
	assert.Equal(t, videoPerson{senderChat: true}, chats)
	assert.Equal(t, chats, shareKey(lookupPerson(channelB.ID)), "another channel")
	assert.Equal(t, chats, shareKey(lookupPerson(groupChatID)), "a group's anonymous admins")
	assert.Equal(t, videoPerson{id: alice.ID}, shareKey(lookupPerson(alice.ID)))
	assert.NotEqual(t, shareKey(lookupPerson(alice.ID)), shareKey(lookupPerson(mallory.ID)))
	assert.NotEqual(t, chats, shareKey(lookupPerson(0)), "the person with id 0 is a person")
}

// Whose share a turn's lookups are charged to: its request's sender's, a
// media turn's message's sender's, a sender chat's as one; and the person
// with id 0's for a turn with no sender on record or a context of no
// turn's, so no lookup is exempt.
func TestTurnLookupPerson(t *testing.T) {
	b := lookupBot(t, nil)
	in := func(turn *chatTurn) context.Context { return context.WithValue(t.Context(), turnKey{}, turn) }
	assert.Equal(t, videoPerson{id: 7}, b.turnLookupPerson(in(&chatTurn{req: turnRequest{userID: 7}})), "a text turn")
	assert.Equal(t, videoPerson{id: 9}, b.turnLookupPerson(in(&chatTurn{mediaSeq: 3, mediaFrom: 9})), "a media turn")
	assert.Equal(t, videoPerson{id: channelA.ID, senderChat: true},
		b.turnLookupPerson(in(&chatTurn{req: turnRequest{userID: channelA.ID}})), "a channel's post")
	assert.Equal(t, videoPerson{id: groupChatID, senderChat: true},
		b.turnLookupPerson(in(&chatTurn{mediaSeq: 3, mediaFrom: groupChatID})), "an anonymous admin's media")
	assert.Equal(t, videoPerson{}, b.turnLookupPerson(in(&chatTurn{})), "no sender on record")
	assert.Equal(t, videoPerson{}, b.turnLookupPerson(t.Context()), "no turn")
}

// Two people and two bots of the process, one clock, each person looking
// at a video of their own (v1 Alice's, v2 Bob's), so each lookup is
// charged once, to its asker's share, and no videos' share is touched
// (R2-1, R3-1). Alice's lookups through the first bot each hold the
// slot 150 s: the third starts with a little left and takes her balance
// below 0. Her next is refused, at once, before the slot (which the test
// holds, so a lookup that asked for it would wait), with the fixed text;
// it used one of its call's lookups, as every call does, and it leaves
// the call's tools on (R2-2). Through the other bot she is refused too:
// the share is hers across every bot. Bob is served through either, and
// his lookups cost her nothing. Nothing rendered for the refused. Her
// share refills with the clock: still none at 0 or less, one again above
// it, and full, and off the ledger, in time.
func TestViewFrames_APersonsShareOfTheLookupSlot(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	freshLookupShares(t)
	_ = captureInfoLocked(t)
	shortLookupDeadline(t, 2*time.Second)
	first, second := lookupBot(t, nil), lookupBot(t, nil)
	second.botID = first.botID + 1 // two bots of one process
	require.Equal(t, uint(1), first.botID)
	tools := standInLookupTools(t)
	k := chatKey(42)
	a, ann, ben := lookupPerson(alice.ID), alice.ID, mallory.ID
	for _, b := range []*Bot{first, second} {
		standInVideoFrom(t, b, k, 10, ann) // v1: Alice's own
		standInVideoFrom(t, b, k, 11, ben) // v2: Bob's own
	}
	holdsSlot(tools, 150*time.Second)

	for _, left := range []float64{150, 12.5, -125} {
		text, _ := lookAs(t, first, k, ann)
		assert.Equal(t, lookedAt, text)
		assert.InDelta(t, left, shareLeft(a), 1e-9)
	}
	renders, probes := tools.renders.Load(), tools.probes.Load()

	lookupSlots <- struct{}{} // the slot is taken
	text, budget := lookAs(t, first, k, ann)
	assert.Equal(t, lookupShareUsed, text, "refused before the slot")
	assert.Equal(t, 1, budget.used, "it used one of the call's lookups")
	assert.False(t, budget.refused, "not a refusal for good: the tools stay on")
	text, _ = lookAs(t, second, k, ann)
	assert.Equal(t, lookupShareUsed, text, "the same person through the other bot")
	<-lookupSlots
	assert.Equal(t, renders, tools.renders.Load(), "nothing rendered")
	assert.Equal(t, probes, tools.probes.Load(), "nor probed")
	assert.InDelta(t, -125, shareLeft(a), 1e-9, "a refusal costs no share")

	text, budget = lookAt(t, first, k, ben, "v2")
	assert.Equal(t, lookedAt, text, "another person through the same bot")
	assert.False(t, budget.refused)
	text, _ = lookAt(t, second, k, ben, "v2")
	assert.Equal(t, lookedAt, text, "and through the other")
	assert.InDelta(t, 12.5, shareLeft(lookupPerson(ben)), 1e-9, "both charged to the one share")
	assert.InDelta(t, -125+300.0/12, shareLeft(a), 1e-9, "and to no one else's: hers only refilled meanwhile")

	shareClock.Advance(25*time.Minute - 300*time.Second) // 25 minutes after her last lookup: -125 + 125
	assert.InDelta(t, 0, shareLeft(a), 1e-9)
	text, _ = lookAs(t, first, k, ann)
	assert.Equal(t, lookupShareUsed, text, "0 is no share")
	shareClock.Advance(time.Minute)
	text, _ = lookAs(t, second, k, ann)
	assert.Equal(t, lookedAt, text, "a minute on, 5 slot-seconds: served again")
	assert.InDelta(t, 5+12.5-150, shareLeft(a), 1e-9)

	shareClock.Advance(2 * time.Hour)
	assert.Equal(t, lookupShareSize, shareLeft(a), "full again")
	assert.Equal(t, lookupShareSize, shareLeft(lookupPerson(ben)))
	assert.Zero(t, sharesHeld(), "and off the ledger")
	assert.Zero(t, videoSharesHeld(), "their own videos: no videos' share was charged")
	requireJobsFree(t, first)
}

// Every sender chat's lookups are charged to the one asker's share they
// all have: one channel's turn, into its own post, uses it up, and
// another channel's, and a group's anonymous admins', are refused. A
// person is served all the while, for the channel's video as for a video
// of her own: the sender chats' asker's share is drawn on by their own
// turns alone, and a person's lookup of a video posted as a channel draws
// on their one videos' share, which is another (R3-1; round 2 had one
// bucket for both, and refused her the channel's video).
func TestViewFrames_SenderChatsShareOneShare(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	freshLookupShares(t)
	_ = captureInfoLocked(t)
	b := lookupBot(t, nil)
	tools := standInLookupTools(t)
	k := chatKey(groupChatID)
	standInVideoFrom(t, b, k, 10, channelA.ID) // v1: channel A's post
	standInVideoFrom(t, b, k, 11, alice.ID)    // v2: Alice's own
	holdsSlot(tools, 300*time.Second)

	text, _ := lookAs(t, b, k, channelA.ID)
	assert.Equal(t, lookedAt, text)
	assert.Equal(t, 0.0, shareLeft(videoPerson{senderChat: true}))
	assert.Zero(t, videoSharesHeld(), "its own bucket's video: no videos' share charged")
	for name, id := range map[string]int64{"the same channel": channelA.ID, "another channel": channelB.ID, "the group's anonymous admins": groupChatID} {
		text, _ = lookAs(t, b, k, id)
		assert.Equal(t, lookupShareUsed, text, name)
	}
	holdsSlot(tools, 30*time.Second)
	text, _ = lookAs(t, b, k, alice.ID)
	assert.Equal(t, lookedAt, text, "a channel's video, asked for by a person: the sender chats' videos' share is another than their asker's")
	assert.Equal(t, 270.0, videoShareLeft(videoPerson{senderChat: true}), "charged to the sender chats' videos' share")
	assert.InDelta(t, 2.5, shareLeft(videoPerson{senderChat: true}), 1e-9, "their asker's share only refilled")
	text, _ = lookAt(t, b, k, alice.ID, "v2")
	assert.Equal(t, lookedAt, text, "a person's share is their own")
	assert.Equal(t, int32(3), tools.renders.Load())
}

// The wait for the slot is not charged: Alice's lookup holds the slot for
// a minute while Bob's waits for it; Bob's then renders in no time. Alice's
// asker's share is charged her minute, and so is the videos' share of the
// video's sender (the customer; R2-1, R3-1); Bob's nothing, and the
// sender's nothing for Bob's wait. The shares' clock tells the test each
// time it is read, so the minute passes only once Bob's lookup has read
// both shares, the step before its wait: a lookup of another person's
// video reads the clock three times before its render (its asker's
// share, its video's sender's videos' share, then the slot's grant).
func TestViewFrames_TheWaitForTheSlotIsNotCharged(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	freshLookupShares(t)
	_ = captureInfoLocked(t)
	b := lookupBot(t, nil)
	tools := standInLookupTools(t)
	k := chatKey(42)
	standInVideo(t, b, k, 10)
	reads := make(chan struct{}, 64)
	lookupShareClock = func() time.Duration {
		reads <- struct{}{}
		return shareClock.Monotonic()
	}
	t.Cleanup(func() { lookupShareClock = shareClock.Monotonic })
	entered, gate := make(chan struct{}, 2), make(chan struct{})
	var held atomic.Bool
	tools.set(nil, nil, func(context.Context, string, sheetSpec) error {
		entered <- struct{}{}
		if held.CompareAndSwap(false, true) {
			<-gate
		}
		return nil
	})
	look := func(id int64) <-chan string {
		done := make(chan string, 1)
		go func() {
			text, _ := lookAs(t, b, k, id)
			done <- text
		}()
		return done
	}

	hers := look(alice.ID)
	await(t, entered, "Alice's render")
	await(t, reads, "the reading of Alice's share")
	await(t, reads, "the reading of the video's sender's videos' share")
	await(t, reads, "the reading at her slot's grant")
	his := look(mallory.ID)
	await(t, reads, "the reading of Bob's share")
	await(t, reads, "the reading of the video's sender's videos' share, before his wait")
	require.Equal(t, int32(1), tools.renders.Load())
	shareClock.Advance(time.Minute)
	close(gate)

	assert.Equal(t, lookedAt, await(t, hers, "Alice's lookup"))
	assert.Equal(t, lookedAt, await(t, his, "Bob's lookup"))
	assert.Equal(t, 240.0, shareLeft(lookupPerson(alice.ID)), "the hold is charged")
	assert.Equal(t, lookupShareSize, shareLeft(lookupPerson(mallory.ID)), "the wait is not")
	assert.Equal(t, 240.0, videoShareLeft(lookupPerson(customer.ID)), "the video's sender's videos' share: Alice's hold, nothing for Bob's wait")
	assert.Equal(t, 1, sharesHeld(), "Alice's asker's share alone")
	assert.Equal(t, 1, videoSharesHeld(), "the sender's videos' share alone")
	requireJobsFree(t, b)
}

// A lookup is charged from the slot's grant to its release, its probe
// included, whatever it comes to: a render that fails holds the slot too.
func TestViewFrames_AFailedLookupIsChargedItsHold(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	freshLookupShares(t)
	_ = captureInfoLocked(t)
	_ = captureErrors(t)
	b := lookupBot(t, nil)
	tools := standInLookupTools(t)
	k := chatKey(42)
	standInVideo(t, b, k, 10)
	prevProbe := videoProbe
	videoProbe = func(ctx context.Context, path, kind string) (mediaProbe, error) {
		shareClock.Advance(6 * time.Second) // the probe's part of the hold
		return prevProbe(ctx, path, kind)
	}
	t.Cleanup(func() { videoProbe = prevProbe })
	tools.set(nil, nil, func(context.Context, string, sheetSpec) error {
		shareClock.Advance(12 * time.Second)
		return errToolFailed
	})

	text, _ := lookAs(t, b, k, alice.ID)

	assert.Equal(t, "video v1 could not be looked at just now", text)
	assert.Equal(t, 300.0-18, shareLeft(lookupPerson(alice.ID)), "the probe's 6 s and the render's 12")
	assert.Equal(t, 300.0-18, videoShareLeft(lookupPerson(customer.ID)), "and the video's sender's videos' share, the same")
}

// Real turns (registerTurnLocked's context): a turn's lookups are charged
// to the asker's share of the sender of the message it answers, their
// asker, and to the videos' share of the sender of the video they look
// into (the customer here; R2-1, R3-1). A text turn's to its request's
// sender; a channel's post's to the sender chats' one asker's share, not
// to Telegram's stand-in user; a media turn's (a sticker's) to its
// message's sender; and the one turn that answers two people's messages of
// one quiet window to the newer message's sender. No third share is
// touched, in either ledger.
func TestHandleUpdate_ATurnsLookupsAreChargedToItsSender(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	one := func(u *models.Update) []*models.Update { return []*models.Update{u} }
	for name, c := range map[string]struct {
		chat    int64
		updates func() []*models.Update
		person  videoPerson
	}{
		"a text turn": {ownerChat, func() []*models.Update { return one(directText(57, owner, "what is in v1?")) }, videoPerson{id: owner.ID}},
		"a channel's post": {groupChatID, func() []*models.Update {
			return one(asChannel(textUpdate(groupChatID, 58, channelBot, "what is in v1?"), channelA))
		}, videoPerson{senderChat: true}},
		"a media turn": {groupChatID, func() []*models.Update { return one(rv4Sticker(groupChatID, 59, alice)) }, videoPerson{id: alice.ID}},
		"two people's messages in one quiet window": {groupChatID, func() []*models.Update {
			return []*models.Update{textUpdate(groupChatID, 60, alice, "look at v1"), textUpdate(groupChatID, 61, mallory, "yes, what is in it?")}
		}, videoPerson{id: mallory.ID}},
	} {
		t.Run(name, func(t *testing.T) {
			freshLookupShares(t)
			k := chatKey(c.chat)
			b, stub, tools := recordBot(t, k, callsOf("toolu_a", viewFramesToolName, frameAt("v1", 1, 1, 1)), answer("A cat."))
			_ = captureInfoLocked(t)
			_ = captureErrors(t)
			holdsSlot(tools, 36*time.Second)
			updates := c.updates()
			if len(updates) > 1 { // they wait in the chat's quiet window, and one turn answers them
				b.config.DebounceMs = int(bufferOnly / time.Millisecond)
			}

			for _, u := range updates {
				b.handleUpdate(context.Background(), nil, u)
			}
			if len(updates) > 1 {
				flushPending(t, b, c.chat)
			}
			waitAllIdle(t, b)

			require.Len(t, stub.requestBetas(), 2, "the lookup's step, and the answer")
			require.Equal(t, int32(1), tools.renders.Load())
			assert.Equal(t, 264.0, shareLeft(c.person))
			sender := videoPerson{id: customer.ID}
			assert.Equal(t, 264.0, videoShareLeft(sender), "the video's sender's videos' share")
			assert.Equal(t, 1, sharesHeld(), "the asker's share alone in its ledger")
			assert.Equal(t, 1, videoSharesHeld(), "and the video's sender's alone in the videos'")
		})
	}
}

// R2-2 (blind hc2b2b #6 and #5; the controller's ruling, which reversed
// batch B2b's): a share's refusal leaves the call's tools on. Step 1's two
// lookups are both refused for the person's share (each uses one of the
// call's lookups), with a text that names no person. Request 2 keeps
// tool_choice as it was, its tools, and its cache breakpoints (the system
// prompt's, and the newest result's on its messages), so the model can
// still search the web there, and reads the cache; its answer is the
// reply. Nothing rendered.
func TestGetAnthropicResponse_AShareRefusalLeavesTheToolsOn(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	freshLookupShares(t)
	stub := newAnthropicStub(t, callsOf("toolu_a", viewFramesToolName, frameAt("v1", 1, 1, 1), frameAt("v1", 2, 2, 1)),
		answer("From what I saw before: a cat."), answer("never asked"))
	b := lookupBot(t, stub)
	b.config.SystemPrompts = map[string]string{"custom_instructions": "be helpful"}
	logged := captureInfoLocked(t)
	tools := standInLookupTools(t)
	standInVideo(t, b, chatKey(42), 10)
	useUpShare(t, b, Video{}) // the turn's person (inTurnReadingAll: id 0) has none left

	reply, err := askAbout(t, b, chatKey(42), "what happens at 0:01?", replySinks{})

	require.NoError(t, err)
	assert.Equal(t, "From what I saw before: a cat.", reply)
	require.Len(t, stub.requestBetas(), 2)
	results := toolResultsOf(t, stub, 1)
	require.Len(t, results, 2)
	for _, r := range results {
		assert.Equal(t, "frame lookups are not available just now; answer from what you have already seen", r.text())
		assert.True(t, r.IsError)
	}
	first, second := requestOf(t, stub, 0), requestOf(t, stub, 1)
	assert.Empty(t, first.ToolChoice)
	assert.Empty(t, second.ToolChoice, "the tools on for the request after")
	assert.Equal(t, first.Tools, second.Tools, "the tools kept")
	assert.Equal(t, 1, cacheBreakpointsIn(t, stub.body(t, 1), "messages"), "it reads the cache: the newest result's breakpoint")
	assert.NotEmpty(t, results[1].CacheControl, "on the newest tool_result")
	assert.Equal(t, 1, cacheBreakpointsIn(t, stub.body(t, 1), "system"), "the system prompt's kept")
	assert.Zero(t, tools.renders.Load())
	assert.Equal(t, 2, strings.Count(logged.String(), ": share used ("), "each call's log line names the outcome")
}

// R2-2: a model that asks for a lookup again after each share refusal is
// bounded as one that only asks for lookups is (HC2-8;
// ToolsStayOnTillALookupPastTheBudget's "it calls again twice", 4
// requests): each refused lookup uses one of the call's lookups. With
// max_lookups 2, requests 2 and 3 have the tools on, each after a share
// refusal; step 3's lookup is past the budget ("lookup budget used up"),
// which turns the tools off for request 4, the call's last: the response
// that asks again all the same ends the call. 4 requests, nothing
// rendered, no share charged.
func TestGetAnthropicResponse_AModelThatAsksAgainAfterEachShareRefusalMakesFourRequests(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	freshLookupShares(t)
	var streams [][]string
	for i := range 6 {
		streams = append(streams, callsOf(fmt.Sprintf("toolu_%d", i), viewFramesToolName, frameAt("v1", 1, 1, 1)))
	}
	stub := newAnthropicStub(t, streams...)
	b := lookupBot(t, stub)
	b.video.MaxLookups = 2
	_ = captureInfoLocked(t)
	_ = captureErrors(t)
	tools := standInLookupTools(t)
	standInVideo(t, b, chatKey(42), 10)
	useUpShare(t, b, Video{})
	before := shareLeft(lookupPerson(0))

	reply, err := askAbout(t, b, chatKey(42), "look", replySinks{})

	assert.EqualError(t, err, emptyStreamError("tool_use", "", 0, defaultMaxTokens).Error(), "nothing written: the usual empty reply")
	assert.Empty(t, reply)
	require.Len(t, stub.requestBetas(), 4, "B2a's count for a model that only asks for lookups")
	for i := 1; i <= 2; i++ {
		assert.Empty(t, requestOf(t, stub, i).ToolChoice, "request %d: the tools on after a share refusal", i+1)
		results := toolResultsOf(t, stub, i)
		require.Len(t, results, 1)
		assert.Equal(t, lookupShareUsed, results[0].text())
	}
	assert.JSONEq(t, `{"type":"none"}`, string(requestOf(t, stub, 3).ToolChoice), "a lookup past the budget: tools off")
	last := toolResultsOf(t, stub, 3)
	require.Len(t, last, 1)
	assert.Equal(t, fmt.Sprintf(lookupBudgetUsed, 2), last[0].text())
	assert.Zero(t, tools.renders.Load()+tools.probes.Load(), "nothing ran")
	assert.Equal(t, before, shareLeft(lookupPerson(0)), "a refusal costs no share")
}

// A rollback hands back no share: v1's and v2's lookups each hold the slot
// 12 s; v2's render kills v1, whose frame lies ahead of a thinking block,
// so the call rolls back to step 1 and drops step 2, v2's lookup with it.
// Both holds stay charged.
func TestGetAnthropicResponse_ARollbackHandsBackNoShare(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	freshLookupShares(t)
	api := &thinkingAPI{streams: [][]string{
		thinkingStep("look at v1", "toolu_a_1", frameAt("v1", 1, 1, 1)),
		thinkingStep("now v2", "toolu_b_1", frameAt("v2", 1, 1, 1)),
		answer("Seen."),
	}}
	b := lookupBot(t, nil)
	b.anthropicClient = api.client(t)
	logged := captureInfoLocked(t)
	_ = captureErrors(t)
	tools := standInLookupTools(t)
	k := shopChat
	b.getOrCreateChatMemory(k)
	v1, _ := standInVideo(t, b, k, 10)
	v2, _ := standInVideo(t, b, k, 11)
	tools.set(nil, nil, func(_ context.Context, path string, _ sheetSpec) error {
		shareClock.Advance(12 * time.Second)
		if path == v2.Path {
			b.buryMessages(k, []int{v1.TelegramMessageID})
		}
		return nil
	})

	reply, _, err := askWithHistory(t, b, k, "look")

	require.NoError(t, err)
	assert.Equal(t, "Seen.", reply)
	require.Equal(t, 3, api.count())
	require.Contains(t, logged.String(), "the call rolls back")
	assert.NotContains(t, string(api.body(t, 2)), "toolu_b_1", "step 2 dropped")
	assert.Equal(t, 300.0-12+1-12, shareLeft(lookupPerson(0)), "both lookups' holds, the dropped step's too")
	assert.Equal(t, 300.0-12+1-12, videoShareLeft(lookupPerson(customer.ID)), "and the videos' sender's videos' share, the same")
}

// A stopped resend hands back no share: v1's lookup holds the slot 12 s;
// request 1, carrying its frame, is answered 529, v1 dies in the wait and
// the resend is stopped before it goes, so the call sends the request
// again without the frame. The hold stays charged.
func TestGetAnthropicResponse_AStoppedResendHandsBackNoShare(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	freshLookupShares(t)
	var b *Bot
	var v1 Video
	api := &thinkingAPI{
		streams: [][]string{thinkingStep("", "toolu_a_1", frameAt("v1", 1, 1, 1)), nil, answer("Seen.")},
		busy:    map[int]time.Duration{1: 100 * time.Millisecond},
		hooks:   map[int]func(){1: func() { b.buryMessages(shopChat, []int{v1.TelegramMessageID}) }},
	}
	b = lookupBot(t, nil)
	b.anthropicClient = api.client(t, resendsAsTheSDKDoes)
	logged := captureInfoLocked(t)
	_ = captureErrors(t)
	tools := standInLookupTools(t)
	b.getOrCreateChatMemory(shopChat)
	v1, _ = standInVideo(t, b, shopChat, 10)
	holdsSlot(tools, 12*time.Second)

	reply, _, err := askWithHistory(t, b, shopChat, "look")

	require.NoError(t, err)
	assert.Equal(t, "Seen.", reply)
	require.Equal(t, 1, strings.Count(logged.String(), "stopped before it went"))
	assert.Equal(t, 288.0, shareLeft(lookupPerson(0)), "the lookup's hold")
	assert.Equal(t, 288.0, videoShareLeft(lookupPerson(customer.ID)), "and the video's sender's videos' share, the same")
}
