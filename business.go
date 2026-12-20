package main

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"gorm.io/gorm"
)

// businessConn is what the bot knows of one Business connection: the user
// whose business account made it, whether it is enabled, and the bot's
// rights in it, as getBusinessConnection or the latest business_connection
// update told it.
type businessConn struct {
	userID  int64
	enabled bool
	rights  models.BusinessBotRights
	// fetched is when Telegram last described the connection, on the bot's
	// clock; zero once a forget asked for its rights to be looked up again.
	fetched time.Time
	seq     uint64 // the order it was stored in (businessConnSeq)
	// updateID is the business_connection update the entry came from, or the
	// one before a lookup that renewed it, and updated is when that update
	// was applied: an older update never overwrites it (applyConnectionUpdate).
	updateID int64
	updated  time.Time
}

// connUpdateReorderWindow is how long an update's update_id orders it after
// the one before: updates of one getUpdates batch run concurrently and can
// be applied out of order within it. Telegram numbers updates in sequence,
// but after a week without any it picks the next number at random, so past
// this window a later update applies whatever its number.
const connUpdateReorderWindow = 10 * time.Minute

// strangerConnCap is how many connections of users the bot may not serve
// (mayConnect) it keeps an entry and a logged refusal of: anyone can connect
// the bot to their business account, as often as they like. Past it, the
// oldest are dropped; an update through one is looked up and refused again.
// The entries of users it may serve, whatever they say, are never dropped
// (R15).
const strangerConnCap = 1024

// connFrom is the entry for a connection Telegram described.
func connFrom(c *models.BusinessConnection, now time.Time) businessConn {
	entry := businessConn{userID: c.User.ID, enabled: c.IsEnabled, fetched: now}
	if c.Rights != nil {
		entry.rights = *c.Rights
	}
	return entry
}

// canReply reports whether the bot may send in the connection's chats.
func (c businessConn) canReply() bool { return c.enabled && c.rights.CanReply }

// serves reports whether the bot serves the connection: it may reply there,
// and its user is one the bot may serve (mayConnect).
func (b *Bot) serves(c businessConn) bool { return c.canReply() && b.mayConnect(c.userID) }

// Connection lookups (R11): at most businessLookupAttempts calls, the first
// retry businessLookupBackoff after the first failure and each later one
// twice as long after the one before, a 429 waited out for its retry_after,
// and no wait that would end past businessLookupBudget from the first call.
const (
	businessLookupAttempts = 3
	businessLookupBackoff  = 500 * time.Millisecond
	businessLookupBudget   = 10 * time.Second
)

// businessConnection is what the bot knows of connection id: its cached
// entry when that is younger than maxAge (any age, for 0), else what
// getBusinessConnection says, which is then cached. Concurrent callers share
// one lookup (single flight per connection), which is retried a bounded
// number of times (lookUpBusinessConnection). A failed lookup is not cached,
// and is tried again next time. A business_connection update that lands
// during the lookup wins over its answer (storeBusinessConn).
//
// The shared lookup runs on a context of its own, detached from the caller
// that started it and bounded by businessLookupBudget: that caller leaving
// (its update's context ended) ends only its own wait, not the lookup every
// other caller joined. A panic inside the lookup, on the goroutine DoChan
// runs it on, which no recoverPanic covers, fails it like an error (S13).
func (b *Bot) businessConnection(ctx context.Context, id string, maxAge time.Duration) (businessConn, error) {
	if entry, ok := b.cachedBusinessConn(id, maxAge); ok {
		return entry, nil
	}
	shared := context.WithoutCancel(ctx)
	flight := b.businessLookups.DoChan(id, func() (_ any, err error) {
		defer func() {
			if r := recover(); r != nil {
				b.logPanic("business connection lookup", r)
				err = errLookupPanicked
			}
		}()
		// A lookup that ended just now may have stored what this one wants.
		if entry, ok := b.cachedBusinessConn(id, maxAge); ok {
			return entry, nil
		}
		return b.lookUpBusinessConnection(shared, id)
	})
	select {
	case r := <-flight:
		if r.Err != nil {
			return businessConn{}, r.Err
		}
		return r.Val.(businessConn), nil
	case <-ctx.Done():
		return businessConn{}, ctx.Err()
	}
}

// cachedBusinessConn is the cached entry for connection id, when there is
// one younger than maxAge (any age, for 0).
func (b *Bot) cachedBusinessConn(id string, maxAge time.Duration) (businessConn, bool) {
	b.businessConnsMu.Lock()
	defer b.businessConnsMu.Unlock()
	entry, ok := b.businessConns[id]
	return entry, ok && (maxAge == 0 || b.clock.Now().Sub(entry.fetched) < maxAge)
}

// lookUpBusinessConnection asks getBusinessConnection about connection id
// and caches the answer. It tries again after a failure that may pass (a
// network or server error, or a 429 once its retry_after is over), never
// after a definite refusal (400, 401, 403, 404, 409) or a cancelled lookup,
// and never past the attempts and the budget above. When every call failed
// it returns the last error.
func (b *Bot) lookUpBusinessConnection(ctx context.Context, id string) (businessConn, error) {
	b.businessConnsMu.Lock()
	since := b.businessConnSeq
	b.businessConnsMu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, businessLookupBudget)
	defer cancel()
	deadline, _ := ctx.Deadline()
	backoff := b.lookupBackoff
	if backoff <= 0 {
		backoff = businessLookupBackoff
	}
	for attempt := 1; ; attempt++ {
		conn, err := b.tgBot.GetBusinessConnection(ctx, &bot.GetBusinessConnectionParams{BusinessConnectionID: id})
		if err == nil && conn == nil {
			err = errors.New("getBusinessConnection returned no connection")
		}
		if err == nil {
			return b.storeBusinessConn(id, connFrom(conn, b.clock.Now()), since), nil
		}
		wait, passing := lookupRetryWait(err, backoff<<(attempt-1))
		if !passing || attempt >= businessLookupAttempts || time.Until(deadline) < wait {
			return businessConn{}, err
		}
		InfoLogger.Printf("[%s] business connection %s: lookup %d failed, trying again in %v: %s",
			b.config.ID, id, attempt, wait, loggedError(err))
		select {
		case <-time.After(wait):
		case <-ctx.Done():
			return businessConn{}, err
		}
	}
}

