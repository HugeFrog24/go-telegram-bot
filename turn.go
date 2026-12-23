package main

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/go-telegram/bot/models"
)

// cancelReason records why a running turn's context was cancelled, so the
// turn can tell a deliberate interruption from a real failure.
type cancelReason int

const (
	cancelNone cancelReason = iota
	// cancelRestart: a newer message or an edit arrived before anything was
	// shown to the user. The turn is abandoned and rerun with it included.
	cancelRestart
	// cancelStop: the user pressed Telegram's Stop button under the draft.
	cancelStop
	// cancelClear: /clear or /clear_hard emptied the chat's history. The turn
	// ends silently: no reply, no rerun, nothing filed.
	cancelClear
)

// errTurnSilent marks a failure runTurn must not report: the turn body has
// either already told the user, or deliberately has nothing to say.
var errTurnSilent = errors.New("turn: failure handled by the turn body")

// turnRequest is everything one assistant turn needs to run and reply.
type turnRequest struct {
	ctx                                         context.Context
	chatID, userID                              int64
	username, firstName, lastName, languageCode string
	isPremium                                   bool
	messageTime                                 int
	businessConnectionID                        string
	threadID                                    int  // forum topic of the message that produced the request; 0 outside topics
	forum                                       bool // threadID is a forum supergroup's topic, a conversation of its own (replyTarget.forum)
	directTopic                                 bool // threadID is a direct-messages chat's topic (replyTarget.directTopic)
	shared                                      bool // the chat is not the sender's alone: a group, a channel or a Business chat (replyTarget.shared)
	isEmojiOnly                                 bool
	memoryGen                                   uint64
	// editRestart: an edit restarted the turn this request reruns. No later
	// edit restarts it again (restartForEdit), so an edit loop costs one
	// extra model request at most.
	editRestart bool
	// joinedSeq is the memory sequence of the message that produced the
	// request, and firstSeq that of the first message of its batch: the
	// earliest message the turn is for. Zero when unknown.
	joinedSeq, firstSeq uint64
}

// target is where this request's replies go, shared as the chat is
// (anthropicErrorReplyIn's gate reads it).
func (r turnRequest) target() replyTarget {
	return replyTarget{chatID: r.chatID, businessConnectionID: r.businessConnectionID, threadID: r.threadID,
		forum: r.forum, directTopic: r.directTopic, shared: r.shared}
}

// to is r for the conversation of target to: its chat, connection and
// topic, and whether the chat is shared.
func (r turnRequest) to(to replyTarget) turnRequest {
	r.chatID, r.businessConnectionID, r.threadID, r.forum, r.directTopic, r.shared =
		to.chatID, to.businessConnectionID, to.threadID, to.forum, to.directTopic, to.shared
	return r
}

// sender is who sent a message, in which conversation's topic and through
// which Business connection.
type sender struct {
	userID   int64
	threadID int // the conversation's topic (convKey), as Message.ThreadID
	conn     string
}

func (r turnRequest) sender() sender {
	return sender{userID: r.userID, threadID: r.conv().threadID, conn: r.businessConnectionID}
}

