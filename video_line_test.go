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
//
// HC2-14 (blind Task 6 r6 #1; the controller's rulings 1 to 3): a sender
// chat's post waits for the sender chats' shared place, first come, first
// served, on its update's context and within one deadline for the place and
// the slot together (videoSlotWait, counted from when it begins to wait for
// the place), instead of being busy at once. A person's own place stays a
// try-take. A waiter that leaves hands on a place that reached it as it
// left. The place is the process's, one for every bot.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-telegram/bot/models"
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
		shortSlotWait(t, 200*time.Millisecond)
		c2, err := b.takeVideoSlot(ctx, chatKey(-1009822), 2, false, videoPerson{id: -1009822, senderChat: true})
		assert.ErrorIs(t, err, errVideoBusy, "and another's waits for it in vain: the stray free made no second one")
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

// heldRenders holds every render of a test's stand-in tools until the test
// lets it go (holdRenders).
type heldRenders struct {
	began chan int      // each render's video's id, as it begins
	gate  chan struct{} // a render goes on for each value sent; closed by rest
	open  sync.Once
}

// holdRenders makes every render of tools wait for the test. As a render
// begins, began carries its video's id: the one of ids (the files "v<id>")
// whose file was fetched and that no render was told of yet, one video job
// rendering at a time on the hosts these tests size. next lets one render
// go on; rest, and the test's end, every one.
func holdRenders(t *testing.T, tools *standInTools, files *videoFiles, ids ...int) *heldRenders {
	t.Helper()
	h := &heldRenders{began: make(chan int, len(ids)), gate: make(chan struct{})}
	var mu sync.Mutex
	told := map[int]bool{}
	tools.inRender = func() {
		mu.Lock()
		for _, id := range ids {
			if !told[id] && files.gotten(fmt.Sprintf("v%d", id)) > 0 {
				told[id] = true
				h.began <- id
				break
			}
		}
		mu.Unlock()
		<-h.gate
	}
	t.Cleanup(h.rest)
	return h
}

// rest lets every render go on, those that begin later too. No next after
// it. The test's end calls it.
func (h *heldRenders) rest() { h.open.Do(func() { close(h.gate) }) }

// next lets the render that waits go on.
func (h *heldRenders) next(t *testing.T) {
	t.Helper()
	select {
	case h.gate <- struct{}{}:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for a render to let go")
	}
}

// watchedNotBusy asserts that conversation k's video message id was
// watched: one sheet, no note.
func watchedNotBusy(t *testing.T, b *Bot, k convKey, id int) {
	t.Helper()
	row := rowOf(t, b, k, id)
	assert.Len(t, row.ImageLabels, 1, "message %d is watched", id)
	assert.Nil(t, row.MediaNotes, "message %d is not busy", id)
}

// sharedPlaceWords is what the log says of a video whose wait for the sender
// chats' shared place ran out, before the deadline's length.
const sharedPlaceWords = "the place every group's and channel's video shares did not come free within "