// lookupRetryWait is how long to wait before trying a failed lookup again,
// and whether to: a 429's retry_after, backoff after a failure that may
// pass; never after a definite refusal or a cancelled lookup.
func lookupRetryWait(err error, backoff time.Duration) (time.Duration, bool) {
	var tooMany *bot.TooManyRequestsError
	switch {
	case errors.As(err, &tooMany):
		return max(time.Duration(tooMany.RetryAfter)*time.Second, backoff), true
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded),
		errors.Is(err, bot.ErrorBadRequest), errors.Is(err, bot.ErrorUnauthorized), errors.Is(err, bot.ErrorForbidden),
		errors.Is(err, bot.ErrorNotFound), errors.Is(err, bot.ErrorConflict):
		return 0, false
	}
	return backoff, true
}

// storeBusinessConn caches a lookup's entry for connection id, unless an
// entry was stored after the store numbered since (an update that came in
// while the lookup ran), and returns the cached entry. The entry keeps the
// update the one it renews came from, which orders later updates.
func (b *Bot) storeBusinessConn(id string, entry businessConn, since uint64) businessConn {
	b.businessConnsMu.Lock()
	defer b.businessConnsMu.Unlock()
	if cur, ok := b.businessConns[id]; ok {
		if cur.seq > since {
			return cur
		}
		entry.updateID, entry.updated = cur.updateID, cur.updated
	}
	return b.putBusinessConnLocked(id, entry)
}

// putBusinessConnLocked caches entry for connection id as the newest store,
// and records in the process's registry whether the bot serves it (peers).
// A stranger's connection joins the bounded queue of those (strangerConnCap);
// it is never served, so the registry holds none of them.
// The caller holds businessConnsMu.
func (b *Bot) putBusinessConnLocked(id string, entry businessConn) businessConn {
	b.businessConnSeq++
	entry.seq = b.businessConnSeq
	b.businessConns[id] = entry
	b.peers.set(b, id, entry.userID, b.serves(entry)) // the process's peers (L6): served, or no longer
	if !b.mayConnect(entry.userID) {
		b.businessStrangers = append(b.businessStrangers, id)
		for len(b.businessStrangers) > strangerConnCap {
			oldest := b.businessStrangers[0]
			b.businessStrangers = b.businessStrangers[1:]
			delete(b.businessConns, oldest) // one stored again since is looked up again sooner
			delete(b.businessRefused, oldest)
		}
	}
	return entry
}

// applyConnectionUpdate caches what business_connection update updateID
// says of connection id, and returns the cached entry and whether the update
// applied. Updates of one batch are handled concurrently, so one can come
// after a newer one: an update numbered below the one the entry came from is
// stale and changes nothing, within connUpdateReorderWindow of it (R7).
func (b *Bot) applyConnectionUpdate(id string, entry businessConn, updateID int64) (businessConn, bool) {
	b.businessConnsMu.Lock()
	defer b.businessConnsMu.Unlock()
	now := b.clock.Now()
	if cur, ok := b.businessConns[id]; ok && updateID < cur.updateID && now.Sub(cur.updated) < connUpdateReorderWindow {
		return cur, false
	}
	entry.updateID, entry.updated = updateID, now
	return b.putBusinessConnLocked(id, entry), true
}

// forgetBusinessRights makes the next progress-note lookup of a connection
// ask Telegram again, as the rights may have changed mid-turn. It changes
// nothing else the bot knows of it: whether it is enabled, its rights and
// its order stay, so a forget can never serve a connection an update
// stopped, nor let a stale lookup win over that update (R7).
func (b *Bot) forgetBusinessRights(connectionID string) {
	b.businessConnsMu.Lock()
	defer b.businessConnsMu.Unlock()
	if cur, ok := b.businessConns[connectionID]; ok {
		cur.fetched = time.Time{}
		b.businessConns[connectionID] = cur
	}
}

// businessNotesAllowed reports whether a Business connection lets the bot
// show progress notes: it must be enabled and able to send messages (which
// covers editing them) and delete them afterwards. Every successful lookup,
// allowing or not, is reused for businessRightsTTL; a failed lookup means no
// notes and is retried next time.
func (b *Bot) businessNotesAllowed(ctx context.Context, connectionID string) bool {
	conn, err := b.businessConnection(ctx, connectionID, businessRightsTTL)
	if err != nil {
		ErrorLogger.Printf("[%s] business rights lookup for connection %s failed, no progress notes: %s",
			b.config.ID, connectionID, loggedError(err))
		return false
	}
	return conn.enabled && conn.rights.CanReply && conn.rights.CanDeleteSentMessages
}

// mayConnect reports whether the bot serves Business connections the user
// makes: its owner, and the users in business.allowed_connection_users
// (user decision B8).
func (b *Bot) mayConnect(userID int64) bool {
	if userID != 0 && userID == b.config.OwnerTelegramID {
		return true
	}
	return b.config.Business != nil && slices.Contains(b.config.Business.AllowedConnectionUsers, userID)
}

// standsDownForOwner reports whether the business owner's hand reply stands
// the bot down (D1): unless business.answer_after_owner_reply is set.
func (b *Bot) standsDownForOwner() bool {
	return b.config.Business == nil || !b.config.Business.AnswerAfterOwnerReply
}

// businessServed is what the bot knows of Business connection id, and
// whether it serves updates through it: the connection must have been made
// by a user it may serve (mayConnect), be enabled, and let the bot reply.
// Through any other connection nothing is stored or answered; a refusal of a
// stranger's connection is logged once per connection. The connection's user
// is looked up once (getBusinessConnection) and cached; business_connection
// updates keep the cache current (handleBusinessConnection). A failed lookup
// (after its retries) refuses the update, which is logged by its IDs (the
// bot's, the connection's, the chat's and the message's), never by what it
// says; the next update tries the lookup again.
func (b *Bot) businessServed(ctx context.Context, id string, chatID int64, msgID int) (businessConn, bool) {
	conn, err := b.businessConnection(ctx, id, 0)
	switch {
	case err != nil:
		ErrorLogger.Printf("[%s] update dropped: business connection %s, chat %d, message %d: the connection could not be looked up: %s",
			b.config.ID, id, chatID, msgID, loggedError(err))
		return conn, false
	case !b.mayConnect(conn.userID):
		b.logRefusedOnce(id, conn.userID)
		return conn, false
	case !conn.canReply():
		InfoLogger.Printf("[%s] business connection %s is disabled or may not reply; its update is ignored", b.config.ID, id)
		return conn, false
	}
	return conn, true
}