// chatTurn is one running assistant turn. At most one exists per
// conversation (convKey).
//
// This is the second half of the debounce design. The intake buffer decides
// when a burst is quiet enough to answer; this decides what happens to a
// message that lands after that, while the model is already working. Without
// it every late fragment started another concurrent turn, and a slow typist
// got one reply per fragment, each split into several messages.
type chatTurn struct {
	seq    uint64
	conv   convKey
	cancel context.CancelFunc
	done   chan struct{}

	// Guarded by Bot.turnsMu.
	draftID     string       // Telegram draft id shown for this turn, "" if none
	coveredSeq  uint64       // newest answerable user message (Message.Seq) this turn's context includes
	frontierSeq uint64       // newest message of any kind this turn's context includes
	memoryGen   uint64       // generation of the memory its context was read from; 0 before it read any
	committed   bool         // must not be restarted: output shown, or work not cheaply redone
	reason      cancelReason // why cancel was called, if it was
	rerun       *turnRequest // a flush that arrived mid-turn and may still need a turn
	rerunWant   uint64       // the newest answerable user message that flush wanted answered
	// firstSeq is the earliest message a text turn was registered for, and
	// rerunFirst the earliest message of the work collected behind it: what
	// closeTurn compares with a waiting media turn's ticket.
	firstSeq, rerunFirst uint64
	// req is a text turn's own request, which a restart without a new flush
	// reruns (stopForRemovalLocked).
	req turnRequest
	// replyAside: a clear of one sender's messages landed after this
	// committed turn read them, and it also answers others: its reply is
	// sent, but stored aside, never in memory or a later context.
	replyAside bool
	// replyNowhere: a clear of the whole conversation, sent in it, landed
	// after this committed turn read messages it deletes (clearInPlaceLocked):
	// its reply is sent, and what it answers counts as answered, but it is
	// stored nowhere, not even aside.
	replyNowhere bool
	// shown: the turn's answer is on its way to the user (markCommitted): its
	// draft or first segment is out, or its reply is being filed and sent
	// (recordTurnReply). A media turn is committed from its registration, as
	// it is never restarted, but has shown nothing until then. A send that
	// is claimed sets it (claimReply), and one that delivered nothing, of a
	// reply nothing of which reached the user, clears it again (noteSent):
	// nothing of the turn is on screen.
	shown bool
	// drafted: a draft of the turn's reply was handed to Telegram, which may
	// show it whether or not its call comes back (handDraft), so the user may
	// have read it though nothing of the reply was sent.
	drafted bool
	// broken: a part of the turn's reply was lost on its way (noteSent), so
	// no later part goes out (claimReply, errDeliveryBroken), as within one
	// delivery (deliverTurnText): what followed would read as if nothing were
	// missing. Its error reply still does.
	broken bool
	// disabled: the turn was stopped by its Business connection's disable
	// (stopConnection), not by a clear: it sends nothing more, but what of
	// its reply went out before is filed all the same
	// (fileReply), unless a clear or deletion that reaches what it read
	// lands first (stopForRemovalLocked).
	disabled bool
	// dropDraft drops what the turn's draft holds unsent (draftStream's
	// setLatest): a redo writes its answer from memory read again, and its
	// draft holds only that (claimReply). nil without a draft.
	dropDraft func()
	// mediaSeq is a media turn's own message: its ticket, set at admission
	// (admitMediaLocked), which its message joins with.
	mediaSeq uint64
	// mediaFrom and mediaRow are a media turn's message's sender and row id,
	// recorded at admission: a clear of the sender's messages stops the turn
	// by them, even once the window has trimmed the message out of memory
	// (stopMediaForRemovalLocked).
	mediaFrom int64
	mediaRow  uint
	// mediaSent is the newest Telegram message of a media turn's message
	// (newestSentID), recorded at admission: a clear sent before it does not
	// stop the turn.
	mediaSent int
	// sentIDs are the Telegram messages the turn's reply went out as, so
	// far, and sentText what of the reply they carried (noteSent): the reply
	// is filed as what went out (recordDelivered), with those messages, so a
	// deletion of any of them takes it.
	sentIDs  []int
	sentText string
	// sendingIDs are the messages of the part being sent that went out
	// already (noteSending), each from the moment its send returned, until
	// the part's send is over and noteSent records them in sentIDs: the
	// bot's own meanwhile too (runningSentIDs). Never filed, so no
	// message is counted twice.
	sendingIDs []int
	// sentAnswer is sentText without an error reply (sendClaimed): what of
	// the model's answer reached the user, which cited, what its last call
	// cited (citedSink), is held against for its sources (sendSources).
	sentAnswer string
	cited      citedReply
	// sentMaybe: a message of the reply may have reached the user with no
	// id (delivered.maybe, noteSent), so its row is PossiblyDelivered.
	sentMaybe bool
	// deletedUnplaced is the newest message a deletion in the turn's Business
	// conversation named, while the turn ran, that the bot had no row of
	// (noteUnplacedDeletion): its reply, filed after it, may have gone out as
	// that message, with no id (discardIfUnplaced).
	deletedUnplaced int
	// heldStoodDown are the customer messages, by row id, its context held
	// as ones the business owner's hand reply answered (stoodDown): to
	// the model they were answered already, so the turn's reply does not
	// answer them (fileReply), and once that hand reply is deleted another
	// turn answers them (restoreStoodDown). Set with its
	// snapshot.
	heldStoodDown map[uint]bool
	// readUnanswered are the user messages its context held unanswered
	// (above answeredThrough as it read them), each by its sequence, row,
	// newest Telegram message and sender: what its reply answers, which
	// later messages can trim out of the window before the reply is filed,
	// so fileReply reads those trimmed since here too (trimmedOf, answersID),
	// and so does a clear or a deletion that runs meanwhile
	// (stopForRemovalLocked). Set with its snapshot.
	readUnanswered []readMessage
	// redos is how often the turn wrote its reply again (claimReply).
	redos int
	// deferred: a deletion or the customer's own clear cancelled the turn
	// to restart it past its restart budget (takeRestart): its rerun
	// waits restartDelay on a timer of its own (deferRestart) instead of
	// taking the chat at once.
	deferred     bool
	restartDelay time.Duration
	// flood is what the turn's reply may still wait on 429s, over all its
	// messages (withFloodRetries). Used by the one goroutine that delivers
	// the reply at a time: the stream's sink, then the turn's body.
	flood floodBudget
	// lookupNote is the record of the frame lookups of the turn's last call
	// of the model (lookupSink), "" for none: its reply's row carries it
	// (recordTurnReply). Each call sets it as it ends, so a redo's reply
	// carries its own call's alone.
	lookupNote string
	// lookupScope is what the turn's lookups may name: the videos of the
	// context it read last (markContext), nil before it read any.
	lookupScope *lookupScope
}

// turnKey is the key under which a turn's own context holds the turn
// (registerTurnLocked), for its lookups (turnLookupScope,
// turnLookupPerson).
type turnKey struct{}

// earliest is the lowest of the non-zero sequences, or 0 when all are zero.
func earliest(seqs ...uint64) uint64 {
	var first uint64
	for _, s := range seqs {
		if s != 0 && (first == 0 || s < first) {
			first = s
		}
	}
	return first
}

