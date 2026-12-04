package main

// H-C2 batch B2b round 2, R2-1 (blind hc2b2b #2; the controller's ruling):
// a lookup is charged to the person whose turn asks for it and to the
// sender of the video it decodes, each the whole hold, once when they are
// one bucket; it is refused before the slot when either has nothing left;
// the video's sender is read from the video's message's row, and a failed
// read is a failed lookup, never a free one.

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
// Mallory sent, each lookup holding the slot 20 s: both shares go down
// together, each by the whole hold, and 17 lookups empty both (300 s at
// 20 s a lookup, less what refills meanwhile); the ledger holds those two
// alone. Then Alice is refused as an asker, here and in her private chat
// with another bot of the process, the tools left on; and so is Mallory,
// in a turn of her own: the lookups of her video cost her share. Before
// R2-1 the video's sender kept a full share, and was served.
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
		require.InDelta(t, 300-20*float64(looked)+float64(looked-1)*20/12, shareLeft(asker), 1e-9, "lookup %d: the asker, the whole hold", looked)
		require.Equal(t, shareLeft(asker), shareLeft(sender), "lookup %d: the video's sender, the whole hold too", looked)
	}
	assert.Equal(t, 17, looked)
	assert.InDelta(t, -40.0/3, shareLeft(sender), 1e-9, "the video's sender is left what the asker is")
	assert.Equal(t, 2, sharesHeld(), "the asker's and the video's sender's, no one else's")

	other := lookupBot(t, nil) // another bot of the process
	private := chatKey(alice.ID)
	standInVideoFrom(t, other, private, 1, alice.ID)
	text, budget := lookAs(t, other, private, alice.ID)
	assert.Equal(t, lookupShareUsed, text, "the asker, in her private chat with another bot")
	assert.False(t, budget.refused, "the tools stay on")

	text, budget = lookAs(t, b, group, mallory.ID)
	assert.Equal(t, lookupShareUsed, text, "the video's sender, in a turn of her own")
	assert.False(t, budget.refused)
	assert.Equal(t, int32(17), tools.renders.Load())
}

// Once a video's sender has nothing of their share left, that video's
// lookups are refused for everyone, before the slot (the test holds it: a
// lookup that asked for it would wait out its deadline, and be logged as
// could not, with an error), with a text that names no person, "could not
// be looked at just now", and an outcome of its own in the log. Each uses
// one of its call's lookups and leaves the tools on; nothing is probed,
// rendered or charged, and no error is logged. The sender's own turn reads
// the asker's text. The same asker's lookup of a third person's video
// still runs, and is charged to her and to that person; and once the first
// sender's share has refilled above zero, their video is looked at again.
func TestViewFrames_AVideoWhoseSendersShareIsUsedUpIsRefusedForEveryone(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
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
	lookupShares.charge(sender, lookupShareSize*time.Second, lookupShareClock())
	require.Equal(t, 0.0, shareLeft(sender), "0 is no share")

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
	text, _ := lookAs(t, b, k, mallory.ID)
	assert.Equal(t, lookupShareUsed, text, "the sender's own turn: the asker's refusal comes first")
	<-lookupSlots
	assert.Equal(t, len(askers), strings.Count(logged.String(), ": video sender's share used ("), "the log names the outcome")
	assert.NotContains(t, logged.String(), ": could not (", "an operator can tell it from a failed render")
	assert.Empty(t, errs.String(), "a refusal, not a failure: no error logged")
	assert.Zero(t, tools.probes.Load()+tools.renders.Load(), "nothing probed or rendered")
	assert.Equal(t, 1, sharesHeld(), "nothing charged: the sender's entry alone")
	assert.Equal(t, 0.0, shareLeft(sender))

	holdsSlot(tools, 30*time.Second)
	text, _ = lookAt(t, b, k, alice.ID, "v2")
	assert.Equal(t, lookedAt, text, "a third person's video is looked at")
	assert.Equal(t, 270.0, shareLeft(lookupPerson(alice.ID)), "charged to the asker")
	assert.Equal(t, 270.0, shareLeft(lookupPerson(customer.ID)), "and to that video's sender")
	assert.InDelta(t, 2.5, shareLeft(sender), 1e-9, "the first sender's share only refilled: 30 s on")
	text, _ = lookAs(t, b, k, alice.ID)
	assert.Equal(t, lookedAt, text, "above zero again: the video is looked at")
	assert.InDelta(t, 2.5+2.5-30, shareLeft(sender), 1e-9)
	assert.InDelta(t, 270+2.5-30, shareLeft(lookupPerson(alice.ID)), 1e-9)
}

// A lookup of one's own video is charged once: the asker's bucket and the
// video's sender's are one (shareKey). A person's own video; a channel's
// own post; and a channel's turn into a video another channel, or the
// group's anonymous admin, posted: every sender chat's bucket is the one.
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
			assert.Equal(t, 270.0, shareLeft(lookupPerson(c.asker)), "the hold, once")
			assert.Equal(t, 270.0, shareLeft(lookupPerson(c.sender)))
			assert.Equal(t, 1, sharesHeld(), "one bucket")
		})
	}
}

// A video posted as a group or channel is charged to the sender chats' one
// bucket, whoever asks: its message's row's sender is the sender chat
// (senderOf's id, negative), not Telegram's stand-in user. The video comes
// in through the bot's own intake here, so the row is what the bot stores
// for such a post.
func TestHandleUpdate_AVideoPostedAsAGroupOrChannelIsChargedToTheSenderChatsShare(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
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
			assert.Equal(t, 270.0, shareLeft(lookupPerson(alice.ID)), "the asker")
			assert.Equal(t, 270.0, shareLeft(videoPerson{senderChat: true}), "the sender chats' one bucket")
			assert.Equal(t, 2, sharesHeld())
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
	assert.Equal(t, 270.0, shareLeft(lookupPerson(alice.ID)), "the asker")
	assert.Equal(t, 270.0, shareLeft(lookupPerson(mallory.ID)), "the video's sender, from its message's row")
	assert.Equal(t, 2, sharesHeld())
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
			assert.Zero(t, sharesHeld(), "nothing charged")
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
