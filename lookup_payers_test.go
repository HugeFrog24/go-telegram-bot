package main

// H-C2 batch B2b round 2, R2-1 (blind hc2b2b #2; the controller's ruling),
// as round 3's R3-1 changed it (the blind re-check of round 2; the
// controller's ruling): a person has two shares of the lookup slot. A
// lookup is charged its whole hold to the asker's share of the person
// whose turn asks for it and, when the video is another bucket's, to the
// videos' share of the video's sender too; it is refused before the slot
// when either has nothing left; a lookup of one's own video draws on the
// asker's share alone, and neither reads nor charges the videos' share;
// the video's sender is read from the video's message's row, and a
// failed read is a failed lookup, never a free one.

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

const couldNotV1 = "video v1 could not be looked at just now"

// The blind reviewer's group probe (probes/hc2-B2b-blind:
// TestZZB2b_ShareIsChargedToTheTurnsSender), adopted, its expectation
// turned around. In a group, turns that answer Alice look into a video
// Mallory sent, each lookup holding the slot 20 s: Alice's asker's share
// and Mallory's videos' share go down together, each by the whole hold,
// and 17 lookups empty both (300 s at 20 s a lookup, less what refills
// meanwhile); each ledger holds that one entry alone, so Mallory's
// asker's share and Alice's videos' share are untouched (R3-1). Then
// Alice is refused as an asker, here and in her private chat with another
// bot of the process, the tools left on. Mallory, in a turn of her own,
// still looks at her own video: the lookups of it cost her videos' share,
// not what her own turns draw on. (Round 2 had one share for both, and
// refused her; before R2-1 nothing of hers was charged at all.)
func TestViewFrames_InAGroupALookupIsChargedToItsAskerAndToTheVideosSender(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	freshLookupShares(t)
	_ = captureInfoLocked(t)
	tools := standInLookupTools(t)
	holdsSlot(tools, 20*time.Second)
	b := lookupBot(t, nil)
	group := chatKey(groupChatID)
	standInVideoFrom(t, b, group, 1, mallory.ID) // v1: Mallory's
	asker, sender := lookupPerson(alice.ID), lookupPerson(mallory.ID)
	looked := 0
	for range 20 {
		text, _ := lookAs(t, b, group, alice.ID)
		if text != lookedAt {
			assert.Equal(t, lookupShareUsed, text, "the asker's own refusal")
			break
		}
		looked++
		// 20 s off, and a slot-second back every 12 s of the lookups after the first.
		require.InDelta(t, 300-20*float64(looked)+float64(looked-1)*20/12, shareLeft(asker), 1e-9, "lookup %d: the asker's share, the whole hold", looked)
		require.Equal(t, shareLeft(asker), videoShareLeft(sender), "lookup %d: the video's sender's videos' share, the whole hold too", looked)
	}
	assert.Equal(t, 17, looked)
	assert.InDelta(t, -40.0/3, videoShareLeft(sender), 1e-9, "the video's sender's videos' share is left what the asker's share is")
	assert.Equal(t, lookupShareSize, shareLeft(sender), "the video's sender's own asker's share is untouched")
	assert.Equal(t, lookupShareSize, videoShareLeft(asker), "and so is the asker's videos' share")
	assert.Equal(t, 1, sharesHeld(), "the asker's alone")
	assert.Equal(t, 1, videoSharesHeld(), "the video's sender's alone")

	other := lookupBot(t, nil) // another bot of the process
	private := chatKey(alice.ID)
	standInVideoFrom(t, other, private, 1, alice.ID)
	text, budget := lookAs(t, other, private, alice.ID)
	assert.Equal(t, lookupShareUsed, text, "the asker, in her private chat with another bot")
	assert.False(t, budget.refused, "the tools stay on")

	text, budget = lookAs(t, b, group, mallory.ID)
	assert.Equal(t, lookedAt, text, "the video's sender, in a turn of her own, of her own video")
	assert.False(t, budget.refused)
	assert.Equal(t, 280.0, shareLeft(sender), "charged to her asker's share")
	assert.InDelta(t, -40.0/3+20.0/12, videoShareLeft(sender), 1e-9, "her videos' share only refilled meanwhile")
	assert.Equal(t, int32(18), tools.renders.Load())
}