// logRefusedOnce logs, once per connection, that the bot ignores a
// connection the user made.
func (b *Bot) logRefusedOnce(id string, userID int64) {
	b.businessConnsMu.Lock()
	logged := b.businessRefused[id]
	if _, kept := b.businessConns[id]; kept { // one dropped since (strangerConnCap) is not recorded either
		b.businessRefused[id] = true
	}
	b.businessConnsMu.Unlock()
	if !logged {
		InfoLogger.Printf("[%s] ignoring business connection %s of user %d: only the owner and business.allowed_connection_users may connect this bot",
			b.config.ID, id, userID)
	}
}

// handleBusinessConnection applies business_connection update updateID: the
// bot was connected to a business account or disconnected from it, or the
// account changed the connection's rights. Telegram's word replaces whatever
// the bot had cached for the connection, a lookup's answer included: a
// disabled connection's entry is dropped for one that says so, so every
// later update through it is ignored without a lookup. An update older than
// the one the entry came from changes nothing (applyConnectionUpdate).
//
// The bot handles these updates one at a time, each from its apply through
// its stop (connUpdatesMu, HC2-65): an enable that comes while a disable's
// stop runs is applied once that stop is done, so the stop cuts short
// nothing the enable lets in. handleUpdate calls it on its update's own
// goroutine, under no lock; the wait holds up no update but the bot's other
// business_connection updates.
func (b *Bot) handleBusinessConnection(conn *models.BusinessConnection, updateID int64) {
	b.connUpdatesMu.Lock()
	defer b.connUpdatesMu.Unlock()
	entry, applied := b.applyConnectionUpdate(conn.ID, connFrom(conn, b.clock.Now()), updateID)
	if !applied {
		InfoLogger.Printf("[%s] business connection %s: update %d is older than update %d, which the bot applied; ignored",
			b.config.ID, conn.ID, updateID, entry.updateID)
		return
	}
	served := b.serves(entry)
	InfoLogger.Printf("[%s] business connection %s of user %d: enabled=%v, can reply=%v, served=%v",
		b.config.ID, conn.ID, entry.userID, entry.enabled, entry.rights.CanReply, served)
	if !served {
		b.stopConnection(conn.ID)
	}
}

// sentByThisBot reports whether a Business message is one of this bot's own,
// sent on behalf of the business account (sender_business_bot). While the
// bot's own ID is unknown, any such message counts as its own: a business
// account connects one chatbot at a time.
func (b *Bot) sentByThisBot(message *models.Message) bool {
	sent := message.SenderBusinessBot
	return sent != nil && (b.selfID == 0 || sent.ID == b.selfID)
}

// ownerSide reports whether m is a business owner's own message.
func ownerSide(m Message) bool { return !m.IsUser && m.UserRole == roleBusinessOwner }

// recordOwnerMessage keeps a message the business account sent its customer
// (from) in a Business chat as the business side of the conversation (user
// decision B9): an assistant-side entry, in order, so later replies know what
// the owner said. It is never answered, starts no turn and is no customer
// message for coverage: it is not a user message (answerable), and a text
// turn's request ends before it if it is last (readForTurn). The model sees
// it as its own side, as the customer sees the bot's replies and the owner's
// messages alike come from the business account; the API combines it with an
// adjacent reply. Text, a caption or a sticker's emoji are kept; other media
// the bot does not read is stored aside, and so is a bot command the owner
// typed (R12): it is meant for a bot, not the customer, and is never run.
func (b *Bot) recordOwnerMessage(ctx context.Context, message *models.Message, to replyTarget, from profile) {
	// A reply the owner typed by hand (not an automatic away or greeting
	// message, another bot's, or a bot command) answers what the customer
	// sent before it (D1).
	hand := message.SenderBusinessBot == nil && !message.IsFromOffline && !startsWithCommand(message) && message.ID > 0
	row, text, ok := b.storeBusinessSide(message, to, from, roleBusinessOwner, false, hand)
	if !ok {
		return
	}
	if hand && b.standsDownForOwner() {
		b.ownerAnswered(ctx, to.conv(), message.ID)
	}
	if strings.TrimSpace(text) == "" {
		return // media the bot does not read: it stays aside
	}
	b.joinConversation(row)
}

// recordChannelMessage keeps a message a channel sends in its
// direct-messages chat (sender_chat is the channel: an admin replying on its
// behalf) as the channel's side of that user's conversation (S11), as
// recordOwnerMessage keeps a business owner's: context for later replies,
// never answered, and a bot command in it stays aside. It does not stand the
// bot down: business.answer_after_owner_reply is for Business chats.
func (b *Bot) recordChannelMessage(message *models.Message, to replyTarget, from profile) {
	row, text, ok := b.storeBusinessSide(message, to, from, roleBusinessOwner, false, false)
	if !ok || strings.TrimSpace(text) == "" {
		return
	}
	b.joinConversation(row)
}

// ownerAnswered applies the business owner's hand reply, Telegram message
// handReply, in conversation k (user decision D1): it answers every message
// the customer sent before it, by Telegram's message ids, which grow in a
// chat, whatever order the bot handles them in (S4); the bot stands down on
// them. A message sent after the reply is left alone, even one the bot
// handled before it. The owner's own message joins afterwards.
//
// A deletion of the reply handled before this left its tombstone: the reply
// then stands no one down (R1). One handled while this runs, which may have
// looked for the messages the reply answered before they were marked,
// is applied again once they are (D5, restoreIfHandReplyGone).
func (b *Bot) ownerAnswered(ctx context.Context, k convKey, handReply int) {
	stood, ok := b.standDown(k, handReply)
	if !ok {
		return
	}
	b.markStoodDown(k, stood, handReply)
	b.restoreIfHandReplyGone(ctx, k, handReply)
}