func (t *chatTurn) draftIDString() string { return strconv.FormatUint(t.seq, 10) }

func (b *Bot) registerTurnLocked(parent context.Context, k convKey, coveredSeq uint64, committed bool) (*chatTurn, context.Context) {
	ctx, cancel := context.WithCancel(parent)
	b.turnSeq++
	t := &chatTurn{
		seq:        b.turnSeq,
		conv:       k,
		cancel:     cancel,
		done:       make(chan struct{}),
		coveredSeq: coveredSeq,
		committed:  committed,
		flood:      floodBudget{left: floodWaitBudget},
	}
	b.turns[k] = t
	return t, context.WithValue(ctx, turnKey{}, t)
}

// beginTextTurnLocked applies the late-message policy for a text flush. wantSeq
// is the newest answerable user message the flush wants answered. The caller
// holds turnsMu, and read the chat's memory before taking it. ok=false means
// the caller must not run a turn, because one of these happened instead:
//
//   - answered: a turn that already recorded its reply covered wantSeq, so
//     there is nothing left to answer. This is checked before anything is
//     registered or shown, under the lock finishTurn takes after the ending
//     turn raised answeredThrough;
//   - dropped: the running turn's context already includes wantSeq, so its
//     reply answers this flush too;
//   - restart: nothing has been shown yet, so the running turn is cancelled and
//     recorded to rerun with the new message in context. This is the only case
//     where tokens are wasted, and it is bounded by the time to first output;
//   - collect: output is already on screen, so the flush is recorded to run as
//     its own turn once this one finishes, unless the finished turn turns out to
//     have covered it after all (see finishTurn).
func (b *Bot) beginTextTurnLocked(req turnRequest, wantSeq uint64, chatMemory *ChatMemory) (*chatTurn, context.Context, bool) {
	first := earliest(req.firstSeq, wantSeq)
	if b.connectionStopped(req.businessConnectionID) { // under turnsMu, as stopConnection runs
		InfoLogger.Printf("[%s] turn: chat %v flush dropped, its business connection was disabled", b.config.ID, req.conv())
		return nil, nil, false
	}
	if req.memoryGen != 0 && req.memoryGen != chatMemory.generation {
		InfoLogger.Printf("[%s] turn: chat %v flush dropped, its history was cleared", b.config.ID, req.conv())
		return nil, nil, false
	}
	if wantSeq <= chatMemory.answeredThrough.Load() {
		InfoLogger.Printf("[%s] turn: chat %v flush dropped, message %d already answered",
			b.config.ID, req.conv(), wantSeq)
		return nil, nil, false
	}
	if running, exists := b.turns[req.conv()]; exists {
		switch {
		case running.reason == cancelClear:
			// The cleared turn is ending silently: the flush runs as a
			// fresh turn after it, and leaves the reason alone.
			running.rerun, running.rerunWant = &req, wantSeq
			running.rerunFirst = earliest(running.rerunFirst, first)
			InfoLogger.Printf("[%s] turn: chat %d collected message %d behind cleared turn %d",
				b.config.ID, req.chatID, wantSeq, running.seq)
		case wantSeq <= running.coveredSeq:
			InfoLogger.Printf("[%s] turn: chat %d flush dropped, message %d already covered by running turn %d",
				b.config.ID, req.chatID, wantSeq, running.seq)
		case !running.committed:
			// A message's flush reruns at once, though a deletion or an own
			// clear past its restart budget deferred the rerun: the new
			// message is the trigger that answers what is left.
			running.reason, running.deferred = cancelRestart, false
			running.rerun, running.rerunWant = &req, wantSeq
			running.rerunFirst = earliest(running.rerunFirst, running.firstSeq, first)
			running.cancel()
			InfoLogger.Printf("[%s] turn: chat %d restarting turn %d, message %d arrived before any output",
				b.config.ID, req.chatID, running.seq, wantSeq)
		default:
			running.rerun, running.rerunWant = &req, wantSeq
			running.rerunFirst = earliest(running.rerunFirst, first)
			InfoLogger.Printf("[%s] turn: chat %d collected message %d, runs after turn %d",
				b.config.ID, req.chatID, wantSeq, running.seq)
		}
		return nil, nil, false
	}

	turn, ctx := b.registerTurnLocked(req.ctx, req.conv(), wantSeq, false)
	turn.firstSeq, turn.req = first, req
	return turn, ctx, true
}

// markSnapshot records the newest answerable user message and the newest
// message of any kind the turn's context includes, and the generation of the
// memory it read, under one lock. The turn's reply is filed right after the
// frontier (fileReply), in that memory only.
func (b *Bot) markSnapshot(turn *chatTurn, coveredSeq, frontierSeq, memoryGen uint64) {
	b.turnsMu.Lock()
	defer b.turnsMu.Unlock()
	turn.coveredSeq = max(turn.coveredSeq, coveredSeq)
	turn.frontierSeq = max(turn.frontierSeq, frontierSeq)
	if memoryGen != 0 {
		turn.memoryGen = memoryGen
	}
}