// The blind re-check's drain probe (probes/hc2-B2b-r2-blind:
// TestZZR2_ADrainThroughTheVictimsVideo), adopted, its expectation turned
// around (R3-1). One member's turns look into another member's video,
// each lookup holding the slot 20 s, until one is refused: 17 run, each
// charged in full to the member's own asker's share, and use the video's
// sender's videos' share up with it. The sender's asker's share is still
// full, and their own lookups run: of their own video in that chat, and
// in a private chat with another bot. Another person's lookup of another
// video of the sender's, in a third chat, is refused before the slot (the
// test holds it), with nothing rendered: "could not be looked at just
// now". Four minutes on, the sender's videos' share is above zero again,
// and a second account's one lookup takes it back below: what can be kept
// up is the refusal of other people's lookups of that person's videos,
// never of that person's own.
func TestViewFrames_LookupsIntoAPersonsVideoLeaveTheirOwnLookupsAlone(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	freshLookupShares(t)
	_ = captureInfoLocked(t)
	const deadline = 2 * time.Second
	shortLookupDeadline(t, deadline)
	tools := standInLookupTools(t)
	holdsSlot(tools, 20*time.Second)
	const victim, bystander = int64(8101), int64(8102)
	a := lookupBot(t, nil)
	group := chatKey(groupChatID)
	standInVideoFrom(t, a, group, 1, victim) // v1: the victim's
	theirs := lookupPerson(victim)

	ran, refusal := lookUntilRefused(t, a, group, mallory.ID)
	assert.Equal(t, 17, ran)
	assert.Equal(t, lookupShareUsed, refusal, "the member's own asker's share is used up")
	assert.InDelta(t, -40.0/3, shareLeft(lookupPerson(mallory.ID)), 1e-9, "the asker was charged every hold in full")
	assert.InDelta(t, -40.0/3, videoShareLeft(theirs), 1e-9, "and so was the video's sender's videos' share")
	assert.Equal(t, lookupShareSize, shareLeft(theirs), "the sender's asker's share is full")

	text, _ := lookAs(t, a, group, victim)
	assert.Equal(t, lookedAt, text, "the sender's own lookup of their own video, in the same chat")
	other := lookupBot(t, nil) // another bot of the process, in chats the member is not in
	private := chatKey(victim)
	standInVideoFrom(t, other, private, 1, victim)
	text, _ = lookAs(t, other, private, victim)
	assert.Equal(t, lookedAt, text, "and in a private chat with another bot")
	assert.InDelta(t, 300-40+20.0/12, shareLeft(theirs), 1e-9, "their own lookups, charged to their asker's share")
	assert.InDelta(t, -40.0/3+40.0/12, videoShareLeft(theirs), 1e-9, "their videos' share only refilled meanwhile")

	elsewhere := chatKey(groupChatID - 1)
	standInVideoFrom(t, other, elsewhere, 1, victim)
	renders := tools.renders.Load()
	lookupSlots <- struct{}{} // the slot is taken
	began := time.Now()
	text, budget := lookAs(t, other, elsewhere, bystander)
	<-lookupSlots
	assert.Equal(t, couldNotV1, text, "a bystander with a full share, in a third chat, of another video of the sender's")
	assert.Less(t, time.Since(began), deadline, "refused before the slot: no wait for it")
	assert.Equal(t, renders, tools.renders.Load(), "nothing rendered")
	assert.Equal(t, 1, budget.used, "it used one of the call's lookups")
	assert.False(t, budget.refused, "the tools stay on")
	assert.Equal(t, lookupShareSize, shareLeft(lookupPerson(bystander)), "and nothing charged")

	shareClock.Advance(4 * time.Minute) // the sender's videos' share is above zero again: -10 and 20 back
	ran, refusal = lookUntilRefused(t, a, group, alice.ID)
	assert.Equal(t, 1, ran, "a second account's one lookup takes it back below zero")
	assert.Equal(t, couldNotV1, refusal, "and its next is refused for the video's sender's share, not for its own")
	text, _ = lookAs(t, a, group, victim)
	assert.Equal(t, lookedAt, text, "the sender's own lookups go on all the while")
}