// restoreIfHandReplyGone undoes what the business owner's hand reply
// handReply in conversation k answered (handRepliesDeleted, D5) if the
// reply is gone by now, once that was marked on the rows (markStoodDown): a
// deletion of the reply handled meanwhile looked for those rows before they
// were marked, and found none to restore (scoped r3 F1). The reply is gone
// when a deletion left its tombstone, or its row is no longer there, which
// holds too once its tombstone expired, or when no tombstone was laid.
// Its lookup (servesNow) answers from a cached entry whatever ctx says, and
// one that ctx ends (no entry cached, the bot stopping) may count as not
// served, or, its answer ready as ctx ends, answer all the same
// (businessConnection's select takes either); either way a stop is read
// where the turn would start (answerRestored), so none starts once ctx has
// ended. ctx is its
// caller's: an update's (ownerAnswered), the restoration's whose cover was
// deleted meanwhile (handRepliesDeleted: the tick's or an update's), or
// the bot's run (join: runContext), each of which ends as the bot stops.
func (b *Bot) restoreIfHandReplyGone(ctx context.Context, k convKey, handReply int) {
	if b.handReplyGone(k, handReply) {
		served, _ := b.servesNow(ctx, k)
		b.handRepliesDeleted(ctx, k, []int{handReply}, served)
	}
}

// handReplyGone reports whether the business owner's hand reply handReply
// in conversation k is gone: a deletion of it left its tombstone, or its row
// is deleted (or cleared). A row that cannot be read counts as there.
func (b *Bot) handReplyGone(k convKey, handReply int) bool {
	if b.buried(k, handReply) {
		return true
	}
	scope, args := b.convScope(k)
	var n int64
	if err := b.db.Model(&Message{}).Where(scope, args...).Where("hand_reply = ? AND telegram_message_id = ?", true, handReply).
		Count(&n).Error; err != nil {
		ErrorLogger.Printf("[%s] reading the owner's hand reply %d in chat %v: %v", b.config.ID, handReply, k, err)
		return false
	}
	return n == 0
}

// standDown is ownerAnswered's one step under chatMemoriesMu, then turnsMu,
// then intakeBuffersMu, unless the reply is deleted:
//
//   - the reply becomes the conversation's boundary (handReplyID): a
//     customer message sent before it that joins later does not, and is
//     marked answered by it (placeJoining);
//   - every answerable customer message in memory sent before it, which no
//     reply of the bot's answered yet, stands down (StoodDownBy): it stays in
//     the conversation as context, and is no answerable message any more.
//     Their row ids are returned, for ownerAnswered to mark;
//   - a running turn that has shown nothing, and has nothing left to answer,
//     stops silently, as a cleared one does (a media turn once its own
//     message stood down, the others' it would have answered collected
//     behind it); one that has shown something finishes; work collected
//     behind a turn for stood-down messages alone is dropped;
//   - a waiting batch keeps only the messages left to answer, or is dropped.
func (b *Bot) standDown(k convKey, handReply int) (stood []uint, ok bool) {
	b.chatMemoriesMu.Lock()
	defer b.chatMemoriesMu.Unlock()
	if b.buried(k, handReply) {
		return nil, false
	}
	mem := b.chatMemoryLocked(k) // loaded here: no eviction since the handler's load loses it (M6)
	mem.handReplyID = max(mem.handReplyID, handReply)
	answered := mem.answeredThrough.Load()
	b.turnsMu.Lock() // chatMemoriesMu, then turnsMu
	defer b.turnsMu.Unlock()
	running := b.turns[k]
	for i, m := range mem.Messages {
		// A media turn's own message joins with its ticket, which can be
		// below what replies answered while it waited: until the turn shows
		// its answer, which answers it, as its reply, filed, does (I3).
		own := running != nil && running.mediaSeq != 0 && running.mediaSeq == m.Seq && !running.shown
		if !answerable(m) || m.ID == 0 || (m.Seq <= answered && !own) {
			continue
		}
		if sent := sentID(m); sent != 0 && sent < handReply {
			mem.Messages[i].StoodDownBy = handReply
			stood = append(stood, m.ID)
		}
	}
	if len(stood) > 0 {
		InfoLogger.Printf("[%s] %d message(s) in chat %v answered by the business owner's reply %d by hand", b.config.ID, len(stood), k, handReply)
	}
	if running != nil && running.reason != cancelClear {
		b.standDownTurnLocked(k, mem, running)
	}
	b.intakeBuffersMu.Lock() // turnsMu, then intakeBuffersMu
	defer b.intakeBuffersMu.Unlock()
	if pending := b.intakeBuffers[k]; pending != nil {
		first, last := leftToAnswer(mem, pending.firstSeq, pending.lastSeq)
		if last == 0 {
			InfoLogger.Printf("[%s] %d waiting message(s) in chat %v dropped: the business owner answered them", b.config.ID, pending.count, k)
			b.removeIntakeLocked(k)
		} else {
			pending.firstSeq, pending.lastSeq = first, last
		}
	}
	return stood, true
}

// standDownTurnLocked applies a stand-down to conversation k's running
// turn (standDown). The caller holds chatMemoriesMu, then turnsMu.
func (b *Bot) standDownTurnLocked(k convKey, mem *ChatMemory, running *chatTurn) {
	if running.rerun != nil {
		if _, last := leftToAnswer(mem, running.rerunFirst, running.rerunWant); last == 0 {
			running.rerun, running.rerunWant, running.rerunFirst = nil, 0, 0
		}
	}
	switch {
	case running.shown:
	case running.mediaSeq != 0:
		own := slices.IndexFunc(mem.Messages, func(m Message) bool { return m.Seq == running.mediaSeq })
		if own >= 0 && stoodDown(mem.Messages[own]) {
			b.stopMediaForRemovalLocked(mem, running, removal{theirs: stoodDown, media: func(*chatTurn) bool { return true }})
		}
	case running.coveredSeq > mem.answeredThrough.Load():
		if _, last := leftToAnswer(mem, 0, running.coveredSeq); last == 0 {
			InfoLogger.Printf("[%s] turn %d for chat %v stopped: the business owner answered by hand", b.config.ID, running.seq, k)
			running.reason = cancelClear // ends silently; work collected behind it for later messages still runs
			running.cancel()
		}
	}
}

