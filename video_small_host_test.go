package main

// Video Task 6 r4, V (the user's decision of 2026-11-26): a host of 3 CPUs
// or fewer runs one video job at a time (videoJobsFor). There, another
// chat's video waits its turn while one renders, first come, first
// served, and is "busy" once it waited out the slot wait's deadline
// (videoSlotWait), as every video is when no slot comes free.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// videoFrom is video id of file "v<id>" that user sends in their private
// chat with the bot.
func videoFrom(user *models.User, id int) *models.Update {
	return &models.Update{Message: &models.Message{ID: id, Chat: models.Chat{ID: user.ID, Type: models.ChatTypePrivate}, From: user,
		Video: &models.Video{FileID: fmt.Sprintf("v%d", id), Duration: 5}}}
}

// V, as on the homelab's 2 CPUs: while conversation A's video renders,
// conversations B's and C's videos, sent in that order, wait their turn,
// nothing of them fetched; once A's render ends B's job goes on, then C's,
// first come, first served, and each is watched. With the slot wait's
// deadline short, a second chat's video that waits it out is "the bot was
// busy": noted, nothing fetched, answered from its note; and A's is still
// watched.
func TestVideoJob_OnTwoCPUsASecondChatsVideoWaitsItsTurn(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	a, b2, c := &models.User{ID: 9501, Username: "a"}, &models.User{ID: 9502, Username: "b"}, &models.User{ID: 9503, Username: "c"}
	setup := func(t *testing.T) (*Bot, *anthropicStub, *videoFiles, func() []string, func(), <-chan struct{}) {
		hostSizedFor(t, 2)
		require.Equal(t, 1, cap(videoJobSlots), "2 CPUs: one video job at a time")
		b, stub, _, files := videoTurnBot(t)
		_ = captureInfo(t)
		tools := standInVideoTools(t)
		hold, entered, release := blockOnce(t)
		tools.inRender = hold
		var mu sync.Mutex
		var fetched []string
		tg := b.tgBot.(*MockTelegramClient)
		inner := tg.GetFileFunc
		tg.GetFileFunc = func(ctx context.Context, p *bot.GetFileParams) (*models.File, error) {
			mu.Lock()
			fetched = append(fetched, p.FileID)
			mu.Unlock()
			return inner(ctx, p)
		}
		order := func() []string {
			mu.Lock()
			defer mu.Unlock()
			return append([]string(nil), fetched...)
		}
		for _, id := range []int{70, 71, 72} {
			files.put(fmt.Sprintf("v%d", id), standInClip)
		}
		aDone := make(chan struct{})
		go func() {
			defer close(aDone)
			b.handleUpdate(context.Background(), nil, videoFrom(a, 70))
		}()
		await(t, entered, "conversation A's render")
		return b, stub, files, order, release, aDone
	}

	t.Run("in turn", func(t *testing.T) {
		b, stub, files, order, release, aDone := setup(t)
		var wg sync.WaitGroup
		for _, u := range []struct {
			user *models.User
			id   int
		}{{b2, 71}, {c, 72}} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				b.handleUpdate(context.Background(), nil, videoFrom(u.user, u.id))
			}()
			time.Sleep(100 * time.Millisecond) // it waits before the next comes
		}
		time.Sleep(200 * time.Millisecond)
		assert.Equal(t, []string{"v70"}, order(), "B and C wait their turn: one video job at a time")
		assert.Zero(t, files.gotten("v71")+files.gotten("v72"))
		assert.Len(t, videoJobSlots, 1, "A's job holds the one slot")

		release()
		await(t, aDone, "A's update")
		awaitGroup(t, &wg, "B's and C's updates")
		waitAllIdle(t, b)
		assert.Equal(t, []string{"v70", "v71", "v72"}, order(), "first come, first served")
		for _, r := range []struct {
			user *models.User
			id   int
		}{{a, 70}, {b2, 71}, {c, 72}} {
			assert.Len(t, rowOf(t, b, chatKey(r.user.ID), r.id).ImageLabels, 1, "message %d watched", r.id)
		}
		assert.Len(t, stub.requestBetas(), 3)
		requireJobsFree(t, b)
	})
	t.Run("busy after the deadline", func(t *testing.T) {
		shortSlotWait(t, 300*time.Millisecond)
		b, stub, files, order, release, aDone := setup(t)
		start := time.Now()
		b.handleUpdate(context.Background(), nil, videoFrom(b2, 71))
		took := time.Since(start)
		row := rowOf(t, b, chatKey(b2.ID), 71)
		assert.Equal(t, []MediaNote{{TelegramMessageID: 71, Note: "[Video 0:05: not watched — the bot was busy]"}}, row.MediaNotes)
		assert.Nil(t, row.ImageFileIDs)
		assert.Zero(t, files.gotten("v71"), "nothing is fetched")
		assert.GreaterOrEqual(t, took, videoSlotWait, "it waited out the deadline")
		assert.Less(t, took, videoSlotWait+5*time.Second)
		require.Eventually(t, func() bool { return len(stub.requestBetas()) == 1 }, 10*time.Second, time.Millisecond, "answered from its note")

		release()
		await(t, aDone, "A's update")
		waitAllIdle(t, b)
		assert.Equal(t, []string{"v70"}, order())
		assert.Len(t, rowOf(t, b, chatKey(a.ID), 70).ImageLabels, 1, "A's watched")
		assert.Len(t, stub.requestBetas(), 2)
		requireJobsFree(t, b)
	})
}

// V: the counts the process's start chose for the CPUs it may use are
// logged once in the process, as the first bot's gate turns video on, and
// not again for the next; counts alone. A bot whose video stays off logs
// none.
func TestNewBot_VideoGateLogsTheHostsCountsOnce(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	onPath(t)
	logged := captureInfo(t)
	_ = captureErrors(t)
	prev := videoJobsLogged
	videoJobsLogged = new(sync.Once)
	t.Cleanup(func() { videoJobsLogged = prev })
	counts := fmt.Sprintf("video: %d CPUs: %d video job(s) at a time, %d video sticker job(s), %d ffmpeg run(s) at once\n",
		hostCPUs(), maxVideoJobs, maxStickerJobs, cap(toolSlots))

	stubGate(t, func() (int, error) { return 0, errors.New("simulated: no Landlock") }, reporting(sandboxReport{Seccomp: true, TaskCap: true}))
	off := videoGateBot(t, setupTestDB(t), &VideoConfig{})
	require.False(t, off.videoOn())
	assert.NotContains(t, logged.String(), "video job(s)", "video off: no counts")

	for range 2 {
		on := videoGateBot(t, setupTestDB(t), &VideoConfig{AllowUnsandboxed: true})
		require.True(t, on.videoOn())
	}
	assert.Equal(t, 1, strings.Count(logged.String(), counts), "once, for the first bot whose video is on: %s", logged.String())
	assert.Equal(t, 1, strings.Count(logged.String(), "video job(s)"))
}