// HC2-14: sender chats' posts are served in the order they came. On a
// "2-CPU" sizing (one video job), the slot wait's deadline its default
// (five minutes): while an anonymous admin's video in one group renders,
// holding the sender chats' shared place, a channel's video in a second
// group and an anonymous admin's in a third wait for the place, nothing of
// them fetched, one place held in all. As each ends, the place goes to the
// post that asked first, still one place, and all three are watched.
func TestVideoPlace_SenderChatsPostsAreServedInTheOrderTheyCame(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	hostSizedFor(t, 2)
	require.Equal(t, 1, cap(videoJobSlots), "2 CPUs: one video job")
	b, _, _, files := videoTurnBot(t)
	_ = captureInfo(t)
	tools := standInVideoTools(t)
	renders := holdRenders(t, tools, files, 200, 201, 202)
	posts := []*models.Update{
		anonymousVideoIn(models.Chat{ID: -1009851, Type: models.ChatTypeSupergroup}, 200),
		channelVideoIn(models.Chat{ID: -1009852, Type: models.ChatTypeSupergroup}, 0, &models.Chat{ID: -1009853, Type: models.ChatTypeChannel, Title: "c"}, 201),
		anonymousVideoIn(models.Chat{ID: -1009854, Type: models.ChatTypeSupergroup}, 202),
	}
	var done []<-chan struct{}
	for i, u := range posts {
		files.put(fmt.Sprintf("v%d", 200+i), standInClip)
		done = append(done, sendIn(context.Background(), b, u))
		if i == 0 {
			require.Equal(t, 200, await(t, renders.began, "the first post's render"))
			continue
		}
		require.Eventually(t, func() bool { return sharedPlaceWaiters() == i }, 10*time.Second, time.Millisecond,
			"post %d waits for the shared place", i)
	}
	assert.Zero(t, files.gotten("v201")+files.gotten("v202"), "nothing of a waiting post is fetched")
	assert.Equal(t, 1, heldVideoPlaces(), "one place in all")

	for i := 1; i < len(posts); i++ {
		renders.next(t)
		require.Equal(t, 200+i, await(t, renders.began, "the next post's render"), "first come, first served")
		assert.Equal(t, len(posts)-1-i, sharedPlaceWaiters(), "the others still wait")
		assert.Equal(t, 1, heldSenderChatPlaces(), "the place went on: still one, held once")
	}
	renders.next(t)
	for i, d := range done {
		await(t, d, "a post's update")
		watchedNotBusy(t, b, convIn(posts[i]), 200+i)
	}
	waitAllIdle(t, b)
	requireJobsFree(t, b)
}

// HC2-14, ruling 1: one deadline for the place and the slot. On a "2-CPU"
// sizing (one video job), the slot wait's deadline 2 s: an anonymous
// admin's video renders; a channel's post waits for the shared place; a
// person's video waits for the slot. After about 1 s the first ends: the
// place goes to the channel's post, and the slot to the person's video,
// which came to the slot line first and renders past every deadline here.
// The channel's post, which waited about 1 s for the place, has only the
// rest of its 2 s for the slot: it is busy 2 s after it began to wait, not
// a full slot wait after it got the place; nothing of it is fetched; it
// keeps no place; and its log line says what it waited for.
func TestVideoPlace_ASenderChatsPostHasOneDeadlineForThePlaceAndTheSlot(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	const wait = 2 * time.Second
	hostSizedFor(t, 2)
	require.Equal(t, 1, cap(videoJobSlots), "2 CPUs: one video job")
	shortSlotWait(t, wait)
	b, _, _, files := videoTurnBot(t)
	logged := captureInfo(t)
	tools := standInVideoTools(t)
	renders := holdRenders(t, tools, files, 210, 211, 212)
	p := &models.User{ID: 9861, Username: "p"}
	groupA := models.Chat{ID: -1009861, Type: models.ChatTypeSupergroup}
	groupB := models.Chat{ID: -1009862, Type: models.ChatTypeSupergroup}
	channel := &models.Chat{ID: -1009863, Type: models.ChatTypeChannel, Title: "c"}
	for _, id := range []int{210, 211, 212} {
		files.put(fmt.Sprintf("v%d", id), standInClip)
	}

	first := sendIn(context.Background(), b, anonymousVideoIn(groupA, 210))
	require.Equal(t, 210, await(t, renders.began, "the anonymous admin's video's render"))
	start := time.Now()
	post := sendIn(context.Background(), b, channelVideoIn(groupB, 0, channel, 211))
	require.Eventually(t, func() bool { return sharedPlaceWaiters() == 1 }, 10*time.Second, time.Millisecond, "the channel's post waits for the shared place")
	persons := sendIn(context.Background(), b, videoIn(privateChatOf(p), p, 212))
	require.Eventually(t, func() bool { return placeHeldBy(p.ID) }, 10*time.Second, time.Millisecond, "the person's video waits for the slot")
	time.Sleep(wait/2 - time.Since(start)) // about half the post's deadline goes by at the place
	renders.next(t)                        // the first ends: the place to the post, the slot to the person's video
	handedOn := time.Since(start)
	require.Equal(t, 212, await(t, renders.began, "the person's video's render"), "it came to the slot line first")
	assert.Zero(t, sharedPlaceWaiters(), "the post has the place, and waits for the slot")

	await(t, post, "the channel's post's update: busy at its one deadline")
	took := time.Since(start)
	assert.GreaterOrEqual(t, took, wait, "not before its deadline")
	assert.Less(t, took, handedOn+wait-300*time.Millisecond,
		"its deadline is counted from when it began to wait for the place (it got the place after %v, and was busy after %v)", handedOn, took)
	row := rowOf(t, b, chatKey(groupB.ID), 211)
	assert.Equal(t, []MediaNote{{TelegramMessageID: 211, Note: placeBusy}}, row.MediaNotes, "busy")
	assert.Zero(t, files.gotten("v211"), "nothing fetched")
	assert.Zero(t, heldSenderChatPlaces(), "it keeps no place")
	assert.Contains(t, logged.String(), fmt.Sprintf("video message %d in chat %v not watched: no video job slot came free within %v, "+
		"its wait for the place every group's and channel's video shares included", row.ID, chatKey(groupB.ID), wait))

	renders.next(t)
	await(t, first, "the anonymous admin's update")
	await(t, persons, "the person's update")
	waitAllIdle(t, b)
	watchedNotBusy(t, b, chatKey(groupA.ID), 210)
	watchedNotBusy(t, b, chatKey(p.ID), 212)
	requireJobsFree(t, b)
}

