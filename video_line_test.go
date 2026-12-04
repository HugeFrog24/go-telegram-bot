package main

// H-C2 batch C1, HC2-15 (blind Task 6 r6 #2; scoped Task 6 r6 F-4): a place
// in the video line is freed once. The free a take returns runs at most
// once, whoever calls it and however often: a later call frees nothing and
// logs one error line. And the line's own free refuses, and logs, one with
// nothing held: a shared place when none is held, a person's place that the
// freeing take does not hold. No job frees twice today; before the guard a
// stray free took the shared count below zero, and then two groups' or
// channels' videos held the one shared place at once until a restart, and
// a person's second free removed the place of that person's next job.

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// lineTakers are who takes a place in the video line twice in a row, in
// two conversations: one person (their own place), and two sender chats
// (the shared place, one after the other).
var lineTakers = []struct {
	name        string
	first, next videoPerson
	held        func() bool // whether the place the two take is held
}{
	{"a person", videoPerson{id: 9801}, videoPerson{id: 9801}, func() bool { return placeHeldBy(9801) }},
	{"sender chats", videoPerson{id: -1009801, senderChat: true}, videoPerson{id: -1009802, senderChat: true},
		func() bool { return heldSenderChatPlaces() == 1 }},
}

// secondFree is what the error log says of a place's free called again.
const secondFree = "a place was freed a second time"

// HC2-15: a job's free of its place runs once. A job took the place and
// freed it, and the place's next job (the person's next video elsewhere;
// another sender chat's post) holds it now: the first job's free, called
// again, once and then by eight goroutines at once, frees nothing, so the
// next job's place stays held, and each call writes one line to the error
// log. The next job's own free then frees it.
func TestVideoPlace_AJobsSecondFreeFreesNothingAndIsLogged(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, who := range lineTakers {
		t.Run(who.name, func(t *testing.T) {
			hostSizedFor(t, 4) // two video jobs
			freshVideoPlaces(t)
			b, _ := historyTestBot(t, nil)
			_ = captureInfo(t)
			logged := captureErrorsLocked(t)
			ctx := context.Background()
			j1, err := b.takeVideoJob(ctx, chatKey(-1009811), 1, who.first)
			require.NoError(t, err)
			free := j1.freePlace // the take's free, as its job holds it
			j1.end()             // the job's own, one, free
			require.False(t, who.held(), "the first job freed the place")
			require.Zero(t, strings.Count(logged.String(), secondFree), "one free is not logged")

			j2, err := b.takeVideoJob(ctx, chatKey(-1009812), 2, who.next)
			require.NoError(t, err, "the place's next job takes it")
			free()
			assert.True(t, who.held(), "the first job's second free frees nothing: the next job's place stays")
			assert.Equal(t, 1, strings.Count(logged.String(), secondFree), "and is logged, once")

			var wg sync.WaitGroup
			for range 8 {
				wg.Add(1)
				go func() {
					defer wg.Done()
					free()
				}()
			}
			awaitGroup(t, &wg, "the frees at once")
			assert.True(t, who.held(), "however often, and whoever calls it")
			assert.Equal(t, 1, heldVideoPlaces(), "one place is held in all")
			assert.Equal(t, 9, strings.Count(logged.String(), secondFree), "each call is logged")
			assert.Equal(t, 9, strings.Count(logged.String(), "\n"), "one line each, and nothing else")

			j2.end()
			assert.False(t, who.held(), "the next job's own free frees it")
			requireJobsFree(t, b)
		})
	}
}

// HC2-15: the line's own free refuses a free with nothing held, and logs
// it. The shared place: one stray free with none held leaves the count at
// 0, not below, so of two sender chats' posts after it the second finds
// the one shared place taken. A person's place: the free of a take that no
// longer holds it (the person's next job took it since) leaves that job's
// place held; and with no place held at all it changes nothing either.
func TestVideoPlace_AFreeWithNothingHeldIsRefusedAndLogged(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	t.Run("the shared place", func(t *testing.T) {
		hostSizedFor(t, 4) // two video jobs
		freshVideoPlaces(t)
		b, _ := historyTestBot(t, nil)
		_ = captureInfo(t)
		logged := captureErrorsLocked(t)
		ctx := context.Background()
		strayFreeOfASharedPlace()
		assert.Zero(t, heldSenderChatPlaces(), "the count stays at 0")
		assert.Equal(t, 1, strings.Count(logged.String(), "a shared place was freed while none is held"), "logged, once")
		assert.Equal(t, 1, strings.Count(logged.String(), "\n"), "one line")

		c1, err := b.takeVideoJob(ctx, chatKey(-1009821), 1, videoPerson{id: -1009821, senderChat: true})
		require.NoError(t, err)
		assert.Equal(t, 1, heldSenderChatPlaces(), "a sender chat's post takes the one shared place")
		c2, err := b.takeVideoSlot(ctx, chatKey(-1009822), 2, false, videoPerson{id: -1009822, senderChat: true})
		assert.ErrorIs(t, err, errSenderChatPlaceTaken, "and another's finds it taken: the stray free made no second one")
		c2.end() // no job, unless the stray free made a place
		c1.end()
		requireJobsFree(t, b)
	})
	t.Run("a person's place", func(t *testing.T) {
		hostSizedFor(t, 4) // two video jobs
		freshVideoPlaces(t)
		b, _ := historyTestBot(t, nil)
		_ = captureInfo(t)
		logged := captureErrorsLocked(t)
		ctx := context.Background()
		const stale = "a person's place was freed that its job does not hold"
		p := videoPerson{id: 9831}
		j1, err := b.takeVideoJob(ctx, chatKey(-1009831), 1, p)
		require.NoError(t, err)
		first := placeTakeOf(p.id)
		require.NotZero(t, first, "the first job's take holds the person's place")
		j1.end()
		j2, err := b.takeVideoJob(ctx, chatKey(-1009832), 2, p)
		require.NoError(t, err, "the person's next job takes the place")

		freePersonsPlaceAs(p.id, first)
		assert.True(t, placeHeldBy(p.id), "the first take's free does not remove the next job's place")
		assert.Equal(t, 1, strings.Count(logged.String(), stale), "logged, once")
		_, err = b.takeVideoSlot(ctx, chatKey(-1009833), 3, false, p)
		assert.ErrorIs(t, err, errVideoPlaceTaken, "the person's place is still taken")

		j2.end()
		require.False(t, placeHeldBy(p.id), "the next job's own free frees it")
		freePersonsPlaceAs(p.id, first)
		assert.Zero(t, heldVideoPlaces(), "with no place held, it changes nothing")
		assert.Equal(t, 2, strings.Count(logged.String(), stale), "and is logged")
		assert.Equal(t, 2, strings.Count(logged.String(), "\n"), "two lines in all")
		requireJobsFree(t, b)
	})
}