// handRepliesDeleted undoes the stand-down of the business owner's hand
// replies with these Telegram ids in conversation k, which a deletion took
// (user decision D5): the customer messages they alone answered are
// unanswered again, in memory and in their rows, and the bot answers them;
// one memory's window trimmed, and not aside, is taken back in its row
// alone, and left there unanswered, outside the window, as the log line's
// count leaves it out (I-9). A message a hand reply still there answers too
// (one sent after it) stays answered, by that reply now. A message a reply
// of the bot's answered is no stood-down message any more (fileReply):
// nothing is answered twice (I3), but for a reply of the bot's that went
// out and was not recorded (its record's write failing, or the bot exiting
// as it went out), which marks nothing: a message it answered that stood
// down stays so, and is answered again here.
// One no reply of the bot's answered, though one came after it (a turn that
// read it as answered by hand), joins again after that reply, as one
// handled after the hand reply does (D5, strict reading). A message handled
// after the reply, which never joined (placeJoining), joins now, a photo
// with the uploads it kept (handlePhotoMessage). It is safe to run twice for
// one reply.
//
// What it restores waits for an answer whatever the bot knows of the
// connection; the bot answers it now only through a connection it knows it
// serves (served: the deletion's own lookup, or servesNow), never through
// one it could not look up or no longer serves (blind r3 F3).
//
// When either of its reads fails (the hand replies kept, or the messages
// the deleted ones answered), it changes nothing, and keeps handReplies
// for the tidy tick to try again (handReplyRetries, retryHandReplies),
// which runs all of this again, both reads included (HC2-57). That is kept
// in memory only: a restart before the retry leaves what they answered
// stood down.
func (b *Bot) handRepliesDeleted(ctx context.Context, k convKey, handReplies []int, served bool) {
	if len(handReplies) == 0 {
		return
	}
	gone := make(map[int]bool, len(handReplies))
	for _, id := range handReplies {
		gone[id] = true
	}
	scope, args := b.convScope(k)
	var kept []int
	if err := b.db.Model(&Message{}).Where(scope, args...).Where("hand_reply = ?", true).
		Pluck("telegram_message_id", &kept).Error; err != nil {
		ErrorLogger.Printf("[%s] reading the owner's hand replies in chat %v: %v", b.config.ID, k, err)
		b.handReplyRetries.add(k, handReplies) // the tidy tick tries again (HC2-57)
		return
	}
	kept = slices.DeleteFunc(kept, func(id int) bool { return gone[id] || b.buried(k, id) })
	slices.Sort(kept)
	cover := func(m Message) int { // the first hand reply kept that was sent after m
		if i, _ := slices.BinarySearch(kept, sentID(m)+1); i < len(kept) {
			return kept[i]
		}
		return 0
	}
	b.getOrCreateChatMemory(k) // after a restart too: what it answers waits there
	var rows []Message
	for chunk := range slices.Chunk(handReplies, deletionChunk) { // a deletion can name any number (S3)
		var found []Message
		if err := b.db.Where(scope, args...).Where("stood_down_by IN ?", chunk).Find(&found).Error; err != nil {
			ErrorLogger.Printf("[%s] reading the messages the owner's deleted hand reply answered in chat %v: %v", b.config.ID, k, err)
			b.handReplyRetries.add(k, handReplies) // the tidy tick tries again (HC2-57)
			return
		}
		rows = append(rows, found...)
	}
	restored, again, held := b.restoreStoodDown(k, gone, &kept, cover)
	var rejoin []Message
	covers := make(map[int]bool)
	for _, row := range rows {
		// Each row is written only while it still stands down by the reply
		// read above: a run of this for the same reply that wrote it first
		// took it back, and rejoins it.
		mark := func() *gorm.DB {
			return b.db.Model(&Message{}).Where("id = ? AND stood_down_by = ?", row.ID, row.StoodDownBy)
		}
		if by := cover(row); by != 0 {
			if err := mark().Update("stood_down_by", by).Error; err != nil {
				ErrorLogger.Printf("[%s] message row %d in chat %v: recording the owner's reply %d that answers it: %v", b.config.ID, row.ID, k, by, err)
			}
			covers[by] = true
			continue
		}
		taken := mark().Updates(map[string]any{"stood_down_by": 0, "answered_on": nil})
		if taken.Error != nil {
			ErrorLogger.Printf("[%s] taking message row %d in chat %v back from the owner's deleted hand reply: %v", b.config.ID, row.ID, k, taken.Error)
			continue
		}
		if taken.RowsAffected == 0 {
			continue
		}
		if row.Aside && !held[row.ID] {
			row.StoodDownBy, row.AnsweredOn = 0, nil
			rejoin = append(rejoin, row)
		}
	}
	rejoin = append(rejoin, again...)
	// What comes back to be answered: restored to memory, or rejoined. A
	// row taken back that memory does not hold and that is not aside (a
	// question memory's window trimmed) is left unanswered in its row,
	// outside the window, as before, and is not counted (I-9).
	if n := len(restored) + len(rejoin); n > 0 {
		InfoLogger.Printf("[%s] %d message(s) in chat %v are unanswered again: the owner's hand reply that answered them was deleted (by either side)",
			b.config.ID, n, k)
	}
	b.answerRestored(ctx, k, restored, rejoin, served)
	// A cover deleted meanwhile, whose own deletion read the rows it answers
	// before they were marked by it, is applied again, as after a
	// stand-down's mark (restoreIfHandReplyGone): no message stands down by a
	// deleted reply (r5 stress finding).
	for by := range covers {
		b.restoreIfHandReplyGone(ctx, k, by)
	}
}

// handReplyRetriesPerTick is how many conversations' restorations a tidy
// tick tries again at most (retryHandReplies). Each runs off the tick, on a
// background job of its own (handRepliesDeletedLater): its two reads, its
// writes, and perhaps a turn, a model request. Eight is a quarter of the
// restorations a tick's unread payments may start (the cap, 64, over their
// weight, 2: 32), so the retries add at most a quarter to the turns a tick
// may start, and still try 480 conversations an hour (a tick a minute).
const handReplyRetriesPerTick = 8

// handReplyRetries is, by conversation, the owner's deleted hand replies
// whose restoration (handRepliesDeleted) could not read what it needs,
// until a tidy tick tries them again (retryHandReplies), a conversation's
// merged into one entry, with no cap: they arise only from failed reads.
// In memory only: a restart drops them, and what they answered stays
// stood down (HC2-57). Guarded by mu, a leaf. after is the conversation a
// tick tried last, so the next goes on from the one after it
// (compareConvs order, around), and none waits behind others whose reads
// keep failing.
type handReplyRetries struct {
	mu    sync.Mutex
	ids   map[convKey]map[int]bool
	after convKey
}

// handReplyRetry is one conversation's hand replies a tick tries again.
type handReplyRetry struct {
	k           convKey
	handReplies []int
}