// The blind re-check's pooled probe (probes/hc2-B2b-r2-blind:
// TestZZR2_AnOrdinaryAskerUsesUpTheSenderChatsBucket), adopted, its
// expectation turned around (R3-1). An ordinary member's lookups of a
// video posted as a channel draw on the sender chats' one videos' share:
// 17 of 20 s use it up, with her own asker's share. Another channel's
// video, in another chat of another bot, is then refused to an asker with
// a full share, nothing rendered. A turn that answers a third channel's
// post still gets its lookups: its asker's share, the sender chats' one,
// is full, since only sender chats' own turns draw on it; a sender chat's
// video is its own bucket's, so the used-up videos' share is not read for
// it; and a person's video is charged to that person's videos' share.
func TestViewFrames_AnOrdinaryAskerDrawsOnTheSenderChatsVideosShare(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	freshLookupShares(t)
	_ = captureInfoLocked(t)
	tools := standInLookupTools(t)
	holdsSlot(tools, 20*time.Second)
	const channelC, bob = int64(-1009203), int64(8103)
	chats := videoPerson{senderChat: true}
	a := lookupBot(t, nil)
	discussion := chatKey(groupChatID)
	standInVideoFrom(t, a, discussion, 1, channelA.ID) // v1: the channel's post, in its discussion group

	ran, refusal := lookUntilRefused(t, a, discussion, mallory.ID)
	assert.Equal(t, 17, ran)
	assert.Equal(t, lookupShareUsed, refusal, "the member's own asker's share is used up")
	assert.InDelta(t, -40.0/3, videoShareLeft(chats), 1e-9, "the sender chats' one videos' share, used up with it")
	assert.Equal(t, lookupShareSize, shareLeft(chats), "their one asker's share is untouched")

	other := lookupBot(t, nil)
	there := chatKey(groupChatID - 1)
	standInVideoFrom(t, other, there, 1, channelB.ID) // v1 there: another channel's
	standInVideoFrom(t, other, there, 2, bob)         // v2 there: a person's
	renders := tools.renders.Load()
	text, _ := lookAs(t, other, there, bob)
	assert.Equal(t, couldNotV1, text, "another channel's video, another chat, another bot, an asker with a full share")
	assert.Equal(t, renders, tools.renders.Load(), "nothing rendered")
	assert.Equal(t, lookupShareSize, shareLeft(lookupPerson(bob)), "nothing charged")

	text, _ = lookAs(t, other, there, channelC)
	assert.Equal(t, lookedAt, text, "a turn that answers a third channel's post, of a channel's video: its own bucket's")
	assert.Equal(t, 280.0, shareLeft(chats), "charged to the sender chats' asker's share alone")
	assert.InDelta(t, -40.0/3+20.0/12, videoShareLeft(chats), 1e-9, "their videos' share only refilled meanwhile")
	text, _ = lookAt(t, other, there, channelC, "v2")
	assert.Equal(t, lookedAt, text, "and of a person's video")
	assert.InDelta(t, 280+20.0/12-20, shareLeft(chats), 1e-9, "charged to the sender chats' asker's share")
	assert.Equal(t, 280.0, videoShareLeft(lookupPerson(bob)), "and to that person's videos' share")
}