// HC2-14: a waiter whose update's context ends leaves the queue at once,
// long before its deadline (the default, five minutes), with nothing
// fetched and no note; and the place goes to the post behind it.
func TestVideoPlace_ASenderChatsPostWhoseUpdateEndsLeavesTheQueue(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	hostSizedFor(t, 2)
	b, _, _, files := videoTurnBot(t)
	_ = captureInfo(t)
	tools := standInVideoTools(t)
	renders := holdRenders(t, tools, files, 220, 221, 222)
	groupA := models.Chat{ID: -1009871, Type: models.ChatTypeSupergroup}
	groupB := models.Chat{ID: -1009872, Type: models.ChatTypeSupergroup}
	groupC := models.Chat{ID: -1009873, Type: models.ChatTypeSupergroup}
	channel := &models.Chat{ID: -1009874, Type: models.ChatTypeChannel, Title: "c"}
	for _, id := range []int{220, 221, 222} {
		files.put(fmt.Sprintf("v%d", id), standInClip)
	}
	first := sendIn(context.Background(), b, anonymousVideoIn(groupA, 220))
	require.Equal(t, 220, await(t, renders.began, "the first post's render"))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	second := sendIn(ctx, b, channelVideoIn(groupB, 0, channel, 221))
	require.Eventually(t, func() bool { return sharedPlaceWaiters() == 1 }, 10*time.Second, time.Millisecond, "the second post waits for the shared place")
	third := sendIn(context.Background(), b, anonymousVideoIn(groupC, 222))
	require.Eventually(t, func() bool { return sharedPlaceWaiters() == 2 }, 10*time.Second, time.Millisecond, "the third waits behind it")

	cancel()
	await(t, second, "the second post's update, ended")
	assert.Equal(t, 1, sharedPlaceWaiters(), "it left the queue")
	assert.Equal(t, 1, heldSenderChatPlaces(), "the place is still the first's")
	renders.next(t)
	require.Equal(t, 222, await(t, renders.began, "the third post's render"), "the place goes to the post behind the one that left")
	renders.next(t)
	await(t, first, "the first post's update")
	await(t, third, "the third post's update")
	waitAllIdle(t, b)

	assert.Zero(t, files.gotten("v221"), "nothing of the post that left is fetched")
	assert.Nil(t, rowOf(t, b, chatKey(groupB.ID), 221).MediaNotes, "and it gets no note: its update ended")
	watchedNotBusy(t, b, chatKey(groupA.ID), 220)
	watchedNotBusy(t, b, chatKey(groupC.ID), 222)
	requireJobsFree(t, b)
}

