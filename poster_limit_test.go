package main

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// L2 (blind B r1 #8): every channel poster of a chat (sender_chat, not the
// chat itself) shares one user's limits there, on top of its own: one
// person posting as many channels is held to one user's worth in the chat.

// channelPost is message id in group chat from channel ch, posting as it.
func channelPost(chat int64, ch int64, id int, text string) *models.Message {
	return &models.Message{ID: id, Chat: models.Chat{ID: chat, Type: models.ChatTypeSupergroup},
		From:       &models.User{ID: 136817688, Username: "Channel_Bot"},
		SenderChat: &models.Chat{ID: ch, Type: models.ChatTypeChannel, Title: "channel"}, Text: text}
}

func TestPoster_TenChannelsInOneChatAreHeldToOneUsersWorth(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, tg := setupBotForTest(t, 123)
	_ = captureInfo(t)
	sent := recordSends(tg)
	require.Equal(t, 5, b.config.MessagePerHour)
	admitted := 0
	for c := int64(1); c <= 10; c++ {
		msg := channelPost(groupChatID, -1000000000000-c, int(c), "post")
		to := targetFor(msg, "")
		from := senderOf(msg)
		require.True(t, from.poster)
		if b.admitted(context.Background(), to, from.limitIn(to), b.incomingMessage(msg, to)) {
			admitted++
		}
	}
	assert.Equal(t, 5, admitted, "one user's hourly limit for all ten channels")
	notices := 0
	for _, s := range sent() {
		if strings.HasPrefix(s.Text, "Rate limit exceeded") {
			notices++
		}
	}
	assert.Equal(t, 1, notices, "told once as the chat's posters run dry")

	// The posters are not banned: their own limits are untouched, so in
	// another chat they post as before.
	msg := channelPost(groupChatID+1, -1000000000006, 99, "elsewhere")
	to := targetFor(msg, "")
	assert.True(t, b.admitted(context.Background(), to, senderOf(msg).limitIn(to), b.incomingMessage(msg, to)))
	// A refused poster's own token was given back: in another chat it posts
	// its own limit in full.
	for i := 0; i < 5; i++ {
		post := channelPost(groupChatID+2, -1000000000010, 200+i, "own")
		pto := targetFor(post, "")
		assert.True(t, b.admitted(context.Background(), pto, senderOf(post).limitIn(pto), b.incomingMessage(post, pto)), "own message %d", i)
	}
	// And a person posting as themselves there is not held by the posters'.
	user := &models.Message{ID: 100, Chat: models.Chat{ID: groupChatID, Type: models.ChatTypeSupergroup}, From: &models.User{ID: 4242}, Text: "me"}
	uto := targetFor(user, "")
	assert.True(t, b.admitted(context.Background(), uto, senderOf(user).limitIn(uto), b.incomingMessage(user, uto)))

	// Once the chat's posters' limit gives a token again, running dry again
	// is told again: once each time.
	advance(b, time.Hour)
	for c := int64(11); c <= 16; c++ {
		msg := channelPost(groupChatID, -1000000000000-c, int(c), "post")
		to := targetFor(msg, "")
		b.admitted(context.Background(), to, senderOf(msg).limitIn(to), b.incomingMessage(msg, to))
	}
	notices = 0
	for _, s := range sent() {
		if strings.HasPrefix(s.Text, "Rate limit exceeded") {
			notices++
		}
	}
	assert.Equal(t, 2, notices, "told again as they run dry again")
}

// Anonymous admins are the group itself: one identity, which shares no
// posters' limit.
func TestPoster_AnAnonymousAdminIsNoPoster(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	msg := channelPost(groupChatID, groupChatID, 1, "anon")
	assert.False(t, senderOf(msg).poster)
	assert.Zero(t, senderOf(msg).limitIn(targetFor(msg, "")).posterChat)
}

// Commands: the posters of a chat share one user's command limit too.
func TestPoster_TenChannelsShareOneUsersCommandLimit(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := setupBotForTest(t, 123)
	_ = captureInfo(t)
	allowed, notices := 0, 0
	for c := int64(1); c <= 10; c++ {
		ok, notify := b.allowCommand(limitKey{user: -1000000000000 - c, posterChat: groupChatID})
		if ok {
			allowed++
		}
		if notify {
			notices++
		}
	}
	assert.Equal(t, commandsPerMinute, allowed)
	assert.Equal(t, 1, notices)
}

// An edit that would act takes its token from the chat's posters' limits
// too, and never bans or notifies.
func TestPoster_AnEditTakesFromTheChatsPostersToo(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := setupBotForTest(t, 123)
	for c := int64(1); c <= 5; c++ {
		require.True(t, b.editToken(limitKey{user: -1000000000000 - c, posterChat: groupChatID}))
	}
	assert.False(t, b.editToken(limitKey{user: -1000000000006, posterChat: groupChatID}), "the chat's posters ran dry")
	assert.True(t, b.editToken(limitKey{user: -1000000000006}), "its own limit untouched, unbanned")
}