// markContext is markSnapshot for a turn that read messages, its context,
// up to frontierSeq, in the memory of generation memoryGen, whose messages up
// to answered were answered: it also records which of them stood down
// (heldStoodDown), which user messages were unanswered (readUnanswered),
// what its lookups may name (lookupScope), and that nothing it read now was
// set aside. The caller holds chatMemoriesMu.
func (b *Bot) markContext(turn *chatTurn, messages []Message, frontierSeq, memoryGen, answered uint64) {
	var stood map[uint]bool
	var unanswered []readMessage
	for _, m := range messages {
		if stoodDown(m) && m.ID != 0 {
			if stood == nil {
				stood = make(map[uint]bool)
			}
			stood[m.ID] = true
		}
		if m.IsUser && m.Seq > answered {
			unanswered = append(unanswered, readMessage{seq: m.Seq, id: m.ID, sent: newestSentID(m), user: m.UserID})
		}
	}
	b.markSnapshot(turn, newestAnswerableSeq(messages), frontierSeq, memoryGen)
	scope := lookupScopeOf(messages)
	b.turnsMu.Lock()
	defer b.turnsMu.Unlock()
	turn.heldStoodDown = stood
	turn.readUnanswered = unanswered
	turn.lookupScope = scope
	// What a clear set aside was written from what the turn read before. A
	// turn that reads again (claimReply's redo) having shown nothing reads
	// memory as the clear left it; a clear from here on sets its reply aside
	// anew. One that showed anything, or delivered it, keeps what the clear
	// set: that reply came from what the clear deleted.
	if !turn.shown && !turn.reachedLocked() {
		turn.replyAside, turn.replyNowhere = false, false
	}
}

// contextStoodDown is what turn's context held as answered by the business
// owner's hand reply (heldStoodDown), under turnsMu; nil for a nil turn.
func (b *Bot) contextStoodDown(turn *chatTurn) map[uint]bool {
	if turn == nil {
		return nil
	}
	b.turnsMu.Lock()
	defer b.turnsMu.Unlock()
	return turn.heldStoodDown
}

// contextEnd is where the turn's context ended: the newest message of any kind
// and the newest answerable user message it included, and the generation of
// the memory it read. The frontier and the generation are zero for a turn
// that never read memory, and all three are for a nil turn.
func (b *Bot) contextEnd(turn *chatTurn) (frontierSeq, coveredSeq, memoryGen uint64) {
	if turn == nil {
		return 0, 0, 0
	}
	b.turnsMu.Lock()
	defer b.turnsMu.Unlock()
	return turn.frontierSeq, turn.coveredSeq, turn.memoryGen
}

// markCovered records the newest answerable user message the turn's context
// includes.
func (b *Bot) markCovered(turn *chatTurn, coveredSeq uint64) {
	b.markSnapshot(turn, coveredSeq, 0, 0)
}

// markCommitted flags that the turn's answer is on its way to the user: its
// draft or first segment is out, or its reply is about to be filed and sent.
// The turn can no longer be restarted, only collected behind: a clear or a
// deletion from here on that takes all it answers still stops it, and one
// that takes part of that, or a message it read, sets its reply aside
// rather than restarting it (stopForRemovalLocked).
func (b *Bot) markCommitted(turn *chatTurn) {
	b.turnsMu.Lock()
	defer b.turnsMu.Unlock()
	turn.committed, turn.shown, turn.drafted = true, true, true
}

// reachedLocked reports whether anything of turn's reply reached the user,
// or may have: a message of it went out (noteSent), or a draft of it was
// handed to Telegram (handDraft, or markCommitted). The caller holds
// turnsMu.
func (t *chatTurn) reachedLocked() bool {
	return t.sentText != "" || len(t.sentIDs) > 0 || t.drafted
}

// setTurnDraft records the turn's draft: its id, and how to drop what it
// holds unsent (dropDraft).
func (b *Bot) setTurnDraft(turn *chatTurn, draftID string, drop func()) {
	b.turnsMu.Lock()
	defer b.turnsMu.Unlock()
	turn.draftID, turn.dropDraft = draftID, drop
}

// lookupSink is where a call of the model of turn hands its record of frame
// lookups (replySinks.onLookups): the turn keeps the last call's, under
// turnsMu.
func (b *Bot) lookupSink(turn *chatTurn) func(string) {
	return func(note string) {
		b.turnsMu.Lock()
		defer b.turnsMu.Unlock()
		turn.lookupNote = note
	}
}

// turnLookupScope is the lookupScope of the turn whose own context ctx is
// (registerTurnLocked), under turnsMu: nil, the empty scope, for a turn
// that has read no context yet, and for a context of no turn's, so a
// lookup outside a turn names no video (the scope fails closed).
// Every call of the model of the bot runs on its turn's
// context; a test that calls the model or a lookup directly gives it a
// turn's (inTurnReading, inTurnReadingAll: test files alone).
func (b *Bot) turnLookupScope(ctx context.Context) *lookupScope {
	turn, inTurn := ctx.Value(turnKey{}).(*chatTurn)
	if !inTurn {
		return nil
	}
	b.turnsMu.Lock()
	defer b.turnsMu.Unlock()
	return turn.lookupScope
}