// endingContext is a context whose end the test sets off by a send on done,
// which returns once the one waiting on Done has taken it.
type endingContext struct {
	context.Context
	done  chan struct{}
	ended atomic.Bool
}

func (c *endingContext) Done() <-chan struct{} { return c.done }

func (c *endingContext) Err() error {
	if c.ended.Load() {
		return context.Canceled
	}
	return nil
}

// HC2-14: a waiter that leaves just as the place reaches it hands it on.
// The shared place is held, and two posts wait for it. The first waiter's
// wait ends (its deadline fires; its context ends), and before it has left
// the queue the holder's free gives it the place: the test holds the line's
// lock from before the waiter's wait ends until after the free's part under
// it, so the waiter finds the place its own as it leaves. It keeps none: it
// returns its wait's error, and the place goes to the waiter behind it. So
// no place is lost, none is held by a job that is not there, and no free is
// refused.
func TestVideoPlace_AWaiterThatLeavesAsThePlaceReachesItHandsItOn(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, c := range []struct {
		name string
		end  func(ctx *endingContext, deadline chan time.Time) // ends the waiter's wait: it returns once the waiter took it
		want error
	}{
		{"its deadline fires", func(_ *endingContext, deadline chan time.Time) { deadline <- time.Now() }, errVideoBusy},
		{"its context ends", func(ctx *endingContext, _ chan time.Time) { ctx.ended.Store(true); ctx.done <- struct{}{} }, context.Canceled},
	} {
		t.Run(c.name, func(t *testing.T) {
			freshVideoPlaces(t)
			logged := captureErrorsLocked(t)
			bg := context.Background()
			_, err := takeSharedPlace(bg, nil) // the holder: its free is run below, by hand
			require.NoError(t, err)
			ctx := &endingContext{Context: bg, done: make(chan struct{})}
			deadline := make(chan time.Time)
			leaver := make(chan error, 1)
			go func() {
				free, err := takeSharedPlace(ctx, deadline)
				if free != nil {
					free() // it left with a place: handed back, and told below by its nil error
				}
				leaver <- err
			}()
			require.Eventually(t, func() bool { return sharedPlaceWaiters() == 1 }, 5*time.Second, time.Millisecond, "the first waiter waits")
			behind := make(chan func(), 1)
			go func() {
				free, _ := takeSharedPlace(bg, nil)
				behind <- free
			}()
			require.Eventually(t, func() bool { return sharedPlaceWaiters() == 2 }, 5*time.Second, time.Millisecond, "the second waits behind it")

			lockVideoLine()
			c.end(ctx, deadline)              // the waiter's wait is over: it waits for the line's lock, to leave the queue
			held := handOnSharedPlaceLocked() // the holder's free reaches it first
			unlockVideoLine()
			require.True(t, held)

			assert.ErrorIs(t, await(t, leaver, "the waiter that left"), c.want, "it returns its wait's error")
			free := await(t, behind, "the waiter behind it")
			require.NotNil(t, free, "the place went on to the waiter behind it")
			assert.Equal(t, 1, heldSenderChatPlaces(), "held once")
			assert.Zero(t, sharedPlaceWaiters())
			free()
			assert.Zero(t, heldSenderChatPlaces(), "and back to the line: no place is lost")
			assert.Empty(t, logged.String(), "no free was refused")
		})
	}
}