// M7 (H-B2 r2, scoped F7, blind #4): a chat's posters' limits that ran dry,
// their notice sent, are evicted once full again, as any limiter is: a day
// on at most. Blind #4's probe, inverted.
func TestPoster_ADryPostersLimitGoesOnceFull(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := setupBotForTest(t, 123)
	_ = captureInfo(t)
	b.config.MessagePerHour, b.config.MessagePerDay = 2, 2
	runDry := func(chat int64) {
		for i, user := range []int64{-2001, -2002} {
			ok, _ := b.admitMessage(limitKey{user: user - chat*10, posterChat: chat})
			require.True(t, ok, "poster %d", i)
		}
		ok, notify := b.admitMessage(limitKey{user: -2003 - chat*10, posterChat: chat})
		require.False(t, ok)
		require.True(t, notify, "run dry, its notice sent")
	}
	for chat := int64(-1001); chat >= -1050; chat-- {
		runDry(chat)
	}
	for n := int64(1); n <= 5; n++ { // one chat's commands run dry too
		ok, _ := b.allowCommand(limitKey{user: -4000 - n, posterChat: -1001})
		require.True(t, ok)
	}
	ok, notify := b.allowCommand(limitKey{user: -4006, posterChat: -1001})
	require.False(t, ok)
	require.True(t, notify)
	posters := func() int {
		b.userLimitersMu.Lock()
		defer b.userLimitersMu.Unlock()
		return len(b.posterLimiters)
	}
	require.Equal(t, 50, posters())
	advance(b, 24*time.Hour+time.Minute)
	b.sweepLimiters()
	assert.Zero(t, posters(), "a day on, full again: evicted")

	// Within the cap: a new chat's posters evict the full ones they meet.
	b.limiterCap = 10
	for chat := int64(-1101); chat >= -1120; chat-- {
		runDry(chat)
	}
	advance(b, 24*time.Hour+time.Minute)
	b.admitMessage(limitKey{user: -3000, posterChat: -9999})
	assert.LessOrEqual(t, posters(), b.limiterCap, "the map stays within its cap")
}

// M7: an edit that takes a token from a dry chat's posters' limits ends the
// dry spell: the next exhaustion is told again.
func TestPoster_AnEditOfADryChatEndsItsDrySpell(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, _ := setupBotForTest(t, 123)
	_ = captureInfo(t)
	b.config.MessagePerHour, b.config.MessagePerDay = 2, 10
	poster := func(n int64) limitKey { return limitKey{user: -1000000000000 - n, posterChat: groupChatID} }
	for n := int64(1); n <= 2; n++ {
		ok, _ := b.admitMessage(poster(n))
		require.True(t, ok)
	}
	ok, notify := b.admitMessage(poster(3))
	require.False(t, ok)
	require.True(t, notify, "run dry: told")
	advance(b, 31*time.Minute) // a token back
	require.True(t, b.editToken(poster(4)), "an edit takes it")
	ok, notify = b.admitMessage(poster(5))
	assert.False(t, ok)
	assert.True(t, notify, "dry again: told again")
}

// M8 (H-B2 r2, blind #5): a channel's post that Telegram forwards into its
// linked discussion group by itself (is_automatic_forward) takes nothing
// from the group's posters' shared limits: it is admitted while they are
// dry, held to its channel's own limits.
func TestPoster_AnAutomaticForwardIsAdmittedWhileTheChatsPostersAreDry(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	b, tg := setupBotForTest(t, 123)
	_ = captureInfo(t)
	_ = recordSends(tg)
	admit := func(msg *models.Message) bool {
		to := targetFor(msg, "")
		return b.admitted(context.Background(), to, senderOf(msg).limitIn(to), b.incomingMessage(msg, to))
	}
	for c := int64(1); c <= 5; c++ {
		require.True(t, admit(channelPost(groupChatID, -1000000000000-c, int(c), "post")))
	}
	require.False(t, admit(channelPost(groupChatID, -1000000000006, 6, "post")), "the group's posters ran dry")

	const linked = -1000000000099
	for i := 0; i < 5; i++ {
		forward := channelPost(groupChatID, linked, 100+i, "the channel's post")
		forward.IsAutomaticForward = true
		assert.False(t, senderOf(forward).poster, "no poster of the group")
		assert.True(t, admit(forward), "forward %d admitted while the posters are dry", i)
	}
	forward := channelPost(groupChatID, linked, 200, "one too many")
	forward.IsAutomaticForward = true
	assert.False(t, admit(forward), "held to its channel's own limits")
}