// A person whose asker's share is used up is refused their own lookups,
// of their own video and of anyone else's; other people's lookups of that
// person's videos still run, charged to their askers' shares and to the
// person's videos' share: the two shares are apart both ways (R3-1).
func TestViewFrames_APersonWhoseAskersShareIsUsedUpStillHasTheirVideosLookedAt(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	freshLookupShares(t)
	_ = captureInfoLocked(t)
	b := lookupBot(t, nil)
	tools := standInLookupTools(t)
	holdsSlot(tools, 30*time.Second)
	k := chatKey(groupChatID)
	standInVideoFrom(t, b, k, 10, alice.ID)   // v1: Alice's own
	standInVideoFrom(t, b, k, 11, mallory.ID) // v2: another member's
	hers := lookupPerson(alice.ID)
	lookupShares.charge(hers, lookupShareSize*time.Second, lookupShareClock())
	require.Equal(t, 0.0, shareLeft(hers), "0 is no share")

	for _, ref := range []string{"v1", "v2"} {
		text, budget := lookAt(t, b, k, alice.ID, ref)
		assert.Equal(t, lookupShareUsed, text, "her own lookup of %s", ref)
		assert.False(t, budget.refused, "the tools stay on")
	}
	assert.Zero(t, tools.probes.Load()+tools.renders.Load(), "nothing probed or rendered")
	assert.Zero(t, videoSharesHeld(), "nothing charged")

	text, _ := lookAs(t, b, k, mallory.ID)
	assert.Equal(t, lookedAt, text, "another member's lookup of her video still runs")
	assert.Equal(t, 270.0, shareLeft(lookupPerson(mallory.ID)), "charged to its asker's share")
	assert.Equal(t, 270.0, videoShareLeft(hers), "and to her videos' share")
	assert.InDelta(t, 2.5, shareLeft(hers), 1e-9, "her asker's share only refilled: 30 s on")
}

// The scoped re-check of round 3's probe (probes/hc2-B2b-r3-scoped:
// TestScopedB2bR3_APersonWhoseVideosShareIsUsedUpLooksAtAnothersVideo),
// adopted (round 4, R4-1). A person whose videos' share other people's
// lookups have used up still looks at another person's video, on their
// own asker's share: the videos' share a lookup reads is its video's
// sender's, never its asker's own. Both are ordinary people, in one
// group; ...AnOrdinaryAskerDrawsOnTheSenderChatsVideosShare holds the
// same for the sender chats' bucket.
func TestViewFrames_APersonWhoseVideosShareIsUsedUpStillLooksAtAnothersVideo(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	freshLookupShares(t)
	_ = captureInfoLocked(t)
	tools := standInLookupTools(t)
	holdsSlot(tools, 20*time.Second)
	b := lookupBot(t, nil)
	k := chatKey(groupChatID)
	standInVideoFrom(t, b, k, 1, mallory.ID) // v1: Mallory's
	standInVideoFrom(t, b, k, 2, alice.ID)   // v2: Alice's
	hers, alices := lookupPerson(mallory.ID), lookupPerson(alice.ID)
	lookupVideoShares.charge(hers, lookupShareSize*time.Second, lookupShareClock())
	require.Equal(t, 0.0, videoShareLeft(hers), "Mallory's videos' share is used up")

	text, budget := lookAt(t, b, k, alice.ID, "v1")
	assert.Equal(t, couldNotV1, text, "another person's lookup of her video is refused")
	assert.False(t, budget.refused)
	assert.Zero(t, sharesHeld(), "and charged to no one")
	assert.Zero(t, tools.renders.Load())

	text, budget = lookAt(t, b, k, mallory.ID, "v2")
	assert.Equal(t, lookedAt, text, "her own lookup of another person's video runs")
	assert.Equal(t, 1, budget.used)
	assert.Equal(t, 280.0, shareLeft(hers), "charged to her asker's share")
	assert.Equal(t, 280.0, videoShareLeft(alices), "and to the video's sender's videos' share")
	assert.InDelta(t, 20.0/12, videoShareLeft(hers), 1e-9, "her own videos' share only refilled meanwhile")
	assert.Equal(t, lookupShareSize, shareLeft(alices), "the video's sender's asker's share is untouched")
	assert.Equal(t, int32(1), tools.renders.Load())
}