// turnLookupPerson is the asker of the lookups of the turn whose own
// context ctx is: whose asker's share of the lookup slot they are charged
// to (lookupShares), beside the videos' share of each one's
// video's sender when that is another's (videoSender;
// lookupVideoShares). Under turnsMu: the sender of the message the turn
// answers, as the turn has it on record (a media turn's message's,
// mediaFrom; any other turn's request's, req.userID), keyed as a video's
// sender is (lookupPerson). It rides the turn's own context with the
// turn's lookupScope (turnKey), so no caller hands it on. A turn that
// answers several people's messages at once (a group's burst) is its
// request's sender's: the newest message's (pendingIntake). A rerun
// carries a request too, and is that request's sender's: a turn restarted
// by an edit is the edit's request's, so its asker is the edited
// message's sender, whoever's the newest message is (restartForEdit);
// a turn restarted for a removal
// keeps the stopped turn's request, and so its sender, whoever's messages
// the removal took (restartForRemovalLocked); the text turn that answers
// others' messages in the place of a media turn whose own message a
// removal took has the sender of the oldest of them
// (stopMediaForRemovalLocked); in both removal cases a newer message's
// request already collected behind the turn stays, with its sender. A
// context of no turn's, and a turn with no sender on record (a test's),
// is the person with id 0's, one person as any other: no lookup is
// exempt.
func (b *Bot) turnLookupPerson(ctx context.Context) videoPerson {
	turn, inTurn := ctx.Value(turnKey{}).(*chatTurn)
	if !inTurn {
		return lookupPerson(0)
	}
	b.turnsMu.Lock()
	defer b.turnsMu.Unlock()
	if turn.mediaFrom != 0 {
		return lookupPerson(turn.mediaFrom)
	}
	return lookupPerson(turn.req.userID)
}

// turnLookupNote is the record of the frame lookups of turn's last call of
// the model (lookupSink), under turnsMu.
func (b *Bot) turnLookupNote(turn *chatTurn) string {
	b.turnsMu.Lock()
	defer b.turnsMu.Unlock()
	return turn.lookupNote
}

// handDraft is the step before a draft of turn's reply goes to Telegram,
// under turnsMu: a turn cancelled for any reason (a clear, the user's Stop,
// a restart) shows nothing more, and a draft whose text
// is no longer the newest its stream holds (a redo dropped it, under this
// lock, claimReply) does not go out. Any other is handed over: the turn
// is committed, shown and drafted from here on, whether or not the call
// comes back, so a clear that catches its reply then never has it written
// again. d.mu is taken under turnsMu.
func (b *Bot) handDraft(turn *chatTurn, d *draftStream, text string) bool {
	b.turnsMu.Lock()
	defer b.turnsMu.Unlock()
	if turn.reason != cancelNone || !d.isLatest(text) {
		return false
	}
	turn.committed, turn.shown, turn.drafted = true, true, true
	return true
}

func (b *Bot) turnReason(turn *chatTurn) cancelReason {
	b.turnsMu.Lock()
	defer b.turnsMu.Unlock()
	return turn.reason
}

// stopTurn handles Telegram's stopped_message_generation update. The draft id
// must match the running turn's, so a stale tap on an old draft cannot kill a
// newer turn. Reports whether a turn was cancelled.
func (b *Bot) stopTurn(k convKey, draftID int) bool {
	b.turnsMu.Lock()
	defer b.turnsMu.Unlock()

	running, exists := b.turns[k]
	if !exists || running.draftID == "" || running.draftID != strconv.Itoa(draftID) || running.reason == cancelClear {
		return false
	}
	running.reason = cancelStop
	running.cancel()
	return true
}

// restartForEdit reruns a turn that is reading the pre-edit text of the
// message at msgSeq and has shown nothing yet. Reports whether it did. A
// committed turn keeps going: the user has already seen a reply to the old
// wording. Edits restart a given turn's work at most once: a turn that
// is itself an edit's rerun is not restarted again; the edit is collected
// behind it as any flush is, and as the turn read the message, does not
// rerun it (finishTurn).
func (b *Bot) restartForEdit(req turnRequest, msgSeq uint64) bool {
	b.turnsMu.Lock()
	defer b.turnsMu.Unlock()

	running := b.editTargetLocked(req.conv(), msgSeq)
	if running == nil {
		return false
	}
	if running.req.editRestart {
		collectLocked(running, &req, msgSeq, msgSeq)
		return false
	}
	req.editRestart = true
	running.reason, running.deferred = cancelRestart, false // the edit's rerun goes at once
	running.rerun, running.rerunWant = &req, msgSeq
	running.rerunFirst = earliest(running.rerunFirst, running.firstSeq, msgSeq)
	running.cancel()
	return true
}

// editTargetLocked is the running turn of conversation k that an edit of the
// message at msgSeq would restart or be collected behind: one that has shown
// nothing, read the message, and was not stopped by a clear; or nil. The
// caller holds turnsMu.
func (b *Bot) editTargetLocked(k convKey, msgSeq uint64) *chatTurn {
	running, exists := b.turns[k]
	if !exists || running.committed || running.coveredSeq < msgSeq || running.reason == cancelClear {
		return nil
	}
	return running
}