// add keeps conversation k's hand replies handReplies to try again.
func (r *handReplyRetries) add(k convKey, handReplies []int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.ids == nil {
		r.ids = make(map[convKey]map[int]bool)
	}
	if r.ids[k] == nil {
		r.ids[k] = make(map[int]bool, len(handReplies))
	}
	for _, id := range handReplies {
		r.ids[k][id] = true
	}
}

// take takes out of r at most n conversations' hand replies: the first in
// compareConvs order after the last taken before, going around.
func (r *handReplyRetries) take(n int) []handReplyRetry {
	r.mu.Lock()
	defer r.mu.Unlock()
	keys := slices.SortedFunc(maps.Keys(r.ids), compareConvs)
	start, found := slices.BinarySearchFunc(keys, r.after, compareConvs)
	if found {
		start++
	}
	var taken []handReplyRetry
	for i := range min(n, len(keys)) {
		k := keys[(start+i)%len(keys)]
		taken = append(taken, handReplyRetry{k: k, handReplies: slices.Sorted(maps.Keys(r.ids[k]))})
		delete(r.ids, k)
		r.after = k
	}
	return taken
}

// retryHandReplies tries again, a tick's worth (handReplyRetriesPerTick),
// the restorations whose reads failed (handReplyRetries), each as a debt
// payment's is made (handRepliesDeletedLater): off the tick, reading the
// hand replies kept again, and starting no turn once ctx has ended, read
// after its lookup and again where the turn would start (answerRestored),
// nor through a rejoin, whose own restoration runs on the bot's run
// (join: runContext), which the stop ends with the tick's ctx: a stop
// that lands after that last read lets the turn start, which the stop
// then cuts short as any turn. One whose read fails again is kept
// again (handRepliesDeleted), for a later tick. A tick whose ctx has ended
// (the bot stopping) tries none.
func (b *Bot) retryHandReplies(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	taken := b.handReplyRetries.take(handReplyRetriesPerTick)
	if len(taken) == 0 {
		return
	}
	InfoLogger.Printf("[%s] trying again what the owner's deleted hand replies answered in %d chat(s), whose reads had failed",
		b.config.ID, len(taken))
	for _, r := range taken {
		b.handRepliesDeletedLater(ctx, r.k, r.handReplies)
	}
}

// restoreStoodDown is handRepliesDeleted's step in memory, under
// chatMemoriesMu, then turnsMu: each message the hand replies gone answered
// is answered by the first one kept that was sent after it (cover), or by
// none: restored, it is answerable again, and waits for an answer, as no
// reply of the bot's answered it (fileReply). It is returned where it is
// (restored) when it is above what the bot's replies answered and the
// running turn did not read it as answered by hand; otherwise (again) it
// must join again after them with a fresh sequence, or a reply that did not
// answer it would count as having done so: one of the bot's that came after
// it (D5, strict reading), or its own media turn's, stopped once it stood
// down, whose ticket was below what other replies answered meanwhile
// (scoped r3 F5). held is every message they answered that memory holds, by
// row id. The conversation's boundary is the newest hand reply kept; one
// that became the boundary after kept, sorted, was read (stored meanwhile)
// is added to kept, which cover reads, as it answers what was sent before it
// too (scoped r4 N1c).
func (b *Bot) restoreStoodDown(k convKey, gone map[int]bool, kept *[]int, cover func(Message) int) (restored, again []Message, held map[uint]bool) {
	b.chatMemoriesMu.Lock()
	defer b.chatMemoriesMu.Unlock()
	held = make(map[uint]bool)
	mem := b.chatMemories[k]
	if mem == nil {
		return nil, nil, held
	}
	if h := mem.handReplyID; h != 0 && !gone[h] && !b.buried(k, h) {
		if i, found := slices.BinarySearch(*kept, h); !found {
			*kept = slices.Insert(*kept, i, h)
		}
	}
	if gone[mem.handReplyID] {
		mem.handReplyID = 0
		if len(*kept) > 0 {
			mem.handReplyID = (*kept)[len(*kept)-1]
		}
	}
	answered := mem.answeredThrough.Load()
	b.turnsMu.Lock() // chatMemoriesMu, then turnsMu
	defer b.turnsMu.Unlock()
	var readByHand map[uint]bool
	if running := b.turns[k]; running != nil {
		readByHand = running.heldStoodDown
	}
	for i, m := range mem.Messages {
		if m.StoodDownBy == 0 || !gone[m.StoodDownBy] {
			continue
		}
		held[m.ID] = true
		mem.Messages[i].StoodDownBy = cover(m)
		switch {
		case mem.Messages[i].StoodDownBy != 0:
		case m.Seq > answered && !readByHand[m.ID]:
			restored = append(restored, mem.Messages[i])
		default:
			again = append(again, mem.Messages[i])
		}
	}
	return restored, again, held
}