// HC2-14: a person's video goes ahead of sender chats' posts waiting at the
// place, so it waits no longer than before the wait was added. On a "2-CPU"
// sizing (one video job): while an anonymous admin's video renders, a
// channel's post and another anonymous admin's wait for the shared place,
// and then a person's video comes: it takes its own place at once and waits
// for the slot, where no sender chat's post waits ahead of it (they wait at
// the place, and together hold one position in the slot line). It is
// watched next, before the two posts that came before it.
func TestVideoPlace_APersonsVideoGoesAheadOfSenderChatsWaitingAtThePlace(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	hostSizedFor(t, 2)
	require.Equal(t, 1, cap(videoJobSlots), "2 CPUs: one video job")
	b, _, _, files := videoTurnBot(t)
	_ = captureInfo(t)
	tools := standInVideoTools(t)
	renders := holdRenders(t, tools, files, 230, 231, 232, 233)
	p := &models.User{ID: 9881, Username: "p"}
	channel := &models.Chat{ID: -1009884, Type: models.ChatTypeChannel, Title: "c"}
	ups := []*models.Update{
		anonymousVideoIn(models.Chat{ID: -1009881, Type: models.ChatTypeSupergroup}, 230),
		channelVideoIn(models.Chat{ID: -1009882, Type: models.ChatTypeSupergroup}, 0, channel, 231),
		anonymousVideoIn(models.Chat{ID: -1009883, Type: models.ChatTypeSupergroup}, 232),
		videoIn(privateChatOf(p), p, 233),
	}
	var done []<-chan struct{}
	for i, u := range ups {
		files.put(fmt.Sprintf("v%d", 230+i), standInClip)
		done = append(done, sendIn(context.Background(), b, u))
		switch i {
		case 0:
			require.Equal(t, 230, await(t, renders.began, "the first post's render"))
		case 3:
			require.Eventually(t, func() bool { return placeHeldBy(p.ID) }, 10*time.Second, time.Millisecond, "the person's video has its place")
			time.Sleep(100 * time.Millisecond) // and waits for the slot
		default:
			require.Eventually(t, func() bool { return sharedPlaceWaiters() == i }, 10*time.Second, time.Millisecond, "post %d waits for the shared place", i)
		}
	}
	for _, want := range []int{233, 231, 232} {
		renders.next(t)
		require.Equal(t, want, await(t, renders.began, "the next render"), "the person's video first, then the posts in the order they came")
	}
	renders.next(t)
	for i, d := range done {
		await(t, d, "an update")
		watchedNotBusy(t, b, convIn(ups[i]), 230+i)
	}
	waitAllIdle(t, b)
	requireJobsFree(t, b)
}