// Once a video's sender has nothing of their videos' share left, that
// video's lookups are refused for everyone else, before the slot (the
// test holds it: a lookup that asked for it would wait out its deadline,
// and be logged as could not, with an error), with a text that names no
// person, "could not be looked at just now", and an outcome of its own in
// the log. Each uses one of its call's lookups and leaves the tools on;
// nothing is probed, rendered or charged, and no error is logged. The
// sender's own turn still looks at it: one's own video draws on the
// asker's share alone, and the videos' share is not read for it (R3-1;
// round 2 refused the sender too). The same asker's lookup of a third
// person's video still runs, and is charged to her asker's share and to
// that person's videos' share; and once the first sender's videos' share
// has refilled above zero, their video is looked at again.
func TestViewFrames_AVideoWhoseSendersVideosShareIsUsedUpIsRefusedForEveryoneElse(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	freshLookupShares(t)
	logged := captureInfoLocked(t)
	errs := captureErrors(t)
	const deadline = 2 * time.Second
	shortLookupDeadline(t, deadline)
	b := lookupBot(t, nil)
	tools := standInLookupTools(t)
	k := chatKey(groupChatID)
	standInVideoFrom(t, b, k, 10, mallory.ID)  // v1: Mallory's
	standInVideoFrom(t, b, k, 11, customer.ID) // v2: a third person's
	sender := lookupPerson(mallory.ID)
	lookupVideoShares.charge(sender, lookupShareSize*time.Second, lookupShareClock())
	require.Equal(t, 0.0, videoShareLeft(sender), "0 is no share")

	lookupSlots <- struct{}{} // the slot is taken
	askers := map[string]int64{"a member": alice.ID, "another member": owner.ID, "a channel": channelA.ID, "a turn with no sender on record": 0}
	for name, id := range askers {
		began := time.Now()
		text, budget := lookAs(t, b, k, id)
		assert.Equal(t, couldNotV1, text, name)
		assert.Less(t, time.Since(began), deadline, "%s: refused before the slot: no wait for it", name)
		assert.Equal(t, 1, budget.used, "%s: it used one of the call's lookups", name)
		assert.False(t, budget.refused, "%s: the tools stay on", name)
	}
	<-lookupSlots
	assert.Equal(t, len(askers), strings.Count(logged.String(), ": video sender's share used ("), "the log names the outcome")
	assert.NotContains(t, logged.String(), ": could not (", "an operator can tell it from a failed render")
	assert.Empty(t, errs.String(), "a refusal, not a failure: no error logged")
	assert.Zero(t, tools.probes.Load()+tools.renders.Load(), "nothing probed or rendered")
	assert.Zero(t, sharesHeld(), "nothing charged: no asker's share")
	assert.Equal(t, 1, videoSharesHeld(), "nor a videos' share: the sender's entry alone")
	assert.Equal(t, 0.0, videoShareLeft(sender))

	holdsSlot(tools, 30*time.Second)
	text, _ := lookAs(t, b, k, mallory.ID)
	assert.Equal(t, lookedAt, text, "the sender's own turn, with their videos' share at 0: their own video is looked at")
	assert.Equal(t, 270.0, shareLeft(sender), "charged to their asker's share")
	assert.InDelta(t, 2.5, videoShareLeft(sender), 1e-9, "their videos' share only refilled: 30 s on")
	text, _ = lookAt(t, b, k, alice.ID, "v2")
	assert.Equal(t, lookedAt, text, "a third person's video is looked at")
	assert.Equal(t, 270.0, shareLeft(lookupPerson(alice.ID)), "charged to the asker's share")
	assert.Equal(t, 270.0, videoShareLeft(lookupPerson(customer.ID)), "and to that video's sender's videos' share")
	assert.InDelta(t, 5.0, videoShareLeft(sender), 1e-9, "the first sender's videos' share only refilled: 30 s more")
	text, _ = lookAs(t, b, k, alice.ID)
	assert.Equal(t, lookedAt, text, "above zero again: the video is looked at")
	assert.InDelta(t, 5.0+2.5-30, videoShareLeft(sender), 1e-9)
	assert.InDelta(t, 270+2.5-30, shareLeft(lookupPerson(alice.ID)), 1e-9)
}

