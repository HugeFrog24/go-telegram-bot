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
//
// Batch C1 round 2, R2-1 (blind C1 #1): a post waits for the place only
// while no other job waits behind it for its conversation's video job; when
// one does, it gives way and is busy at once (video_give_way_test.go has
// the rest of that rule's tests).

import (
	"context"
	"errors"
	"fmt"
	"regexp"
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

// leavingWaiter is what ends the wait of a post that waits for the shared
// place, each by a send that the waiter alone takes: its update's context,
// its deadline, and what tells it that a job waits behind its own.
type leavingWaiter struct {
	ctx      *endingContext
	deadline chan time.Time
	behind   chan struct{}
}

// taken sends v on ch, and reports whether the one waiting on ch took it
// within 5 s.
func taken[T any](ch chan<- T, v T) bool {
	select {
	case ch <- v:
		return true
	case <-time.After(5 * time.Second):
		return false
	}
}

// gaveWayWords is what the log says of a post that gave way at the shared
// place of its line to a job waiting behind it, before how long it had
// waited.
const gaveWayWords = "it gave way to its conversation's next job after waiting "

// HC2-14: a waiter that leaves just as the place reaches it hands it on.
// The shared place is held, and two posts wait for it. The first waiter's
// wait ends (its deadline fires; its context ends; or, batch C1 round 2, a
// job comes to wait behind it in its conversation, and it gives way), and
// before it has left the queue the holder's free gives it the place: the
// test holds the line's lock from before the waiter's wait ends until after
// the free's part under it, so the waiter finds the place its own as it
// leaves. It keeps none: it returns its wait's error, and the place goes to
// the waiter behind it. So no place is lost, none is held by a job that is
// not there, and no free is refused.
func TestVideoPlace_AWaiterThatLeavesAsThePlaceReachesItHandsItOn(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	for _, c := range []struct {
		name string
		end  func(w leavingWaiter) bool // ends the waiter's wait: it returns once the waiter took it, false if it never did
		want error
		says string // its error's words
	}{
		{"its deadline fires", func(w leavingWaiter) bool { return taken(w.deadline, time.Now()) }, errVideoBusy, sharedPlaceWords},
		{"its context ends", func(w leavingWaiter) bool { w.ctx.ended.Store(true); return taken(w.ctx.done, struct{}{}) }, context.Canceled, "context canceled"},
		{"a job comes to wait behind it", func(w leavingWaiter) bool { return taken(w.behind, struct{}{}) }, errVideoBusy, gaveWayWords},
	} {
		t.Run(c.name, func(t *testing.T) {
			freshVideoPlaces(t)
			logged := captureErrorsLocked(t)
			bg := context.Background()
			_, err := takeSharedPlace(bg, nil) // the holder: its free is run below, by hand
			require.NoError(t, err)
			w := leavingWaiter{ctx: &endingContext{Context: bg, done: make(chan struct{})}, deadline: make(chan time.Time), behind: make(chan struct{})}
			leaver := make(chan error, 1)
			go func() {
				free, err := takeSharedPlaceAhead(w.ctx, w.deadline, w.behind)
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
			left := c.end(w)                  // the waiter's wait is over: it waits for the line's lock, to leave the queue
			held := handOnSharedPlaceLocked() // the holder's free reaches it first
			unlockVideoLine()
			require.True(t, left, "the waiter's wait ended")
			require.True(t, held)

			err = await(t, leaver, "the waiter that left")
			assert.ErrorIs(t, err, c.want, "it returns its wait's error")
			assert.ErrorContains(t, err, c.says, "in the words of why it left")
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

// HC2-14 and batch C1 round 2 (R2-1; blind C1 #1), what a waiting post
// holds: its conversation's video job, and that only while no other job
// waits behind it for it. On a "4-CPU" sizing (two video jobs), the slot
// wait's deadline its default (five minutes): while a group's post
// elsewhere is watched (its render held), holding the shared place of its
// line, a channel's post in a second group waits for that place, and has
// asked to be told of a job behind it. Then a job of a member's own comes
// in that second group: a video, a video sticker, an album with a video.
// The post gives way at once: busy, long before any deadline, nothing of it
// fetched, out of the line's queue, charged its message all the same, its
// log line saying that it gave way and after how long. The member's job
// takes the conversation over and is watched. The holder elsewhere is not
// disturbed: it holds the place throughout, and is watched in the end. So
// it goes in both lines, whichever line the job behind is of: the
// conversation's job is one for both. Before round 2 the member's job
// waited behind the post for as long as the post waited, 5 minutes at most.
func TestVideoPlace_APostWaitingForTheSharedPlaceGivesWayToItsConversationsNextJob(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	m := &models.User{ID: 9886, Username: "m"}
	groupA := models.Chat{ID: -1009886, Type: models.ChatTypeSupergroup}
	groupB := models.Chat{ID: -1009887, Type: models.ChatTypeSupergroup}
	channel := &models.Chat{ID: -1009888, Type: models.ChatTypeChannel, Title: "c"}
	videos := waitedLine{"video", sharedPlaceWaiters, heldSenderChatPlaces, placeBusy, oneSheetNoNote,
		func() *models.Update { return anonymousVideoIn(groupA, 260) },
		func() *models.Update { return channelVideoIn(groupB, 0, channel, 261) }}
	stickers := waitedLine{"video sticker", stickerPlaceWaiters, heldStickerSharedPlaces, stickerBusy, stickerSheetNoNote,
		func() *models.Update { return asAnonymousAdmin(stickerIn(groupA, 0, anonymousAdmin, 260)) },
		func() *models.Update { return asChannel(stickerIn(groupB, 0, channelBot, 261), channel) }}
	for _, c := range []struct {
		name    string
		line    waitedLine
		behind  func() []*models.Update // the member's job that comes behind the post: one message, or an album's items
		watched func(t *testing.T, row Message)
	}{
		{"a video behind a video post", videos, func() []*models.Update { return []*models.Update{videoIn(groupB, m, 262)} }, oneSheetNoNote},
		{"a video sticker behind a video post", videos, func() []*models.Update { return []*models.Update{stickerIn(groupB, 0, m, 262)} }, stickerSheetNoNote},
		{"a video behind a video sticker post", stickers, func() []*models.Update { return []*models.Update{videoIn(groupB, m, 262)} }, oneSheetNoNote},
		{"an album with a video behind a video post", videos, func() []*models.Update {
			return []*models.Update{albumIn(groupB, m, 262, videoMedia(262, "and this?", models.Video{Duration: 5})), albumIn(groupB, m, 263, photoMedia(263, ""))}
		}, albumSheetsNoNote},
	} {
		t.Run(c.name, func(t *testing.T) {
			hostSizedFor(t, 4)
			require.Equal(t, 2, cap(videoJobSlots), "4 CPUs: two video jobs")
			b, _, _, files, tools := albumBot(t, 263)
			b.config.MessagePerHour, b.config.MessagePerDay = 10, 10
			logged := captureInfoLocked(t)
			hold, entered, release := blockOnce(t)
			tools.inRender = hold
			for _, name := range []string{"v260", "v261", "v262", "s260", "s261", "s262"} {
				files.put(name, standInClip)
			}
			ctx := context.Background()

			holder := sendIn(ctx, b, c.line.holder())
			await(t, entered, "the holder's render, elsewhere")
			post := sendIn(ctx, b, c.line.post())
			require.Eventually(t, func() bool { return c.line.waiters() == 1 }, 10*time.Second, time.Millisecond, "the channel's post waits for the shared place")
			require.True(t, toldOfWaiters(b, chatKey(groupB.ID)), "and has asked to be told of a job behind it")
			require.False(t, toldOfWaiters(b, chatKey(groupA.ID)), "the holder, which found the place free, has not")
			time.Sleep(200 * time.Millisecond) // its conversation quiet, it goes on waiting
			require.Equal(t, 1, c.line.waiters(), "with no job behind it, it waits")

			sent := time.Now()
			var behind []<-chan struct{}
			for _, u := range c.behind() {
				behind = append(behind, sendIn(ctx, b, u))
				time.Sleep(20 * time.Millisecond) // an album's items in their order
			}
			await(t, post, "the channel's post's update: it gave way")
			gaveWay := time.Since(sent)
			assert.Less(t, gaveWay, 5*time.Second+albumFlushWindow, "at once, long before its deadline (%v)", videoSlotWait)
			row := rowOf(t, b, chatKey(groupB.ID), 261)
			assert.Equal(t, []MediaNote{{TelegramMessageID: 261, Note: c.line.busy}}, row.MediaNotes, "the post is busy")
			assert.Nil(t, row.ImageFileIDs)
			assert.Zero(t, files.gotten("v261")+files.gotten("s261"), "nothing of it fetched")
			assert.Zero(t, c.line.waiters(), "it left the line's queue")
			assert.Equal(t, 1, c.line.held(), "the holder elsewhere still holds the place")
			assert.InDelta(t, 9, tokensLeft(b, channel.ID), 0.01, "it is charged its message: no token back")
			assert.Regexp(t, gaveWayLine(row, c.line.what), logged.String(), "its log line says that it gave way, and after how long")
			waited := waitedBeforeGivingWay(logged.String(), row, c.line.what)
			assert.GreaterOrEqual(t, waited, 200*time.Millisecond, "how long it had waited for the place: at least the time the test left it there")
			assert.Less(t, waited, 200*time.Millisecond+gaveWay+5*time.Second, "and no more than it was there")

			for _, done := range behind {
				await(t, done, "the member's update")
			}
			waitAlbumsDone(t, b)
			c.watched(t, albumRowOf(t, b, chatKey(groupB.ID), 262))
			assert.Equal(t, 1, c.line.held(), "the member's job is watched while the holder elsewhere still holds the place")
			release()
			await(t, holder, "the holder's update")
			waitAllIdle(t, b)
			c.line.watched(t, rowOf(t, b, chatKey(groupA.ID), 260))
			requireJobsFree(t, b)
		})
	}
}

// gaveWayLine matches the log line of row's post that gave way at the
// shared place of the line named what ("video", "video sticker"), whatever
// time it had waited.
func gaveWayLine(row Message, what string) string {
	return gaveWayLog(fmt.Sprintf("video message %d in chat %v", row.ID, row.conv()), what)
}

// gaveWayLog is gaveWayLine for the log line of whose job it was: a video
// message, or an album's video item. Its one group is the time waited.
func gaveWayLog(whose, what string) string {
	return regexp.QuoteMeta(whose+" not watched: "+gaveWayWords) + `([0-9.]+(?:ms|s)) for the place every group's and channel's ` + what + ` shares\n`
}

// waitedBeforeGivingWay is how long the log says row's post had waited at
// the shared place of the line named what when it gave way; -1 when the log
// has no such line.
func waitedBeforeGivingWay(logged string, row Message, what string) time.Duration {
	m := regexp.MustCompile(gaveWayLine(row, what)).FindStringSubmatch(logged)
	if m == nil {
		return -1
	}
	d, err := time.ParseDuration(m[1])
	if err != nil {
		return -1
	}
	return d
}

// waitedLine is one of the two lines whose shared place a post waits for in
// a test: its name in the log, how many posts wait for its shared place and
// how many hold one, a busy post's note, what a watched one's row holds,
// and two posts of its kind: one that takes the place (an anonymous
// admin's, message 260 in a first group) and one that then waits for it (a
// channel's, message 261 in a second group).
type waitedLine struct {
	what          string
	waiters, held func() int
	busy          string
	watched       func(t *testing.T, row Message)
	holder, post  func() *models.Update
}

// oneSheetNoNote asserts that row's video was watched: one sheet, no note.
func oneSheetNoNote(t *testing.T, row Message) {
	t.Helper()
	assert.Len(t, row.ImageLabels, 1, "message %d is watched", row.TelegramMessageID)
	assert.Nil(t, row.MediaNotes, "message %d is not busy", row.TelegramMessageID)
}

// stickerSheetNoNote asserts that row's video sticker was watched.
func stickerSheetNoNote(t *testing.T, row Message) {
	t.Helper()
	assert.Equal(t, []string{stickerWatched}, row.ImageLabels, "sticker %d is watched", row.TelegramMessageID)
	assert.Nil(t, row.MediaNotes, "sticker %d is not busy", row.TelegramMessageID)
}

// albumSheetsNoNote asserts that row's album of a video and a photo has its
// video watched: its sheet's label, and no busy one.
func albumSheetsNoNote(t *testing.T, row Message) {
	t.Helper()
	require.Len(t, row.ImageLabels, 2, "the album's two items")
	assert.Contains(t, row.ImageLabels[0], "Video v", "its video is watched")
	assert.NotContains(t, strings.Join(row.ImageLabels, " "), "not watched", "none is busy")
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

// stressPost is one post of the stress: whose it is, its conversation, and
// when its update ends after it came (never, when negative; before its job
// begins, when 0).
type stressPost struct {
	person videoPerson
	conv   convKey
	ends   time.Duration
}

// stressNever is the ends of a stress post whose update does not end.
const stressNever = time.Duration(-1)

// stressFollowed is how many conversations of the stress have a sender
// chat's post that waits for the shared place with no job behind it, and
// then a person's video that comes behind it once it waits.
const stressFollowed = 12

// stressPosts are the stress's posts that come at once, 224 of them:
//   - 60 sender chats' posts, each in a quiet conversation of its own, so
//     each waits for the shared place with no job behind it: more of them
//     than the place can serve within one deadline. Every sixth one's update
//     ends 10 to 40 ms after it came, while most of them still wait;
//   - 160 posts in 8 busy conversations, 20 in each, 13 of them sender
//     chats' and 7 people's: a sender chat's post that finds the place taken
//     there has jobs behind it already, and gives way. Every seventh one's
//     update ends up to 12 ms after it came;
//   - 4 people's, each in a conversation of their own, whose update ended
//     before their job began.
//
// Ten sender chats and twelve people post the first two kinds between them.
// The test adds stressFollowed pairs to them, which do not come at once: a
// sender chat's post, and a person's video behind it once it waits.
func stressPosts() []stressPost {
	var posts []stressPost
	for i := range 60 {
		p := stressPost{videoPerson{id: int64(-1009920 - i%10), senderChat: true}, chatKey(int64(-1011000 - i)), stressNever}
		if i%6 == 5 {
			p.ends = time.Duration(i%4+1) * 10 * time.Millisecond
		}
		posts = append(posts, p)
	}
	for i := range 160 {
		p := stressPost{videoPerson{id: int64(9920 + i%12)}, chatKey(int64(-1009960 - i%8)), stressNever}
		if (i/8)%3 != 0 {
			p.person = videoPerson{id: int64(-1009920 - i%10), senderChat: true}
		}
		if i%7 == 0 {
			p.ends = time.Duration(i%5) * 3 * time.Millisecond
		}
		posts = append(posts, p)
	}
	for i := range 4 {
		posts = append(posts, stressPost{videoPerson{id: int64(9990 + i)}, chatKey(int64(-1012000 - i)), 0})
	}
	return posts
}

// HC2-14, the stress (run with -race), as batch C1 round 2 left it (R2-1,
// R2-4): many posts at once from many sender chats and many people, in many
// conversations (stressPosts), on a "4-CPU" sizing (two video jobs), the
// slot wait's deadline 300 ms, a sender chat's job at work for 10 ms and a
// person's for 1 ms. The shared place is held as they come (by the test, as
// another chat's video being watched would hold it). In stressFollowed more
// conversations a sender chat's post waits for the place with no job behind
// it, and a person's video comes behind it only once it has asked to be told
// of one: that post gives way to a job that came while it waited, where a
// busy conversation's post mostly finds jobs waiting behind it already. Once
// those posts are done the place is freed and goes from post to post. A run
// reaches every way a post leaves the place, and counts them in its log
// line: some posts are watched; some give way to a job behind them, in the
// busy conversations and in the followed ones; some are busy at their
// deadline at the place (the quiet conversations' posts stand deeper there
// than one deadline serves); and some updates end while their post waits
// there. A job busy at a slot's deadline and a person's video busy by its
// own place are counted too, and are none as a rule: the jobs here are 1 to
// 10 ms long. Throughout, the sender chats' shared place is held by one job
// at most, and no sender chat's post is refused for a place taken. At the
// end every post got a job, was busy, or ended with its update; no place,
// slot or conversation is held, and no post waits; no free was refused; and
// the place can be taken again at once, so none was lost. What it cannot
// count from outside is how many leavers were handed the place as they
// left: the three cases of
// TestVideoPlace_AWaiterThatLeavesAsThePlaceReachesItHandsItOn hold that.
func TestVideoPlace_ManyPostsAtOnceNeverHoldTheSharedPlaceTwiceNorLoseIt(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	hostSizedFor(t, 4)
	require.Equal(t, 2, cap(videoJobSlots), "4 CPUs: two video jobs")
	shortSlotWait(t, 300*time.Millisecond)
	freshVideoPlaces(t)
	b, _ := historyTestBot(t, nil)
	_ = captureInfo(t)
	logged := captureErrorsLocked(t)
	posts := stressPosts()
	total := len(posts) + 2*stressFollowed
	var holders, twice, got, gotShared, gave, gaveLater, ranOut, slotOut, taken, refused, ended, left, finished, followedDone atomic.Int32
	hold, err := takeSharedPlace(context.Background(), nil)
	require.NoError(t, err)
	holders.Add(1) // the test's own hold counts as a holder
	// post is one post's job from its coming to its end, counted. quiet: a
	// quiet conversation's post; later: what counts it when it gave way.
	post := func(row uint, p stressPost, quiet bool, later *atomic.Int32) {
		defer finished.Add(1)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		switch {
		case p.ends == 0:
			cancel()
		case p.ends > 0:
			go func() {
				time.Sleep(p.ends)
				cancel()
			}()
		}
		j, err := b.takeVideoJob(ctx, p.conv, row, p.person)
		counted := err == nil && p.person.senderChat && p.ends < 0 // a job whose update's end may free its place early is not counted
		switch {
		case err == nil:
			got.Add(1)
			work := time.Millisecond
			if p.person.senderChat {
				gotShared.Add(1)
				work = 10 * time.Millisecond
			}
			if counted && holders.Add(1) > 1 {
				twice.Add(1)
			}
			time.Sleep(work)
			if counted {
				holders.Add(-1)
			}
		case errors.Is(err, errVideoBusy) && strings.Contains(err.Error(), gaveWayWords):
			gave.Add(1)
			if later != nil {
				later.Add(1)
			}
		case errors.Is(err, errVideoBusy) && strings.Contains(err.Error(), sharedPlaceWords):
			ranOut.Add(1)
		case errors.Is(err, errVideoBusy):
			slotOut.Add(1)
		case errors.Is(err, errVideoPlaceTaken):
			taken.Add(1)
			if p.person.senderChat {
				refused.Add(1)
			}
		default:
			ended.Add(1)
			if quiet {
				left.Add(1) // it waited for the shared place, or for a slot
			}
		}
		j.end() // a job, a held conversation, or none
	}
	var wg sync.WaitGroup
	for i, p := range posts {
		wg.Add(1)
		go func() {
			defer wg.Done()
			post(uint(i+1), p, i < 60, nil)
		}()
	}
	for i := range stressFollowed {
		conv := chatKey(int64(-1013000 - i))
		waited := make(chan struct{}) // closed once the conversation's first post is done
		wg.Add(2)
		go func() {
			defer wg.Done()
			defer followedDone.Add(1)
			defer close(waited)
			post(uint(1000+i), stressPost{videoPerson{id: int64(-1009920 - i%10), senderChat: true}, conv, stressNever}, false, &gaveLater)
		}()
		go func() {
			defer wg.Done()
			asked := func() bool { // the first post waits for the place and asked to be told of a job behind it; or is done
				select {
				case <-waited:
					return true
				default:
					return toldOfWaiters(b, conv)
				}
			}
			for !asked() {
				time.Sleep(time.Millisecond)
			}
			post(uint(2000+i), stressPost{videoPerson{id: int64(9940 + i)}, conv, stressNever}, false, nil)
		}()
	}
	assert.Eventually(t, func() bool { return followedDone.Load() == stressFollowed || int(finished.Load()) == total }, 10*time.Second, time.Millisecond,
		"the followed conversations' first posts are done: each gave way, or ran out of time first")
	holders.Add(-1)
	hold()
	awaitGroup(t, &wg, "every post")

	t.Logf("%d posts: %d watched (%d of them sender chats'), %d gave way to a job behind them (%d of them to one that came once they waited), "+
		"%d busy at the shared place's deadline, %d busy at a slot's deadline, %d busy by their own place, "+
		"%d ended with their update (%d of them quiet conversations' posts that waited for the shared place or a slot)",
		total, got.Load(), gotShared.Load(), gave.Load(), gaveLater.Load(), ranOut.Load(), slotOut.Load(), taken.Load(), ended.Load(), left.Load())
	assert.Zero(t, twice.Load(), "the shared place was never held by two jobs at once")
	assert.Zero(t, refused.Load(), "no sender chat's post was refused for a place taken")
	assert.EqualValues(t, total, got.Load()+gave.Load()+ranOut.Load()+slotOut.Load()+taken.Load()+ended.Load(), "every post got a job, was busy, or ended")
	assert.NotZero(t, got.Load(), "some were watched")
	assert.Greater(t, gave.Load(), gaveLater.Load(), "some of the busy conversations' posts gave way to a job behind them")
	assert.NotZero(t, gaveLater.Load(), "some waiting posts gave way to a job that came behind them once they waited")
	assert.NotZero(t, ranOut.Load(), "some posts' deadlines ran out at the shared place")
	assert.NotZero(t, left.Load(), "some updates ended while their post waited")
	assert.GreaterOrEqual(t, ended.Load(), int32(4), "those whose update ended before their job began among them")
	requireJobsFree(t, b)
	assert.Empty(t, logged.String(), "no free was refused")
	free, err := takeSharedPlace(context.Background(), time.After(2*time.Second))
	require.NoError(t, err, "the shared place is there to take: none was lost")
	free()
	for id := int64(9920); id < 9952; id++ {
		j, err := b.takeVideoSlot(context.Background(), chatKey(id), 1, false, videoPerson{id: id})
		require.NoError(t, err, "person %d's place is there to take", id)
		j.end()
	}
	requireJobsFree(t, b)
}
