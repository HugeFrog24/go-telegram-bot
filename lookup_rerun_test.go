package main

// H-C2 batch B2b round 3, R3-3 (the scoped re-check of round 2, its
// findings 1 and 2): statements of the lookups' fairness that were held by
// reading the code get a test. A lookup that never got the slot charges no
// one; a turn restarted for a removal keeps its asker; a turn restarted by
// an edit has the editor as its asker; and many askers at once take a
// video's sender's videos' share about two deadlines below zero at most.
// The scoped reviewer's probes (probes/hc2-B2b-r2-scoped/tools/probe),
// adopted and brought into line with the two shares (R3-1).

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A lookup that waited for the slot and ran out of its deadline without it
// charges no one: neither its asker's share nor the videos' share of its
// video's sender, though the shares' clock, the process's own here, moved
// on through all of its wait. Nothing is probed or rendered; the lookup
// could not be looked at, with its error logged, one lookup used, the
// tools on.
func TestViewFrames_ALookupThatNeverGetsTheSlotChargesNoOne(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	freshLookupShares(t)
	logged := captureInfoLocked(t)
	errs := captureErrorsLocked(t)
	lookupShareClock = processShareClock // the wait takes time by the shares' clock too
	t.Cleanup(func() { lookupShareClock = shareClock.Monotonic })
	const deadline = 300 * time.Millisecond
	shortLookupDeadline(t, deadline)
	b := lookupBot(t, nil)
	tools := standInLookupTools(t)
	k := chatKey(groupChatID)
	standInVideoFrom(t, b, k, 10, mallory.ID)
	lookupSlots <- struct{}{} // the slot is taken for the whole of the lookup's deadline
	t.Cleanup(func() { <-lookupSlots })
	began := time.Now()

	text, budget := lookAs(t, b, k, alice.ID)

	assert.Equal(t, couldNotV1, text)
	assert.GreaterOrEqual(t, time.Since(began), deadline, "it waited its deadline out")
	assert.Zero(t, sharesHeld()+videoSharesHeld(), "no one charged")
	assert.Equal(t, lookupShareSize, shareLeft(lookupPerson(alice.ID)), "the asker's share")
	assert.Equal(t, lookupShareSize, videoShareLeft(lookupPerson(mallory.ID)), "the video's sender's videos' share")
	assert.Zero(t, tools.probes.Load()+tools.renders.Load(), "nothing probed or rendered")
	assert.Equal(t, 1, budget.used, "it used one of the call's lookups")
	assert.False(t, budget.refused, "the tools stay on")
	assert.Contains(t, logged.String(), ": could not (")
	assert.Contains(t, errs.String(), "waiting for a lookup slot")
}

// Nine askers, each with a full asker's share, start lookups of one
// sender's video through two bots of the process, on the real clock, each
// let through on the last slot-second of that sender's videos' share: the
// first holds the slot to its deadline, and the others are let through
// just before it is charged. The videos' share goes about two deadlines
// below 0 at most, however many askers there are, since the slot is one
// and each lookup's hold lies within its own deadline; the askers are
// charged the same holds between them, each its own; the sender's own
// asker's share is untouched; and a tenth asker is refused at once, for
// the sender's share.
func TestViewFrames_ManyAskersAtOnceTakeAVideosShareAboutTwoDeadlinesBelowZero(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	freshLookupShares(t)
	_ = captureInfoLocked(t)
	_ = captureErrorsLocked(t)
	lookupShareClock = processShareClock
	t.Cleanup(func() { lookupShareClock = shareClock.Monotonic })
	const deadline = 1500 * time.Millisecond
	shortLookupDeadline(t, deadline)
	b := lookupBot(t, nil)
	other := lookupBot(t, nil) // a second bot of the process, with a store of its own
	tools := standInLookupTools(t)
	k := chatKey(groupChatID)
	standInVideoFrom(t, b, k, 10, mallory.ID)
	standInVideoFrom(t, other, k, 10, mallory.ID)
	tools.set(nil, nil, func(ctx context.Context, _ string, _ sheetSpec) error {
		<-ctx.Done() // holds the slot to the lookup's deadline, as a heavy render does
		return ctx.Err()
	})
	sender := lookupPerson(mallory.ID)
	lookupVideoShares.charge(sender, time.Duration((lookupShareSize-0.001)*float64(time.Second)), lookupShareClock())
	require.True(t, lookupVideoShares.has(sender, lookupShareClock()), "a last sliver of the sender's videos' share")

	const n = 9
	bots := make([]*Bot, n)
	turns := make([]context.Context, n)
	for i := range n {
		bots[i] = b
		if i%2 == 1 {
			bots[i] = other
		}
		turns[i] = inTurnOf(context.Background(), t, bots[i], int64(9001+i))
	}
	texts := make([]string, n)
	var wg sync.WaitGroup
	look := func(i int) {
		defer wg.Done()
		texts[i], _, _ = bots[i].viewFrames(turns[i], k, viewFramesInput{Video: "v1", Start: 1, End: 1, Count: 1}, bots[i].newLookupBudget())
	}
	wg.Add(1)
	go look(0)
	time.Sleep(deadline - 250*time.Millisecond) // just before the first is charged
	for i := 1; i < n; i++ {
		wg.Add(1)
		go look(i)
		time.Sleep(20 * time.Millisecond)
	}
	wg.Wait()

	now := lookupShareClock()
	left := lookupVideoShares.left(sender, now)
	total, worst := 0.0, 0.0
	for i := range n {
		used := lookupShareSize - lookupShares.left(lookupPerson(int64(9001+i)), now)
		total, worst = total+used, max(worst, used)
		assert.NotEqual(t, lookupShareUsed, texts[i], "asker %d has a share of its own", i)
	}
	began := time.Now()
	text, _, _ := b.viewFrames(inTurnOf(context.Background(), t, b, 9100), k, viewFramesInput{Video: "v1", Start: 1, End: 1, Count: 1}, b.newLookupBudget())
	assert.Equal(t, couldNotV1, text, "a tenth asker is refused for the sender's share")
	assert.Less(t, time.Since(began), deadline/3, "at once: it asked for no slot")
	t.Logf("deadline %.2f s; the sender's videos' share after %d askers' lookups let through on one last sliver: %.3f slot-seconds (%.2f deadlines below 0); "+
		"the askers were charged %.3f in all, %.3f at most each; renders %d",
		deadline.Seconds(), n, left, -left/deadline.Seconds(), total, worst, tools.renders.Load())
	assert.Less(t, left, 0.0)
	assert.GreaterOrEqual(t, left, -(2*deadline.Seconds() + 0.75), "about two deadlines below 0 at most")
	assert.InDelta(t, 0.001-left, total, 1.0, "the askers are charged the same holds between them (less what refilled)")
	assert.LessOrEqual(t, worst, deadline.Seconds()+0.75, "each asker its own hold")
	assert.Equal(t, lookupShareSize, lookupShares.left(sender, now), "the sender's own asker's share is untouched")
	assert.Zero(t, len(lookupSlots))
}