// HC2-14, what a waiting post holds: its conversation's video job, and so
// only one post of a conversation stands at the shared place at a time. On
// a "2-CPU" sizing (one video job), the slot wait's deadline 3 s: while an
// anonymous admin's video in one group renders, holding the shared place, a
// channel's post in a second group waits for the place. A member's own
// video sent there meanwhile, and then a member's video sticker, wait behind
// it in their conversation: neither takes a place in its line, and nothing
// of them is fetched. Their own deadlines have not begun: once the post's
// ran out (busy), the member's video takes its place and waits for the
// slot, and gets it more than a slot wait after it was sent; it is watched,
// and the sticker after it.
func TestVideoPlace_APostWaitingForTheSharedPlaceHoldsItsConversation(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	const wait = 3 * time.Second
	hostSizedFor(t, 2)
	require.Equal(t, 1, cap(videoJobSlots), "2 CPUs: one video job")
	shortSlotWait(t, wait)
	b, _, _, files := videoTurnBot(t)
	_ = captureInfo(t)
	tools := standInVideoTools(t)
	renders := holdRenders(t, tools, files, 260, 261, 262)
	m := &models.User{ID: 9886, Username: "m"}
	groupA := models.Chat{ID: -1009886, Type: models.ChatTypeSupergroup}
	groupB := models.Chat{ID: -1009887, Type: models.ChatTypeSupergroup}
	channel := &models.Chat{ID: -1009888, Type: models.ChatTypeChannel, Title: "c"}
	for _, name := range []string{"v260", "v261", "v262", "s263"} {
		files.put(name, standInClip)
	}

	first := sendIn(context.Background(), b, anonymousVideoIn(groupA, 260))
	require.Equal(t, 260, await(t, renders.began, "the anonymous admin's video's render"))
	post := sendIn(context.Background(), b, channelVideoIn(groupB, 0, channel, 261))
	require.Eventually(t, func() bool { return sharedPlaceWaiters() == 1 }, 10*time.Second, time.Millisecond, "the channel's post waits for the shared place")
	sent := time.Now()
	video := sendIn(context.Background(), b, videoIn(groupB, m, 262))
	requireQueued(t, b, chatKey(groupB.ID), 1)
	sticker := sendIn(context.Background(), b, stickerIn(groupB, 0, m, 263))
	requireQueued(t, b, chatKey(groupB.ID), 2)
	time.Sleep(300 * time.Millisecond) // behind the post, they stay where they are
	assert.Equal(t, 2, queuedVideoJobs(b, chatKey(groupB.ID)), "the member's video and sticker wait for their conversation's job")
	assert.False(t, placeHeldBy(m.ID), "the member's video has no place in the video line yet")
	assert.Zero(t, heldStickerPlaces(), "nor the sticker one in the stickers'")
	assert.Equal(t, 1, sharedPlaceWaiters(), "one post of the conversation stands at the shared place")
	assert.Zero(t, files.gotten("v261")+files.gotten("v262")+files.gotten("s263"), "nothing of the three is fetched")

	await(t, post, "the channel's post's update: busy at its deadline")
	assert.Equal(t, []MediaNote{{TelegramMessageID: 261, Note: placeBusy}}, rowOf(t, b, chatKey(groupB.ID), 261).MediaNotes, "the post is busy")
	require.Eventually(t, func() bool { return placeHeldBy(m.ID) }, 10*time.Second, time.Millisecond, "the member's video takes its place now, and waits for the slot")
	time.Sleep(500 * time.Millisecond)
	require.Greater(t, time.Since(sent), wait, "by now it was sent more than a slot wait ago")
	renders.next(t) // the first ends: the slot to the member's video
	require.Equal(t, 262, await(t, renders.began, "the member's video's render"), "its own deadline began when the post's wait ended")
	renders.rest()

	for _, done := range []<-chan struct{}{first, video, sticker} {
		await(t, done, "an update")
	}
	waitAllIdle(t, b)
	watchedNotBusy(t, b, chatKey(groupA.ID), 260)
	watchedNotBusy(t, b, chatKey(groupB.ID), 262)
	row := rowOf(t, b, chatKey(groupB.ID), 263)
	assert.Equal(t, []string{stickerWatched}, row.ImageLabels, "the sticker is watched")
	assert.Nil(t, row.MediaNotes)
	requireJobsFree(t, b)
}

// HC2-14, an album: its items take the shared place one at a time, each
// behind whoever asked before it. An anonymous admin's album of two videos
// in one group; while its first item renders, a channel's post in another
// group asks for the place and waits. As the first item ends, the place
// goes to the channel's post, which asked before the album's second item
// did; the second item waits for the place in its turn, nothing of it
// fetched, and is watched after the post. All three are watched.
func TestVideoPlace_AnotherChatsPostTakesTheSharedPlaceBetweenAnAlbumsItems(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	hostSizedFor(t, 2)
	require.Equal(t, 1, cap(videoJobSlots), "2 CPUs: one video job")
	b, _, _, files, tools := albumBot(t)
	renders := holdRenders(t, tools, files, 241, 242, 243)
	group := models.Chat{ID: -1009891, Type: models.ChatTypeSupergroup}
	other := models.Chat{ID: -1009892, Type: models.ChatTypeSupergroup}
	channel := &models.Chat{ID: -1009893, Type: models.ChatTypeChannel, Title: "c"}
	for _, id := range []int{241, 242, 243} {
		files.put(fmt.Sprintf("v%d", id), standInClip)
	}
	item := func(id int, caption string) *models.Update {
		return asAnonymousAdmin(albumIn(group, anonymousAdmin, id, videoMedia(id, caption, models.Video{Duration: 5})))
	}
	b.handleUpdate(context.Background(), nil, item(241, "what are these?"))
	b.handleUpdate(context.Background(), nil, item(242, ""))
	require.Equal(t, 241, await(t, renders.began, "the album's first item's render"))
	post := sendIn(context.Background(), b, channelVideoIn(other, 0, channel, 243))
	require.Eventually(t, func() bool { return sharedPlaceWaiters() == 1 }, 10*time.Second, time.Millisecond, "the other chat's post waits for the shared place")

	renders.next(t)
	require.Equal(t, 243, await(t, renders.began, "the other chat's post's render"), "it asked for the place before the album's second item")
	require.Eventually(t, func() bool { return sharedPlaceWaiters() == 1 }, 10*time.Second, time.Millisecond, "the album's second item waits for the place in its turn")
	assert.Zero(t, files.gotten("v242"), "nothing of it fetched meanwhile")
	renders.next(t)
	require.Equal(t, 242, await(t, renders.began, "the album's second item's render"))
	renders.next(t)
	await(t, post, "the other chat's post's update")
	waitAlbumsDone(t, b)

	row := albumRowOf(t, b, chatKey(group.ID), 241)
	assert.Equal(t, []int{241, 242}, row.TelegramMessageIDs)
	require.Len(t, row.ImageLabels, 2, "both items have their sheets")
	for _, label := range row.ImageLabels {
		assert.NotContains(t, label, "not watched", "neither is busy")
	}
	watchedNotBusy(t, b, chatKey(other.ID), 243)
	requireJobsFree(t, b)
}