// editWouldAct reports whether an edit of the message at msgSeq in
// conversation k would re-arm a quiet window or restart a turn, both of
// which a sender over their rate limit may not do.
func (b *Bot) editWouldAct(k convKey, msgSeq uint64) bool {
	b.turnsMu.Lock()
	defer b.turnsMu.Unlock()
	if b.editTargetLocked(k, msgSeq) != nil {
		return true
	}
	b.intakeBuffersMu.Lock() // turnsMu, then intakeBuffersMu
	defer b.intakeBuffersMu.Unlock()
	_, waiting := b.intakeBuffers[k]
	return waiting
}

// clearedTurn reports whether /clear cancelled the turn (beginClear). The
// reason is sticky: no Stop, edit or flush can overwrite it.
func (b *Bot) clearedTurn(turn *chatTurn) bool {
	return b.turnReason(turn) == cancelClear
}

// claimDelivery is runTurn's step between the model call and delivering its
// reply, under turnsMu: a turn a clear stopped or a restart cancelled is
// reported so; any other is committed, so no restart lands from here on
// (draft mode's finish closes the draft and sends after this).
func (b *Bot) claimDelivery(turn *chatTurn) cancelReason {
	b.turnsMu.Lock()
	defer b.turnsMu.Unlock()
	if turn.reason != cancelClear && turn.reason != cancelRestart {
		turn.committed = true
	}
	return turn.reason
}

// replyKind is what a message of a turn's reply is, which tells claimReply
// whether it may go out.
type replyKind int

const (
	// replyPart is a part of the reply that goes out as the model writes it:
	// a segment, a stopped partial.
	replyPart replyKind = iota
	// replyWhole is a reply the turn holds whole before any of it goes out:
	// a sticker's answer, a voice reply or its text fallback.
	replyWhole
	// replyError is an error reply, held whole too. It goes out after a lost
	// part of the reply as well: it tells the user that
	// something is missing.
	replyError
	// replyFinal is the final message of a reply streamed as drafts
	// (newAnswerOutput), which goes out whole once the model is done: until
	// a draft of it was handed to Telegram, nothing of it reached the user,
	// and it is held whole as replyWhole is; after that, it is a
	// part as any other.
	replyFinal
)

// claimReply is the step before a message of turn's reply, of kind, goes
// out, under turnsMu: a turn a clear stopped (cancelClear) sends nothing
// more, and gets errStaleReply; nor does one a part of whose reply was lost
// (broken), with errDeliveryBroken, but for its error reply (replyError:
// only the reply's content stops there); any other is
// committed and shown from here on (as markCommitted), so a clear that
// lands while its reply goes out does as one landing after it does: it
// stops the turn only when it takes all the turn answers, and otherwise
// sets the reply aside rather than restarting a turn whose answer the user
// is reading.
// nil for a nil turn.
//
// A reply the turn holds whole before any of it goes out (replyWhole, an
// error reply, or the final message of a reply streamed as drafts,
// replyFinal) is not sent when a clear of the whole conversation caught it
// first (replyNowhere, clearInPlaceLocked), with nothing of the turn's reply
// delivered to the user (reachedLocked: no message of it went out and no
// draft of it was handed to Telegram; a send claimed before that delivered
// nothing does not count): it was written from what the
// clear deleted. The turn writes it again instead, from memory as the clear
// left it (errReplyRedo), at most maxReplyRedos times; it stays the turn it
// was, holding the conversation, and what it answers is answered once, by
// the reply that goes out.
func (b *Bot) claimReply(turn *chatTurn, kind replyKind) error {
	if turn == nil {
		return nil
	}
	if hook := b.beforeClaim.Load(); hook != nil {
		(*hook)(turn)
	}
	b.turnsMu.Lock()
	defer b.turnsMu.Unlock()
	switch {
	case turn.reason == cancelClear:
		return errStaleReply
	case kind != replyPart && turn.replyNowhere && !turn.reachedLocked() && turn.redos < maxReplyRedos:
		turn.redos++
		if turn.dropDraft != nil {
			turn.dropDraft() // written from what the clear deleted, and never handed over
		}
		turn.broken = false // nothing of it reached the user: the reply written again is whole
		InfoLogger.Printf("[%s] turn %d for chat %v writes its reply again: a clear deleted what it read before any of it went out",
			b.config.ID, turn.seq, turn.conv)
		return errReplyRedo
	case turn.broken && kind != replyError:
		return errDeliveryBroken
	}
	turn.committed, turn.shown = true, true
	return nil
}

// errReplyRedo is claimReply's answer for a reply a clear of the whole
// conversation caught before it went out: the turn writes it again.
var errReplyRedo = errors.New("turn: a clear caught the reply before it went out")

// errDeliveryBroken is claimReply's answer for a part of a reply sent after
// a part of it was lost: it does not go out (an error reply does).
var errDeliveryBroken = errors.New("turn: a part of the reply was lost; nothing after it goes out")