// The rerun rule's restart case, read at the function the texts name
// (restartForRemovalLocked). A text turn answers Alice's message and
// Bob's, so its request is the newest one's, Bob's; a newer message of
// Alice's then joins the conversation. Restarted for a removal, the turn
// keeps the asker it had: its rerun is the stopped turn's request, Bob's,
// not the sender's of what is now the newest message. And a newer
// message's request already collected behind the turn stays: its sender,
// Alice, is the asker.
func TestTurnLookupPerson_ATurnRestartedForARemovalKeepsItsAsker(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	bob := &models.User{ID: 206, Username: "bob"}
	for name, collected := range map[string]bool{"no rerun collected": false, "a newer message's request collected": true} {
		t.Run(name, func(t *testing.T) {
			b, _ := historyTestBot(t, nil)
			_ = captureInfo(t)
			k := chatKey(groupChatID)
			to := replyTarget{chatID: groupChatID, shared: true}
			storeTextIn(t, b, k, alice, "first")
			his := storeTextIn(t, b, k, bob, "second")
			turn, ctx, ok := b.beginTextTurn(turnRequest{ctx: context.Background(), userID: bob.ID}.to(to), his.Seq)
			require.True(t, ok)
			defer b.finishTurn(turn)
			require.Equal(t, lookupPerson(bob.ID), b.turnLookupPerson(ctx), "the newest message's sender, as the turn began")
			newer := storeTextIn(t, b, k, alice, "third")
			want := bob.ID
			b.chatMemoriesMu.Lock()
			b.turnsMu.Lock()
			if collected {
				hers := turnRequest{ctx: context.Background(), userID: alice.ID}.to(to)
				collectLocked(turn, &hers, newer.Seq, newer.Seq)
				want = alice.ID
			}
			b.restartForRemovalLocked(k, turn, removal{})
			rerun, reason := turn.rerun, turn.reason
			b.turnsMu.Unlock()
			b.chatMemoriesMu.Unlock()

			require.NotNil(t, rerun)
			assert.Equal(t, cancelRestart, reason)
			assert.Equal(t, want, rerun.userID)
			asker := b.turnLookupPerson(context.WithValue(context.Background(), turnKey{}, &chatTurn{req: *rerun}))
			assert.Equal(t, lookupPerson(want), asker)
		})
	}
}

// A turn restarted by an edit is the edit's request's, so its asker is
// the editor, the sender of the edited message: here Alice, whose message
// is the older of the two the turn answers, not Bob, the newest one's
// sender, who was the asker before the edit.
func TestTurnLookupPerson_ATurnRestartedByAnEditHasTheEditorAsItsAsker(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	bob := &models.User{ID: 206, Username: "bob"}
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	k := chatKey(groupChatID)
	to := replyTarget{chatID: groupChatID, shared: true}
	hers := storeTextIn(t, b, k, alice, "first")
	his := storeTextIn(t, b, k, bob, "second")
	turn, ctx, ok := b.beginTextTurn(turnRequest{ctx: context.Background(), userID: bob.ID}.to(to), his.Seq)
	require.True(t, ok)
	defer b.finishTurn(turn)
	require.Equal(t, lookupPerson(bob.ID), b.turnLookupPerson(ctx), "the newest message's sender, before the edit")

	edit := turnRequest{ctx: context.Background(), userID: alice.ID, joinedSeq: hers.Seq, firstSeq: hers.Seq}.to(to)
	require.True(t, b.restartForEdit(edit, hers.Seq), "the edit restarts the turn")

	b.turnsMu.Lock()
	rerun := turn.rerun
	b.turnsMu.Unlock()
	require.NotNil(t, rerun)
	assert.Equal(t, alice.ID, rerun.userID, "the rerun is the edit's request")
	asker := b.turnLookupPerson(context.WithValue(context.Background(), turnKey{}, &chatTurn{req: *rerun}))
	assert.Equal(t, lookupPerson(alice.ID), asker, "the editor, not the newest message's sender")
}