// A lookup of one's own video is charged once, to the asker's share
// alone: the asker's bucket and the video's sender's are one (shareKey).
// The videos' share is not charged, which leaves it with no entry, nor
// read: once other people's lookups have used it up, one's own video is
// looked at all the same (R3-1). A person's own video; a channel's own
// post; and a channel's turn into a video another channel, or the group's
// anonymous admin, posted: every sender chat's bucket is the one.
func TestViewFrames_ALookupOfOnesOwnVideoIsChargedOnce(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for name, c := range map[string]struct{ asker, sender int64 }{
		"a person's own video":                         {alice.ID, alice.ID},
		"a channel's own post":                         {channelA.ID, channelA.ID},
		"a channel's turn, another channel's video":    {channelA.ID, channelB.ID},
		"a channel's turn, an anonymous admin's video": {channelA.ID, groupChatID},
	} {
		t.Run(name, func(t *testing.T) {
			freshLookupShares(t)
			_ = captureInfoLocked(t)
			b := lookupBot(t, nil)
			tools := standInLookupTools(t)
			holdsSlot(tools, 30*time.Second)
			k := chatKey(groupChatID)
			standInVideoFrom(t, b, k, 10, c.sender)

			text, _ := lookAs(t, b, k, c.asker)

			assert.Equal(t, lookedAt, text)
			assert.Equal(t, 270.0, shareLeft(lookupPerson(c.asker)), "the hold, once, to the asker's share")
			assert.Equal(t, 270.0, shareLeft(lookupPerson(c.sender)))
			assert.Equal(t, 1, sharesHeld(), "one bucket")
			assert.Zero(t, videoSharesHeld(), "the videos' share is not charged: it has no entry")

			lookupVideoShares.charge(lookupPerson(c.sender), lookupShareSize*time.Second, lookupShareClock())
			require.Equal(t, 0.0, videoShareLeft(lookupPerson(c.asker)), "the bucket's videos' share, as other people's lookups would use it up")
			text, _ = lookAs(t, b, k, c.asker)
			assert.Equal(t, lookedAt, text, "one's own video is looked at all the same: the videos' share is not read")
			assert.InDelta(t, 270+2.5-30, shareLeft(lookupPerson(c.asker)), 1e-9, "charged to the asker's share again")
			assert.InDelta(t, 2.5, videoShareLeft(lookupPerson(c.sender)), 1e-9, "the videos' share only refilled: 30 s on")
		})
	}
}