// maxReplyRedos bounds how often one turn writes its reply again
// (claimReply). Each time needs another clear of the whole conversation,
// sent in it, to land in the moment before the reply goes out, and costs a
// model call; past the bound the reply goes out, filed nowhere, as one a
// clear catches once on its way is.
const maxReplyRedos = 3

// finishTurn unregisters the turn and returns the flush that still needs a turn
// of its own, if any.
//
// A restart always reruns: the cancelled turn delivered nothing. A collected
// flush reruns only if this turn's final context did not include its message.
// Media turns snapshot after their uploads or transcription, so a text that
// arrived during that work was collected and then answered anyway; rerunning
// it would produce a second, unprompted reply. Stop does not discard the
// flush: the message predates the tap and still deserves an answer.
func (b *Bot) finishTurn(turn *chatTurn) *turnRequest {
	rerun, _, _ := b.closeTurn(turn, false)
	return rerun
}

// endTurn finishes the turn and hands the chat to the flush collected behind
// it, which runs on its own goroutine, so a chain of collected turns does not
// nest on the stack of whichever update handler happened to run the first one.
func (b *Bot) endTurn(turn *chatTurn) {
	if rerun, next, nextCtx := b.closeTurn(turn, true); next != nil {
		b.goTextTurn(next, nextCtx, *rerun)
	}
}

// closeTurn is finishTurn. In the same step that unregisters this turn, it
// hands the chat on, so no other turn can take it in between:
//
//   - with handOver, to a rerun that still has something to answer and was
//     collected before the oldest waiting media turn took its ticket: text
//     sent before the media goes first;
//   - otherwise to that media turn (steady text cannot starve it), with
//     the rerun, if any, collected behind it; unless a batch from before its
//     ticket is waiting that it may not take over, which beginMediaTurn then
//     runs first;
//   - otherwise, with handOver, to the rerun.
//
// A text turn handed the chat is returned for the caller to run; a media turn
// runs on its own goroutine.
func (b *Bot) closeTurn(turn *chatTurn, handOver bool) (*turnRequest, *chatTurn, context.Context) {
	defer func() {
		turn.cancel()
		close(turn.done)
	}()
	h := b.handOn(turn, handOver, b.getOrCreateChatMemory(turn.conv))
	switch {
	case h.rerun == nil:
		return nil, nil, nil
	case !h.due:
		InfoLogger.Printf("[%s] turn %d for chat %v covered collected message %d; no rerun",
			b.config.ID, turn.seq, turn.conv, h.want)
		return nil, nil, nil
	case h.deferred:
		b.deferRestart(turn.conv, *h.rerun, h.delay) // past its restart budget
		return nil, nil, nil
	case h.runnable && h.media != nil:
		InfoLogger.Printf("[%s] turn: chat %v collected message %d runs after waiting media turn %d",
			b.config.ID, turn.conv, h.want, h.media.seq)
		return nil, nil, nil
	case handOver && h.next == nil:
		InfoLogger.Printf("[%s] turn: chat %v collected message %d already answered; no rerun",
			b.config.ID, turn.conv, h.want)
	}
	return h.rerun, h.next, h.nextCtx
}

// handover is what closeTurn decided in its one step under turnsMu.
type handover struct {
	rerun         *turnRequest
	want          uint64
	due, runnable bool
	// deferred: the rerun waits delay for its restart budget; the
	// chat is not handed to it.
	deferred bool
	delay    time.Duration
	next     *chatTurn // the text turn handed the chat
	nextCtx  context.Context
	media    *chatTurn // the media turn handed the chat
}

// handOn unregisters turn and hands the chat on, in one step under turnsMu
// (closeTurn).
func (b *Bot) handOn(turn *chatTurn, handOver bool, chatMemory *ChatMemory) (h handover) {
	b.turnsMu.Lock()
	defer b.turnsMu.Unlock()
	if b.turns[turn.conv] == turn {
		delete(b.turns, turn.conv)
	}
	rerun, want, reason, covered := turn.rerun, turn.rerunWant, turn.reason, turn.coveredSeq
	first := earliest(turn.rerunFirst, want)
	h.rerun, h.want = rerun, want
	h.due = rerun != nil && (reason == cancelRestart || reason == cancelClear || want > covered) // a cleared turn filed nothing
	h.deferred, h.delay = h.due && handOver && reason == cancelRestart && turn.deferred, turn.restartDelay
	h.runnable = h.due && !h.deferred && handOver && want > chatMemory.answeredThrough.Load() &&
		(rerun.memoryGen == 0 || rerun.memoryGen == chatMemory.generation)
	if b.turns[turn.conv] != nil {
		return h
	}
	waiter := b.oldestMediaWaiterLocked(turn.conv)
	textFirst := h.runnable && (waiter == nil || first <= waiter.ticket)
	if !textFirst && waiter != nil {
		h.media = b.grantMediaLocked(turn.conv, waiter)
	}
	switch {
	case h.media != nil && h.runnable:
		collectLocked(h.media, rerun, want, first)
	case h.media == nil && h.runnable:
		h.next, h.nextCtx = b.registerTurnLocked(rerun.ctx, turn.conv, want, false)
		h.next.firstSeq, h.next.req = first, *rerun
	}
	return h
}

