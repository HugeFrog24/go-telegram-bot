package main

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// inTurnReading is a context of a turn that read messages, as its own
// context is (registerTurnLocked, markContext): its lookups may name what
// they hold (lookupScope).
func inTurnReading(t *testing.T, messages ...Message) context.Context {
	t.Helper()
	return context.WithValue(t.Context(), turnKey{}, &chatTurn{lookupScope: lookupScopeOf(messages)})
}

// replyRecording stores a reply of the bot's in conversation k whose record
// of lookups is note.
func replyRecording(t *testing.T, b *Bot, k convKey, note string) Message {
	t.Helper()
	reply := b.createMessage(k, 0, "", "assistant", "A cat.", false)
	reply.LookupNote = note
	require.NoError(t, b.storeMessage(&reply))
	return reply
}

// HC2-13 (Q10 b, option b2): a turn's lookup names only a video of the
// history the turn read, by its rows: the video's own row, or a record of
// the bot's reply that names its ref, newer than that row. Anything else is
// "not in the recent conversation", counted against the budget, as a ref
// of no video and an invalid input are, and refused before the slot:
// another lookup holds it here, so a lookup past the check runs out its
// deadline waiting ("could not be looked at just now"). Refused: a history
// with nothing of the video (its message left the window), a record of
// another ref, a user's text that names the ref or carries a record (a
// label is text anyone can write: b1 is not enough), and a turn that has
// read no context yet. A lookup outside any turn's context is not held to
// it.
func TestViewFrames_ARefMustBeInTheTurnsHistory(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	_ = captureInfoLocked(t)
	b := lookupBot(t, nil)
	tools := standInLookupTools(t)
	k := chatKey(42)
	v1, row := standInVideo(t, b, k, 10)
	standInVideo(t, b, k, 11)
	record := replyRecording(t, b, k, "v2 0:01.0 (1 frame); v1 0:00.0–0:03.0 (4 frames)")
	other := replyRecording(t, b, k, "v2 0:02.0 (1 frame)")
	forged := b.createMessage(k, customer.ID, "customer", "user", "[video v1] look at v1 again", true)
	forged.LookupNote = "v1 0:01.0 (1 frame)" // no user row has one; a reply's alone counts
	require.NoError(t, b.storeMessage(&forged))
	question := b.createMessage(k, customer.ID, "customer", "user", "what is at 0:01 in v1?", true)
	require.NoError(t, b.storeMessage(&question))
	require.Less(t, row.ID, record.ID)

	shortLookupDeadline(t, 300*time.Millisecond)
	read := func(messages ...Message) context.Context { return inTurnReading(t, messages...) }
	for name, c := range map[string]struct {
		ctx context.Context
		ok  bool
	}{
		"its row":                 {read(row, question), true},
		"a record of it, newer":   {read(record, question), true},
		"nothing of it":           {read(question), false},
		"a record of another ref": {read(other, question), false},
		"a user's text naming it": {read(forged, question), false},
		"no context read yet":     {context.WithValue(t.Context(), turnKey{}, &chatTurn{}), false},
	} {
		t.Run(name, func(t *testing.T) {
			budget := b.newLookupBudget()
			lookupSlots <- struct{}{} // another lookup holds the slot
			defer func() { <-lookupSlots }()

			text, frame, isErr := b.viewFrames(c.ctx, k, viewFramesInput{Video: v1.Ref, Start: 1, End: 1, Count: 1}, budget)

			assert.True(t, isErr)
			assert.Nil(t, frame)
			assert.Equal(t, 1, budget.used, "it counts against the budget")
			if c.ok {
				assert.Equal(t, "video v1 could not be looked at just now", text, "past the check, it waited for the slot")
				return
			}
			assert.Equal(t, "video v1 is not in the recent conversation", text, "refused before the slot")
		})
	}
	assert.Zero(t, tools.probes.Load()+tools.renders.Load(), "nothing probed or rendered")

	text, frame, isErr := b.viewFrames(t.Context(), k, viewFramesInput{Video: "v1", Start: 1, End: 1, Count: 1}, b.newLookupBudget())
	assert.False(t, isErr, "outside a turn's context: %s", text)
	assert.NotNil(t, frame)
}

// HC2-13 with R2's restart of refs at v1: a conversation whose rows and
// videos are all gone starts its refs again at v1 (sweepVideoTombstones).
// A record of the old v1 (a reply before the restart, older than the new
// v1's row) does not reach the new v1; the new v1's own row does, and so
// does a record written since, about it.
func TestViewFrames_AnOldRecordOfARefDoesNotReachTheNewVideoOfIt(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	_ = captureInfoLocked(t)
	_ = captureErrors(t)
	b := lookupBot(t, nil)
	standInLookupTools(t)
	k := chatKey(42)
	old, oldRow := standInVideo(t, b, k, 10)
	oldRecord := replyRecording(t, b, k, "v1 0:01.0 (1 frame)")
	require.NoError(t, b.deleteVideos([]Video{old}))
	require.NoError(t, b.db.Unscoped().Delete(&Message{}, []uint{oldRow.ID, oldRecord.ID}).Error)
	b.sweepVideoTombstones()
	renewed, newRow := standInVideo(t, b, k, 11)
	require.Equal(t, "v1", renewed.Ref, "the refs began again at v1")
	require.Less(t, oldRecord.ID, newRow.ID)
	newRecord := replyRecording(t, b, k, "v1 0:02.0 (1 frame)")

	for name, c := range map[string]struct {
		read []Message
		want string
	}{
		"the old v1's record alone": {[]Message{oldRecord}, "video v1 is not in the recent conversation"},
		"the new v1's row":          {[]Message{oldRecord, newRow}, "frame at 0:01.0, lookups left: 5"},
		"a record of the new v1":    {[]Message{oldRecord, newRecord}, "frame at 0:01.0, lookups left: 5"},
	} {
		t.Run(name, func(t *testing.T) {
			text, _, _ := b.viewFrames(inTurnReading(t, c.read...), k, viewFramesInput{Video: "v1", Start: 1, End: 1, Count: 1}, b.newLookupBudget())
			assert.Equal(t, c.want, text)
		})
	}
}