// A video posted as a group or channel is charged to the sender chats' one
// videos' share when a person asks: its message's row's sender is the
// sender chat (senderOf's id, negative), not Telegram's stand-in user.
// The sender chats' asker's share is not touched (R3-1). The video comes
// in through the bot's own intake here, so the row is what the bot stores
// for such a post.
func TestHandleUpdate_AVideoPostedAsAGroupOrChannelIsChargedToTheSenderChatsVideosShare(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	group := models.Chat{ID: groupChatID, Type: models.ChatTypeSupergroup}
	for name, c := range map[string]struct {
		post   func() *models.Update
		sender int64
	}{
		"an anonymous admin's": {func() *models.Update { return anonymousVideoIn(group, 40) }, groupChatID},
		"a channel's":          {func() *models.Update { return channelVideoIn(group, 0, channelA, 40) }, channelA.ID},
	} {
		t.Run(name, func(t *testing.T) {
			freshLookupShares(t)
			b, _, _, files := videoTurnBot(t)
			_ = captureInfoLocked(t)
			standInVideoTools(t)
			files.put("v40", standInClip)
			b.handleUpdate(context.Background(), nil, c.post())
			waitAllIdle(t, b)
			k := chatKey(groupChatID)
			row := rowOf(t, b, k, 40)
			require.Len(t, row.ImageLabels, 1, "watched")
			require.Equal(t, c.sender, row.UserID, "the row's sender is the sender chat")
			require.NotEqual(t, channelBot.ID, row.UserID)
			tools := standInLookupTools(t)
			holdsSlot(tools, 30*time.Second)

			text, _ := lookAs(t, b, k, alice.ID)

			assert.Equal(t, lookedAt, text)
			assert.Equal(t, 270.0, shareLeft(lookupPerson(alice.ID)), "the asker's share")
			assert.Equal(t, 270.0, videoShareLeft(videoPerson{senderChat: true}), "the sender chats' one videos' share")
			assert.Equal(t, 1, sharesHeld(), "the asker's alone: the sender chats' asker's share is not touched")
			assert.Equal(t, 1, videoSharesHeld())
			requireJobsFree(t, b)
		})
	}
}

// A video brought into a turn's scope by a reply's record alone
// (lookupScope.records: the turn read the bot's reply that names the ref,
// not the video's own row) is charged to its sender all the same: the
// sender is read from the video's message's row in the database, not from
// what the turn read.
func TestViewFrames_AVideoInScopeByAReplysRecordAloneIsChargedToItsSender(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	freshLookupShares(t)
	_ = captureInfoLocked(t)
	b := lookupBot(t, nil)
	tools := standInLookupTools(t)
	holdsSlot(tools, 30*time.Second)
	k := chatKey(groupChatID)
	v, row := standInVideoFrom(t, b, k, 10, mallory.ID)
	scope := lookupScopeOf([]Message{replyRecording(t, b, k, "v1 0:01.0 (1 frame)")})
	require.False(t, scope.rows[row.ID], "the turn did not read the video's own row")
	require.True(t, scope.holds(v), "its reply's record holds the video")
	ctx := context.WithValue(t.Context(), turnKey{}, &chatTurn{lookupScope: scope, req: turnRequest{userID: alice.ID}})

	text, _, isErr := b.viewFrames(ctx, k, viewFramesInput{Video: "v1", Start: 1, End: 1, Count: 1}, b.newLookupBudget())

	assert.Equal(t, lookedAt, text)
	assert.False(t, isErr)
	assert.Equal(t, 270.0, shareLeft(lookupPerson(alice.ID)), "the asker's share")
	assert.Equal(t, 270.0, videoShareLeft(lookupPerson(mallory.ID)), "the videos' share of the video's sender, from its message's row")
	assert.Equal(t, 1, sharesHeld())
	assert.Equal(t, 1, videoSharesHeld())
}

// failTheSendersRead makes every read of a video's sender through b fail
// (videoSender's: the user_id alone of a messages row), and no other read:
// the live check's read of the same row, just before it, passes. It
// returns how many reads it failed.
func failTheSendersRead(t *testing.T, b *Bot) *atomic.Int32 {
	t.Helper()
	var failed atomic.Int32
	require.NoError(t, b.db.Callback().Query().Before("gorm:query").Register("test:fail_the_senders_read", func(db *gorm.DB) {
		if db.Statement.Table == "messages" && slices.Equal(db.Statement.Selects, []string{"user_id"}) {
			failed.Add(1)
			_ = db.AddError(errors.New("disk I/O error"))
		}
	}))
	t.Cleanup(func() { _ = b.db.Callback().Query().Remove("test:fail_the_senders_read") })
	return &failed
}