// runTurn drives a registered turn to completion: keeps the typing indicator
// alive, picks the reply sink (draft or segments), runs call, delivers and
// records the reply, and afterwards runs anything collected while it was busy.
//
// call receives the turn's cancellable context and the sink, and returns the
// joined reply text. Both the debounced text path and the photo path go
// through here, so the two behave identically once the model is involved.
//
// Delivery of a finished reply uses the request's context, not the turn's: a
// Stop or restart that lands after the stream ended must not cut off a
// complete reply. What of the reply reached the user is what the turn
// records (recordDelivered).
//
// With progress notes on, the status message goes after the answer, but
// before an error reply or a stopped partial; on a restart the deferred close
// removes it, and the rerun starts its own if it writes notes.
func (b *Bot) runTurn(turn *chatTurn, turnCtx context.Context, req turnRequest,
	call func(ctx context.Context, out replyOutput) (string, error)) {
	defer b.endTurn(turn)

	stopTyping := b.startChatAction(turnCtx, req.target(), models.ChatActionTyping)
	defer stopTyping()

	out := b.newReplyOutput(turnCtx, turn, req)
	defer out.close()

	for {
		joined, err := call(turnCtx, out)
		if !b.deliverTurn(turn, req, out, joined, err) {
			return
		}
	}
}

// deliverTurn delivers and records what runTurn's call returned: the reply
// (joined), or for its failure an error reply. It reports whether the turn
// must write its reply again, and call is run once more: a clear of the
// whole conversation set the error reply, or the final message of a reply
// streamed as drafts none of which was handed to Telegram, nowhere before it
// went out (claimReply); nothing is recorded then. An answer the closed
// connection cut short (errAnswerCut, with what of it finished) goes out as a
// reply does, then its error reply, unless the turn was stopped. A reply
// filed, whole or cut short, is followed by its sources (sendSources).
func (b *Bot) deliverTurn(turn *chatTurn, req turnRequest, out replyOutput, joined string, err error) (again bool) {
	switch b.claimDelivery(turn) {
	case cancelClear:
		InfoLogger.Printf("[%s] turn %d for chat %d dropped: the chat's history was cleared, or its connection disabled", b.config.ID, turn.seq, req.chatID)
		b.recordDelivered(turn, req.conv()) // what went out before a disable; a cleared turn files nothing
		return false
	case cancelRestart:
		// Also when the call finished before it noticed: the turn showed
		// nothing, and its rerun answers in its place.
		InfoLogger.Printf("[%s] turn %d for chat %d abandoned for restart", b.config.ID, turn.seq, req.chatID)
		return false
	}
	if err != nil {
		if errors.Is(err, errTurnSilent) {
			return false
		}
		if joined == "" && b.turnReason(turn) == cancelStop {
			b.deliverStoppedTurn(turn, req, out)
			return false
		}
	}
	if err == nil || joined != "" {
		finishErr := out.finish(req.ctx, joined)
		if errors.Is(finishErr, errReplyRedo) {
			return true // a draft's final message, caught before any of it reached the user (replyFinal)
		}
		if finishErr != nil && !errors.Is(finishErr, errStaleReply) {
			ErrorLogger.Printf("[%s] delivering reply to chat %d: %s", b.config.ID, req.chatID, loggedError(finishErr))
		}
	}
	if err == nil || joined != "" && b.turnReason(turn) != cancelNone {
		b.recordDelivered(turn, req.conv())
	} else {
		out.dropStatus()
		// anthropicErrorReplyIn logs the error, with the reply's reference.
		sendErr := b.sendErrorReply(req.ctx, turn, req.target(), b.anthropicErrorReplyIn(req.target(), err, req.userID))
		if errors.Is(sendErr, errReplyRedo) {
			return true
		}
		if sendErr != nil {
			ErrorLogger.Printf("[%s] Error sending response: %s", b.config.ID, loggedError(sendErr))
		}
	}
	b.sendSources(req.ctx, turn, req.target(), out.dropStatus) // after an error, of what went out before it
	return false
}

// deliverStoppedTurn keeps what the user watched being written. Telegram drops
// the draft shortly after a stop unless the bot re-sends it as a real message,
// and memory must hold the same text the user saw, or the next turn continues
// from a reply that was never delivered. Its sources follow it, for what of it
// cites a page (sendSources).
func (b *Bot) deliverStoppedTurn(turn *chatTurn, req turnRequest, out replyOutput) {
	out.dropStatus()
	if b.replyIsStale(turn) {
		return // the history the partial belongs to was cleared
	}
	partial := strings.TrimSpace(out.partial())
	InfoLogger.Printf("[%s] turn %d for chat %d stopped by user with %d chars shown",
		b.config.ID, turn.seq, req.chatID, len(partial))
	if partial == "" {
		return
	}
	if _, err := b.sendReply(req.ctx, turn, req.target(), partial, replyPart); err != nil && !errors.Is(err, errStaleReply) {
		ErrorLogger.Printf("[%s] sending stopped partial to chat %d: %s", b.config.ID, req.chatID, loggedError(err))
	}
	b.recordDelivered(turn, req.conv())
	b.sendSources(req.ctx, turn, req.target(), out.dropStatus)
}