// HC2-14, ruling 2: the shared place is the process's, not a bot's. On a
// "4-CPU" sizing (two video jobs): while the first bot renders an anonymous
// admin's video, a channel's video to the second bot waits for the one
// shared place, though a job slot is free: nothing of it is fetched. As the
// first ends, it is watched.
func TestVideoPlace_TwoBotsOfOneProcessShareTheSharedPlace(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	hostSizedFor(t, 4)
	require.Equal(t, 2, cap(videoJobSlots), "4 CPUs: two video jobs")
	b1, _, _, files1 := videoTurnBot(t)
	b2, _, _, files2 := videoTurnBot(t)
	_ = captureInfo(t)
	tools := standInVideoTools(t)
	hold, entered, release := blockOnce(t)
	tools.inRender = hold
	groupA := models.Chat{ID: -1009901, Type: models.ChatTypeSupergroup}
	groupB := models.Chat{ID: -1009902, Type: models.ChatTypeSupergroup}
	channel := &models.Chat{ID: -1009903, Type: models.ChatTypeChannel, Title: "c"}
	files1.put("v250", standInClip)
	files2.put("v251", standInClip)

	first := sendIn(context.Background(), b1, anonymousVideoIn(groupA, 250))
	await(t, entered, "the first bot's render")
	second := sendIn(context.Background(), b2, channelVideoIn(groupB, 0, channel, 251))
	require.Eventually(t, func() bool { return sharedPlaceWaiters() == 1 }, 10*time.Second, time.Millisecond,
		"the second bot's post waits for the process's one shared place")
	time.Sleep(100 * time.Millisecond)
	assert.Zero(t, files2.gotten("v251"), "nothing of it fetched, though a job slot is free")
	assert.Len(t, videoJobSlots, 1, "one of the two slots is free")
	assert.Equal(t, 1, heldSenderChatPlaces(), "one shared place for the two bots")

	release()
	await(t, first, "the first bot's update")
	await(t, second, "the second bot's update")
	waitAllIdle(t, b1)
	waitAllIdle(t, b2)
	watchedNotBusy(t, b1, chatKey(groupA.ID), 250)
	watchedNotBusy(t, b2, chatKey(groupB.ID), 251)
	requireJobsFree(t, b1)
	requireJobsFree(t, b2)
}

// The place is freed before the slot (endWork), a sender chat's shared one
// as a person's own: with the line's lock held by the test, a job whose
// work is done waits to free its place, and its slot stays held meanwhile.
// So no slot is ever seen free while its job's place is held: a person's
// next video would be busy for nothing, and a post waiting for the shared
// place would reach the slot line behind a video that came after it.
func TestVideoPlace_IsFreedBeforeItsSlot(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	hostSizedFor(t, 2)
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	for _, who := range []videoPerson{{id: 9911}, {id: -1009911, senderChat: true}} {
		j, err := b.takeVideoJob(context.Background(), chatKey(who.id), 1, who)
		require.NoError(t, err)
		lockVideoLine()
		done := make(chan struct{})
		go func() {
			defer close(done)
			j.workDone()
		}()
		time.Sleep(200 * time.Millisecond) // its work's end waits for the line's lock, to free its place
		assert.Len(t, videoJobSlots, 1, "its slot is held until its place is freed (sender chat: %v)", who.senderChat)
		unlockVideoLine()
		await(t, done, "the job's work's end")
		j.end()
		requireJobsFree(t, b)
	}
}