// answerRestored answers the messages a deleted hand reply no longer
// answers (handRepliesDeleted): restored, in memory, and rejoin, rows that
// never joined or must join again, which join first, as text that arrives
// does (joinText), a photo or an album with its uploads, a voice note as its
// transcript. One turn reads them all, as a flush does: through the quiet
// window when there is one. Unless served, they only join: no turn runs for
// them through a connection the bot cannot tell it serves, and the next
// turn there reads them, as messages it has to answer.
//
// Nor does one run once ctx has ended (the bot stopping: HC2-51): it is
// read here, where the turn would start, for every caller, so a stop that
// lands during the restoration's reads and writes holds the turn back too
// (the blind F1b review's P4), and so does one before a cover's
// restoration (restoreIfHandReplyGone), whose lookup answers from a cached
// entry whatever ctx says (scoped F1b S1), and may count one that ctx ends
// as not served, or answer it all the same (businessConnection: the blind
// F1b round 3 review's I1). Each caller's ctx ends only as the bot stops:
// the tick's, for a payment's restoration and its retry
// (handRepliesDeletedLater), and an update's, for the Business deletion's
// handler and an owner's hand reply
// (ownerAnswered), are both Start's, which go-telegram hands every handler
// as it is; and a join a hand reply refuses restores what that reply
// answered, if it is gone, on the bot's run, Start's context too (join:
// runContext), so a stop holds that turn back as well, whether the join is
// an update's handler still at work after it (which the stop does not
// wait for) or a rejoin here (the blind F1b round 2 review's N1). What
// they restore is written all the same, and waits for the next turn
// there. A stop that lands after this read lets the turn start, and the
// stop cuts it short as it does any turn: once its context has ended, its
// model call fails, making no request if none had gone out yet, and its
// error reply (an apology) is not sent.
func (b *Bot) answerRestored(ctx context.Context, k convKey, restored, rejoin []Message, served bool) {
	var onWay []uint64
	defer func() {
		for _, seq := range onWay {
			b.landText(k, seq)
		}
	}()
	for _, row := range rejoin {
		held, outcome := b.joinText(row)
		if outcome != joinOK {
			continue
		}
		onWay = append(onWay, held.Seq)
		restored = append(restored, held)
	}
	if len(restored) == 0 {
		return
	}
	if !served {
		InfoLogger.Printf("[%s] %d message(s) in chat %v wait for an answer: business connection %s is not one the bot can tell it serves now, so it sends nothing through it",
			b.config.ID, len(restored), k, k.businessConnectionID)
		return
	}
	if ctx.Err() != nil { // the bot stopping, for every caller (HC2-51, scoped F1b S1)
		InfoLogger.Printf("[%s] %d message(s) in chat %v wait for an answer: the bot is stopping, so it starts no turn for them",
			b.config.ID, len(restored), k)
		return
	}
	first, last := restored[0], restored[0]
	for _, m := range restored {
		if m.Seq < first.Seq {
			first = m
		}
		if m.Seq > last.Seq {
			last = m
		}
	}
	to := replyTarget{chatID: k.chatID, businessConnectionID: k.businessConnectionID, threadID: k.threadID, shared: true}
	req := turnRequest{
		ctx: ctx, userID: first.UserID, username: first.Username, messageTime: int(first.Timestamp.Unix()),
		joinedSeq: last.Seq, firstSeq: first.Seq,
	}.to(to)
	if b.config.DebounceWindow() > 0 {
		b.bufferIntake(req)
		return
	}
	b.respondToChat(req)
}

// leftToAnswer is the first and the last sequence, between from and to, of
// the messages in mem left to answer: answerable, and above what replies
// answered. Both are 0 for none. The caller holds chatMemoriesMu.
func leftToAnswer(mem *ChatMemory, from, to uint64) (first, last uint64) {
	answered := mem.answeredThrough.Load()
	for _, m := range mem.Messages {
		if answerable(m) && m.Seq > answered && m.Seq >= from && m.Seq <= to {
			first, last = earliest(first, m.Seq), max(last, m.Seq)
		}
	}
	return first, last
}

// storeBusinessSide stores, aside, a Business message that is context only:
// the owner's (isUser false) or another served business's (isUser true),
// as role; handReply marks an owner's hand reply (D1). Text, a caption or a
// sticker's emoji are what it says. It reports false when the message goes
// no further: its store failed, a deletion of it came first (R1), a /clear
// covers it (S12), or it is a bot command (R12), which stays aside.
func (b *Bot) storeBusinessSide(message *models.Message, to replyTarget, from profile, role string, isUser, handReply bool) (Message, string, bool) {
	text := message.Text
	if text == "" {
		text = message.Caption
	}
	if message.Sticker != nil {
		text = "Sent a sticker."
		if message.Sticker.Emoji != "" {
			text = "Sent a sticker: " + message.Sticker.Emoji
		}
	}
	row := b.createMessage(to.conv(), from.id, from.username, role, text, isUser)
	row.UserID, row.Username = from.id, from.username
	row.TelegramMessageID = message.ID
	row.HandReply = handReply
	row.Aside = true // until it joins, as every message
	if err := b.storeMessage(&row); err != nil {
		ErrorLogger.Printf("[%s] storing the %s message %d in chat %v: %v", b.config.ID, role, message.ID, to.conv(), err)
		return Message{}, "", false
	}
	if _, deleted := b.discardIfGone(row); deleted {
		return Message{}, "", false // deleted before it was stored (R1), or cleared (S12)
	}
	if startsWithCommand(message) {
		return Message{}, "", false // a command: it stays aside, and answers nothing
	}
	return row, text, true
}

// peerBusiness reports whether sender, writing in a Business chat of
// connection conn, is another business a bot of the process serves (R4):
// the user of another connection this bot, or another of the process's
// (peerRegistry, blind B r2 #7), knows it serves. Answering them would have
// the bots talk to themselves: a reply through conn reaches the other
// connection as conn's business writing to them, which would be answered in
// turn, and so on. The bot's owner is one only so (user decision D6): with
// their own business connected and served; otherwise they are a customer
// like any other, and are answered.
func (b *Bot) peerBusiness(sender int64, conn string) bool {
	return b.peers.peer(b, sender, conn)
}

// recordPeerMessage keeps a message another business the bot serves sent
// into a Business chat (peerBusiness) as the other party's words, as a
// customer's would be (user-side), so later replies know what was said, but
// never answers it: it is no answerable message (rolePeerBusiness), starts
// no turn, and costs no rate limit, so no notice goes back either.
func (b *Bot) recordPeerMessage(message *models.Message, to replyTarget, from profile) {
	row, text, ok := b.storeBusinessSide(message, to, from, rolePeerBusiness, true, false)
	if !ok || strings.TrimSpace(text) == "" {
		return
	}
	InfoLogger.Printf("[%s] message %d in chat %v is from business %d, which the bot serves too: kept, not answered",
		b.config.ID, message.ID, to.conv(), from.id)
	b.joinConversation(row)
}

// startsWithCommand reports whether message's text or caption starts with a
// bot command, for any bot.
func startsWithCommand(message *models.Message) bool {
	for _, entities := range [][]models.MessageEntity{message.Entities, message.CaptionEntities} {
		for _, entity := range entities {
			if entity.Type == models.MessageEntityTypeBotCommand && entity.Offset == 0 {
				return true
			}
		}
	}
	return false
}

// connectionStopped reports whether the bot knows Business connection id to
// be one it no longer serves: disabled, unable to reply, or made by a user it
// may not serve. A connection it knows nothing of is not stopped: its
// messages passed the check on their way in (businessServed).
func (b *Bot) connectionStopped(id string) bool {
	if id == "" {
		return false
	}
	b.businessConnsMu.Lock()
	conn, ok := b.businessConns[id]
	b.businessConnsMu.Unlock()
	return ok && !b.serves(conn)
}