// A lookup whose video's sender cannot be read is a failed lookup, never a
// free one: "could not be looked at just now", logged as could not with
// the error, nothing probed, rendered or charged; it used one of the
// call's lookups and leaves the tools on. With the slot free it still does
// not run; with the slot taken it does not wait for it: the read comes
// before the slot.
func TestViewFrames_AFailedReadOfTheVideosSenderCouldNotBeLookedAt(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for name, slotTaken := range map[string]bool{"the slot free": false, "the slot taken": true} {
		t.Run(name, func(t *testing.T) {
			freshLookupShares(t)
			logged := captureInfoLocked(t)
			errs := captureErrors(t)
			const deadline = 2 * time.Second
			shortLookupDeadline(t, deadline)
			b := lookupBot(t, nil)
			tools := standInLookupTools(t)
			holdsSlot(tools, 30*time.Second)
			k := chatKey(42)
			standInVideoFrom(t, b, k, 10, mallory.ID)
			inTurn := inTurnOf(t.Context(), t, b, alice.ID)
			failed := failTheSendersRead(t, b)
			if slotTaken {
				lookupSlots <- struct{}{}
				t.Cleanup(func() { <-lookupSlots })
			}
			budget := b.newLookupBudget()
			began := time.Now()

			text, jpeg, isErr := b.viewFrames(inTurn, k, viewFramesInput{Video: "v1", Start: 1, End: 1, Count: 1}, budget)

			assert.Equal(t, couldNotV1, text)
			assert.True(t, isErr)
			assert.Nil(t, jpeg)
			assert.Less(t, time.Since(began), deadline, "no wait for the slot")
			assert.Equal(t, int32(1), failed.Load(), "the sender's read, once")
			assert.Equal(t, 1, strings.Count(logged.String(), ": could not ("), "logged as a failed lookup")
			assert.Contains(t, errs.String(), "reading the sender of video v1: disk I/O error", "with its error, for the operator")
			assert.Zero(t, tools.probes.Load()+tools.renders.Load(), "nothing probed or rendered")
			assert.Zero(t, sharesHeld()+videoSharesHeld(), "nothing charged")
			assert.Equal(t, 1, budget.used, "it used one of the call's lookups")
			assert.False(t, budget.refused, "the tools stay on")
		})
	}
}

// videoSender reads a video's sender from its message's row: a person by
// their own id, a post made as a channel or a group by the sender chat's,
// keyed as a turn's sender is; and a row that is not there (deleted, or
// never stored) or a read that fails is an error, never a person.
func TestVideoSender_IsReadFromTheVideosMessagesRow(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b := lookupBot(t, nil)
	k := chatKey(groupChatID)
	for i, c := range []struct {
		sender int64
		want   videoPerson
	}{
		{mallory.ID, videoPerson{id: mallory.ID}},
		{channelA.ID, videoPerson{id: channelA.ID, senderChat: true}},
		{groupChatID, videoPerson{id: groupChatID, senderChat: true}},
	} {
		v, _ := standInVideoFrom(t, b, k, 10+i, c.sender)
		person, err := b.videoSender(v)
		require.NoError(t, err)
		assert.Equal(t, c.want, person)
		assert.Equal(t, shareKey(lookupPerson(c.sender)), shareKey(person), "keyed as a turn's sender is")
	}

	v, row := standInVideoFrom(t, b, k, 20, alice.ID)
	unlinked := v
	unlinked.MessageID = row.ID + 1000
	_, err := b.videoSender(unlinked)
	assert.ErrorIs(t, err, errNoVideoSender, "no such row")
	require.NoError(t, b.db.Delete(&Message{}, row.ID).Error)
	_, err = b.videoSender(v)
	assert.ErrorIs(t, err, errNoVideoSender, "a deleted row")
	assert.ErrorContains(t, err, "reading the sender of video "+v.Ref)

	closeTheDB(t, b, v)
	_, err = b.videoSender(v)
	require.Error(t, err, "a failed read")
	assert.NotErrorIs(t, err, errNoVideoSender)
	assert.ErrorContains(t, err, "reading the sender of video "+v.Ref)
}