// HC2-14, the stress (run with -race): many posts at once from many sender
// chats and many people, in many conversations, on a "4-CPU" sizing (two
// video jobs), with a slot wait short enough that some run out and some
// updates ending while they wait or work. Throughout, the sender chats'
// shared place is held by one job at most, and no sender chat's post is
// refused for a place taken: it waits. At the end every post got a job, was
// busy, or ended with its update; no place, slot or conversation is held,
// and no post waits; no free was refused; and the place can be taken again
// at once, so none was lost.
func TestVideoPlace_ManyPostsAtOnceNeverHoldTheSharedPlaceTwiceNorLoseIt(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	const posts = 240
	hostSizedFor(t, 4)
	require.Equal(t, 2, cap(videoJobSlots), "4 CPUs: two video jobs")
	shortSlotWait(t, 100*time.Millisecond)
	freshVideoPlaces(t)
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	logged := captureErrorsLocked(t)
	var holders, twice, got, busy, taken, refused, ended atomic.Int32
	var wg sync.WaitGroup
	for i := range posts {
		wg.Add(1)
		go func() {
			defer wg.Done()
			person := videoPerson{id: int64(9920 + i%12)} // one of 12 people
			if i%2 == 0 {
				person = videoPerson{id: int64(-1009920 - i%10), senderChat: true} // one of 10 sender chats
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			ends := i%5 == 0 // its update ends while it waits, or while it works
			if ends {
				go func() {
					time.Sleep(time.Duration(i%7) * 5 * time.Millisecond)
					cancel()
				}()
			}
			j, err := b.takeVideoJob(ctx, chatKey(int64(-1009960-i%16)), uint(i+1), person) // one of 16 conversations
			counted := err == nil && person.senderChat && !ends                             // a job whose update's end may free its place early is not counted
			switch {
			case err == nil:
				got.Add(1)
				if counted && holders.Add(1) > 1 {
					twice.Add(1)
				}
				time.Sleep(time.Millisecond) // its work
				if counted {
					holders.Add(-1)
				}
			case errors.Is(err, errVideoBusy):
				busy.Add(1)
			case errors.Is(err, errVideoPlaceTaken):
				taken.Add(1)
				if person.senderChat {
					refused.Add(1)
				}
			default:
				ended.Add(1)
			}
			j.end() // a job, a held conversation, or none
		}()
	}
	awaitGroup(t, &wg, "every post")

	assert.Zero(t, twice.Load(), "the shared place was never held by two jobs at once")
	assert.Zero(t, refused.Load(), "no sender chat's post was refused for a place taken: each waited")
	assert.EqualValues(t, posts, got.Load()+busy.Load()+taken.Load()+ended.Load(), "every post got a job, was busy, or ended")
	assert.NotZero(t, got.Load(), "some were watched")
	requireJobsFree(t, b)
	assert.Empty(t, logged.String(), "no free was refused")
	free, err := takeSharedPlace(context.Background(), time.After(2*time.Second))
	require.NoError(t, err, "the shared place is there to take: none was lost")
	free()
	for id := int64(9920); id < 9932; id++ {
		j, err := b.takeVideoSlot(context.Background(), chatKey(id), 1, false, videoPerson{id: id})
		require.NoError(t, err, "person %d's place is there to take", id)
		j.end()
	}
	requireJobsFree(t, b)
	t.Logf("%d watched, %d busy at a deadline, %d busy by their own place, %d ended with their update", got.Load(), busy.Load(), taken.Load(), ended.Load())
}