// stopConnection stops all of the bot's work through Business connection
// id, which it no longer serves (B10, R6), in one step under turnsMu, then
// intakeBuffersMu:
//
//   - each running turn of its conversations ends, sending nothing more, as
//     one a /clear stopped does, and the work collected behind it is
//     dropped, behind a turn a clear stopped before too; what of its reply
//     went out before is filed all the same (disabled, ruling R-a);
//   - its media turns waiting for their chat give up, each deleting its
//     uploads (beginMediaTurn);
//   - its waiting batches are dropped;
//   - then its albums still being buffered are dropped, outside those locks;
//   - and its voice notes being transcribed are cancelled (connectionWork);
//   - its tombstones are the first to go once the bot is at its cap
//     (markTombstonesStale).
//
// The connection's cached entry says it is stopped before this runs
// (handleBusinessConnection), and everything that would start work for it
// checks that under the lock it would start the work under: no batch opens
// (bufferIntake), no text turn registers (beginTextTurnLocked), no media
// turn takes the chat (mediaStep), and no reply is filed (fileReply). Voice
// notes and photos check before their download, transcription, upload and
// model call, and nothing is sent through the connection (sendSegment's
// check, connectionStopped, and the audio send's, sendAudio).
func (b *Bot) stopConnection(id string) {
	defer b.takeConnectionWork(id)() // taken now, as the disable is applied; cancelled last
	b.markTombstonesStale(id)
	func() {
		b.turnsMu.Lock()
		defer b.turnsMu.Unlock()
		for k, running := range b.turns {
			if k.businessConnectionID != id {
				continue
			}
			running.rerun, running.rerunWant, running.rerunFirst = nil, 0, 0
			if running.reason == cancelClear {
				continue
			}
			InfoLogger.Printf("[%s] turn %d for chat %v stopped: its business connection was disabled", b.config.ID, running.seq, k)
			running.reason, running.disabled = cancelClear, true
			running.cancel()
		}
		for k, waiters := range b.mediaWaiters {
			if k.businessConnectionID != id {
				continue
			}
			for _, w := range waiters {
				w.giveUp()
			}
			delete(b.mediaWaiters, k)
			InfoLogger.Printf("[%s] %d media turn(s) waiting in chat %v dropped: its business connection was disabled", b.config.ID, len(waiters), k)
		}
		b.intakeBuffersMu.Lock() // turnsMu, then intakeBuffersMu
		defer b.intakeBuffersMu.Unlock()
		for k := range b.intakeBuffers {
			if k.businessConnectionID == id {
				b.removeIntakeLocked(k)
			}
		}
	}()
	// The deletions handled while an album arrived that its row did not
	// name yet left their tombstones: they apply to the row aside, as the
	// album's flush would have applied them (blind r4 #2).
	for _, row := range b.dropAlbumsOf(id) {
		b.discardIfDeleted(row)
	}
}

// dropAlbumsOf drops the albums still being buffered through Business
// connection id, under albumBuffersMu, and returns the rows of those stored.
// One whose row is still being stored is marked so: its store applies the
// deletions to the row once it is there (storeFirstItem). Their holds are
// released once the lock is (M1).
func (b *Bot) dropAlbumsOf(id string) (rows []Message) {
	var releases []func()
	defer func() {
		for _, release := range releases {
			release()
		}
	}()
	b.albumBuffersMu.Lock()
	defer b.albumBuffersMu.Unlock()
	for key, album := range b.albumBuffers {
		if key.conv.businessConnectionID != id {
			continue
		}
		if album.timer != nil {
			album.timer.Stop()
		}
		if album.stored {
			rows = append(rows, album.row)
		} else if album.storing != nil && !closed(album.storing) {
			album.dropped = true
		}
		releases = append(releases, album.release) // its conversation's hold (L1)
		delete(b.albumBuffers, key)
		InfoLogger.Printf("[%s] album in chat %v dropped: its business connection was disabled", b.config.ID, key.conv)
	}
	return rows
}

// connectionWork is ctx, cancelled too once Business connection id is
// stopped (stopConnection), for work through it that holds no lock the stop
// takes while it runs: a voice note's transcription, which would otherwise
// send its audio to ElevenLabs after a disable (S13). done ends it. The
// connection's cached entry says it is stopped before stopConnection takes
// its stop (handleBusinessConnection), so work hooked after that is
// cancelled here instead, at once.
func (b *Bot) connectionWork(ctx context.Context, id string) (_ context.Context, done context.CancelFunc) {
	ctx, cancel := context.WithCancel(ctx)
	if id == "" {
		return ctx, cancel
	}
	b.connWorkMu.Lock()
	stop, ok := b.connStops[id]
	if !ok {
		if b.connStops == nil {
			b.connStops = make(map[string]connStop)
		}
		stop.ctx, stop.cancel = context.WithCancel(context.Background())
		b.connStops[id] = stop
	}
	unhook := context.AfterFunc(stop.ctx, cancel)
	b.connWorkMu.Unlock()
	if b.connectionStopped(id) {
		cancel()
	}
	return ctx, func() {
		unhook()
		cancel()
	}
}

// connStop is cancelled when its Business connection is stopped: the work
// through it connectionWork hooked to it ends.
type connStop struct {
	ctx    context.Context
	cancel context.CancelFunc
}

// takeConnectionWork takes the stop of the work hooked to Business
// connection id so far (connectionWork) off the connection, under
// connWorkMu, a leaf lock, and returns its cancel: work hooked from then on
// hooks to a stop of its own. A disable takes it as it is applied
// (stopConnection) and cancels it, whatever becomes of the connection
// meanwhile: the work from before the disable stops though an enable comes
// at once (blind r4 #6), and the work hooked after that enable goes on
// (scoped r3 F7).
func (b *Bot) takeConnectionWork(id string) context.CancelFunc {
	b.connWorkMu.Lock()
	defer b.connWorkMu.Unlock()
	stop, ok := b.connStops[id]
	if !ok {
		return func() {} // no work hooked to it: nothing to stop
	}
	delete(b.connStops, id)
	return func() { stop.cancel() }
}

// errConnectionStopped refuses a send through a Business connection the bot
// no longer serves.
var errConnectionStopped = errors.New("the business connection is disabled or may not reply")

// errLookupPanicked is a connection lookup that panicked: recovered, it
// fails the lookup like any other error.
var errLookupPanicked = errors.New("the business connection lookup panicked")
