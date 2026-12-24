package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"
	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"golang.org/x/sync/singleflight"
	"golang.org/x/time/rate"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Bot's locks are taken in this order, a lock only under those before it:
// chatMemoriesMu, then turnsMu, then intakeBuffersMu; restartsMu under
// turnsMu; the peer registry's mu under businessConnsMu; userLimitersMu
// under albumBuffersMu. holdsMu is a leaf, and a hold's release takes no
// other lock, so both run under any of them; tombstonesMu, connWorkMu,
// journalMu, videoRefMu and handReplyRetries' mu are leaves too.
type Bot struct {
	tgBot           TelegramClient
	db              *gorm.DB
	anthropicClient anthropic.Client
	chatMemories    map[convKey]*ChatMemory
	memorySize      int
	chatMemoriesMu  sync.RWMutex
	config          BotConfig
	userLimiters    map[int64]*userLimiter
	userLimitersMu  sync.RWMutex
	clock           Clock
	botID           uint
	// install is the database's install marker (installMarker), which the
	// bot's uploads are named with.
	install         string
	albumBuffers    map[albumKey]*pendingAlbum
	albumSeq        uint64 // numbers the albums buffered (pendingAlbum.seq); guarded by albumBuffersMu
	albumBuffersMu  sync.Mutex
	intakeBuffers   map[convKey]*pendingIntake
	intakeBuffersMu sync.Mutex
	intakeSeq       uint64
	turns           map[convKey]*chatTurn
	turnsMu         sync.Mutex
	turnSeq         uint64

	// modelMu guards config.Model, which turns read (model) while a
	// /set_model sets it (loadModel). Held across loadModel's read of the
	// bot's row (one row, one column) and no other I/O; nothing that holds
	// the database's connection takes it.
	modelMu sync.RWMutex
	// setModelMu makes a /set_model's store of its choice and the read of
	// the bot's model after it one step (switchModel), one /set_model at a
	// time, so the model in memory is the one stored last. It takes modelMu
	// inside, and no other lock.
	setModelMu sync.Mutex
	// configModel is the model the bot's config file names (BotConfig's
	// Model as loaded): the bot's model when its row holds no /set_model
	// choice (loadModel), and the model a /set_model clears the choice
	// with (switchModel).
	configModel string
	// proofs is what is known, per model, of its taking a role:"system"
	// message (systemProofs: proven and switched, and each bot's canary in
	// flight and last one not accepted): the process's own, which main
	// shares between the bots it runs and sets before Start, or this bot's
	// alone (NewBot).
	proofs *systemProofs

	// albumsInFlight holds every album whose row is stored, or being stored,
	// from its first item until it is answered or dropped (its release):
	// buffered, or flushed and being answered. A clear asks it which album
	// rows its messages leave (albumsSentAfter). Keys *pendingAlbum; their
	// fields are read under albumBuffersMu, and an entry is taken off under
	// any lock (a sync.Map's own is a leaf).
	albumsInFlight sync.Map

	// memorySeq is the last sequence given to a message in chat memory
	// (Message.Seq), and memoryGen the last generation given to a chat
	// memory (ChatMemory.generation). Guarded by chatMemoriesMu.
	memorySeq, memoryGen uint64

	// allChatsCutoffs holds, per user, the admin's clears of their messages
	// in every chat (/clear <user_id>, beginUserClear with chat 0), each
	// with its own cutoff and command (heldClear): a message of theirs at or
	// below a clear's cutoff was deleted, and never joins or loads, in any
	// chat, including one whose memory was not loaded then; but for one sent
	// after that clear's command in the chat it was sent in. Each
	// clear is held for clearKeep after it, or for the process's life once
	// its delete failed (sweepClears), at most maxHeldClears per user, past
	// which two merge into one that reaches at least what both did by their
	// cutoffs (heldClears.with, heldClear.merge). In the chat its command was
	// sent in, a clear also takes a message of theirs sent before it though
	// stored after its cutoff (clearSent.before); guarded by
	// chatMemoriesMu.
	allChatsCutoffs map[int64]heldClears

	// chatCutoffs holds, per chat ID and user, the admin's clears of that
	// user's messages in that chat (/clear <user_id> <chat_id>), each of
	// which covers every conversation with that chat ID: each Business
	// connection's and each topic's, loaded or not. Each with its own cutoff
	// and command, held as allChatsCutoffs' are; guarded by chatMemoriesMu.
	chatCutoffs map[chatUser]heldClears

	// chatClears holds, per connection and chat ID, the newest cutoff of an
	// admin's clear of a user's whole private chat (clearDirectChat):
	// every row of every conversation of it (each topic, loaded, unloaded
	// or never loaded) at or below it was deleted, and never loads or
	// joins. Kept for clearKeep after the newest such clear, or for the
	// process's life once a delete failed (sweepClears); guarded by
	// chatMemoriesMu.
	chatClears map[chatConn]heldCutoff

	// keptClears holds the clear state of each unloaded memory that still
	// decides anything (unloadLocked), until it loads again or expires.
	// Guarded by chatMemoriesMu.
	keptClears map[convKey]*convClears

	// owed holds, per conversation, the database writes it still owes onto
	// its rows (its debt: owe, payDebts), loaded or not. Guarded by
	// chatMemoriesMu.
	owed map[convKey]map[owedKey]*owedWrite
	// unreadSeq is the key of the unread deletion owed last (owedUnread):
	// each is filed under the next, a key of its own (owe).
	// Guarded by chatMemoriesMu.
	unreadSeq uint
	// unread holds, per conversation, what its unread deletions owed hide
	// (unreadIndex), kept beside owed as owe and settleLocked change it.
	// Guarded by chatMemoriesMu.
	unread map[convKey]*unreadIndex
	// debtResume is where the next tick's payments start, after it
	// (debtResumed: once a tick made one); guarded by chatMemoriesMu.
	debtResume  debtPos
	debtResumed bool
	// storedThrough is the highest row id the bot has stored (noteStored),
	// from the database's highest as it starts: what an unread deletion's
	// possibly delivered step reaches (owedWrite.filedBefore).
	storedThrough atomic.Uint64

	// holds counts, per conversation, what keeps it in flight beyond the
	// turns, batches and texts on their way (hold): an update being
	// handled, an album, a deferred restart, a clear deleting its rows;
	// released is when each conversation's hold was last released, until
	// the next sweep or cap pass notes its memory used then
	// (noteReleasesLocked). Guarded by holdsMu, a leaf.
	holds    map[convKey]int
	released map[convKey]time.Duration
	holdsMu  sync.Mutex

	// memoryIdle, memoryCap and memoryLowWater are when a memory is idle
	// and how many are loaded at most (memoryLimits); zero for the
	// production values. Fields so tests can shrink them.
	memoryIdle                time.Duration
	memoryCap, memoryLowWater int
	// capStuckAt is how many memories were loaded after the last cap pass
	// that could not get down to the low water mark (0: none since the
	// tidy tick), and capLogDue when a pass that unloads nothing may log
	// again. Guarded by chatMemoriesMu.
	capStuckAt int
	capLogDue  time.Duration

	// commandLimiters holds each user's handled-command limit (allowCommand),
	// and posterLimiters, per chat, the limits its channel posters share
	// (posterLimiter). Guarded by userLimitersMu.
	commandLimiters map[int64]*commandLimiter
	posterLimiters  map[int64]*posterLimiter
	// limiterCap is the cap of each limiter map (limiterLimit); 0 for
	// limiterCap. A field so tests can shrink it.
	limiterCap int

	// mediaWaiters holds each conversation's media turns waiting for it, in
	// no order (beginMediaTurn). Guarded by turnsMu.
	mediaWaiters map[convKey][]*mediaWaiter

	// noticesOut holds, per Business conversation, its notices whose send is
	// out, or whose mark is being written once it is (noticeSending,
	// deliverNotice). Guarded by turnsMu.
	noticesOut map[convKey]map[*noticeOut]bool
	// noticeIDsOut holds, per Business conversation, what its notices have
	// gone out as that their rows do not record yet (noticeIDsSending,
	// sendResponse). Guarded by turnsMu.
	noticeIDsOut map[convKey]map[*noticeIDs]bool

	// textsOnWay holds, per conversation, the text messages that joined
	// memory but whose batch or turn is not on record yet (joinText,
	// landText). Guarded by intakeBuffersMu.
	textsOnWay map[convKey]*textsOnWay

	// username is the bot's Telegram username, from GetMe at startup: a
	// command addressed to a bot counts only when it names this one
	// (handledCommand). Set before updates are handled.
	username string

	// selfID is the bot's own Telegram user ID, from the same GetMe: a
	// Business message whose sender_business_bot is this bot is one of its
	// own replies, already recorded. 0 while unknown.
	selfID int64

	// ElevenLabs endpoints: fields so tests can point them at a stand-in.
	sttURL, ttsURL string

	// mediaHTTP carries the bot's media calls, its Telegram file downloads
	// and its ElevenLabs calls, on http.DefaultTransport, following no
	// redirect (refuseRedirect); media bounds them (mediaBudgets). Fields so
	// tests can stand in a transport and shrink the bounds.
	mediaHTTP *http.Client
	media     mediaBudgets

	// streamIdle is how long a streamed model response may go silent
	// (streamMessages); a field so tests can shorten it.
	streamIdle time.Duration

	// floodAfter is how a delivery waits out a 429's retry_after
	// (withFloodRetries): time.After outside tests.
	floodAfter func(time.Duration) <-chan time.Time

	// filesPace paces this bot's background calls to the Files API
	// (paceFilesCall); nil shares the process's (backgroundFilesPace). A
	// field so tests can lift it.
	filesPace *rate.Limiter

	// inlinePace and inlineWait pace this bot's inline Files API deletes
	// (inlineBatch): nil and 0 share the process's pace (inlineFilesPace)
	// and its wait (inlineFilesWait). Fields so tests can use their own.
	inlinePace *rate.Limiter
	inlineWait time.Duration

	// jobs is when the background jobs run (maintain); its zero value is
	// the production schedule. A field so tests can shorten it, as
	// firstSweepCap the first-sweep count's cap (0: firstSweepCountCap).
	jobs          jobSchedule
	firstSweepCap int

	// journal is the journal entry (UploadJournal) of each upload of the
	// bot's that came back with its file ID and whose outcome is not known
	// yet, by that ID (uploadLanded, closeJournal). Guarded by journalMu,
	// which nothing else is taken under.
	journal   map[string]uint
	journalMu sync.Mutex

	// reconcilePage is the Files API list cursor the next reconcile run
	// starts at, "" for the newest page (reconcileUploads), and keptCursor
	// the row ID the blanking of old kept rows goes on after
	// (blankOldKeptRows). Used by the one goroutine that runs the background
	// jobs.
	reconcilePage string
	keptCursor    uint
	// journalLeft is whether the last stale journal drop stopped at its
	// run's bound, with more to drop (dropStaleJournal): the maintenance
	// loop runs it again at the catch-up pace.
	journalLeft atomic.Bool

	// maintaining is the background jobs' goroutines, that one (maintain)
	// and the heartbeat's (beat), which Start starts and the end of Start's
	// context stops: Wait returns once both have.
	maintaining sync.WaitGroup

	// run is Start's context, the bot's run, which ends as the bot stops
	// (main's signal): Start keeps it first, before it starts any job or
	// handler that reads it (runContext). Nil for a bot never started.
	run atomic.Pointer[context.Context]

	// prunes is when the bot's users were last pruned (pruneUsers): the
	// bot's own, or, for a bot not run here, the steward's record of it
	// (orphanSweep.prunesOf).
	prunes *pruneSchedule

	// orphans is the retention of the bots of the database this process
	// does not run, which one running bot sweeps (orphanSweep); nil for none.
	// Set before Start.
	orphans *orphanSweep

	// serverTime is what Telegram's servers said the time was, which the
	// retention sweep checks the host's clock against (clockTrusted), and
	// clockUnknownLogged whether the sweep logged its wait for a first one,
	// heartbeatWaitLogged whether the heartbeat logged its (heartbeat), and
	// reconcileWaitLogged whether the reconcile logged a run with no time
	// to go by (reconcileNow).
	serverTime          *serverTime
	clockUnknownLogged  atomic.Bool
	heartbeatWaitLogged atomic.Bool
	reconcileWaitLogged atomic.Bool
	// clockBehindLogged is when the bot last logged that the host's clock
	// is behind Telegram's, a monotonic reading plus one (logClockBehind).
	clockBehindLogged atomic.Int64

	// Drafts: the send throttle, the keepalive and how the sender sleeps
	// (fields so tests can shorten the timings and count the sender's timers).
	draftInterval  time.Duration
	draftKeepalive time.Duration
	draftAfter     func(time.Duration) <-chan time.Time

	// Progress-note status messages: the first-send delay and edit throttle
	// (fields so tests can shorten them), and the lines a shutdown waits for.
	statusFirstDelay   time.Duration
	statusEditInterval time.Duration
	statusLines        openCount

	// businessConns caches what the bot knows of each Business connection
	// (businessConnection), businessConnSeq orders its stores, and
	// businessRefused holds the connections whose refusal was logged.
	// businessStrangers is the connections of users the bot may not serve,
	// oldest first, at most strangerConnCap of them kept. Guarded by
	// businessConnsMu.
	businessConns     map[string]businessConn
	businessConnSeq   uint64
	businessRefused   map[string]bool
	businessStrangers []string
	businessConnsMu   sync.Mutex

	// handReplyRetries is the owner's deleted hand replies whose
	// restoration could not read what it needs (handRepliesDeleted), which
	// the tidy tick tries again (retryHandReplies). Its own lock
	// guards it.
	handReplyRetries handReplyRetries

	// peers is the registry of the connections the bots of the process
	// serve (peerBusiness): the process's own, which main shares between
	// the bots it runs and sets before Start, or this bot's alone (NewBot).
	// The bot's entries go as it stops (stop).
	peers *peerRegistry

	// tombstones holds the Telegram messages deletions named, as they were
	// laid, in their pools and queues (buryMessages); nil until
	// the first. Guarded by tombstonesMu, which nothing else is taken under:
	// it may be taken under any other lock.
	tombstones   *tombstoneState
	tombstonesMu sync.Mutex

	// ownMessages holds the ids of the bot's own messages in each Business
	// chat that no row stands for, as its status line's, those that name a
	// reply's sources (sendSources), a reply's that was not stored, a
	// notice's that its row could not record (sendResponse), or a reply's
	// or a notice's that a deletion took whole (noteOwnTaken), and of those
	// it deleted itself (noteOwnMessages),
	// under a lock of its own, under which no other is taken: a deletion of
	// one of them takes no possibly delivered reply.
	ownMessages ownMessages

	// connStops holds, per Business connection, what its stop cancels of the
	// work through it no lock covers (connectionWork). Guarded by connWorkMu,
	// which nothing else is taken under.
	connStops  map[string]connStop
	connWorkMu sync.Mutex

	// connUpdatesMu makes the bot handle its business_connection updates
	// one at a time, each from its apply through its stop
	// (handleBusinessConnection). It is taken under no other lock:
	// every lock the stop takes is taken under it.
	connUpdatesMu sync.Mutex

	// businessLookups makes concurrent lookups of one connection one call
	// (single flight), and lookupBackoff is the wait before a lookup's first
	// retry (businessLookupBackoff when 0; a field so tests can shorten it).
	businessLookups singleflight.Group
	lookupBackoff   time.Duration

	// beforeSnapshot and afterSnapshot, when set, run right before a turn's
	// snapshot step takes the memory lock, and right after it releases it:
	// the last point a clear can reach a turn before it reads memory, and the
	// earliest once it has. Tests land one there; production leaves them nil.
	beforeSnapshot, afterSnapshot atomic.Pointer[func(*chatTurn)]

	// beforeClaim, when set, runs right before a reply's send is claimed
	// (claimReply): the last point a clear can catch a reply before any of
	// it goes out. Tests land one there; production leaves it nil.
	beforeClaim atomic.Pointer[func(*chatTurn)]

	// restartBudget is the size of the restart budgets that deletions and
	// own clears in a Business chat draw on (rules); zero for the
	// production one. A field so tests can shrink it.
	// restartBudgets and userRestartBudgets are each Business
	// conversation's and each customer's budget (takeRestart), and
	// deferredRestarts the reruns waiting for theirs (deferRestart), which
	// stop with the bot (restartsStopped, stopDeferredRestarts);
	// deferredRuns counts those not done yet. Guarded by restartsMu, taken
	// under turnsMu; under it only leaves are taken: holdsMu (hold,
	// release) and deferredRuns' own mu.
	restartBudget      restartRules
	restartBudgets     map[convKey]*rate.Limiter
	userRestartBudgets map[int64]*rate.Limiter
	deferredRestarts   map[*deferredRestart]bool
	restartsStopped    bool
	restartsMu         sync.Mutex
	deferredRuns       runGroup

	// beforeFileWrite, when set, runs right after fileReply decided a reply's
	// filing under the memory lock and released it, before its row is
	// written: the moment a clear can land between the two. Tests land one
	// there; production leaves it nil. afterFileWrite runs right after the
	// row is written, before the second step: where tests stop the process.
	// beforeSettle runs right after the second step, before the row's
	// settling write.
	beforeFileWrite, afterFileWrite, beforeSettle atomic.Pointer[func(*chatTurn)]

	// beforeDraft, when set, runs on a draft's sender right before it hands
	// a draft to Telegram (handDraft): the last point a redo can drop it.
	// Tests land one there; production leaves it nil.
	beforeDraft atomic.Pointer[func()]

	// video is the defaulted video block; nil means video watching is off
	// (no block configured, ffmpeg/ffprobe not found as absolute paths, no
	// sandbox without video.allow_unsandboxed, or a failed self-test).
	// It is the feature's only switch: later code tests b.video (or
	// videoOn), never b.config.Video, which stays set when the tools are
	// missing: read b.video, never b.config.Video.
	video *VideoConfig

	// videoRoot is the video store's directory (video_store.go):
	// defaultVideoRoot as the bot runs, a field so tests can use their own.
	// videoRefMu serializes what the store decides of its records and
	// directories, a video's ref and the cap's evictions among them
	// (reserveVideo): a leaf, held across a few statements and directory
	// operations, never a file's write. videoCap is the store's cap (0:
	// maxVideoStoreBytes), a field so tests can shrink it.
	// videoDisk is what the bot logged of the store's disk being nearly full
	// (roomForVideo), under a lock of its own, a leaf.
	videoRoot  string
	videoRefMu sync.Mutex
	videoCap   int64
	videoDisk  videoDiskLog
	// videoJobs is each conversation's video jobs while one runs, with
	// those waiting for it in the order they asked (takeVideoJob): one runs
	// at a time in a conversation. videoJobsMu guards it: a
	// leaf, held for no wait.
	videoJobsMu sync.Mutex
	videoJobs   map[convKey]*videoJobQueue
	// videoJobsAtWork counts the bot's video jobs that hold a slot, until
	// their work with their downloads is done (workDone): a shutdown waits
	// for it (stop).
	videoJobsAtWork openCount
	// sheetUploadTokens is the bot's own sheet upload tokens
	// (maxSheetUploads, per bot): read through sheetUploadPool, which
	// makes them on first use (sheetUploadsOnce).
	sheetUploadTokens chan struct{}
	sheetUploadsOnce  sync.Once
	// videosKept is whether the bot may hold videos with video off: it
	// found some as it was made (NewBot), or saved one since. With video
	// off and none, what deletes rows makes no video statement at all
	// (mayHoldVideos).
	videosKept atomic.Bool
	// videoTombstoneAfter is the record ID after which the next pass of
	// the tombstones' sweep reads (sweepVideoTombstones), 0 for the first.
	videoTombstoneAfter atomic.Uint64
}

// videoOn reports whether the bot watches videos.
func (b *Bot) videoOn() bool {
	return b.video != nil
}

// The gate's Landlock probe, self-test and version runs; variables so tests
// can stand in for a host without Landlock, for tools that cannot pass a
// real self-test, or for other ffmpeg and ffprobe builds.
var (
	gateSandbox  = sandboxAvailable
	gateSelfTest = toolSelfTest
	gateVersion  = toolVersion
)

// errGateStopped is a bot's creation that the process's stop ended during
// its video gate (resolveVideo): an errStartStopped, as the creation's
// callers read it (processBots.newBot, logStartFailure).
var errGateStopped = fmt.Errorf("%w (the video gate)", errStartStopped)

// resolveVideo returns the defaulted video block when the feature can run:
// the block is configured, both ffmpeg and ffprobe resolve to absolute paths
// on PATH, kept for the process from the first gate that finds both
// (pinTools), the tools' limits can be set, no sandbox rule reaches the
// bot's own directories, the video jobs of install (the database's
// install marker) can make their directories where the sandbox lets the
// tools read them (videoJobsReady), the Landlock sandbox is there (or
// video.allow_unsandboxed accepts its absence, with a loud warning), the
// self-test passes through the production runner, and neither ffmpeg nor
// ffprobe is a release below the floor, a build the gate cannot judge that
// video.accept_tool_version does not name, or a version run that failed
// (checkToolVersions). It does not log "video watching on": NewBot does,
// once the bot's creation has succeeded. Otherwise it returns
// nil, logging why when the block asked for the feature: one line, naming
// the cause (paths are configuration, not content), or one for each tool
// the version check turned it off for. It also reports whether the gate let
// the tools run without a whole sandbox for the process (unsandboxedGrants),
// a grant that stays with the bot it turned video on for: NewBot gives it
// back when the bot's creation fails after the gate. Every run of the
// gate, its self-test's and its version reads', runs under ctx, the
// process's run (NewBot's): the process's stop ends the run in progress
// at once. Once the process has stopped by a run's end, the gate logs
// nothing of that run or after it, gives back any grant it took, and
// returns errGateStopped, which ends the bot's creation.
func resolveVideo(ctx context.Context, config *BotConfig, install string) (*VideoConfig, bool, error) {
	if config.Video == nil {
		return nil, false, nil
	}
	if err := videoRunnable(); err != nil {
		InfoLogger.Printf("[%s] video: %v; video watching is off", config.ID, err)
		return nil, false, nil
	}
	if err := videoJobsReady(install); err != nil {
		InfoLogger.Printf("[%s] video: %v; video watching is off", config.ID, err)
		return nil, false, nil
	}
	// Landlock before ABI 3 cannot deny truncation: no sandbox.
	abi, probeErr := gateSandbox()
	noSandbox := sandboxUsable(abi, probeErr)
	granted := false
	// A sandbox that is not whole turns video off, unless the block's
	// video.allow_unsandboxed accepts it; the loud warning comes once the
	// self-test has reported which layers are missing.
	acceptUnsandboxed := func(why error) bool {
		if !config.Video.AllowUnsandboxed {
			InfoLogger.Printf("[%s] video: no sandbox for ffmpeg (%v); video watching is off (video.allow_unsandboxed runs ffmpeg without one)",
				config.ID, why)
			return false
		}
		unsandboxedGrants.Add(1)
		granted = true
		return true
	}
	if noSandbox != nil && !acceptUnsandboxed(noSandbox) {
		return nil, false, nil
	}
	report, err := gateSelfTest(ctx, config.Video.FontFile, noSandbox == nil)
	// Once the process has stopped by the check run's end, the stop's check
	// below ends the gate, as after every run: nothing logged, no grant
	// taken.
	if noSandbox == nil && ctx.Err() == nil && errors.Is(err, errTaskCapUnbound) {
		// Only the check run can tell: the task cap is probed after the
		// helper drops its capabilities.
		noSandbox = err
		if !acceptUnsandboxed(err) {
			return nil, false, nil
		}
		report, err = gateSelfTest(ctx, config.Video.FontFile, false)
	}
	// A gate that turns video off after its grant takes the grant back; so
	// does one the process's stop ends (stopped), which ends the bot's
	// creation too.
	off := func(stopped error) (*VideoConfig, bool, error) {
		if granted {
			unsandboxedGrants.Add(-1) // this bot's video is off: its grant goes too
		}
		return nil, false, stopped
	}
	if ctx.Err() != nil {
		return off(errGateStopped) // the process stopped by the self-test's end: nothing to log
	}
	if err != nil {
		InfoLogger.Printf("[%s] video: the ffmpeg self-test failed: %v, stderr %q; video watching is off", config.ID, err, toolStderr(err))
		return off(nil)
	}
	on, err := checkToolVersions(ctx, config.ID, config.Video.AcceptToolVersion)
	if err != nil {
		return off(errGateStopped) // the process stopped by a version read's end: checkToolVersions logged nothing of it
	}
	if !on {
		return off(nil)
	}
	if noSandbox != nil {
		// From the self-test's report, so every missing layer is named, not
		// only the first the probe met.
		ErrorLogger.Printf("[%s] Warning: video: ffmpeg runs WITHOUT a full sandbox (%v) because video.allow_unsandboxed is set: "+
			"a video that exploits ffmpeg could, %s", config.ID, noSandbox, unsandboxedHarm(sandboxHelper, report))
	}
	logSandbox(config.ID, noSandbox == nil, report)
	logVideoJobs()
	video := config.Video.withDefaults()
	return &video, granted, nil
}

// videoRunnable says why no tool can run for video at all, or returns nil.
// It finds ffmpeg and ffprobe first, keeping their paths for every run of
// the process once it finds both, or takes the paths an earlier gate kept
// (pinTools).
func videoRunnable() error {
	if err := pinTools(); err != nil {
		return errors.New("ffmpeg/ffprobe not found on PATH")
	}
	if err := toolLimitsUsable(); err != nil {
		return err
	}
	return sandboxSparesBot()
}

// unsandboxedHarm is what a video that exploits ffmpeg could do for want of
// each layer the self-test's report r shows missing, for the opt-out's
// warning: Landlock (reading, writing and running files), the seccomp
// filter, and a task cap that binds the user, every one of them. helper is
// whether the sandbox helper runs the tools (sandboxHelper); without it
// there is no layer at all. The gaps line lists the rest.
func unsandboxedHarm(helper bool, r sandboxReport) string {
	if !helper {
		return "with no sandbox on this OS, do anything the bot's user can: read, write and run any file " +
			"(every bot's token, the chat database, other chats' media) and use the network"
	}
	var harms []string
	switch {
	case r.ABI == 0:
		harms = append(harms, "without Landlock, read, write and run any file the bot's user can (every bot's token, the chat database, other chats' media)")
	case r.ABI < minSandboxABI:
		harms = append(harms, fmt.Sprintf("with Landlock ABI %d, below %d, empty any file the bot's user can write "+
			"(the chat database, stored videos, a writable config)", r.ABI, minSandboxABI))
	}
	if !r.Seccomp {
		harms = append(harms, "without the seccomp filter, fork processes that leave the tool's group and outlive the run, and use what else "+
			"only the filter closes, as the gaps line lists (other processes, SysV IPC, ptrace, the sockets its Landlock ABI allows)")
	}
	if !r.TaskCap {
		harms = append(harms, "without a task cap (root), start threads until the host, or a container's pids limit, runs out of them")
	}
	if len(harms) == 0 {
		return "do what the gaps line lists"
	}
	return strings.Join(harms, "; and, ")
}

// logSandbox logs the sandbox the self-test reported, in every mode that runs
// video (sandboxSummary): its layers, a partial sandbox's too, and, once,
// what they leave open; and when oom_score_adj, or the check run's nice
// level, could not be set: each only where the helper sets it, on Linux.
func logSandbox(botID string, sandboxed bool, report sandboxReport) {
	for _, line := range sandboxSummary(sandboxHelper, sandboxed, report) {
		InfoLogger.Printf("[%s] video: %s", botID, line)
	}
	if toolMemoryCapped && !report.OOMScoreAdj {
		InfoLogger.Printf("[%s] video: oom_score_adj could not be set; under memory pressure the OOM killer may pick the bot before ffmpeg", botID)
	}
	if sandboxHelper && !report.Nice {
		InfoLogger.Printf("[%s] video: the nice level of ffmpeg's runs could not be set (%d was asked); a run whose level cannot be set "+
			"keeps the bot's own CPU priority", botID, toolNice)
	}
}

// videoJobsLogged makes logVideoJobs log once in the process.
var videoJobsLogged = new(sync.Once)

// logVideoJobs logs, once in the process, as the first bot's gate turns
// video on, the counts its start chose for the CPUs it may use (hostCPUs):
// the video jobs at once (videoJobsFor), the video sticker jobs and the
// tool runs at once (toolConcurrency). Counts alone: the slots are the
// process's, shared by every bot.
func logVideoJobs() {
	videoJobsLogged.Do(func() {
		InfoLogger.Printf("video: %d CPUs: %d video job(s) at a time, %d video sticker job(s), %d ffmpeg run(s) at once",
			hostCPUs(), cap(videoJobSlots), cap(stickerJobSlots), cap(toolSlots))
	})
}

func messageType(msg *models.Message) string {
	if msg.Sticker != nil {
		return "sticker"
	}
	return "text"
}

// NewBot makes the bot of config, on db, and its Telegram client, unless
// tgClient is given (tests): its Telegram init is tried while its errors may
// pass, until ctx, the process's run, ends (initTelegramBot). A creation
// that fails after the video gate let the tools run without a whole sandbox
// gives that grant back: a bot that does not start runs no tool. Once
// the creation has succeeded, past its last step that can fail (the
// Telegram init; with a client given, the database reads before it), a bot
// whose gate turned video on logs "video watching on", once: a bot
// whose init was refused, or ended by the process's stop, does not. The
// video gate runs under ctx too (resolveVideo): a stop by the end of one of
// its runs ends the creation at once, with errStartStopped
// (errGateStopped), the gate's grant given back.
func NewBot(ctx context.Context, db *gorm.DB, config BotConfig, clock Clock, tgClient TelegramClient) (_ *Bot, err error) {
	var botEntry BotModel
	err = db.Where("identifier = ?", config.ID).First(&botEntry).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		botEntry = BotModel{Identifier: config.ID, Name: config.ID}
		if err := db.Create(&botEntry).Error; err != nil {
			return nil, err
		}
	} else if err != nil {
		return nil, err
	}

	var owner User
	err = db.Where("telegram_id = ? AND bot_id = ?", config.OwnerTelegramID, botEntry.ID).First(&owner).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		var ownerRole Role
		err := db.Where("name = ?", "owner").First(&ownerRole).Error
		if err != nil {
			return nil, fmt.Errorf("owner role not found: %w", err)
		}

		owner = User{
			BotID:      botEntry.ID,
			TelegramID: config.OwnerTelegramID,
			Username:   "",
			RoleID:     ownerRole.ID,
			IsOwner:    true,
		}

		if err := db.Create(&owner).Error; err != nil {
			if strings.Contains(err.Error(), "unique index") {
				return nil, fmt.Errorf("an owner already exists for this bot")
			}
			return nil, fmt.Errorf("failed to create owner user: %w", err)
		}
	} else if err != nil {
		return nil, err
	}

	install, err := installMarker(db)
	if err != nil {
		return nil, err
	}

	anthropicClient := anthropic.NewClient(anthropicOptions(config)...)

	video, granted, err := resolveVideo(ctx, &config, install)
	if err != nil {
		return nil, err // the process's stop ended the gate: the bot does not start
	}
	defer func() {
		if err != nil && granted {
			unsandboxedGrants.Add(-1) // the bot does not start: its gate's grant goes
		}
	}()

	b := &Bot{
		db:              db,
		anthropicClient: anthropicClient,
		chatMemories:    make(map[convKey]*ChatMemory),
		memorySize:      config.MemorySize,
		config:          config,
		configModel:     config.Model,
		userLimiters:    make(map[int64]*userLimiter),
		commandLimiters: make(map[int64]*commandLimiter),
		allChatsCutoffs: make(map[int64]heldClears),
		chatCutoffs:     make(map[chatUser]heldClears),
		clock:           clock,
		botID:           botEntry.ID,
		install:         install,
		tgBot:           tgClient,
		albumBuffers:    make(map[albumKey]*pendingAlbum),
		intakeBuffers:   make(map[convKey]*pendingIntake),
		turns:           make(map[convKey]*chatTurn),
		mediaWaiters:    make(map[convKey][]*mediaWaiter),
		textsOnWay:      make(map[convKey]*textsOnWay),

		draftInterval:  draftUpdateInterval,
		draftKeepalive: draftKeepaliveInterval,
		draftAfter:     time.After,

		statusFirstDelay:   defaultStatusFirstDelay,
		statusEditInterval: defaultStatusEditInterval,
		businessConns:      make(map[string]businessConn),
		businessRefused:    make(map[string]bool),
		peers:              newPeerRegistry(),
		proofs:             newSystemProofs(),

		sttURL: elevenLabsSTTURL,
		ttsURL: elevenLabsTTSURL,

		mediaHTTP: &http.Client{CheckRedirect: refuseRedirect},
		media:     defaultMediaBudgets,

		streamIdle: anthropicStreamIdle,

		floodAfter: time.After,

		serverTime: &serverTime{},
		prunes:     &pruneSchedule{},

		video:     video,
		videoRoot: defaultVideoRoot,
	}

	// The model a /set_model chose and the bot's row holds overrides the
	// config's, while the config's model is the one it was made
	// over: a choice made over another, or over none recorded, is cleared
	// first, logged (dropStaleChoice). An override is logged once,
	// both named, as a warning: the config file does not say what runs.
	if err := b.dropStaleChoice(); err != nil {
		return nil, err
	}
	chosen, err := b.loadModel()
	if err != nil {
		return nil, err
	}
	if chosen != "" && chosen != config.Model {
		WarnLogger.Printf("[%s] model %s, a /set_model's choice stored in the database, overrides the config's model %s (/set_model %s goes back to it)",
			config.ID, chosen, config.Model, config.Model)
	}

	var newest uint
	if err := db.Unscoped().Model(&Message{}).Select("COALESCE(MAX(id), 0)").Scan(&newest).Error; err != nil {
		return nil, fmt.Errorf("reading the newest message row: %w", err)
	}
	b.noteStored(newest)
	if b.video == nil {
		b.videosKept.Store(b.holdsVideos()) // kept while video was on: they still go with their rows
	}

	if tgClient == nil {
		tgClient, err = initTelegramBot(ctx, config.TelegramToken, b)
		if err != nil {
			return nil, fmt.Errorf("failed to initialize Telegram bot: %w", err)
		}
		b.tgBot = tgClient
	}

	if b.video != nil { // the creation has succeeded: the bot runs with video
		InfoLogger.Printf("[%s] video watching on: lookups are narrated only on models that write progress notes", config.ID)
	}
	return b, nil
}

// anthropicOptions are what the bot's Anthropic client is built with: its
// key, and an HTTP client that follows no redirect (refuseRedirect).
func anthropicOptions(config BotConfig) []option.RequestOption {
	opts := []option.RequestOption{option.WithHTTPClient(anthropicHTTPClient())}
	// An explicitly passed credential is used as is, so an empty key would go
	// out as an empty bearer token; leave it out to use the SDK's default chain.
	if config.AnthropicAPIKey != "" {
		opts = append(opts, option.WithAPIKey(config.AnthropicAPIKey))
	}
	return opts
}

// anthropicResponseHeaderTimeout is the Anthropic SDK's own bound on the
// wait for a response's headers (its DefaultHTTPClient): ten minutes.
const anthropicResponseHeaderTimeout = 10 * time.Minute

// anthropicHTTPClient is the HTTP client the Anthropic SDK builds for itself
// (a clone of http.DefaultTransport with its response-header timeout, or
// http.DefaultTransport itself once something replaced it), but one that
// refuses redirects (refuseRedirect).
func anthropicHTTPClient() *http.Client {
	transport := http.DefaultTransport
	if t, ok := http.DefaultTransport.(*http.Transport); ok {
		t = t.Clone()
		t.ResponseHeaderTimeout = anthropicResponseHeaderTimeout
		transport = t
	}
	return &http.Client{Transport: transport, CheckRedirect: refuseRedirect}
}

// errRedirectRefused is a call answered with a redirect, which the bot never
// follows (refuseRedirect).
var errRedirectRefused = errors.New("redirect refused")

// refuseRedirect is the CheckRedirect of every HTTP client of the bot's:
// none follows a redirect. Go's client carries every header
// but Authorization, Cookie and the like to wherever a redirect points
// (ElevenLabs' xi-api-key among them), a 307 or 308 the request's body too
// (a reply's text, a conversation), and the URL it leaves as the Referer
// (Telegram's token is in its path). None of the APIs the bot calls
// redirects; one that does is refused, its call failing.
func refuseRedirect(req *http.Request, _ []*http.Request) error {
	return fmt.Errorf("%w: to %s", errRedirectRefused, req.URL.Host)
}

// telegramPollTimeout is go-telegram's default long-poll and request
// timeout (its defaultPollTimeout), kept with the client the bot gives it.
const telegramPollTimeout = time.Minute

func (b *Bot) Start(ctx context.Context) {
	b.run.Store(&ctx) // first: the jobs and handlers started below read it (runContext)
	b.maintaining.Go(func() { b.beat(ctx) })
	b.maintaining.Go(func() { b.maintain(ctx) })
	b.maintaining.Go(func() { b.tidy(ctx) })
	if b.mayHoldVideos() { // a bot with video off sweeps those it kept while it was on
		b.maintaining.Go(func() { b.sweepVideosEvery(ctx) }) // its first run sweeps stale video jobs' directories too
	} else {
		// A video job's directory that a crash left, a download in it,
		// goes whatever the bot's video is now: once, at the start; hourly
		// only with the video sweep.
		b.maintaining.Go(func() { b.maintenanceStep("stale video jobs", b.sweepStaleVideoJobs) })
	}
	b.tgBot.Start(ctx)
}

// runContext is the bot's run (Start's context), for work that no caller's
// context reaches: a join's restoration (join), and a canary, which no
// call's end ends (fallBack). It ends as the bot stops, so once the bot is
// stopping no turn starts on it (answerRestored), and one started on it
// before is cut short by the stop, as any turn, and a canary on it fails.
// context.Background for a bot never started (tests).
func (b *Bot) runContext() context.Context {
	if ctx := b.run.Load(); ctx != nil {
		return *ctx
	}
	return context.Background()
}

// getOrCreateUser is the user row of Telegram user userID, created on their
// first message. go-telegram/bot handles each update of a getUpdates batch
// on a goroutine of its own, so a new user's first messages can each find no
// row and each insert one: the unique (bot_id, telegram_id) index lets one
// through, and the others insert nothing and read the row it stored,
// so none of those messages is dropped.
func (b *Bot) getOrCreateUser(userID int64, username string, isOwner bool) (User, error) {
	user, err := b.findUser(userID)
	if err == nil {
		if isOwner && !user.IsOwner {
			return User{}, fmt.Errorf("cannot change existing user to owner")
		}
		return user, nil
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return User{}, err
	}
	if isOwner {
		var existingOwner User
		err := b.db.Where("bot_id = ? AND is_owner = ?", b.botID, true).First(&existingOwner).Error
		if err == nil {
			return User{}, fmt.Errorf("an owner already exists for this bot")
		} else if !errors.Is(err, gorm.ErrRecordNotFound) {
			return User{}, fmt.Errorf("failed to check existing owner: %w", err)
		}
	}

	roleName := "user"
	if isOwner {
		roleName = "owner"
	}
	var role Role
	if err := b.db.Where("name = ?", roleName).First(&role).Error; err != nil {
		return User{}, fmt.Errorf("failed to get role: %w", err)
	}

	user = User{
		BotID:      b.botID,
		TelegramID: userID,
		Username:   username,
		RoleID:     role.ID,
		Role:       role,
		IsOwner:    isOwner,
	}
	created := b.db.Clauses(clause.OnConflict{DoNothing: true}).Create(&user)
	if created.Error != nil {
		if strings.Contains(created.Error.Error(), "unique index") {
			return User{}, fmt.Errorf("an owner already exists for this bot")
		}
		return User{}, fmt.Errorf("failed to create user: %w", created.Error)
	}
	if created.RowsAffected == 0 { // another update of theirs stored the row first
		if user, err = b.findUser(userID); err != nil {
			return User{}, fmt.Errorf("failed to read the user another update created: %w", err)
		}
		if isOwner && !user.IsOwner {
			return User{}, fmt.Errorf("cannot change existing user to owner")
		}
	}
	return user, nil
}

// findUser is the user row of Telegram user userID, with its role.
func (b *Bot) findUser(userID int64) (User, error) {
	var user User
	err := b.db.Preload("Role").Where("telegram_id = ? AND bot_id = ?", userID, b.botID).First(&user).Error
	return user, err
}

func (b *Bot) getRoleByName(roleName string) (Role, error) {
	var role Role
	err := b.db.Where("name = ?", roleName).First(&role).Error
	return role, err
}

// createMessage is a new row for conversation k: its chat, connection and
// topic, which every row stores ("" and 0 where there are none).
func (b *Bot) createMessage(k convKey, userID int64, username, userRole, text string, isUser bool) Message {
	message := Message{
		UserRole:  userRole,
		Text:      text,
		Timestamp: time.Now(),
		IsUser:    isUser,
	}
	message.inConv(k)

	if isUser {
		message.UserID = userID
		message.Username = username
	} else {
		message.UserID = 0
		message.Username = "AI Assistant"
	}

	return message
}

// storeMessage stores message as a new row of the bot's. Its creation time
// is the bot's clock as it is stored, unless set: a row's age, which the
// retention sweep goes by (expiredRows), comes from the clock the sweep's
// cutoff does; or Telegram's time while the bot's clock is behind it
// (guardedNow), so a host clock that is behind never creates a fresh row
// old.
func (b *Bot) storeMessage(message *Message) error {
	if err := b.storeMessageIn(b.db, message); err != nil {
		return err
	}
	b.noteStored(message.ID)
	return nil
}

// noteStored notes that the bot stored row id (storedThrough).
func (b *Bot) noteStored(id uint) {
	for {
		was := b.storedThrough.Load()
		if uint64(id) <= was || b.storedThrough.CompareAndSwap(was, uint64(id)) {
			return
		}
	}
}

// storeMessageIn is storeMessage in db, a transaction's.
func (b *Bot) storeMessageIn(db *gorm.DB, message *Message) error {
	message.BotID = b.botID
	if message.CreatedAt.IsZero() {
		message.CreatedAt = wallUTC(b.guardedNow())
	}
	return db.Create(message).Error
}

// storePhotoArrival stores a photo or album message aside as it arrives,
// before its upload, as voice notes are stored: a /clear during the upload
// then covers it, and the photo does not join afterwards. The row carries
// its conversation, as a text's does. A single video the bot watches is
// stored so too: its caption as its text, its own message its
// item, no item list.
func (b *Bot) storePhotoArrival(message *models.Message, to replyTarget) (Message, error) {
	return b.storeMediaArrival(message, to, message.ID, nil)
}

// storeAlbumArrival is storePhotoArrival for an album, as its first item
// arrives. Until its record write (recordAlbum) names each item's picture
// with its message, the row stands for the items' messages alone
// (TelegramMessageIDs: this item's, and each later one's as it arrives,
// recordAlbumItem), and names this one as its own message only when it
// holds its caption. A deletion of one item then takes only that item's
// message out of the row, and the caption with it when it is that item's
// (cutRow): naming the first item as the whole row, the row, with no photo
// of it yet, went whole with that one deletion. A deletion reaches the row
// whatever becomes of the album, one the rate limit, a failed upload, a
// disable or a clear leaves aside included. An item a deletion handled
// before it arrived took (its tombstone) is stored without its message and
// caption: nothing of it is kept, whatever becomes of the
// album, and the album's later items still go into the row. The check is
// made again once the row is stored: a deletion handled
// meanwhile, whose lookup ran before the row was there, has the row lose
// the item's message and caption then (blankDeletedArrival).
func (b *Bot) storeAlbumArrival(message *models.Message, to replyTarget) (Message, error) {
	if b.buried(to.conv(), message.ID) {
		InfoLogger.Printf("[%s] album item %d in chat %v was deleted before it arrived", b.config.ID, message.ID, to.conv())
		deleted := *message
		deleted.Caption = ""
		return b.storeMediaArrival(&deleted, to, 0, nil)
	}
	captioned := 0
	if message.Caption != "" {
		captioned = message.ID
	}
	row, err := b.storeMediaArrival(message, to, captioned, []int{message.ID})
	if err != nil || !b.buried(to.conv(), message.ID) {
		return row, err
	}
	InfoLogger.Printf("[%s] album item %d in chat %v was deleted while it was stored", b.config.ID, message.ID, to.conv())
	return b.blankDeletedArrival(row), nil
}

// blankDeletedArrival takes the message, caption and media notes of an
// album's first item, deleted while its row was stored, out of that row, as
// stored (storeAlbumArrival), only while it is still as stored, its labels
// and notes too, a compare-and-set: the JSON columns byte for byte as the
// store wrote them (writtenJSON). It returns the row as the album
// keeps it: without them. A miss (another write since the store: a deletion that
// found the row, any write of its columns) reads the row again, its JSON
// columns as read (readStored), and applies to it the deletions handled by
// then (discardIfDeletedAsRead, whose trim compares them as read), logged
// by the row's id alone, so the deleted item's message, caption and note
// never stay on it, and returns what is left of it; a read again that fails
// owes them (oweBuried), as no write then follows that would apply them.
// Before its write, its messages count as placed in the unread deletions
// owed that name them (placeOwed): the row stood for them.
func (b *Bot) blankDeletedArrival(row Message) Message {
	items := map[int]bool{row.TelegramMessageID: true}
	for _, id := range row.TelegramMessageIDs {
		items[id] = true
	}
	notes := notesWithout(row.MediaNotes, items)
	stored := writtenJSON(row) // the row as it stored it
	// The row stood for them.
	b.placeOwed(row.conv(), standingIn([]Message{row}, items)...)
	result := b.db.Unscoped().Model(&Message{}).
		Where("id = ? AND text IS ? AND telegram_message_id IS ? AND telegram_message_ids IS ? AND image_labels IS ? AND media_notes IS ?",
			row.ID, row.Text, row.TelegramMessageID, stored.telegramMessageIDs, stored.imageLabels, stored.mediaNotes).
		Select("Text", "TelegramMessageID", "TelegramMessageIDs", "MediaNotes").
		Updates(&Message{MediaNotes: notes})
	if result.Error != nil {
		ErrorLogger.Printf("[%s] taking a deleted item out of album row %d in chat %v: %v", b.config.ID, row.ID, row.conv(), result.Error)
	}
	b.markErased()
	// The items' videos go with them.
	b.dropVideosOfItems(row.conv(), items, "an album item deleted as its row was stored")
	blanked := row
	blanked.Text, blanked.TelegramMessageID, blanked.TelegramMessageIDs, blanked.MediaNotes = "", 0, nil, notes
	if result.Error != nil || result.RowsAffected > 0 {
		return blanked
	}
	InfoLogger.Printf("[%s] album row %d in chat %v changed before its deleted first item was taken out of it: the deletions are applied to it as it is now",
		b.config.ID, row.ID, row.conv())
	now, read, err := readStored(b.db.Unscoped().Where("id = ?", row.ID).Limit(1))
	if err != nil {
		ErrorLogger.Printf("[%s] reading album row %d in chat %v again, its deletions owed: %v", b.config.ID, row.ID, row.conv(), err)
		b.oweBuried(row.conv(), b.buriedOf(row))
		return blanked
	}
	if len(now) == 1 {
		if cut, whole := b.discardIfDeletedAsRead(now[0], read); !whole {
			return cut
		}
	}
	return blanked
}

// recordAlbumItem adds the Telegram message id of an album's item that
// arrived after its first to the album's row (storeAlbumArrival) in the
// database, after the caller added it to the album's copy under
// albumBuffersMu and released that: the database appends to
// the list as it is there, which a deletion may have trimmed meanwhile, and
// only while the row's uploads are NULL, none recorded yet: once recorded,
// they name every photo (a value no writer here makes there, the JSON text
// null or the empty text, counts as recorded, so the item is not
// appended). A list that is not a JSON array, which no writer here makes,
// counts as none (rowItemsJSON), so the item is neither lost nor the write
// failed. So does a list SQLite's JSON functions read as an array but
// json_valid does not take (stored as JSONB, as JSON5, or with a raw
// control character in a string), which no writer here makes either: the
// item then replaces it, and the list's other items are lost.
func (b *Bot) recordAlbumItem(row uint, k convKey, id int) {
	err := b.db.Unscoped().Model(&Message{}).Where("id = ? AND image_file_ids IS NULL", row).
		Update("telegram_message_ids", gorm.Expr("json_insert("+rowItemsJSON+", '$[#]', ?)", id)).Error
	if err != nil {
		ErrorLogger.Printf("[%s] recording item %d of album row %d in chat %v: %v", b.config.ID, id, row, k, err)
	}
}

// storeMediaArrival stores a photo or album message aside as it arrives,
// standing for Telegram message telegramID (0: none of its own) and for the
// messages ids.
func (b *Bot) storeMediaArrival(message *models.Message, to replyTarget, telegramID int, ids []int) (Message, error) {
	row := b.mediaArrival(message, to, telegramID, ids)
	return row, b.storeMessage(&row)
}

// mediaArrival is the row storeMediaArrival stores, not stored yet.
func (b *Bot) mediaArrival(message *models.Message, to replyTarget, telegramID int, ids []int) Message {
	from := senderOf(message)
	row := b.createMessage(to.conv(), from.id, from.username, "user", message.Caption, true)
	row.TelegramMessageID, row.TelegramMessageIDs = telegramID, ids
	row.Aside = true
	return row
}

// photoRowLive reports whether the photo's row stored at its arrival is still
// there, no clear's cutoff covers it, and its conversation's debt does not
// hide it (a deletion of it owed, its rows' read or its delete having
// failed: owedView). It is asked once its uploads are done, not before
// them: by a photo's turn a clear came during, once its request to the
// model returned, to drop its uploads (answerMedia); by an album whose
// uploads failed, once they all returned, to tell a clear that deleted it
// from a failure (uploadPhotoItems); and by a sticker's turn a clear came
// during, once its request to the model returned, to drop its sheet's
// upload (handleStickerMessage). A failed read of the row leaves the
// answer to the clears' cutoffs and the debt alone (mediaRowKept). Each
// item of it is checked on its own before its upload (mediaItemLive).
func (b *Bot) photoRowLive(row Message) bool {
	live, _ := b.mediaRowKept(row, 0, true)
	return live
}

// mediaRecord is what preparing a media message made of it, for its row
// stored aside at its arrival (recordMediaRow): the uploads of its images,
// the Telegram message each came in (the row's item list) and their labels,
// its media notes, and when the uploads expire. A watched video is one
// image, its sheet, on its own message, with its label; one the bot did not
// watch is a note alone, on its own message, with no image and no list: an
// item has a sheet with a label, or a note, never both. An album's item has
// an image whatever it is (a photo, a video's sheet, or a video's
// not-watched picture with the note as its label), and an album's
// record carries no notes.
//
// album routes the record to the album write (recordAlbum), its caller's to
// say, never its row's list's; text and own, the caption and the message
// it is on, are that write's alone: an album's caption is the one its
// items brought, on any of them, and own is that item, or else its first
// kept, always one of items. A single message's record write (recordMedia)
// ignores them and keeps its row's text and own message as it reads them,
// so a caption edited during the preparation survives. edits are the
// caption edits the album kept until its record write (albumEdits;
// nil: none), which that write reads (recordAlbum); captions, the text of
// each as that write read them, by item, a copy taken under their lock
// (nil: none).
type mediaRecord struct {
	images   []string
	items    []int
	labels   []string
	notes    []MediaNote
	text     string // the album write's alone
	own      int    // the album write's alone
	album    bool
	expire   *time.Time
	edits    *albumEdits    // the album write's alone
	captions map[int]string // the album write's alone
}

// errNoteWouldNotCount is a record write that refused a media note that
// would not count on the row as written (noteCounts): a writer's bug.
// Written, the note would never be shown, and no deletion of its item
// would reach it; refused, it never is.
var errNoteWouldNotCount = errors.New("a media note would not count on its row")

// errRowHoldsMedia is a record write that found its arrival row already
// holding media its write would write over: a single message's holding
// images, items, labels or notes, an album's holding uploads or labels. A
// writer's bug, never written over.
var errRowHoldsMedia = errors.New("the arrival row already holds media")

// recordMedia is the record write of a single media message (a photo; a
// video's or a video sticker's sheet and label, or its note): rec's uploads,
// item list, labels, notes and their expiry onto row, its row stored aside
// at its arrival, with its own message and its caption as they are, in one
// compare-and-set (writeRecord). The row must hold no media yet: one found
// holding images, items, labels or notes is not written (errRowHoldsMedia).
// It returns the row as written.
func (b *Bot) recordMedia(row Message, rec mediaRecord) (Message, bool, error) {
	return b.writeRecord(row, func(cur Message) (Message, bool, error) {
		if len(cur.ImageFileIDs) > 0 || len(cur.TelegramMessageIDs) > 0 || len(cur.ImageLabels) > 0 || len(cur.MediaNotes) > 0 {
			ErrorLogger.Printf("[%s] media message row %d holds media before its record is written, a writer's bug: it is not written", b.config.ID, cur.ID)
			return Message{}, false, errRowHoldsMedia
		}
		written := cur
		written.ImageFileIDs, written.TelegramMessageIDs, written.ImageLabels = rec.images, rec.items, rec.labels
		written.MediaNotes, written.UploadsExpireAt = rec.notes, rec.expire
		return written, true, nil
	}, "ImageFileIDs", "TelegramMessageIDs", "ImageLabels", "MediaNotes", "Text", "UploadsExpireAt")
}

// recordAlbum is the record write of an album (handleAlbumMessage): rec's
// uploads, a picture for each item it kept, in item order, their labels,
// the item list they make, its caption with the message it is on (rec.text,
// rec.own) and their expiry, onto row, the album's row stored as its first
// item arrived, its later items' messages recorded on it (recordAlbumItem),
// in one compare-and-set (writeRecord): a caption edited during the album's
// preparation survives it, as a single message's does. A miss reads
// the row again, and writes onto it only the items it still lists (albumOnto):
// a deletion handled meanwhile took the others, whose uploads the caller
// deletes again. An album's record writes no notes: it leaves media_notes as
// they are, and is refused when a note there would not count on
// the row as written (errNoteWouldNotCount), as is a row found holding
// uploads or labels already (errRowHoldsMedia). It returns the row as
// written: false, with nothing written, when it lists none of rec's items.
//
// The caption edits the album kept until now (rec.edits) are read
// (rec.captions, a copy) and the write made under their lock, and the album
// then keeps none (recorded): an edit handled meanwhile waits, and then goes
// to the row as every edit does. The row then holds what it would hold had
// each kept edit come just after the write, when an edit goes to the row's
// own message alone (editRow): the kept edit of the item the write makes
// the row's own message, whichever that is (albumOnto), is its caption;
// each other kept edit of an item the row as written lists is not applied,
// and is logged so, once, by what was written (logKeptEditsNotApplied); one
// of an item the write did not keep (a deletion took it) is neither.
func (b *Bot) recordAlbum(row Message, rec mediaRecord) (Message, bool, error) {
	if edits := rec.edits; edits != nil {
		edits.mu.Lock()
		defer edits.mu.Unlock()
		defer func() { edits.recorded = true }()
		rec.captions = edits.keptCaptions()
	}
	written, ok, err := b.writeRecord(row, func(cur Message) (Message, bool, error) {
		if len(cur.ImageFileIDs) > 0 || len(cur.ImageLabels) > 0 {
			ErrorLogger.Printf("[%s] album row %d holds uploads before its record is written, a writer's bug: it is not written", b.config.ID, cur.ID)
			return Message{}, false, errRowHoldsMedia
		}
		written := albumOnto(cur, rec)
		return written, len(written.ImageFileIDs) > 0, nil
	}, "ImageFileIDs", "TelegramMessageIDs", "ImageLabels", "Text", "TelegramMessageID", "UploadsExpireAt")
	if ok {
		b.logKeptEditsNotApplied(written, rec.captions)
	}
	return written, ok, err
}

// logKeptEditsNotApplied logs each caption edit an album kept (captions)
// of an item of its row as written other than that row's own
// message: it is not applied, as an edit of such an item of a recorded
// album is not, by the row's id and the message's alone
// (logCaptionEditNotApplied's words). Once, by the write that was made: a
// contended write's tries before it log nothing.
func (b *Bot) logKeptEditsNotApplied(written Message, captions map[int]string) {
	for _, id := range written.TelegramMessageIDs {
		if _, kept := captions[id]; kept && id != written.TelegramMessageID {
			InfoLogger.Printf("[%s] edit to the caption of message %d in chat %v not applied: it is an item of album row %d other than the row's own message",
				b.config.ID, id, written.conv(), written.ID)
		}
	}
}

// albumOnto is album record rec as it is written onto cur, the album's row
// as last read: the pictures of rec's items cur still lists, in rec's order,
// with their labels (none, nil, for an album of photos alone: keptUploads),
// and that list; its own
// message rec's (the captioned item, or its first kept), with rec's caption
// unless cur already holds that message's (an edit made during the
// preparation); when a deletion took rec's own message meanwhile, the row's
// own message and caption as cur holds them if it still lists that message,
// else its first item kept, with no caption. Whichever message it is
// written on, the edit its album kept of that message (rec.captions, the
// newest) is its caption, as such an edit just after the write would be.
// Its own message is always one of its list. An item whose own
// recordAlbumItem write failed (a database error, logged) is not in cur's
// list either, so it is left out as a deleted one is: the safe direction,
// as no row then stands for it. Its picture, uploaded already (its fallback
// picture: its video's link refused it, errRowLacksItem), is deleted again
// by the caller (recordMediaRow), as every picture is that the row as
// written does not hold.
func albumOnto(cur Message, rec mediaRecord) Message {
	written := cur
	written.ImageFileIDs, written.TelegramMessageIDs, written.ImageLabels = nil, nil, nil
	for i, id := range rec.items {
		if !slices.Contains(cur.TelegramMessageIDs, id) {
			continue
		}
		written.ImageFileIDs = append(written.ImageFileIDs, rec.images[i])
		written.TelegramMessageIDs = append(written.TelegramMessageIDs, id)
		if len(rec.labels) == len(rec.images) {
			written.ImageLabels = append(written.ImageLabels, rec.labels[i])
		}
	}
	kept := written.TelegramMessageIDs
	if len(kept) == 0 {
		return written // nothing of rec is left to write
	}
	switch {
	case slices.Contains(kept, rec.own):
		if cur.TelegramMessageID != rec.own {
			written.Text = rec.text
		}
		written.TelegramMessageID = rec.own
	case slices.Contains(kept, cur.TelegramMessageID):
	default:
		written.TelegramMessageID, written.Text = kept[0], ""
	}
	if text, ok := rec.captions[written.TelegramMessageID]; ok {
		written.Text = text // the edit kept of the message it is written on
	}
	written.UploadsExpireAt = rec.expire
	return written
}

// writeRecord is the compare-and-set of a media message's record write
// (recordMedia, recordAlbum): onto row, its row stored aside at its
// arrival, it writes columns of what onto makes of the row as read, only
// while the row is still as read: its text above all, so a caption edited
// during the preparation survives, its own message, and its item
// list, uploads, labels and notes, the JSON columns byte for byte
// (col IS ?). The first try holds the row as stored at arrival
// (writtenJSON); on a miss it reads the row again, live (one a clear or a
// deletion took is not written: false), its JSON columns as read
// (readStored), and writes what onto makes of that, trimAttempts tries at
// most (errAlbumRowContended): never a copy read before the miss. A read
// again that fails gives up, owing the deletions of the row's messages
// handled by then (oweBuried), as no write then follows that would apply
// them. onto refuses a row (its error), or finds nothing to write (false).
// A note that would not count on the row as written is refused
// (errNoteWouldNotCount), logged by the row's id alone. Written only
// through gorm's json serializer (Message.ImageLabels, Message.MediaNotes).
// Once written, the uploads' journal entries close. It returns the row as
// written. The items the row as read stood for that a write leaves off
// count as placed in their unread deletions owed (placeOwed), before it is
// made: a row stood for them.
func (b *Bot) writeRecord(row Message, onto func(cur Message) (Message, bool, error), columns ...string) (Message, bool, error) {
	cur, stored := row, writtenJSON(row) // the row as it stored it
	for try := range trimAttempts {
		if try > 0 {
			now, read, err := readStored(b.db.Where("id = ?", row.ID).Limit(1))
			if err != nil {
				if gone := b.buriedOf(cur); len(gone) > 0 {
					b.oweBuried(cur.conv(), gone)
				}
				return Message{}, false, fmt.Errorf("reading media message row %d again: %w", row.ID, err)
			}
			if len(now) == 0 {
				return Message{}, false, nil // a clear or a deletion took it meanwhile
			}
			cur, stored = now[0], read[now[0].ID]
		}
		written, ok, err := onto(cur)
		if err != nil || !ok {
			return Message{}, false, err
		}
		for _, n := range written.MediaNotes {
			if !noteCounts(written, n.TelegramMessageID) {
				ErrorLogger.Printf("[%s] message row %d: a media note would not count on it, a writer's bug: it is not written", b.config.ID, cur.ID)
				return Message{}, false, errNoteWouldNotCount
			}
		}
		b.placeOwed(cur.conv(), leftOff(cur, written)...) // before the write: a payment that reads no row for them finds them placed
		result := b.db.Model(&Message{}).
			Where("id = ? AND text IS ? AND telegram_message_id IS ? AND telegram_message_ids IS ? "+
				"AND image_file_ids IS ? AND image_labels IS ? AND media_notes IS ?",
				cur.ID, cur.Text, cur.TelegramMessageID, stored.telegramMessageIDs,
				stored.imageFileIDs, stored.imageLabels, stored.mediaNotes).
			Select(columns).
			Updates(&Message{ImageFileIDs: written.ImageFileIDs, TelegramMessageIDs: written.TelegramMessageIDs,
				ImageLabels: written.ImageLabels, MediaNotes: written.MediaNotes, Text: written.Text,
				TelegramMessageID: written.TelegramMessageID, UploadsExpireAt: written.UploadsExpireAt})
		if result.Error != nil {
			return Message{}, false, result.Error
		}
		if result.RowsAffected > 0 {
			b.closeJournal(written.ImageFileIDs)
			return written, true, nil
		}
	}
	return Message{}, false, errAlbumRowContended
}

func (b *Bot) getOrCreateChatMemory(k convKey) *ChatMemory {
	if chatMemory := b.loadedChatMemory(k); chatMemory != nil {
		return chatMemory
	}

	b.chatMemoriesMu.Lock()
	defer b.chatMemoriesMu.Unlock()
	return b.chatMemoryLocked(k)
}

// chatMemoryLocked is getOrCreateChatMemory for a caller holding
// chatMemoriesMu for writing: conversation k's memory, loaded first if it
// is not.
func (b *Bot) chatMemoryLocked(k convKey) *ChatMemory {
	now := b.monotonic()
	if chatMemory, exists := b.chatMemories[k]; exists {
		chatMemory.lastUsed.Store(int64(now))
		return chatMemory
	}
	history := b.loadChatHistory(k)
	b.memoryGen++
	chatMemory := &ChatMemory{Messages: make([]Message, 0, len(history)), Size: b.memorySize * 2, generation: b.memoryGen}
	// The clears of a memory unloaded while they still decide anything
	// hold for it again (keptClears).
	if kept := b.keptClearsLocked(k, now); kept != nil {
		kept.restore(chatMemory)
		delete(b.keptClears, k)
	}
	view := b.owedViewer(k)
	for _, message := range history {
		if b.deletedByClear(chatMemory, message) {
			continue // a clear is deleting its row, or its delete failed
		}
		message, ok := view(message)
		if !ok {
			continue // a deletion whose write failed: owed
		}
		b.insertLocked(chatMemory, message, len(chatMemory.Messages))
	}
	chatMemory.answeredThrough.Store(reloadedAnsweredThrough(chatMemory.Messages))
	chatMemory.handReplyID = b.loadHandReplyID(k)
	chatMemory.lastUsed.Store(int64(now))
	b.chatMemories[k] = chatMemory
	b.evictOverCapLocked(k)
	return chatMemory
}

// loadHandReplyID is the Telegram message id of the newest hand reply of a
// Business conversation's owner that is not deleted, or 0: a memory created
// after a restart keeps answering by it. Only Business chats have
// one. The caller holds chatMemoriesMu, as for the history.
func (b *Bot) loadHandReplyID(k convKey) int {
	if k.businessConnectionID == "" {
		return 0
	}
	var newest int
	scope, args := b.convScope(k)
	if err := b.db.Model(&Message{}).Where(scope, args...).Where("hand_reply = ?", true).
		Select("COALESCE(MAX(telegram_message_id), 0)").Scan(&newest).Error; err != nil {
		ErrorLogger.Printf("[%s] reading the owner's last hand reply in chat %v: %v", b.config.ID, k, err)
	}
	return newest
}

// loadedChatMemory is the conversation's memory if it is loaded, or nil,
// noted as used now.
func (b *Bot) loadedChatMemory(k convKey) *ChatMemory {
	b.chatMemoriesMu.RLock()
	defer b.chatMemoriesMu.RUnlock()
	mem := b.chatMemories[k]
	if mem != nil {
		mem.lastUsed.Store(int64(b.monotonic()))
	}
	return mem
}

// loadChatHistory reads the conversation's newest messages from the
// database, oldest first, for a memory being created: at startup, or after
// /clear dropped it. Aside rows are skipped, and so are rows stored before
// rows carried their connection (convScope). Messages with the same
// timestamp keep the order they were stored in.
func (b *Bot) loadChatHistory(k convKey) []Message {
	var messages []Message
	err := b.historyQuery(k).Find(&messages).Error
	if err != nil {
		ErrorLogger.Printf("Error fetching messages from database: %v", err)
		return nil
	}
	slices.Reverse(messages)
	return messages
}

// historyQuery is loadChatHistory's query: the conversation's newest rows
// not aside, by their stamp, which idx_messages_reload serves from the
// index, with no sort (a load holds the memory lock).
func (b *Bot) historyQuery(k convKey) *gorm.DB {
	scope, args := b.convScope(k)
	return b.db.Where(scope, args...).Where("aside = ? OR aside IS NULL", false).
		Order("timestamp desc, id desc").
		Limit(b.memorySize * 2)
}

// reloadedAnsweredThrough is answeredThrough for a memory just loaded from the
// database: the last answerable user message before the last bot message, or
// the last one marked answered, if later. A model reply follows the messages
// its turn read, so those before the last reply are answered and those after
// it are not, unless a reply stored aside answered them, which marked them.
// A message the business owner's hand reply answered is no answerable
// message while it stands down (StoodDownBy).
func reloadedAnsweredThrough(messages []Message) uint64 {
	var marked uint64
	for _, m := range messages {
		if answerable(m) && m.AnsweredOn != nil {
			marked = max(marked, m.Seq)
		}
	}
	return max(marked, lastRepliedThrough(messages))
}

// lastRepliedThrough is the last answerable user message before the last bot
// message, or 0.
func lastRepliedThrough(messages []Message) uint64 {
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].IsUser || ownerSide(messages[i]) { // a business owner's message is no reply of the bot's
			continue
		}
		for j := i - 1; j >= 0; j-- {
			if answerable(messages[j]) {
				return messages[j].Seq
			}
		}
		return 0
	}
	return 0
}

// answerable reports whether msg is a user message the model can be asked to
// answer: one with content to send, from anyone but another business the
// bot serves (rolePeerBusiness), and not one the business owner's hand reply
// answered (StoodDownBy): those stay in the conversation as context.
func answerable(msg Message) bool {
	return msg.IsUser && msg.UserRole != rolePeerBusiness && msg.StoodDownBy == 0 && len(contentBlocksForMessage(msg)) > 0
}

// stoodDown reports whether m is a customer message the business owner's
// hand reply answered.
func stoodDown(m Message) bool { return m.IsUser && m.StoodDownBy != 0 }

// sentID is the Telegram message m was sent as, by Telegram's order: its
// message id, or for an album the lowest of its photos'; 0 when unknown.
// Message ids grow in a chat, so it tells what was sent before what, however
// the bot happened to handle them.
func sentID(m Message) int {
	sent := m.TelegramMessageID
	for _, id := range m.TelegramMessageIDs {
		if sent <= 0 || (id > 0 && id < sent) {
			sent = id
		}
	}
	return max(sent, 0)
}

// newestSentID is the newest Telegram message m stands for: its message id,
// or the highest of its ids (an album's photos, a reply's segments); 0 when
// unknown.
func newestSentID(m Message) int {
	newest := m.TelegramMessageID
	for _, id := range m.TelegramMessageIDs {
		newest = max(newest, id)
	}
	return max(newest, 0)
}

// sentAfter reports whether m stays when a clear sent as Telegram message
// msgID of its chat is handled, by Telegram's message ids, which grow in a
// chat: a user's message when it was sent after the clear (its id, or
// any of its ids, is above it); anything else, the bot's reply above all,
// when the newest message it answered was (AnswersTelegramID), however late
// it went out, or, with none recorded, when its lowest id is (the owner's
// message, a notice). Never for msgID 0 (no message), nor for a row that
// knows no message of its own (a legacy row, a reply whose sends were
// not recorded).
func sentAfter(m Message, msgID int) bool {
	switch {
	case msgID == 0:
		return false
	case m.IsUser:
		return newestSentID(m) > msgID
	case m.AnswersTelegramID > 0:
		return m.AnswersTelegramID >= msgID
	default:
		return sentID(m) >= msgID
	}
}

// stripDeadFileIDFromMemory takes the upload deadFileID out of conversation
// k's memory, if it is loaded: out of every copy holding it, with its
// message, its label and its message's note (withoutImages), as the
// database strip takes it out of the rows (markFilesPendingCleanup).
func (b *Bot) stripDeadFileIDFromMemory(k convKey, deadFileID string) {
	b.chatMemoriesMu.Lock()
	defer b.chatMemoriesMu.Unlock()
	cm, exists := b.chatMemories[k]
	if !exists {
		return
	}
	for i := range cm.Messages {
		if len(cm.Messages[i].ImageFileIDs) == 0 {
			continue
		}
		withoutImages(&cm.Messages[i], func(fid string, _ int) bool { return fid == deadFileID }) // the row's strip logs what it drops (stray)
	}
}

// withoutImages takes the images drop accepts (by file id, or the message
// each came in) out of m, the messages of its images with them while they
// are kept aligned (TelegramMessageIDs), and their labels (ImageLabels),
// and keeps the media notes that count on what it leaves (keepNotes), and
// reports whether any image went. It is the one strip of a row's images, in
// memory and in the database (stripRow, cutRow), so a label never outlives
// its image, nor ends up against another, and a note never outlives its
// item's listing: a strip that takes an item out of the list takes its note,
// and one that empties the list keeps the note on the row's own message
// when the list named it, as the row then stands for that message (a note
// never comes to count, keepNotes). Labels that do not match the images (a
// writer's bug) all go, and the images are stripped as ever; a note that
// did not count before goes too (keepNotes). Either is reported (stray),
// for the caller that writes the row to log, once (logStray). None left is
// none (nil). A strip that strips nothing changes nothing. A strip of an
// album video item's sheet (a dead or expiring upload, never a deletion)
// takes the item out of the list with it, so the row no longer stands for
// that item, and its video goes with it: a lookup refuses it, and the
// hourly sweep removes it; a strip that empties a single video's list
// leaves the row its own message, so its video stays.
func withoutImages(m *Message, drop func(fileID string, messageID int) bool) (stripped bool, stray strayMedia) {
	aligned := len(m.TelegramMessageIDs) == len(m.ImageFileIDs)
	labelled := len(m.ImageLabels) == len(m.ImageFileIDs)
	files := make([]string, 0, len(m.ImageFileIDs))
	var ids []int
	var labels []string
	for i, fid := range m.ImageFileIDs {
		messageID := 0
		if aligned {
			messageID = m.TelegramMessageIDs[i]
		}
		if drop(fid, messageID) {
			continue
		}
		files = append(files, fid)
		if aligned {
			ids = append(ids, messageID)
		}
		if labelled {
			labels = append(labels, m.ImageLabels[i])
		}
	}
	if len(files) == len(m.ImageFileIDs) {
		return false, strayMedia{}
	}
	stray.labels = m.ImageLabels != nil && !labelled
	before := *m
	m.ImageFileIDs = files
	if aligned {
		m.TelegramMessageIDs = ids
	}
	m.ImageLabels = labels
	stray.notes = keepNotes(m, before, nil)
	return true, stray
}

// strayMedia is what a strip or a cut of a row dropped that a writer's bug
// had left on it (withoutImages, keepNotes): labels that did not match its
// images, a note on no item the row stood for.
type strayMedia struct {
	labels, notes bool
}

// logStray logs what a write of row id dropped that a writer's bug had left
// on it, by the row's id alone: once per row and write, by the caller that
// wrote it, never by a copy's cut in memory, a load's view or a
// compare-and-set's try that missed.
func (b *Bot) logStray(id uint, stray strayMedia) {
	if stray.labels {
		ErrorLogger.Printf("[%s] message row %d: its image labels do not match its images, a writer's bug: they are dropped", b.config.ID, id)
	}
	if stray.notes {
		ErrorLogger.Printf("[%s] message row %d: a media note names no item the row stands for, a writer's bug: it is dropped", b.config.ID, id)
	}
}

// joinText is joinConversation for a text message that goes on to a batch or
// a turn of its own: from its placement until that is on record (landText),
// it is on its way, and a media turn whose ticket came after it waits for
// it. It is recorded in the same step under the memory lock as its
// placement, so any ticket taken after it sees it.
func (b *Bot) joinText(message Message) (held Message, outcome joinOutcome) {
	var seq uint64
	outcome = joinWriteFailed // until join returns: a panic inside it lands the text below
	defer func() {
		if outcome != joinOK && seq != 0 {
			b.landText(message.conv(), seq)
		}
	}()
	held, outcome = b.join(message, func(chatMemory *ChatMemory) (int, uint64) {
		b.memorySeq++
		seq = b.memorySeq
		b.intakeBuffersMu.Lock() // chatMemoriesMu, then intakeBuffersMu
		defer b.intakeBuffersMu.Unlock()
		b.markTextOnWayLocked(message.conv(), seq)
		return len(chatMemory.Messages), seq
	})
	return held, outcome
}

// joinConversation puts a stored user message into its chat's memory once it
// joins the conversation, and reports whether it did. Until then its row is
// aside: no turn can read, cover or answer it, and no reload can load it.
//
// Under the memory lock it takes its sequence and its join time as its
// timestamp, later than every message already in memory, so a reload keeps
// memory's order, and goes into memory; a copy already there (a row stored
// before rows waited aside) moves to the end with a fresh sequence. The row
// leaves aside after the lock is released, so a slow database stalls no other
// chat's memory. If that write finds the row gone (/clear deleted it), or
// /clear replaced the memory meanwhile, the message leaves memory again and
// joinConversation reports false: its path ends silently.
func (b *Bot) joinConversation(message Message) (Message, bool) {
	held, outcome := b.join(message, func(chatMemory *ChatMemory) (int, uint64) {
		return len(chatMemory.Messages), 0
	})
	return held, outcome == joinOK
}

// joinOutcome is how a join ended.
type joinOutcome uint8

const (
	joinOK          joinOutcome = iota
	joinCleared                 // a /clear deleted the message, or replaced its memory
	joinWriteFailed             // its row's write failed: the row stays aside
	joinNoRoom                  // a window of size 0
	joinAnswered                // the business owner's hand reply answered it first
)

func (o joinOutcome) String() string {
	return [...]string{"joined", "its history was cleared", "its write failed", "the window was full", "the business owner answered it"}[o]
}

// join is joinConversation with the slot in memory and the sequence (0 for
// the next) that place picks under the memory lock. The message is stamped
// between its neighbours there (replyStamp), so a reload keeps the order.
func (b *Bot) join(message Message, place func(*ChatMemory) (at int, seq uint64)) (Message, joinOutcome) {
	b.getOrCreateChatMemory(message.conv())
	chatMemory, held, outcome, why := b.placeJoining(message, place)
	if outcome != joinOK {
		InfoLogger.Printf("[%s] message %d in chat %v did not join: %s", b.config.ID, message.ID, message.conv(), outcome)
		switch {
		case message.ID == 0:
		case why.cleared:
			b.deleteCleared(message, why.clearedHard)
		case why.sibling.msgID != 0:
			b.deleteSibling(message, why.sibling)
		case why.handReply != 0:
			// On the bot's run, as no caller's context reaches here: once
			// the bot is stopping it starts no turn, and the stop cuts
			// short one it started before (answerRestored).
			b.markStoodDown(message.conv(), []uint{message.ID}, why.handReply)
			b.restoreIfHandReplyGone(b.runContext(), message.conv(), why.handReply)
		}
		return Message{}, outcome
	}
	if message.ID == 0 {
		return held, joinOK
	}

	// The row leaves aside only now that the message survived its placement.
	result := b.db.Model(&Message{}).Where("id = ?", message.ID).
		Updates(map[string]any{"aside": false, "timestamp": held.Timestamp})
	if result.Error != nil {
		ErrorLogger.Printf("[%s] joining message %d to chat %v: %v", b.config.ID, message.ID, message.conv(), result.Error)
	}
	if outcome, owed := b.keepJoined(chatMemory, held, result); outcome != joinOK {
		InfoLogger.Printf("[%s] message %d in chat %v did not join: %s", b.config.ID, message.ID, message.conv(), outcome)
		if owed {
			// Its deletion was owed as its row went live: back aside, out of
			// every load, a restart's too. Best effort: if this write
			// fails as well, the row is still owed its delete, which hides it
			// from every load and join of this process and the tick pays;
			// only a restart before that shows it (the debt is in memory).
			if err := b.db.Model(&Message{}).Where("id = ?", message.ID).Update("aside", true).Error; err != nil {
				ErrorLogger.Printf("[%s] putting message %d in chat %v back aside: %v", b.config.ID, message.ID, message.conv(), err)
			}
		}
		return Message{}, outcome
	}
	return held, joinOK
}

// placeJoining is join's first step, under the memory lock: unless a /clear
// deleted message first, it goes into its chat's memory where place says,
// stamped between its neighbours. It returns that memory and the copy it
// holds, or why it did not join.
//
// A customer message sent before the business owner's newest hand reply in
// its conversation, by Telegram's message ids, was answered by it:
// handled after that reply (a photo uploading, a voice note transcribing, an
// album buffering, a message of the same getUpdates batch handled later), it
// does not join, and is marked answered by the reply (join).
func (b *Bot) placeJoining(message Message, place func(*ChatMemory) (at int, seq uint64)) (*ChatMemory, Message, joinOutcome, refusal) {
	b.chatMemoriesMu.Lock()
	defer b.chatMemoriesMu.Unlock()
	chatMemory := b.chatMemories[message.conv()]
	if b.deletedByClear(chatMemory, message) {
		return nil, Message{}, joinCleared, refusal{cleared: true, clearedHard: b.deletedHard(chatMemory, message)}
	}
	// A deletion of the message whose write failed is owed: as on a
	// load, the message, or the album's photos the deletion took, never
	// join, whether a tombstone still covers it or not; before place, so a
	// media message is never pinned. A copy in memory leaves it too.
	owed, ok := b.owedView(message.conv(), message)
	if !ok {
		chatMemory.Messages = slices.DeleteFunc(chatMemory.Messages, func(held Message) bool { return held.ID == message.ID })
		return nil, Message{}, joinCleared, refusal{}
	}
	message = owed
	if mark, cleared := siblingCleared(chatMemory, message); cleared {
		return nil, Message{}, joinCleared, refusal{sibling: mark}
	}
	// A deletion of the message handled before it joins: the message,
	// or the album's photos deleted, never join; the deletion takes the row.
	if gone := b.buriedOf(message); len(gone) > 0 {
		cut, _, whole := cutRow(message, gone)
		if whole {
			return nil, Message{}, joinCleared, refusal{}
		}
		message = cut
	}
	if message.ID != 0 {
		// A message already in memory that the conversation's boundary
		// answers (a restoration's rejoin, refused by a hand reply that came
		// after the one deleted) stays there, stood down by it: its row is not
		// aside, so the boundary's own deletion finds it there.
		if i := slices.IndexFunc(chatMemory.Messages, func(held Message) bool { return held.ID == message.ID }); i >= 0 {
			if by := b.answeredByHand(chatMemory, message); by != 0 {
				chatMemory.Messages[i].StoodDownBy = by
				return nil, Message{}, joinAnswered, refusal{handReply: by}
			}
		}
		chatMemory.Messages = slices.DeleteFunc(chatMemory.Messages, func(held Message) bool {
			return held.ID == message.ID
		})
	}
	message.Aside = false
	at, seq := place(chatMemory)
	if by := b.answeredByHand(chatMemory, message); by != 0 {
		chatMemory.pinnedSeq.CompareAndSwap(seq, 0) // a media message's pin
		return nil, Message{}, joinAnswered, refusal{handReply: by}
	}
	message.Timestamp = b.stampAt(chatMemory, at)
	held := b.placeLocked(chatMemory, message, at, seq)
	if !slices.ContainsFunc(chatMemory.Messages, func(m Message) bool { return m.Seq == held.Seq }) {
		return nil, Message{}, joinNoRoom, refusal{} // only for a window of size 0: a media message is pinned, text goes last
	}
	return chatMemory, held, joinOK, refusal{}
}

// refusal is why placeJoining refused a message, where its row needs more
// than staying aside: a clear deleted it before it could join
// (deletedByClear; clearedHard, with a /clear_hard among those clears:
// deletedHard), the /clear that covers it (siblingCleared), or the business
// owner's hand reply that answered it (answeredByHand).
type refusal struct {
	cleared     bool
	clearedHard bool
	sibling     clearMark
	handReply   int
}

// answeredByHand is the Telegram message id of the business owner's hand
// reply in message's conversation that answered it, one sent after it, or 0:
// only for a customer message the bot would answer, whose sent id
// is known, while the owner's reply stands the bot down. The caller holds
// chatMemoriesMu.
func (b *Bot) answeredByHand(chatMemory *ChatMemory, message Message) int {
	if chatMemory.handReplyID == 0 || !answerable(message) || !b.standsDownForOwner() {
		return 0
	}
	if sent := sentID(message); sent != 0 && sent < chatMemory.handReplyID {
		return chatMemory.handReplyID
	}
	return 0
}

// clearMark is a /clear command by its Telegram message, and how it deleted
// (/clear_hard: for good): what it covers of messages sent before it but
// handled after it (siblingCleared).
type clearMark struct {
	msgID int
	hard  bool
}

// clearMarks are the /clear commands of one scope (a conversation, or one
// sender's messages in it) that cover messages sent before them but handled
// after them: the newest of them, and the newest /clear_hard. Clears are
// handled in any order, so a /clear_hard handled after a later /clear
// lowers neither: a message sent before the /clear still goes as it deleted
// the rest, and one sent before the /clear_hard for good.
type clearMarks struct {
	newest, hard int
}

// with is c with the clear mark added.
func (c clearMarks) with(mark clearMark) clearMarks {
	c.newest = max(c.newest, mark.msgID)
	if mark.hard {
		c.hard = max(c.hard, mark.msgID)
	}
	return c
}

// covering is the clear of c that covers a message sent as Telegram message
// sent: a /clear_hard sent after it if there is one, else the newest clear
// sent after it.
func (c clearMarks) covering(sent int) (clearMark, bool) {
	switch {
	case sent < c.hard:
		return clearMark{msgID: c.hard, hard: true}, true
	case sent < c.newest:
		return clearMark{msgID: c.newest}, true
	}
	return clearMark{}, false
}

// hardBefore reports whether the newest /clear_hard of c was sent after m,
// by every Telegram message m stands for (sentAfter): it deletes m for good,
// by its cutoff, or as its sibling handled after it. A row that knows no
// message of its own (sentAfter: a legacy row, or a reply of the bot's whose
// sends were not recorded and that answered none with an id) counts as sent
// before it too, though only that clear's cutoff, which c does not keep,
// says whether it reached the row: such a row a later /clear refuses at its
// join, if still there, goes for good (deletedHard, deleteCleared).
func (c clearMarks) hardBefore(m Message) bool {
	return c.hard != 0 && !sentAfter(m, c.hard)
}

// clearReach is what a clear deletes of its scope: the rows stored by the
// time it ran (through, its cutoff), but none sent after its own command
// (msgID, its Telegram message in the conversation it clears): a clear
// handled late, after messages sent after it, leaves them. A clear with no
// message in that conversation (an admin's form sent in another chat, msgID
// 0), and a row that knows no Telegram message of its own, go by the cutoff
// alone; but the row of an album still in flight goes by its items, as the
// album knows them, before its row names them (albumsSentAfter).
type clearReach struct {
	through uint
	msgID   int
}

// reaches reports whether the clear deletes m.
func (c clearReach) reaches(m Message) bool {
	return m.ID <= c.through && !sentAfter(m, c.msgID)
}

// reachesRead reports whether the clear deletes m, a user message a turn read
// unanswered, by the row and the newest Telegram message the turn recorded
// of it (readMessage), as reaches would: the window may have trimmed it out
// of memory since.
func (c clearReach) reachesRead(m readMessage) bool {
	return m.id <= c.through && (c.msgID == 0 || m.sent <= c.msgID)
}

// reachesMedia reports whether the clear deletes the media message of the
// media turn running, by the row and the Telegram message the turn recorded
// at its admission: its message may not have joined yet, or the window may
// have trimmed it since.
func (c clearReach) reachesMedia(running *chatTurn) bool {
	return running.mediaRow != 0 && running.mediaRow <= c.through && (c.msgID == 0 || running.mediaSent <= c.msgID)
}

// rows is db narrowed to the rows the clear deletes: by the cutoff, and
// none that stays after the clear's own message (sentAfter): no user's row
// whose Telegram message, or one of whose messages, came after it, and no
// other row whose newest message answered (the bot's reply), or else lowest
// message, did.
func (c clearReach) rows(db *gorm.DB) *gorm.DB {
	db = db.Where("id <= ?", c.through)
	if c.msgID == 0 {
		return db
	}
	return db.Where(`NOT (CASE
		WHEN is_user = ? THEN COALESCE(telegram_message_id, 0) > ? OR EXISTS (SELECT 1 FROM json_each(`+rowItemsJSON+`) WHERE json_each.value > ?)
		WHEN COALESCE(answers_telegram_id, 0) > 0 THEN answers_telegram_id >= ?
		ELSE `+lowestSentSQL+` >= ? END)`,
		true, c.msgID, c.msgID, c.msgID, c.msgID)
}

// lowestSentSQL is sentID in SQL: the lowest of a row's Telegram message
// ids above 0 (its own and its others), or 0.
const lowestSentSQL = `COALESCE(min(` + ownSentSQL + `, ` + itemsSentSQL + `), ` + ownSentSQL + `, ` + itemsSentSQL + `, 0)`

// ownSentSQL is a row's own Telegram message id, NULL for none.
const ownSentSQL = `CASE WHEN telegram_message_id > 0 THEN telegram_message_id END`

// itemsSentSQL is the lowest of a row's other Telegram message ids
// (telegram_message_ids), NULL for none.
const itemsSentSQL = `(SELECT MIN(json_each.value) FROM json_each(` + rowItemsJSON + `) WHERE json_each.value > 0)`

// leavesNoneOf reports whether the clear deletes every user message of
// batch p that mem holds: a batch only of messages it deletes goes, one
// holding a message sent after it stays.
func (c clearReach) leavesNoneOf(mem *ChatMemory, p *pendingIntake) bool {
	return !slices.ContainsFunc(mem.Messages, func(m Message) bool {
		return m.IsUser && m.Seq >= p.firstSeq && m.Seq <= p.lastSeq && !c.reaches(m)
	})
}

// siblingCleared reports whether a /clear in message's conversation covers
// it though its row came after the clear's cutoff: its sender (anyone, for a
// whole clear) sent it before the /clear command, by Telegram's message ids,
// which grow in a chat, and it was handled after the clear, as two updates
// of one batch can be. A user's message is sent before it only if each
// of its Telegram messages is (newestSentID, as sentAfter reads it): an
// album with a photo sent after the clear stays, as the clear's delete left
// it (leavingAlbums). It returns that clear: a /clear_hard among those that
// cover it, if any. The caller holds chatMemoriesMu.
func siblingCleared(chatMemory *ChatMemory, message Message) (clearMark, bool) {
	sent := sentID(message)
	if message.IsUser {
		sent = newestSentID(message)
	}
	if sent == 0 {
		return clearMark{}, false
	}
	whole, byWhole := chatMemory.clearedBefore.covering(sent)
	own, byOwn := chatMemory.userClearedBefore[message.UserID].covering(sent)
	if byOwn && (own.hard || !byWhole) {
		return own, true
	}
	return whole, byWhole
}

// discardIfGone is discardIfDeleted for a message just stored at intake,
// which a /clear can cover too: one sent before a /clear in its
// conversation, by a sender the clear covers, but handled after it
// (siblingCleared) goes as that clear deleted the rest, whether it would
// join or stay aside (a command, a message the rate limit refused, media the
// bot does not read). It reports whether the row went, and returns what
// is left of it otherwise. Only a loaded memory holds a clear's mark (and the
// clears kept while it is unloaded); an admin's /clear <user_id> [chat_id]
// held bot-wide covers one in its chat not in memory when it ran too
// (heldSiblingLocked).
func (b *Bot) discardIfGone(row Message) (Message, bool) {
	row, deleted := b.discardIfDeleted(row)
	if deleted {
		return row, true
	}
	if b.discardIfCleared(row) {
		return Message{}, true
	}
	return row, false
}

// discardIfCleared deletes row, just stored, as a /clear in its
// conversation, or an admin's form held bot-wide whose command was sent in
// its chat, deleted the rest, when that clear covers it though it was
// handled after it (clearedSibling), and reports whether it did.
func (b *Bot) discardIfCleared(row Message) bool {
	mark, cleared := b.clearedSibling(row)
	if cleared {
		b.deleteSibling(row, mark)
	}
	return cleared
}

// clearedSibling is siblingCleared in row's conversation, by its memory if
// it is loaded, or by its clears kept while it is unloaded (keptClears),
// and by the admin's clears of its sender held bot-wide (heldSiblingLocked):
// a /clear_hard among those that cover it, if any. It takes
// chatMemoriesMu.
func (b *Bot) clearedSibling(row Message) (clearMark, bool) {
	b.chatMemoriesMu.RLock()
	defer b.chatMemoriesMu.RUnlock()
	mark, cleared := siblingCleared(b.clearStateLocked(row.conv()), row)
	if held, ok := b.heldSiblingLocked(row); ok && (!cleared || held.hard && !mark.hard) {
		return held, true
	}
	return mark, cleared
}

// heldSiblingLocked is siblingCleared for the admin's clears of row's sender
// held bot-wide (allChatsCutoffs, chatCutoffs): one whose command was sent
// in row's chat after row (clearSent.before) covers it, whatever its row,
// though its conversation, not in memory when that clear ran, holds no
// mark of it (beginUserClear). It returns that clear, a
// /clear_hard among them if any. The caller holds chatMemoriesMu.
func (b *Bot) heldSiblingLocked(row Message) (clearMark, bool) {
	var mark clearMark
	for _, h := range slices.Concat(b.allChatsCutoffs[row.UserID], b.chatCutoffs[chatUser{chatID: row.ChatID, userID: row.UserID}]) {
		if h.sent.before(row) && (mark.msgID == 0 || h.hard && !mark.hard) {
			mark = clearMark{msgID: h.sent.msgID, hard: h.hard}
		}
	}
	return mark, mark.msgID != 0
}

// deleteSibling deletes the row of a message a /clear covered though it was
// stored after the clear's cutoff (siblingCleared), as that clear deleted
// the rest: soft, or for good with its uploads. Kept for an upload whose
// cleanup record could not be stored, the row is owed a delete for good,
// which the tidy tick records (payHardPart).
func (b *Bot) deleteSibling(row Message, mark clearMark) {
	InfoLogger.Printf("[%s] message %d in chat %v was sent before the /clear %d it was handled after: it is cleared",
		b.config.ID, row.ID, row.conv(), mark.msgID)
	b.deleteAsCleared(row, mark.hard, false)
}

// deleteCleared deletes the row of a message a clear deleted before it
// could join (placeJoining's deletedByClear), as that clear deleted the
// rest: soft, or for good with its uploads when a /clear_hard was
// among those clears (hard: deletedHard). Such a row is still there, aside,
// when that clear left it: an album stored before the clear with an item
// sent after it, which a deletion took before the album joined
// (albumsSentAfter), or a clear whose delete failed or is still to run. A
// row another delete took first, the clear's own above all, is left as
// that delete left it (soft-deleted, kept for its uploads' cleanup, or
// gone). Under a /clear_hard a row can still be deleted for good twice:
// one this soft delete takes after the /clear_hard's own delete read it
// (hardDeleteScope reads its rows before its soft delete) is deleted for
// good by both; and a refused photo's uploads are asked to be deleted
// again after this, by its turn (answerMedia's compensatingDelete). The
// second delete of an upload answers 404, which counts as done
// (deleteFileFromAnthropic), and the first case's second purge finds no
// row: nothing is kept or lost by it, at the cost of a Files API call more
// for each upload.
func (b *Bot) deleteCleared(row Message, hard bool) {
	InfoLogger.Printf("[%s] message %d in chat %v was cleared before it joined (hard=%v): its row goes as the clear's did",
		b.config.ID, row.ID, row.conv(), hard)
	b.deleteAsCleared(row, hard, true)
}

// deleteAsCleared deletes row as a clear deletes: soft, and for good with
// its uploads when hard, by row as held; with own set, only a row this
// soft delete took goes for good, by the row as the database then holds
// it. A failed soft delete is owed, for good too when hard; a row kept
// for an upload whose cleanup record could not be stored is owed a delete
// for good, which the tidy tick records (payHardPart).
func (b *Bot) deleteAsCleared(row Message, hard, own bool) {
	deleted := b.db.Delete(&Message{}, row.ID)
	if err := deleted.Error; err != nil {
		ErrorLogger.Printf("[%s] clearing message row %d: %v", b.config.ID, row.ID, err)
		// Owed, its delete for good too for a /clear_hard's.
		b.owe(row.conv(), owedDelete, []uint{row.ID}, owedWrite{hard: hard})
		return
	}
	if !hard || own && deleted.RowsAffected == 0 {
		return
	}
	rows := []Message{row}
	if own {
		rows = nil
		if err := b.db.Unscoped().Where("id = ?", row.ID).Find(&rows).Error; err != nil {
			ErrorLogger.Printf("[%s] reading message row %d to delete it for good: %v", b.config.ID, row.ID, err)
			b.owe(row.conv(), owedDelete, []uint{row.ID}, owedWrite{hard: true})
			return
		}
		if len(rows) == 0 {
			return // gone for good meanwhile
		}
	}
	undone, _ := b.hardDeleteRows(context.Background(), rows) // logged, its purge owed
	b.owe(row.conv(), owedDelete, rowsHolding(rows, undone.lost), owedWrite{hard: true})
}

// keepJoined is join's second step, under the memory lock again, once the
// row's write is done. It returns why the message did not join, after taking
// it out of memory: the write failed (the row stays aside) or found the row
// gone (/clear deleted it), /clear replaced the memory meanwhile, or a clear
// of its sender's messages took it out. Such a refusal does not delete the
// row as placeJoining's does (deleteCleared): it is the clear's own delete
// that takes it, so a clear landing during this join's write (aside=false)
// whose delete fails leaves the row live and not aside, with the rest that
// clear missed; its sender is told the clear failed, and a clear sent again
// takes it. A text message the window trimmed while its write ran (a flood
// of later messages) did join: the conversation moved past it, as past any
// old message. A media message is never trimmed before its turn reads it
// (pinnedSeq).
func (b *Bot) keepJoined(chatMemory *ChatMemory, held Message, result *gorm.DB) (outcome joinOutcome, owed bool) {
	b.chatMemoriesMu.Lock()
	defer b.chatMemoriesMu.Unlock()
	var refused joinOutcome
	switch {
	case result.Error != nil:
		refused = joinWriteFailed
	case result.RowsAffected == 0, b.chatMemories[held.conv()] != chatMemory, b.deletedByClear(chatMemory, held):
		refused = joinCleared
	case !b.owedJoins(held):
		refused, owed = joinCleared, true // its deletion owed meanwhile, its row live now
	case !slices.ContainsFunc(chatMemory.Messages, func(m Message) bool { return m.Seq == held.Seq }):
		InfoLogger.Printf("[%s] message %d in chat %v joined, and later messages already trimmed it out of the window",
			b.config.ID, held.ID, held.conv())
		return joinOK, false
	default:
		return joinOK, false
	}
	chatMemory.Messages = slices.DeleteFunc(chatMemory.Messages, func(m Message) bool { return m.Seq == held.Seq })
	return refused, owed
}

// deletedByClear reports whether a /clear deleted message before it could
// join chatMemory: the clear that created the memory, or the newest of the
// whole conversation sent in it, a clear of its sender's messages in this
// conversation, in every conversation with its chat ID, or in every chat,
// an admin's clear of its whole chat (chatClears), up to that clear's
// cutoff; a clear sent in this conversation, or an admin's clear of its
// sender sent in any conversation of its chat, never deletes a message sent
// after it (clearReach, heldClear.reaches), and the latter takes one sent
// before it though stored after its cutoff (clearSent.before). The caller
// holds chatMemoriesMu.
func (b *Bot) deletedByClear(chatMemory *ChatMemory, message Message) bool {
	return message.ID != 0 && (message.ID <= chatMemory.clearedThrough || chatMemory.sentClear.reaches(message) ||
		chatMemory.userCutoffs[message.UserID].reaches(message) || b.deletedEverywhere(message) ||
		message.ID <= b.chatClears[chatConn{conn: message.BusinessConnectionID, chatID: message.ChatID}].cutoff)
}

// deletedHard reports whether a /clear_hard is among the clears that
// deleted message before it could join chatMemory (deletedByClear), so its
// row goes for good, as theirs did (deleteCleared): one of the whole
// conversation, or of its sender's own messages here, sent after it
// (clearedBefore, userClearedBefore: hardBefore), whether its cutoff or its
// mark covers it; or one whose cutoff covers it and which kept no mark here:
// one that created this memory or one it replaced (clearedHard), one of its
// sender's messages in every conversation with its chat ID or in every
// chat (chatCutoffs, allChatsCutoffs: one of those that are /clear_hard,
// each by its own cutoff and command, reachesHard), or one of its whole
// private chat (chatClears). The caller holds chatMemoriesMu.
func (b *Bot) deletedHard(chatMemory *ChatMemory, message Message) bool {
	return chatMemory.clearedBefore.hardBefore(message) || chatMemory.userClearedBefore[message.UserID].hardBefore(message) ||
		message.ID <= chatMemory.clearedHard ||
		b.allChatsCutoffs[message.UserID].reachesHard(message) ||
		b.chatCutoffs[chatUser{chatID: message.ChatID, userID: message.UserID}].reachesHard(message) ||
		message.ID <= b.chatClears[chatConn{conn: message.BusinessConnectionID, chatID: message.ChatID}].hard
}

// chatConn is every conversation of one chat ID through one connection
// ("" for the bot's own chats): a chat's topics.
type chatConn struct {
	conn   string
	chatID int64
}

// clearSent is the command of an admin's clear of a user's messages
// (/clear <user_id> [chat_id]): the chat it was sent in (every conversation
// of it: a chat's topics share one run of Telegram message ids) and its
// message there; none (msgID 0) for a clear with no command. In that chat
// the clear never deletes a message sent after it, and takes one sent
// before it though handled after it, as any clear sent there; elsewhere
// it goes by its cutoff alone.
type clearSent struct {
	chat  chatConn
	msgID int
}

// in reports whether conversation k is of the chat s was sent in.
func (s clearSent) in(k convKey) bool {
	return s.msgID != 0 && s.chat == chatConn{conn: k.businessConnectionID, chatID: k.chatID}
}

// after reports whether m is a message of the chat s was sent in, sent
// after it (sentAfter).
func (s clearSent) after(m Message) bool {
	return s.in(m.conv()) && sentAfter(m, s.msgID)
}

// before reports whether m is a message of the chat s was sent in, sent
// before it (not sentAfter: a user's message by each of its Telegram
// messages, as siblingCleared reads it): one a clear sent there takes
// though it is handled after it, whatever its row. A row that knows no
// message of its own never is.
func (s clearSent) before(m Message) bool {
	return s.msgID != 0 && s.in(m.conv()) && sentID(m) != 0 && !sentAfter(m, s.msgID)
}

// unseenThread is a thread ID no topic has: a clear whose match takes a
// conversation of k's chat in that thread takes every topic of the chat,
// those never seen included (everyTopic).
const unseenThread = -1

// everyTopic reports whether match, a clear's, takes every conversation of
// k's chat through k's connection, topics never loaded included: an
// admin's clear of a user's private chat (clearDirectChat).
func everyTopic(match func(convKey) bool, k convKey) bool {
	return match(convKey{businessConnectionID: k.businessConnectionID, chatID: k.chatID, threadID: unseenThread})
}

// deletedEverywhere reports whether an admin's clear of its sender's
// messages, in every chat or in every conversation with its chat ID, deleted
// message: any of those held, each up to its cutoff, but for a message sent
// after its command in the chat it was sent in, where it also deleted one
// sent before it though stored after its cutoff (heldClears.reaches).
// The caller holds chatMemoriesMu.
func (b *Bot) deletedEverywhere(message Message) bool {
	return b.allChatsCutoffs[message.UserID].reaches(message) ||
		b.chatCutoffs[chatUser{chatID: message.ChatID, userID: message.UserID}].reaches(message)
}

// chatUser is one user in every conversation with one chat ID.
type chatUser struct {
	chatID, userID int64
}

// latestTimestamp is the latest Timestamp among messages, or the zero time.
func latestTimestamp(messages []Message) time.Time {
	var latest time.Time
	for _, m := range messages {
		if m.Timestamp.After(latest) {
			latest = m.Timestamp
		}
	}
	return latest
}

// stampAfter is now, or a microsecond after latest when the clock has not
// moved past it (one clock tick, or a clock set back), so stamps given in
// memory order sort in that order.
func (b *Bot) stampAfter(latest time.Time) time.Time {
	now := wallUTC(b.clock.Now())
	if next := latest.Add(time.Microsecond); now.Before(next) {
		return wallUTC(next)
	}
	return now
}

// wallUTC is t as a conversation stamp: wall-clock UTC with the monotonic
// reading stripped. The database sorts stamps as text, so they share one
// offset; and Go compares two times by their monotonic readings when both
// carry one, which, after the wall clock is set back, contradicts the wall
// times the database sorts by.
func wallUTC(t time.Time) time.Time {
	return t.Round(0).UTC()
}

// insertLocked puts message into memory at index at with the next sequence
// number, then trims the window from the front, and returns the copy memory
// holds. Sequences only grow, across chats and reloads, so one taken before a
// message was inserted is always below that message's. The caller holds
// chatMemoriesMu for writing.
func (b *Bot) insertLocked(chatMemory *ChatMemory, message Message, at int) Message {
	return b.placeLocked(chatMemory, message, at, 0)
}

// placeLocked is insertLocked with the sequence seq reserved for the message
// earlier (reserveSeq), or the next one for 0.
func (b *Bot) placeLocked(chatMemory *ChatMemory, message Message, at int, seq uint64) Message {
	if seq == 0 {
		b.memorySeq++
		seq = b.memorySeq
	}
	message.Seq = seq
	chatMemory.Messages = slices.Insert(chatMemory.Messages, at, message)
	trimLocked(chatMemory)
	return message
}

// trimLocked drops the oldest messages beyond the window, but never the media
// message pinned until its turn reads it (pinnedSeq, set before it is
// placed): a media message that waited for the chat can be placed at the
// front of a window full of later text. A reply placed at the front, because
// the window moved past its context, is still trimmed at once. The caller
// holds chatMemoriesMu.
func trimLocked(chatMemory *ChatMemory) {
	pinned := chatMemory.pinnedSeq.Load()
	for len(chatMemory.Messages) > chatMemory.Size {
		oldest := slices.IndexFunc(chatMemory.Messages, func(m Message) bool { return pinned == 0 || m.Seq != pinned })
		if oldest < 0 {
			return
		}
		if m := chatMemory.Messages[oldest]; m.IsUser {
			chatMemory.trimmedThrough = max(chatMemory.trimmedThrough, m.Seq)
		}
		chatMemory.Messages = slices.Delete(chatMemory.Messages, oldest, oldest+1)
	}
}

// fileReply stores a turn's reply and puts it into memory right after the
// last message at or below frontier, or at the end when frontier is 0, and
// raises the chat's answeredThrough to covered. Messages that arrived while
// the turn ran have higher sequences, so they stay after the reply. It
// returns the database ids of the user messages the reply newly answers.
// The reply records the newest message it answers (answersID): a clear sent
// in the conversation takes it with that message.
//
// The reply is stamped under the memory lock, and its stamp reserved
// (ChatMemory.filingStamp), so a message that joins before it is inserted
// is stamped after it: a reload, which goes by timestamp, then keeps
// memory's order (replyStamp). Its row is stored after the lock is
// released, aside, in one transaction with the answered marks of the
// user messages it covers as the first step read them (storeReplyAside),
// and the reply is then inserted, in a second step under the lock, right
// after the last message at or below frontier, which messages joined
// meanwhile are above (commitFiling). A clear that lands between the two
// steps read its cutoff before the row was there, so its delete misses the
// row: the second step applies the clear as if it had landed before the
// first, and the clear wins. Only then does the row go live, in one
// transaction with the final answered marks, if the reply is filed into
// memory (settleFiledRow): a failure or a crash between the steps
// leaves it aside, so no reload brings back a reply a clear wanted gone or
// aside, and its questions answered; a write that fails is owed.
//
// A turn that read a memory /clear has since replaced (memoryGen no longer
// the chat's) answers a history that is gone: its reply is not stored at all,
// so the clear's cutoff stays exact, and errStaleReply tells the caller not
// to send it either.
//
// A turn a clear or a deletion stopped (cancelClear: one that took all it
// answers, whether a clear of one sender's messages or of the whole
// conversation, or a Business deletion) files nothing either, with
// errStaleReply, nor one of a Business connection the bot no longer serves
// that delivered nothing. One that delivered a part of its reply before that
// connection's disable stopped it files that part as any reply (a disable
// stops new work and sends, but never erases what the customer read). One
// whose reply that clear wants aside (replyAside) has it stored aside
// instead, and not put into memory, and one whose reply a clear of the whole
// conversation wants nowhere (replyNowhere) has it neither stored nor put
// into memory: its ID stays 0. What it answers counts as answered all the
// same. They are read under the lock here (filingOf). A reply a message of
// which may have gone out with no id (PossiblyDelivered) is filed as any
// reply, in a Business chat too, so a later turn reads its question
// answered: a deletion there that may be of that message takes
// it (possiblyDeliveredRows).
func (b *Bot) fileReply(chatMemory *ChatMemory, reply *Message, frontier, covered, memoryGen uint64, turn *chatTurn) ([]uint, error) {
	plan, err := b.planFiling(chatMemory, reply, frontier, covered, memoryGen, turn)
	if err != nil {
		return nil, err
	}
	defer b.releaseFiling(chatMemory, &plan) // a failed or panicking write leaves nothing reserved
	if hook := b.beforeFileWrite.Load(); hook != nil {
		(*hook)(turn)
	}
	if !plan.nowhere {
		if err := b.storeReplyAside(reply, plan.marks); err != nil {
			return nil, err
		}
		if hook := b.afterFileWrite.Load(); hook != nil {
			(*hook)(turn)
		}
	}
	answered, outcome, err := b.commitFiling(chatMemory, reply, &plan, frontier, covered, memoryGen, turn)
	if hook := b.beforeSettle.Load(); hook != nil {
		(*hook)(turn)
	}
	b.settleFiledRow(reply, outcome, answered)
	return answered, err
}

// filingPlan is what fileReply's first step decided for a reply under the
// memory lock (planFiling): whether it goes aside or nowhere, whether its
// stamp is reserved on the memory, and the user messages it covers then
// (marks), which its row's write marks answered.
type filingPlan struct {
	aside, nowhere, reserved bool
	marks                    []uint
}

// storeReplyAside stores reply's row aside, whatever the first step
// decided, in one transaction with the answered marks of the user messages
// marks: until the second step makes it live (settleFiledRow), no load
// reads it, and its questions read answered.
func (b *Bot) storeReplyAside(reply *Message, marks []uint) error {
	decided := reply.Aside
	reply.Aside = true
	defer func() { reply.Aside = decided }()
	err := b.db.Transaction(func(tx *gorm.DB) error {
		if err := b.storeMessageIn(tx, reply); err != nil {
			return err
		}
		return b.markAnsweredIn(tx, reply.conv(), marks)
	})
	if err != nil {
		reply.ID = 0
		return err
	}
	b.noteStored(reply.ID)
	return nil
}

// coversRow reports whether a reply covering the user messages up to
// covered answers m, which its turn did not read as answered by the owner's
// hand reply (byHand).
func coversRow(m Message, covered uint64, byHand map[uint]bool) bool {
	return m.IsUser && m.ID != 0 && m.Seq <= covered && !byHand[m.ID]
}

// planFiling is fileReply's first step, under the memory lock: unless the
// reply is stale (the memory it answers was replaced, a clear stopped its
// turn, or its connection's disable did with nothing of it delivered,
// errStaleReply), it decides what the reply answers (AnswersTelegramID),
// its stamp at its slot, and whether it goes aside or nowhere, and reserves
// the stamp on the memory for one stored (filingStamp).
func (b *Bot) planFiling(chatMemory *ChatMemory, reply *Message, frontier, covered, memoryGen uint64, turn *chatTurn) (filingPlan, error) {
	b.chatMemoriesMu.Lock()
	defer b.chatMemoriesMu.Unlock()
	filing := b.filingOf(turn)
	if b.staleFiling(chatMemory, reply, memoryGen, filing) {
		return filingPlan{}, errStaleReply
	}
	at := replyIndex(chatMemory, frontier)
	byHand := b.contextStoodDown(turn)
	reply.AnswersTelegramID = answersID(chatMemory.Messages, trimmedOf(chatMemory, filing.read), covered, chatMemory.answeredThrough.Load(), byHand, filing.mediaSent)
	reply.Timestamp = b.stampAt(chatMemory, at)
	reply.Aside = filing.aside
	plan := filingPlan{aside: filing.aside, nowhere: filing.nowhere}
	if plan.nowhere {
		InfoLogger.Printf("[%s] reply for chat %v stored nowhere: a clear deleted what it read", b.config.ID, reply.conv())
		return plan, nil
	}
	for _, m := range chatMemory.Messages {
		if coversRow(m, covered, byHand) {
			plan.marks = append(plan.marks, m.ID)
		}
	}
	chatMemory.filings++
	chatMemory.filingStamp = later(chatMemory.filingStamp, reply.Timestamp)
	plan.reserved = true
	return plan, nil
}

// staleFiling reports, and logs, that a reply about to be filed into
// chatMemory answers a history that is gone: a clear replaced the memory
// it read (memoryGen), a clear stopped its turn, or its connection's
// disable did with nothing of it delivered. The caller holds chatMemoriesMu.
func (b *Bot) staleFiling(chatMemory *ChatMemory, reply *Message, memoryGen uint64, filing replyFiling) bool {
	stale := memoryGen != 0 && (memoryGen != chatMemory.generation || b.chatMemories[reply.conv()] != chatMemory)
	if stale || filing.cleared || (!filing.delivered && b.connectionStopped(reply.BusinessConnectionID)) {
		InfoLogger.Printf("[%s] reply for chat %v dropped: the history it answers was cleared", b.config.ID, reply.conv())
		return true
	}
	return false
}

// releaseFiling takes plan's reserved stamp off chatMemory, if it still
// holds it, taking chatMemoriesMu.
func (b *Bot) releaseFiling(chatMemory *ChatMemory, plan *filingPlan) {
	if !plan.reserved {
		return
	}
	b.chatMemoriesMu.Lock()
	defer b.chatMemoriesMu.Unlock()
	releaseFilingLocked(chatMemory, plan)
}

// releaseFilingLocked is releaseFiling for a caller holding chatMemoriesMu.
func releaseFilingLocked(chatMemory *ChatMemory, plan *filingPlan) {
	if !plan.reserved {
		return
	}
	plan.reserved = false
	if chatMemory.filings--; chatMemory.filings == 0 {
		chatMemory.filingStamp = time.Time{}
	}
}

// later is the later of a and b.
func later(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

// filedOutcome is what fileReply's second step made of a reply whose row
// its write stored (commitFiling), for the fix of that row after it
// (fixFiledRow).
type filedOutcome struct {
	drop, aside bool // a clear that landed between the steps wants the row gone, or aside
	answers     bool // the newest message it answers changed meanwhile
}

// commitFiling is fileReply's second step, under the memory lock again,
// once the reply's row is stored (or for one filed nowhere): a clear that
// landed since the first step wins, as if it had landed before it. Stale
// now (the memory replaced, the turn stopped), the reply is not filed
// (errStaleReply, and its row goes); newly wanted nowhere, or aside, it is
// so, what it answers still answered. Otherwise it goes into memory right
// after the last message at or below frontier, the user messages it covers
// are answered (StoodDownBy 0), and so is answeredThrough raised. It
// returns the database ids of the user messages the reply newly answers,
// read from memory as it is now.
func (b *Bot) commitFiling(chatMemory *ChatMemory, reply *Message, plan *filingPlan, frontier, covered, memoryGen uint64, turn *chatTurn) ([]uint, filedOutcome, error) {
	b.chatMemoriesMu.Lock()
	defer b.chatMemoriesMu.Unlock()
	releaseFilingLocked(chatMemory, plan)
	filing := b.filingOf(turn)
	if b.staleFiling(chatMemory, reply, memoryGen, filing) {
		return nil, filedOutcome{drop: reply.ID != 0}, errStaleReply
	}
	var outcome filedOutcome
	if filing.nowhere && !plan.nowhere {
		InfoLogger.Printf("[%s] reply for chat %v stored nowhere: a clear deleted what it read as it was filed", b.config.ID, reply.conv())
		outcome.drop = true
	} else if filing.aside && !plan.aside {
		outcome.aside = true
		reply.Aside = true
	}
	if _, ok := b.owedView(reply.conv(), *reply); reply.ID != 0 && !ok && !reply.Aside {
		// A deletion of the reply owed since its row was written (its
		// tombstone gone, or never laid): it is filed into no memory and
		// stays aside; what it answered is answered all the same.
		outcome.aside = true
		reply.Aside = true
	}
	before := chatMemory.answeredThrough.Load()
	byHand := b.contextStoodDown(turn)
	if answers := answersID(chatMemory.Messages, trimmedOf(chatMemory, filing.read), covered, before, byHand, filing.mediaSent); answers != reply.AnswersTelegramID {
		reply.AnswersTelegramID, outcome.answers = answers, !outcome.drop
	}
	// Every user message the reply covers, those answered before included
	// (markAnswered skips them): a media message joins with the sequence of
	// its ticket, which may be below messages answered while it waited.
	// A customer message the owner's hand reply answered only after the turn
	// read it is the bot's answered message now too: no deletion of that
	// hand reply brings it back. One the turn read as answered by hand
	// already is not: the reply did not answer it.
	var answered []uint
	for i, m := range chatMemory.Messages {
		if coversRow(m, covered, byHand) {
			answered = append(answered, m.ID)
			chatMemory.Messages[i].StoodDownBy = 0
		}
	}
	if !reply.Aside && !plan.nowhere && !outcome.drop {
		b.insertLocked(chatMemory, *reply, replyIndex(chatMemory, frontier))
	}
	if covered > before {
		chatMemory.answeredThrough.Store(covered)
	}
	return answered, outcome, nil
}

// settleFiledRow writes onto reply's row, stored aside, outside the memory
// lock, what commitFiling made of it: gone for good (and reply's id 0),
// or else live unless aside, answering the message it answers now, in one
// transaction with the answered marks of what it covers (answered). A
// write that fails leaves the row aside, out of every load, and is owed:
// the tidy tick writes it again. A crash after the aside row's write leaves
// a delivered reply out of the history, its questions marked answered: the
// reply is delivered but not filed. A crash, or a database that never
// recovers, before a drop leaves the aside row at rest: after a clear that
// landed between the steps it was built from cleared history, and for a
// /clear_hard it is not deleted for good; it never loads, and goes at
// retention or with a later clear.
func (b *Bot) settleFiledRow(reply *Message, outcome filedOutcome, answered []uint) {
	id, k := reply.ID, reply.conv()
	if id == 0 {
		return
	}
	if outcome.drop {
		reply.ID = 0
		if err := b.db.Unscoped().Delete(&Message{}, id).Error; err != nil {
			ErrorLogger.Printf("[%s] deleting reply row %d in chat %v, which a clear that landed as it was filed wants gone: %v", b.config.ID, id, k, err)
			b.owe(k, owedPurge, []uint{id}, owedWrite{})
			return
		}
		b.markErased()
		// The row's videos go with it.
		b.dropVideosOf([]uint{id}, "a clear wanted its row gone")
		return
	}
	w := owedWrite{fix: !reply.Aside || outcome.answers, aside: reply.Aside, answers: reply.AnswersTelegramID, marks: answered, reply: filedKey(*reply)}
	if err := b.settleRow(context.Background(), k, id, b.settleNow(k, id, w)); err != nil { // decided as its retry is
		ErrorLogger.Printf("[%s] settling reply row %d in chat %v: %v", b.config.ID, id, k, err)
		b.owe(k, owedSettle, []uint{id}, w)
	}
}

// settleRow writes w onto the reply row id of conversation k: whether it is
// aside and what it answers (when w.fix), and the answered marks of what it
// covers, in one transaction.
func (b *Bot) settleRow(ctx context.Context, k convKey, id uint, w owedWrite) error {
	if !w.fix && len(w.marks) == 0 {
		return nil
	}
	return b.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if w.fix {
			if err := tx.Model(&Message{}).Where("id = ?", id).
				Updates(map[string]any{"aside": w.aside, "answers_telegram_id": w.answers}).Error; err != nil {
				return err
			}
		}
		return b.markAnsweredIn(tx, k, w.marks)
	})
}

// answersID is the Telegram message id of the newest message a reply filed
// into messages answers (AnswersTelegramID): among the user messages up to
// covered that no reply answered before it (above before, answeredThrough as
// it was), none its turn held as answered by hand (byHand), in memory or
// among those its turn read unanswered that the window trimmed since
// (trimmed: trimmedOf), and a media turn's own message (mediaSent), which
// the window may have trimmed too; 0 when none knows its id.
func answersID(messages []Message, trimmed []readMessage, covered, before uint64, byHand map[uint]bool, mediaSent int) int {
	answers := func(seq uint64, id uint) bool { return seq > before && seq <= covered && !byHand[id] }
	newest := mediaSent
	for _, m := range messages {
		if m.IsUser && answers(m.Seq, m.ID) {
			newest = max(newest, newestSentID(m))
		}
	}
	for _, m := range trimmed {
		if answers(m.seq, m.id) {
			newest = max(newest, m.sent)
		}
	}
	return newest
}

// trimmedOf is what of read, the user messages a turn read unanswered, the
// window has trimmed out of chatMemory since: those no longer in it, at or
// below the newest it trimmed (trimmedThrough). One a deletion or a clear
// took out of memory is not among them, unless the window trimmed a later
// message after it. The caller holds chatMemoriesMu.
func trimmedOf(chatMemory *ChatMemory, read []readMessage) []readMessage {
	var trimmed []readMessage
	for _, m := range read {
		if m.seq <= chatMemory.trimmedThrough && !slices.ContainsFunc(chatMemory.Messages, func(held Message) bool { return held.ID == m.id }) {
			trimmed = append(trimmed, m)
		}
	}
	return trimmed
}

// readMessage is a user message a turn read unanswered (readUnanswered): its
// memory sequence, its row id, its newest Telegram message (newestSentID)
// and its sender: what a clear or a deletion that runs while the turn waits
// judges it by once the window trimmed it out of memory
// (stopForRemovalLocked).
type readMessage struct {
	seq  uint64
	id   uint
	sent int
	user int64
}

// replyFiling is what fileReply reads of a turn: whether a clear stopped it
// (cancelClear, not its connection's disable) or wants its reply aside
// (replyAside) or nowhere (replyNowhere), whether any of its reply went out
// (delivered), a media turn's own message (mediaSent), and the user messages
// it read unanswered (read: readUnanswered).
type replyFiling struct {
	cleared, aside, nowhere, delivered bool
	mediaSent                          int
	read                               []readMessage
}

// filingOf reads turn's replyFiling under turnsMu; none for a nil turn.
// fileReply calls it holding chatMemoriesMu, the order the clears set the
// flags in, so no clear can land between the check and the filing.
func (b *Bot) filingOf(turn *chatTurn) replyFiling {
	if turn == nil {
		return replyFiling{}
	}
	b.turnsMu.Lock()
	defer b.turnsMu.Unlock()
	return replyFiling{
		cleared:   turn.reason == cancelClear && (!turn.disabled || turn.sentText == ""),
		aside:     turn.replyAside,
		nowhere:   turn.replyNowhere,
		delivered: turn.sentText != "",
		mediaSent: turn.mediaSent,
		read:      turn.readUnanswered,
	}
}

// replyStamp is the timestamp for a reply going in at index at of messages:
// a microsecond after the latest message before its slot, kept before the
// earliest message after it (halfway, when they are a microsecond or less
// apart); at the end, now, or after the latest message if the clock has not
// passed it; at the front, a microsecond before the first. Messages join with
// increasing stamps (joinConversation), so the slot always has room.
func (b *Bot) replyStamp(messages []Message, at int) time.Time {
	if at == len(messages) {
		return b.stampAfter(latestTimestamp(messages))
	}
	next := messages[at].Timestamp
	for _, m := range messages[at:] {
		if m.Timestamp.Before(next) {
			next = m.Timestamp
		}
	}
	if at == 0 {
		return wallUTC(next.Add(-time.Microsecond))
	}
	latest := latestTimestamp(messages[:at])
	if stamp := latest.Add(time.Microsecond); stamp.Before(next) {
		return wallUTC(stamp)
	}
	return wallUTC(latest.Add(next.Sub(latest) / 2))
}

// stampAt is the timestamp for a message going in at index at of
// chatMemory (replyStamp): at the end, after a reply's stamp reserved while
// its row is stored (filingStamp, fileReply), too, so a message joining
// before that reply is inserted still sorts after it on a reload. The
// caller holds chatMemoriesMu.
func (b *Bot) stampAt(chatMemory *ChatMemory, at int) time.Time {
	if at == len(chatMemory.Messages) && chatMemory.filings > 0 {
		return b.stampAfter(later(latestTimestamp(chatMemory.Messages), chatMemory.filingStamp))
	}
	return b.replyStamp(chatMemory.Messages, at)
}

// replyIndex is where a reply to a context that ended at frontier goes: right
// after the last message at or below it; at the end for frontier 0; at the
// front, to be trimmed at once, when the window has moved past it.
func replyIndex(chatMemory *ChatMemory, frontier uint64) int {
	if frontier == 0 {
		return len(chatMemory.Messages)
	}
	for i := len(chatMemory.Messages) - 1; i >= 0; i-- {
		if chatMemory.Messages[i].Seq <= frontier {
			return i + 1
		}
	}
	return 0
}

// snapshotForTurn builds the model context for turn and records on it what
// that context covers, all read under one lock so they cannot disagree: the
// newest answerable user message, which lets a later flush tell whether the
// turn answers it, and the newest message of any kind, where the turn's reply
// goes (fileReply).
//
// unanswered reports whether the context holds a user message no reply
// covers yet. A /clear of one sender's messages can take away all a turn was
// for before it reads memory; that turn then ends silently.
func (b *Bot) snapshotForTurn(turn *chatTurn, chatMemory *ChatMemory) (contextMessages []anthropic.BetaMessageParam, unanswered bool) {
	messages, unanswered := b.readForTurn(turn, chatMemory)
	return b.buildContextMessages(messages), unanswered
}

// readForTurn copies chatMemory's messages and records on turn what they
// cover, in one step under the memory lock, taking turnsMu inside it, the
// established order: a clear, which applies itself to the turn under the
// memory lock, lands before the copy, which then lacks its messages, or after
// the record, which it then sees. The context is built from
// the copy outside the lock. The copy ends with the newest user message, as
// every request must: what follows it is a business owner's message
// (recordOwnerMessage), or a customer message that owner answered by
// hand, handled late, which came after what the turn answers, and stays
// after its reply, as a message that lands while the turn runs does; or a
// user's message with nothing left to show the model (its picture's upload
// died, and it has no caption, or had it taken away).
func (b *Bot) readForTurn(turn *chatTurn, chatMemory *ChatMemory) (messages []Message, unanswered bool) {
	b.snapshotStarting(turn)
	defer b.snapshotTaken(turn) // once the lock below is released
	b.chatMemoriesMu.RLock()
	defer b.chatMemoriesMu.RUnlock()
	end := len(chatMemory.Messages)
	for end > 0 {
		last := chatMemory.Messages[end-1]
		if !ownerSide(last) && !stoodDown(last) && (!last.IsUser || len(contentBlocksForMessage(last)) > 0) {
			break
		}
		end--
	}
	messages = slices.Clone(chatMemory.Messages[:end])
	var frontier uint64
	for _, m := range messages {
		frontier = max(frontier, m.Seq)
	}
	b.markContext(turn, messages, frontier, chatMemory.generation, chatMemory.answeredThrough.Load())
	return messages, newestAnswerableSeq(messages) > chatMemory.answeredThrough.Load()
}

// snapshotStarting runs the beforeSnapshot seam, if set, for turn.
func (b *Bot) snapshotStarting(turn *chatTurn) {
	if hook := b.beforeSnapshot.Load(); hook != nil {
		(*hook)(turn)
	}
}

// snapshotTaken runs the afterSnapshot seam, if set, for turn.
func (b *Bot) snapshotTaken(turn *chatTurn) {
	if hook := b.afterSnapshot.Load(); hook != nil {
		(*hook)(turn)
	}
}

// newestAnswerableSeq is the highest sequence among the answerable user
// messages, or 0. The caller holds chatMemoriesMu.
func newestAnswerableSeq(messages []Message) uint64 {
	var newest uint64
	for _, msg := range messages {
		if answerable(msg) {
			newest = max(newest, msg.Seq)
		}
	}
	return newest
}

// newestAnswerableSeqInChat is what a text flush for the conversation wants
// answered.
func (b *Bot) newestAnswerableSeqInChat(k convKey) uint64 {
	want, _ := b.flushWant(k)
	return want
}

// flushWant is what a text flush for the conversation wants answered, and
// the generation of the memory it read that from. A flush that reaches a
// turn in another generation (/clear replaced the memory meanwhile) is
// dropped.
func (b *Bot) flushWant(k convKey) (wantSeq, memoryGen uint64) {
	chatMemory := b.getOrCreateChatMemory(k)
	b.chatMemoriesMu.RLock()
	defer b.chatMemoriesMu.RUnlock()
	return newestAnswerableSeq(chatMemory.Messages), chatMemory.generation
}

// currentGeneration is the generation of the conversation's memory.
func (b *Bot) currentGeneration(k convKey) uint64 {
	_, gen := b.flushWant(k)
	return gen
}

// beginClear empties conversation k for /clear or /clear_hard, in one
// step under the memory lock: it records the highest message id as the
// clear's cutoff, swaps in an empty memory with a fresh generation (a swap,
// not a delete, so no reload before the rows are gone can bring them back),
// cancels its running turn for good (cancelClear), and drops its waiting
// batch: otherwise its quiet window would end moments later
// and answer the very messages being deleted (the openclaw/openclaw#51046
// failure mode, with a privacy cost), while a batch of a message sent after
// this step is kept. It takes the locks in the established order,
// chatMemoriesMu, then turnsMu, then intakeBuffersMu. The caller then
// deletes the scope's rows up to the cutoff.
//
// A reply filed into the old memory before this step has an id at or below
// the cutoff and is deleted with the rest; one filed after finds its memory
// replaced and is neither stored nor sent (fileReply). A message stored
// before it never joins the new memory (joinConversation).
func (b *Bot) beginClear(k convKey) (uint, error) {
	return b.beginClearWhere(func(convKey) bool { return false }, k, clearMark{})
}

// beginClearWhere is beginClear for several conversations in one step: k and
// every loaded one match accepts (the topics of a private chat, for an
// admin's clear of it), with one cutoff. mark is the /clear command sent in
// k, if it was (siblingCleared): then nothing sent after it goes, by
// Telegram's message ids (clearReach), however late it is handled. A
// memory that holds such a message is not swapped but cleared in place
// (clearInPlaceLocked); in a swapped one, a media turn whose message, sent
// after the clear, has not joined yet goes on, and its message joins the new
// memory.
func (b *Bot) beginClearWhere(match func(convKey) bool, k convKey, mark clearMark) (uint, error) {
	cutoff, release, err := b.beginClearHolding(match, k, mark)
	if err == nil {
		release(true)
	}
	return cutoff, err
}

// beginClearHolding is beginClearWhere holding the conversations it clears
// in flight (hold) until its caller, its rows deleted, releases them
// (release): one whose delete failed (deleted false) keeps its clear for
// the process's life (clearFailed), and is never unloaded, as the rows it
// meant to delete are still there.
func (b *Bot) beginClearHolding(match func(convKey) bool, k convKey, mark clearMark) (uint, func(deleted bool), error) {
	if mark.msgID != 0 {
		b.getOrCreateChatMemory(k) // what was sent after it stays in memory: loaded first, after a restart too
	}
	b.chatMemoriesMu.Lock()
	defer b.chatMemoriesMu.Unlock()
	cutoff, err := b.clearCutoff()
	if err != nil {
		return 0, nil, err
	}
	now := b.monotonic()
	sent := clearReach{through: cutoff, msgID: mark.msgID}
	// The sent-after test is not only a choice of path. With nothing in
	// memory sent after the clear, clearing in place would take every
	// message too, but would treat the running turn as a clear of one
	// sender's messages does (stopForRemovalLocked): a media turn whose
	// answer is on screen, its message cleared, would finish, filed
	// nowhere, where the swap stops it, its answer cut short.
	if old := b.chatMemories[k]; old != nil && mark.msgID != 0 &&
		slices.ContainsFunc(old.Messages, func(m Message) bool { return sentAfter(m, mark.msgID) }) {
		b.clearInPlaceLocked(k, old, sent, mark)
		return cutoff, b.clearHoldLocked([]convKey{k}), nil
	}
	keys := []convKey{k}
	for loaded := range b.chatMemories {
		if loaded != k && match(loaded) {
			keys = append(keys, loaded)
		}
	}
	// A matching conversation unloaded with its clears kept has them
	// raised to this clear's cutoff, as a loaded one's memory is replaced,
	// and is held as it is: a failed delete keeps its clears for the
	// process's life.
	var raised []convKey
	for unloaded, kept := range b.keptClears {
		if unloaded != k && match(unloaded) {
			kept.clearedThrough, kept.at = max(kept.clearedThrough, cutoff), now
			if mark.hard {
				kept.clearedHard = max(kept.clearedHard, cutoff)
			}
			raised = append(raised, unloaded)
		}
	}
	for _, key := range keys {
		b.memoryGen++
		fresh := &ChatMemory{
			Messages: []Message{}, Size: b.memorySize * 2, generation: b.memoryGen, clearedThrough: cutoff, clearedAt: now,
		}
		fresh.lastUsed.Store(int64(now))
		// The clears of the memory it replaces, loaded or kept while it is
		// unloaded, still cover their siblings handled later.
		old := b.chatMemories[key]
		if kept := b.keptClearsLocked(key, now); old == nil && kept != nil {
			old = &ChatMemory{}
			kept.restore(old)
			delete(b.keptClears, key)
		}
		if old != nil {
			fresh.clearedBefore, fresh.userClearedBefore = old.clearedBefore, old.userClearedBefore
			fresh.clearedHard = old.clearedHard // what a /clear_hard reached of it still goes for good
		}
		if key == k && mark.msgID != 0 {
			// A message sent after the clear, still on its way, joins:
			// only the cutoffs of clears sent elsewhere hold for every row.
			fresh.clearedThrough, fresh.sentClear = 0, sent
			if old != nil {
				fresh.clearedThrough = old.clearedThrough
			}
		} else if mark.hard {
			fresh.clearedHard = max(fresh.clearedHard, cutoff)
		}
		b.chatMemories[key] = fresh
	}
	release := b.clearHoldLocked(append(slices.Clone(keys), raised...))
	if everyTopic(match, k) {
		// Every topic of the chat, never loaded ones too, by one cutoff: a
		// topic that loads before the delete is done loads none of the
		// rows it deletes, nor, once the delete failed, ever.
		whole := chatConn{conn: k.businessConnectionID, chatID: k.chatID}
		if b.chatClears == nil {
			b.chatClears = make(map[chatConn]heldCutoff)
		}
		prev := b.chatClears[whole]
		b.chatClears[whole] = heldCutoff{cutoff: max(cutoff, prev.cutoff), at: now, failed: prev.failed, hard: prev.hardFor(cutoff, mark.hard)}
		held := release
		release = func(deleted bool) {
			if !deleted {
				b.chatClearFailed(whole)
			}
			held(deleted)
		}
	}
	b.chatMemories[k].clearedBefore = b.chatMemories[k].clearedBefore.with(mark)
	b.turnsMu.Lock()
	defer b.turnsMu.Unlock()
	for _, key := range keys {
		if running, exists := b.turns[key]; exists {
			if key == k && joinsAfterClear(running, mark) {
				continue
			}
			running.reason = cancelClear
			running.rerun, running.rerunWant, running.rerunFirst = nil, 0, 0
			running.cancel()
		}
	}
	b.intakeBuffersMu.Lock()
	defer b.intakeBuffersMu.Unlock()
	for _, k := range keys {
		if pending := b.removeIntakeLocked(k); pending != nil {
			InfoLogger.Printf("[%s] discarded %d buffered message(s) for chat %v on history clear",
				b.config.ID, pending.count, k)
		}
	}
	return cutoff, release, nil
}

// clearHoldLocked holds the conversations of keys, which a clear just
// emptied, in flight until the clear's rows are deleted, and returns their
// release: deleted false marks their clears failed (clearFailed), loaded
// or kept. The caller holds chatMemoriesMu.
func (b *Bot) clearHoldLocked(keys []convKey) func(deleted bool) {
	releases := make([]func(), 0, len(keys))
	for _, key := range keys {
		releases = append(releases, b.hold(key))
	}
	return func(deleted bool) {
		if !deleted {
			b.markClearsFailed(keys)
		}
		for _, release := range releases {
			release()
		}
	}
}

// chatClearFailed notes that the delete of an admin's clear of chat whole
// failed: its cutoff is kept for the process's life.
func (b *Bot) chatClearFailed(whole chatConn) {
	b.chatMemoriesMu.Lock()
	defer b.chatMemoriesMu.Unlock()
	if c, ok := b.chatClears[whole]; ok {
		c.failed = true
		b.chatClears[whole] = c
	}
}

// markClearsFailed notes that the delete of a clear of the conversations
// of keys failed: their clears are kept, and their memories loaded, for the
// process's life (clearFailed), as the rows they meant to delete are still
// there.
func (b *Bot) markClearsFailed(keys []convKey) {
	b.chatMemoriesMu.Lock()
	defer b.chatMemoriesMu.Unlock()
	for _, key := range keys {
		if mem := b.chatMemories[key]; mem != nil {
			mem.clearFailed = true
		} else if kept := b.keptClears[key]; kept != nil {
			kept.failed = true
		}
	}
}

// joinsAfterClear reports whether running is a media turn whose message was
// sent after the clear mark and has not joined yet: the clear does not stop
// it. Its message joins the memory the clear swapped in, which it then
// reads. The caller holds turnsMu.
func joinsAfterClear(running *chatTurn, mark clearMark) bool {
	return mark.msgID != 0 && running.mediaSeq != 0 && running.frontierSeq == 0 && running.mediaSent > mark.msgID
}

// clearInPlaceLocked is beginClearWhere's step for a memory that holds a
// message sent after the clear: what the clear reaches (sent) leaves
// the memory, and never joins it again (sentClear), while the memory, its
// generation and its turn go on with what was sent after the clear. The
// turn and the batch are dealt with as for a clear of one sender's messages
// (stopForRemovalLocked), everyone's messages the clear's: a turn that
// answers only messages it deletes ends silently; one that also answers a
// message sent after it, or read anything it deletes, restarts without it,
// having shown nothing, or, committed, finishes with its reply set aside;
// one that read only what was sent after it goes on as it was; a batch it
// leaves no message of is dropped. A committed turn's reply it would set
// aside is filed nowhere, not even aside: nothing written from what it
// deletes is kept. The caller holds chatMemoriesMu.
func (b *Bot) clearInPlaceLocked(k convKey, mem *ChatMemory, sent clearReach, mark clearMark) {
	mem.sentClear, mem.clearedAt = sent, b.monotonic()
	mem.clearedBefore = mem.clearedBefore.with(mark)
	b.stopForRemovalLocked(k, mem, removal{
		theirs:   func(m Message) bool { return m.IsUser && sent.reaches(m) },
		recorded: sent.reachesRead,
		touched:  sent.reaches,
		media:    sent.reachesMedia,
		batch:    func(p *pendingIntake) bool { return sent.leavesNoneOf(mem, p) },
		nowhere:  true,
	})
	mem.Messages = slices.DeleteFunc(mem.Messages, sent.reaches)
}

// clearCutoff is the highest message id stored so far, deleted or not: a
// clear that starts now deletes its scope's rows up to it. The caller holds
// chatMemoriesMu.
func (b *Bot) clearCutoff() (uint, error) {
	var cutoff uint
	if err := b.db.Unscoped().Model(&Message{}).Select("COALESCE(MAX(id), 0)").Scan(&cutoff).Error; err != nil {
		return 0, fmt.Errorf("reading the clear's cutoff: %w", err)
	}
	return cutoff, nil
}

// userClear is the scope of a clear of one user's own messages: one
// conversation (conv, an own /clear), every conversation with one chat ID
// (an admin's /clear <user_id> <chat_id>: each Business connection's and
// each topic's), or every conversation (an admin's /clear <user_id>, chatID
// 0).
type userClear struct {
	userID int64
	conv   *convKey
	chatID int64
	// mark is the own /clear command sent in conv, if it was
	// (siblingCleared).
	mark clearMark
	// sentIn is an admin's form's command: in the conversations of the chat
	// it was sent in, nothing of the user's sent after it goes, and
	// what they sent before it, handled after it, goes, by its mark there
	// and its clear held bot-wide.
	sentIn clearSent
	// hard is whether it deletes for good (/clear_hard), which its clear
	// held bot-wide says (heldClear.hard, deletedHard).
	hard bool
}

// covers reports whether the clear reaches conversation k.
func (c userClear) covers(k convKey) bool {
	switch {
	case c.conv != nil:
		return k == *c.conv
	case c.chatID != 0:
		return k.chatID == c.chatID
	default:
		return true
	}
}

// rows is the database scope of the user's rows the clear deletes. The chat
// and all-chats forms name no connection: they reach rows stored before rows
// carried one, too.
func (c userClear) rows(b *Bot) (string, []any) {
	switch {
	case c.conv != nil:
		scope, args := b.convScope(*c.conv)
		return scope + " AND user_id = ?", append(args, c.userID)
	case c.chatID != 0:
		return "bot_id = ? AND chat_id = ? AND user_id = ?", []any{b.botID, c.chatID, c.userID}
	default:
		return "bot_id = ? AND user_id = ?", []any{b.botID, c.userID}
	}
}

// beginUserClear takes the user's own messages out of every conversation in
// memory the clear covers, for a /clear of only their messages, in one step
// under the memory lock: it records the highest message id as that clear's
// cutoff, and removes their messages from memory. The cutoff stays in force
// (deletedByClear): a message of theirs stored before it never joins
// (joinConversation), not even for the moment its row's write takes, and
// none loads into a memory first loaded later (getOrCreateChatMemory). Each
// memory, its generation and its turn stay: the conversation goes on for
// everyone else. The caller then deletes the sender's rows up to the cutoff.
//
// An own clear's cutoff is kept with its conversation's memory
// (ChatMemory.userCutoffs), the newest per sender, which is loaded first for
// that; an admin's is held bot-wide, beside the others held for the same
// user and chat ID (chatCutoffs) or the same user in every chat
// (allChatsCutoffs), as it also covers conversations not loaded yet, with
// its command (c.sentIn): in the chat it was sent in, it leaves what the
// user sent after it, and, as an own clear does there, takes what
// they sent before it though it is handled after it: by its mark in each
// conversation of that chat in memory (userClearedBefore, siblingCleared),
// and by its held clear in one not in memory, as it is stored
// (heldSiblingLocked) or at its join or load (clearSent.before). A failed
// delete leaves nothing to undo: the rows it missed stay out of memory.
func (b *Bot) beginUserClear(c userClear) (uint, error) {
	if c.conv != nil {
		b.getOrCreateChatMemory(*c.conv)
	}
	b.chatMemoriesMu.Lock()
	defer b.chatMemoriesMu.Unlock()
	cutoff, err := b.clearCutoff()
	if err != nil {
		return 0, err
	}
	now := b.monotonic()
	held := heldClear{cutoff: cutoff, low: cutoff, sent: c.sentIn, hard: c.hard, at: now}
	var merged bool
	switch {
	case c.conv != nil:
	case c.chatID != 0:
		if b.chatCutoffs == nil {
			b.chatCutoffs = make(map[chatUser]heldClears)
		}
		cu := chatUser{chatID: c.chatID, userID: c.userID}
		b.chatCutoffs[cu], merged = b.chatCutoffs[cu].with(held, now)
	default:
		if b.allChatsCutoffs == nil {
			b.allChatsCutoffs = make(map[int64]heldClears)
		}
		b.allChatsCutoffs[c.userID], merged = b.allChatsCutoffs[c.userID].with(held, now)
	}
	if merged {
		InfoLogger.Printf("[%s] more than %d clears of user %d's messages held for chat %d (0: every chat): two merged into one, which may also refuse a message sent after one of their commands",
			b.config.ID, maxHeldClears, c.userID, c.chatID)
	}
	for k, chatMemory := range b.chatMemories {
		if !c.covers(k) {
			continue
		}
		reach, mark := clearReach{through: cutoff}, c.mark // an own clear's command, sent in conv
		if c.sentIn.in(k) {
			// An admin's form, in the chat it was sent in, as an own clear
			// there: nothing of theirs sent after it goes, and
			// what they sent before it that is handled after it goes as it
			// deleted the rest (its mark: siblingCleared).
			reach.msgID, mark = c.sentIn.msgID, clearMark{msgID: c.sentIn.msgID, hard: c.hard}
			chatMemory.clearedAt = now
		}
		if c.conv != nil {
			reach.msgID = c.mark.msgID // nothing of theirs sent after it goes
			if chatMemory.userCutoffs == nil {
				chatMemory.userCutoffs = make(map[int64]clearReach)
			}
			chatMemory.userCutoffs[c.userID], chatMemory.clearedAt = reach, now
		}
		if mark.msgID != 0 {
			if chatMemory.userClearedBefore == nil {
				chatMemory.userClearedBefore = make(map[int64]clearMarks)
			}
			chatMemory.userClearedBefore[c.userID] = chatMemory.userClearedBefore[c.userID].with(mark)
		}
		budgeted := c.conv != nil && c.conv.businessConnectionID != "" // an own clear in a Business chat
		b.stopForRemovalLocked(k, chatMemory, userClearRemoval(chatMemory, c.userID, reach, budgeted))
		chatMemory.Messages = slices.DeleteFunc(chatMemory.Messages, func(m Message) bool {
			return m.UserID == c.userID && reach.reaches(m)
		})
	}
	return cutoff, nil
}

// removal is what a clear of one sender's messages, or a deletion, takes out
// of a conversation, as stopForRemovalLocked applies it to the turn and the
// batch that hold it:
//
//   - theirs: a user message it takes out;
//   - recorded: whether it takes out a user message the running turn read
//     unanswered that the window trimmed out of memory since (trimmedOf),
//     judged by what the turn recorded of it (readMessage: its row, its
//     newest Telegram message and its sender); nil for none: those
//     messages then count neither as taken nor as left (every removal
//     stopForRemovalLocked applies sets it);
//   - touched: a message it changes (an album that loses a photo), or a
//     message it takes out that the turn may not answer (the bot's reply,
//     the owner's message, a user message already answered): a turn that
//     read it must not keep what it wrote from it, though nothing it
//     answers need be gone; nil for none;
//   - media: whether a media turn's own message is one it takes out, by the
//     sender and row the turn recorded at its admission;
//   - batch: whether a waiting batch holds only messages it takes out;
//   - nowhere: a reply it sets aside is filed nowhere instead (replyNowhere:
//     a clear of the whole conversation sent in it).
//   - budgeted: its restarts are bounded (takeRestart): a deletion's,
//     or a clear's of one sender's messages sent in a Business chat (an own
//     /clear there; beginUserClear).
type removal struct {
	theirs   func(Message) bool
	recorded func(readMessage) bool
	touched  func(Message) bool
	media    func(*chatTurn) bool
	batch    func(*pendingIntake) bool
	nowhere  bool
	budgeted bool
}

// userClearFailed notes that the delete of clear c, whose cutoff is
// cutoff, failed: its cutoff is kept for the process's life, on its
// conversation's memory (clearFailed) or bot-wide, where its own held clear
// (or the one it was merged into) is marked failed, as the rows it meant to
// delete are still there; the other clears held there stay as they are.
func (b *Bot) userClearFailed(c userClear, cutoff uint) {
	if c.conv != nil {
		b.markClearsFailed([]convKey{*c.conv})
		return
	}
	b.chatMemoriesMu.Lock()
	defer b.chatMemoriesMu.Unlock()
	if c.chatID != 0 {
		b.chatCutoffs[chatUser{chatID: c.chatID, userID: c.userID}].fail(cutoff, c.hard)
		return
	}
	b.allChatsCutoffs[c.userID].fail(cutoff, c.hard)
}

// userClearRemoval is the removal from mem of a clear of userID's messages
// that reaches reach: every message of theirs it reaches is one it takes out
// (theirs, when unanswered) and touches (answered too), so a turn that read
// one restarts without it or, committed, finishes with its reply set aside,
// as for a whole clear or a deletion; a waiting batch of theirs goes
// only if the clear leaves none of its messages (one sent after it stays).
// budgeted is whether its restarts are bounded: an own clear's in a
// Business chat.
func userClearRemoval(mem *ChatMemory, userID int64, reach clearReach, budgeted bool) removal {
	mine := func(m Message) bool { return m.UserID == userID && reach.reaches(m) }
	return removal{
		theirs:   mine,
		recorded: func(m readMessage) bool { return m.user == userID && reach.reachesRead(m) },
		touched:  mine,
		media:    func(running *chatTurn) bool { return running.mediaFrom == userID && reach.reachesMedia(running) },
		batch: func(p *pendingIntake) bool {
			return !p.mixed && p.from.userID == userID && reach.leavesNoneOf(mem, p)
		},
		budgeted: budgeted,
	}
}

// stopForRemovalLocked applies removal r to conversation k's running turn
// and waiting batch, in the removal's one step, before its messages leave
// memory:
//
//   - a turn whose unanswered messages are all r's ends silently
//     (cancelClear);
//   - a media turn whose own media message is r's ends silently too, the
//     others' messages it covered collected behind it, or, having shown part
//     of its answer, finishes with its reply stored aside
//     (stopMediaForRemovalLocked);
//   - one that also answers others, or that read a message r touches,
//     restarts if it has shown nothing (a text turn), reading memory again
//     without r's messages, or, committed, goes on with its reply stored
//     aside (replyAside);
//   - work collected behind the turn, and a waiting batch, that hold only
//     r's messages are dropped. Mixed work stays, and reads memory without
//     them.
//
// What the turn answers is the user messages it read unanswered: those
// memory holds, and those the window trimmed out of it since, which r
// judges by what the turn recorded of them (r.recorded, trimmedOf),
// counted as memory's are (senders). readTouched reads memory alone.
//
// The caller holds chatMemoriesMu; it takes turnsMu, then intakeBuffersMu.
func (b *Bot) stopForRemovalLocked(k convKey, chatMemory *ChatMemory, r removal) {
	answered := chatMemory.answeredThrough.Load()
	// senders reports whether the user messages from to to not answered
	// yet, memory's and those of trimmed, are r's (theirs) or not (others).
	senders := func(from, to uint64, trimmed []readMessage) (theirs, others bool) {
		count := func(seq uint64, taken bool) {
			switch {
			case seq <= answered || seq < from || seq > to:
			case taken:
				theirs = true
			default:
				others = true
			}
		}
		for _, m := range chatMemory.Messages {
			if m.IsUser {
				count(m.Seq, r.theirs(m))
			}
		}
		for _, m := range trimmed {
			count(m.seq, r.recorded(m))
		}
		return theirs, others
	}
	// readTouched reports whether the turn's context held a message r
	// touches: one at or below the newest message it read.
	readTouched := func(running *chatTurn) bool {
		return r.touched != nil && running.frontierSeq != 0 && slices.ContainsFunc(chatMemory.Messages, func(m Message) bool {
			return m.Seq <= running.frontierSeq && r.touched(m)
		})
	}
	b.turnsMu.Lock()
	defer b.turnsMu.Unlock()
	running := b.turns[k]
	var trimmed []readMessage // the running turn's recorded messages the window trimmed
	if running != nil && r.recorded != nil {
		trimmed = trimmedOf(chatMemory, running.readUnanswered)
	}
	if running != nil && running.disabled {
		theirs, others := senders(0, running.coveredSeq, trimmed)
		disabledForRemovalLocked(running, r, theirs, others, readTouched(running))
	} else if running != nil && running.reason != cancelClear {
		if running.rerun != nil {
			// A rerun reads memory again: what it would answer is there.
			if theirs, others := senders(running.rerunFirst, running.rerunWant, nil); theirs && !others {
				running.rerun, running.rerunWant, running.rerunFirst = nil, 0, 0
			}
		}
		theirs, others := senders(0, running.coveredSeq, trimmed)
		switch touched := readTouched(running); {
		case b.stopMediaForRemovalLocked(chatMemory, running, r):
		case !theirs && !touched:
		case theirs && !others:
			InfoLogger.Printf("[%s] turn %d for chat %v stopped: it answers only cleared messages", b.config.ID, running.seq, k)
			running.reason, running.coveredSeq = cancelClear, 0 // it answers nothing now
			running.cancel()
		case !running.committed && running.req.ctx != nil:
			b.restartForRemovalLocked(k, running, r)
		default:
			setAside(running, r)
		}
	}
	b.intakeBuffersMu.Lock()
	defer b.intakeBuffersMu.Unlock()
	if pending := b.intakeBuffers[k]; pending != nil && r.batch(pending) {
		b.removeIntakeLocked(k)
	}
}

// restartForRemovalLocked restarts running, which has shown nothing,
// without what removal r takes, reading memory again: at once, or, for a
// budgeted removal (a deletion's, or an own clear's in a Business chat)
// past its restart budget, cancelled all the same, before r's messages
// leave memory, its rerun deferred until the budget gives a token again
// (deferRestart). A turn already restarting costs no token. The caller holds
// chatMemoriesMu, then turnsMu.
func (b *Bot) restartForRemovalLocked(k convKey, running *chatTurn, r removal) {
	delay, now := time.Duration(0), true
	if r.budgeted && running.reason != cancelRestart {
		delay, now = b.takeRestart(k)
	}
	if now {
		InfoLogger.Printf("[%s] turn %d for chat %v restarting without cleared messages", b.config.ID, running.seq, k)
	} else {
		InfoLogger.Printf("[%s] turn %d for chat %v stopped without the deleted or cleared messages: past its restart budget, it reruns in %v",
			b.config.ID, running.seq, k, delay.Round(time.Second))
		running.deferred, running.restartDelay = true, max(running.restartDelay, delay)
	}
	if running.rerun == nil {
		req := running.req
		running.rerun, running.rerunWant = &req, running.coveredSeq
	}
	running.rerunFirst = earliest(running.rerunFirst, running.firstSeq)
	running.reason = cancelRestart
	running.cancel()
}

// disabledForRemovalLocked applies removal r to running, a turn its
// connection's disable stopped, which still files what of its reply went
// out, as stopForRemovalLocked would to a committed turn, but starts
// nothing: one that answers only what r takes (theirs, not others) files
// nothing (no longer disabled, it is a turn a clear stopped); one that also
// answers others, or read a message r touches, or whose own media message r
// takes, files its reply aside or nowhere (setAside). The caller holds
// turnsMu.
func disabledForRemovalLocked(running *chatTurn, r removal, theirs, others, touched bool) {
	switch {
	case theirs && !others:
		running.disabled = false
	case theirs || touched || (running.mediaSeq != 0 && r.media(running)):
		setAside(running, r)
	}
}

// stopMediaForRemovalLocked applies removal r to running when it is a media
// turn answering one of r's messages, its own media message, whatever
// answeredThrough says (a media message joins with its ticket, which can be
// below it): having shown nothing, the turn ends silently, and the other
// senders' unanswered messages before its media message, which it would have
// covered, are collected behind it, to be answered by a text turn; having
// shown part of its answer, or begun filing its reply (shown), it finishes,
// its reply stored aside (replyAside). The media message is known by the
// sender and row the turn recorded at its admission, not looked up in
// memory: once the turn read it, later messages can trim it out of the
// window. It reports whether running was such a turn. The caller holds
// chatMemoriesMu, then turnsMu.
func (b *Bot) stopMediaForRemovalLocked(chatMemory *ChatMemory, running *chatTurn, r removal) bool {
	theirs := r.theirs
	if running.mediaSeq == 0 || !r.media(running) {
		return false
	}
	// What the turn reads: the messages before its own (its snapshot may not
	// be recorded yet). Once the window trimmed its message, every message
	// before it went first; before it joined, those with an earlier sequence.
	before := chatMemory.Messages
	if at := slices.IndexFunc(chatMemory.Messages, func(m Message) bool { return m.Seq == running.mediaSeq }); at >= 0 {
		before = chatMemory.Messages[:at]
	} else {
		before = slices.DeleteFunc(slices.Clone(before), func(m Message) bool { return m.Seq > running.mediaSeq })
	}
	if running.shown {
		setAside(running, r)
		return true
	}
	InfoLogger.Printf("[%s] media turn %d for chat %v stopped: its message was cleared", b.config.ID, running.seq, running.conv)
	answered := chatMemory.answeredThrough.Load()
	var first, want uint64
	var oldest Message
	for _, m := range before {
		if answerable(m) && !theirs(m) && m.Seq > answered {
			if first == 0 || m.Seq < first {
				oldest = m
			}
			first, want = earliest(first, m.Seq), max(want, m.Seq)
		}
	}
	if want != 0 {
		// The rerun answers others' messages in the media turn's place: its
		// conversation and reply target are the media turn's, and its sender
		// is the oldest message's it answers, as far as a stored message
		// tells it.
		req := running.req
		req.userID, req.username, req.messageTime = oldest.UserID, oldest.Username, int(oldest.Timestamp.Unix())
		collectLocked(running, &req, want, first)
	}
	running.reason, running.coveredSeq = cancelClear, 0 // it answers nothing now
	running.cancel()
	return true
}

// setAside has running, committed, finish with its reply set aside
// (replyAside), or, for a removal r that wants it, filed nowhere
// (replyNowhere). The caller holds turnsMu.
func setAside(running *chatTurn, r removal) {
	running.replyAside = true
	running.replyNowhere = running.replyNowhere || r.nowhere
}

// replyIsStale reports whether turn read a memory /clear has since replaced,
// so whatever it would send answers a history that is gone.
func (b *Bot) replyIsStale(turn *chatTurn) bool {
	_, _, memoryGen := b.contextEnd(turn)
	return memoryGen != 0 && memoryGen != b.currentGeneration(turn.conv)
}

// buildContextMessages converts memory messages, a copy taken under
// chatMemoriesMu, into API messages. A message whose uploads have expired,
// or will within uploadExpiryMargin, is sent without them, a note standing
// in for each image, as a self-healed one is (replaceDeadImage), and they
// leave its row and memory (forgetExpiredUploads): the Files API has
// dropped them, or will before the request is read, and an album of more
// of them than the self-heal retries would fail the turn. A reply's record
// of frame lookups goes right before it, as a role:"system" message
// (appendReply), wherever the reply stands: the request places it once its
// model is known (placeRecords), so these messages are sent only
// through getAnthropicResponse.
func (b *Bot) buildContextMessages(messages []Message) []anthropic.BetaMessageParam {
	InfoLogger.Printf("Chat memory contains %d messages", len(messages))
	if b.config.DebugScreening {
		for i, msg := range messages {
			InfoLogger.Printf("Message %d: IsUser=%v, Text=%q Images=%d", i, msg.IsUser, msg.Text, len(msg.ImageFileIDs))
		}
	}

	var contextMessages []anthropic.BetaMessageParam
	var expired []Message
	// By the earlier of the two clocks, once Telegram's time is known
	// (earlierNow): neither a host clock jumped forward nor a Telegram time
	// forged ahead strips a live upload.
	now, known := b.earlierNow()
	soon := now.Add(uploadExpiryMargin)
	for _, msg := range messages {
		blocks := contentBlocksForMessage(msg)
		record := lookupNoteShown(msg)
		if len(blocks) == 0 && record == "" {
			continue
		}
		if msg.IsUser {
			contextMessages = append(contextMessages, anthropic.NewBetaUserMessage(blocks...))
		} else {
			contextMessages = appendReply(contextMessages, blocks, record)
		}
		if known && len(msg.ImageFileIDs) > 0 && msg.UploadsExpireAt != nil && !soon.Before(*msg.UploadsExpireAt) {
			for _, fid := range msg.ImageFileIDs {
				replaceDeadImage(contextMessages[len(contextMessages)-1:], fid)
			}
			expired = append(expired, msg)
		}
	}

	if b.config.CacheHistoryEnabled() {
		markTrailingCacheBreakpoint(contextMessages)
	}
	b.forgetExpiredUploads(expired)
	return contextMessages
}

// forgetExpiredUploads takes the uploads of messages, which have expired
// or are about to (buildContextMessages), out of memory and their rows, so
// no later request names them; nothing is deleted. A failure is logged:
// the next request leaves them out again.
func (b *Bot) forgetExpiredUploads(messages []Message) {
	for _, msg := range messages {
		gone := make(map[string]bool, len(msg.ImageFileIDs))
		for _, fid := range msg.ImageFileIDs {
			gone[fid] = true
			b.stripDeadFileIDFromMemory(msg.conv(), fid)
		}
		if _, err := b.stripUploads(msg.ID, gone); err != nil {
			ErrorLogger.Printf("[%s] taking %d expired upload(s) out of row %d: %v", b.config.ID, len(gone), msg.ID, err)
		}
		InfoLogger.Printf("[%s] message %d in chat %v sent without its %d upload(s): they expire at %s", b.config.ID, msg.ID, msg.conv(),
			len(gone), msg.UploadsExpireAt.Format(time.RFC3339))
	}
}

// markTrailingCacheBreakpoint puts a cache_control breakpoint on the final
// content block of the conversation, so the next turn reads the whole prefix
// from cache instead of reprocessing it. The system prompt keeps its own
// breakpoint; tools and system render ahead of messages, so the two compose.
//
// Caveat worth knowing when reading [usage] lines: chat memory is a sliding
// window. Once it is full, each new turn evicts the oldest message, which
// changes the prefix and forces a miss. Until then, and for any chat shorter
// than the window, this converts a full-price reread into a cache read.
func markTrailingCacheBreakpoint(messages []anthropic.BetaMessageParam) {
	if len(messages) == 0 {
		return
	}
	var blocks []anthropic.BetaContentBlockParamUnion
	switch last := messages[len(messages)-1]; {
	case last.OfUser != nil:
		blocks = last.OfUser.Content
	case last.OfAssistant != nil:
		blocks = last.OfAssistant.Content
	}
	if len(blocks) == 0 {
		return
	}

	switch last := &blocks[len(blocks)-1]; {
	case last.OfText != nil:
		last.OfText.CacheControl = anthropic.NewBetaCacheControlEphemeralParam()
	case last.OfImage != nil:
		last.OfImage.CacheControl = anthropic.NewBetaCacheControlEphemeralParam()
	}
}

// contentBlocksForMessage is what msg shows the model in its own message. A
// user's message shows its images first, each after its label
// (ImageLabels, such as a video sheet's) when it has one, else after
// "Image i+1:" when there are several; then its media notes, those that
// count (notesText), in one block in their order; then its text. A message
// of anyone else's shows its text alone; the bot's reply's record of the
// frames its call looked at (lookupNoteShown) goes with it apart
// (appendReply). Labels that do not match the images (a writer's bug) are
// not shown; nor is a blank note, nor one that does not count. A row with
// no labels or only default ones and no notes shows exactly what it showed
// before rows carried them.
func contentBlocksForMessage(msg Message) []anthropic.BetaContentBlockParamUnion {
	var blocks []anthropic.BetaContentBlockParamUnion
	if msg.IsUser && len(msg.ImageFileIDs) > 0 {
		multi := len(msg.ImageFileIDs) > 1
		labelled := len(msg.ImageLabels) == len(msg.ImageFileIDs)
		for i, fileID := range msg.ImageFileIDs {
			label := ""
			if labelled {
				label = strings.TrimSpace(msg.ImageLabels[i])
			}
			switch {
			case label != "":
				blocks = append(blocks, anthropic.NewBetaTextBlock(label))
			case multi:
				blocks = append(blocks, anthropic.NewBetaTextBlock(fmt.Sprintf("Image %d:", i+1)))
			}
			blocks = append(blocks, anthropic.NewBetaImageBlock(anthropic.BetaFileImageSourceParam{FileID: fileID}))
		}
	}
	if notes := notesText(msg); notes != "" {
		blocks = append(blocks, anthropic.NewBetaTextBlock(notes))
	}
	if textContent := strings.TrimSpace(msg.Text); textContent != "" {
		blocks = append(blocks, anthropic.NewBetaTextBlock(textContent))
	}
	return blocks
}

// lookupNoteShown is the record of frame lookups the bot's reply msg shows
// the model (LookupNote: its entries), as notesText is a user's media
// notes: "" for none, and for a message of anyone else's.
func lookupNoteShown(msg Message) string {
	if msg.IsUser || msg.UserRole != "assistant" {
		return ""
	}
	return strings.TrimSpace(msg.LookupNote)
}

// appendReply is history with a message of the bot's side added: blocks,
// its content (contentBlocksForMessage), and, for the bot's reply with a
// record of frame lookups (record, its entries), that record right before
// it, as a role:"system" message (lookupRecordMessage), wherever the reply
// stands, its content empty or not. The request places the records once
// it knows its model (getAnthropicResponse, placeRecords): in that system
// message where the API takes one and nowhere else (recordsInSystem), or
// every one after its reply's text (recordsInReplies). So a system message
// is never last here: its reply follows it.
func appendReply(history []anthropic.BetaMessageParam, blocks []anthropic.BetaContentBlockParamUnion, record string) []anthropic.BetaMessageParam {
	if record != "" {
		history = append(history, lookupRecordMessage(record))
	}
	return append(history, anthropic.BetaMessageParam{OfAssistant: &anthropic.BetaAssistantMessageParam{Content: blocks}})
}

// lookupRecordMessage is the role:"system" message that shows the model a
// reply's record of frame lookups (entries) right before that reply
// (lookupRecordSystem): text alone, with no cache breakpoint.
func lookupRecordMessage(entries string) anthropic.BetaMessageParam {
	return anthropic.BetaMessageParam{OfSystem: &anthropic.BetaSystemMessageParam{
		Content: []anthropic.BetaSystemMessageParamContentUnion{{OfText: &anthropic.BetaTextBlockParam{
			Text: fmt.Sprintf(lookupRecordSystem, entries),
		}}},
	}}
}

// lookupRecordBlock is the text block that shows the model a reply's
// record of frame lookups (entries) after the reply's text (lookupRecord).
func lookupRecordBlock(entries string) anthropic.BetaContentBlockParamUnion {
	return anthropic.NewBetaTextBlock(fmt.Sprintf(lookupRecord, entries))
}

// recordEntries is the entries of the record a role:"system" message m
// shows (lookupRecordMessage).
func recordEntries(m anthropic.BetaSystemMessageParam) string {
	var text strings.Builder
	for _, c := range m.Content {
		if c.OfText != nil {
			text.WriteString(c.OfText.Text)
		}
	}
	return strings.TrimPrefix(text.String(), strings.TrimSuffix(lookupRecordSystem, "%s"))
}

// notesText is the media notes a user's message msg shows the model
// (contentBlocksForMessage): each one that counts on it (noteCounts: on an
// item it stands for) and is not blank, in their order, a line each; ""
// for none, and for a message of anyone else's, whose media is not shown
// either. A note that does not count is a writer's bug, never shown, and
// not logged here: the next trim or strip that writes its row drops it
// (keepNotes) and logs it, once (logStray).
func notesText(msg Message) string {
	if !msg.IsUser {
		return ""
	}
	var lines []string
	for _, n := range msg.MediaNotes {
		if note := strings.TrimSpace(n.Note); note != "" && noteCounts(msg, n.TelegramMessageID) {
			lines = append(lines, note)
		}
	}
	return strings.Join(lines, "\n")
}

func roleHasScope(role Role, scope string) bool {
	for _, s := range role.Scopes {
		if s.Name == scope {
			return true
		}
	}
	return false
}

// hasScopeIn is hasScope for a sender in the chat to: in a Business chat
// every sender has an ordinary user's scope, whatever their role, the bot's
// owner and admins included. The chat is a business's conversation with
// its customer: a bot admin's commands, what they show of the bot's other
// chats, and the model's raw errors do not belong in it.
func (b *Bot) hasScopeIn(to replyTarget, userID int64, scope string) bool {
	if to.businessConnectionID == "" {
		return b.hasScope(userID, scope)
	}
	var role Role
	if err := b.db.Preload("Scopes").Where("name = ?", "user").First(&role).Error; err != nil {
		ErrorLogger.Printf("[%s] reading the user role's scopes: %v", b.config.ID, err)
		return false
	}
	return roleHasScope(role, scope)
}

func (b *Bot) hasScope(userID int64, scope string) bool {
	var user User
	if err := b.db.Preload("Role.Scopes").
		Where("telegram_id = ? AND bot_id = ?", userID, b.botID).
		First(&user).Error; err != nil {
		return false
	}
	if user.IsOwner {
		return true
	}
	return roleHasScope(user.Role, scope)
}

var publicBotCommands = []models.BotCommand{
	{Command: "stats", Description: "Get bot statistics. Usage: /stats or /stats user [user_id]"},
	{Command: "whoami", Description: "Get your user information"},
	{Command: "clear", Description: "Clear chat history (soft delete). Admins: /clear [user_id]"},
}

var adminBotCommands = []models.BotCommand{
	{Command: "clear_hard", Description: "Clear chat history (permanently delete). Admins: /clear_hard [user_id]"},
	{Command: "set_model", Description: "Switch the AI model (admin/owner only). Usage: /set_model <model-id>"},
}

// registerAdminCommandsForUser sets the admin commands for telegramID's
// chat, a failure logged (headed by the bot's identifier, the token masked
// in it, escaped and cut: tokenMasked, loggedError), on ctx, its caller's,
// so the caller's end ends the call, and within telegramInitTimeout, as
// setElevatedCommands sets each at the start.
func (b *Bot) registerAdminCommandsForUser(ctx context.Context, telegramID int64) {
	allCommands := make([]models.BotCommand, 0, len(publicBotCommands)+len(adminBotCommands))
	allCommands = append(allCommands, publicBotCommands...)
	allCommands = append(allCommands, adminBotCommands...)
	callCtx, cancel := context.WithTimeout(ctx, telegramInitTimeout)
	defer cancel()
	_, err := b.tgBot.SetMyCommands(callCtx, &bot.SetMyCommandsParams{
		Commands: allCommands,
		Scope:    &models.BotCommandScopeChat{ChatID: telegramID},
	})
	if err != nil {
		ErrorLogger.Printf("[%s] Failed to register admin commands for user %d: %s", b.config.ID, telegramID,
			loggedError(tokenMasked{err: err, token: b.config.TelegramToken}))
	}
}

// setElevatedCommands sets the admin commands for each of users who is the
// owner or may set the model, once each, each call within
// telegramInitTimeout and ended by ctx's end (initTelegramBot's). A failure
// is logged, headed by id (the bot's identifier), token (the bot's) masked
// in it (tokenMasked), escaped and cut (loggedError). ctx's end, the
// process's stop, ends the loop too: no line for the call it ended, nor for
// the users it did not reach.
func setElevatedCommands(ctx context.Context, tgBot TelegramClient, users []User, id, token string) {
	allCommands := make([]models.BotCommand, 0, len(publicBotCommands)+len(adminBotCommands))
	allCommands = append(allCommands, publicBotCommands...)
	allCommands = append(allCommands, adminBotCommands...)
	for _, u := range users {
		if u.TelegramID == 0 {
			continue
		}
		if !u.IsOwner && !roleHasScope(u.Role, ScopeModelSet) {
			continue
		}
		callCtx, cancel := context.WithTimeout(ctx, telegramInitTimeout)
		_, err := tgBot.SetMyCommands(callCtx, &bot.SetMyCommandsParams{
			Commands: allCommands,
			Scope:    &models.BotCommandScopeChat{ChatID: u.TelegramID},
		})
		cancel()
		if ctx.Err() != nil {
			return // the stop: no line for this call, which it ended, nor for the users not reached
		}
		if err != nil {
			ErrorLogger.Printf("[%s] Warning: could not set admin commands for user %d: %s", id, u.TelegramID,
				loggedError(tokenMasked{err: err, token: token}))
		}
	}
}

// allowedUpdates are the update types the bot asks getUpdates for: every
// type handleUpdate reads, and only those. Named explicitly, as an
// unset allowed_updates keeps whatever a deployment set before, and a list
// from before Business support would hide business_connection and
// deleted_business_messages. A channel's direct-messages chat arrives as
// message updates too.
var allowedUpdates = []string{
	models.AllowedUpdateMessage,
	models.AllowedUpdateEditedMessage,
	models.AllowedUpdateBusinessConnection,
	models.AllowedUpdateBusinessMessage,
	models.AllowedUpdateEditedBusinessMessage,
	models.AllowedUpdateDeletedBusinessMessages,
	models.AllowedUpdateStoppedMessageGeneration,
}

// telegramOptions are the options the bot's Telegram client is built with.
// Its errors handler is the bot's own (logTelegramError), in place of
// go-telegram's, which writes each error raw on the standard logger.
func (b *Bot) telegramOptions() []bot.Option {
	return []bot.Option{
		bot.WithDefaultHandler(b.handleUpdate),
		bot.WithSkipGetMe(), // called below, to learn the bot's username
		bot.WithAllowedUpdates(allowedUpdates),
		bot.WithHTTPClient(telegramPollTimeout, telegramHTTP{client: telegramHTTPClient().client, answered: b.noteAnswerDate}),
		bot.WithErrorsHandler(b.logTelegramError),
	}
}

// logTelegramError logs an error go-telegram reports on its own, outside
// any call of the bot's (its errors handler): a failed getUpdates, which it
// then tries again at its own pace, an update it could not decode (whose
// text it quotes), the end of its run with updates not handled, a response
// body it could not close. Each goes on ErrorLogger as "[<bot id>]
// Telegram: <the error>", the token masked (tokenMasked) and the error
// escaped and cut (loggedError): an answer's page, which go-telegram's
// error quotes, can neither show the token as tokenMasker's five forms
// write it, nor fill the log, nor forge a line of it.
func (b *Bot) logTelegramError(err error) {
	ErrorLogger.Printf("[%s] Telegram: %s", b.config.ID, loggedError(tokenMasked{err: err, token: b.config.TelegramToken}))
}

// telegramHTTPClient is go-telegram's own client, with its timeout, but one
// that follows no redirect (refuseRedirect): the bot's token is in every
// request's URL. It tells a send the HTTP status of its answer
// (telegramHTTP), and what of it was written (countWrites; on the standard
// transport, which it copies).
func telegramHTTPClient() telegramHTTP {
	client := &http.Client{Timeout: telegramPollTimeout, CheckRedirect: refuseRedirect}
	client.Transport = countWrites(http.DefaultTransport) // what of a send left the bot (sendTraced)
	return telegramHTTP{client: client}
}

// initTelegramBot makes the bot's Telegram client (maskedTelegram, each of
// its calls' errors the token masked in), learns the bot's name from getMe,
// and sets its commands: the default list, then each elevated user's. getMe
// and the default list's setMyCommands are each tried until an attempt
// succeeds, an attempt that fails with an error that may pass tried again
// after a wait, until ctx, the process's run, ends (telegramInitCall): only
// these Telegram calls, nothing else of the bot's creation (NewBot). One
// that will not pass (a bad token) ends the init at once, as does ctx's end
// (errStartStopped), which an elevated user's commands, set once each, a
// failure only logged, end too. An init that succeeds after a failed
// attempt says so in the log.
func initTelegramBot(ctx context.Context, token string, b *Bot) (TelegramClient, error) {
	tgBot, err := bot.New(token, append(b.telegramOptions(), telegramInitOptions...)...)
	if err != nil {
		return nil, err
	}
	failedGetMe, err := b.telegramInitCall(ctx, "getMe", func(ctx context.Context) error {
		me, err := tgBot.GetMe(ctx)
		if err == nil {
			b.username, b.selfID = me.Username, me.ID
		}
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("error call getMe, %w", err)
	}

	failedCommands, err := b.telegramInitCall(ctx, "setMyCommands", func(ctx context.Context) error {
		_, err := tgBot.SetMyCommands(ctx, &bot.SetMyCommandsParams{
			Commands: publicBotCommands,
			Scope:    &models.BotCommandScopeDefault{},
		})
		return err
	})
	if err != nil {
		if !errors.Is(err, errStartStopped) {
			ErrorLogger.Printf("[%s] Error setting default bot commands: %s", b.config.ID, loggedError(err))
		}
		return nil, err
	}
	if failed := failedGetMe + failedCommands; failed > 0 {
		InfoLogger.Printf("[%s] Telegram init: succeeded after %d failed attempt(s)", b.config.ID, failed)
	}

	var allUsers []User
	if err := b.db.Preload("Role.Scopes").Where("bot_id = ?", b.botID).Find(&allUsers).Error; err != nil {
		ErrorLogger.Printf("Warning: could not query users for command scoping: %v", err)
	} else {
		setElevatedCommands(ctx, tgBot, allUsers, b.config.ID, b.config.TelegramToken)
	}
	if ctx.Err() != nil {
		return nil, fmt.Errorf("%w (setting the elevated users' commands)", errStartStopped)
	}

	return maskedTelegram{client: tgBot, token: token}, nil
}

// sendResponse sends a notice that is not part of the conversation: a
// command's reply, a refusal, a failure the user is told about, anything sent
// outside a model turn. It is stored aside, so it never enters memory or the
// model's context, answers nothing, and cannot leave a pending message
// looking answered.
//
// The row records what went out: a notice that never did leaves none, and one
// cut short keeps the part that went out, marked PossiblyDelivered when a
// message of it may have gone out with no id. It is stored before it is
// sent, so a clear handled meanwhile reaches it by its row id. In a Business
// chat the row records the messages it went out as, so a deletion of them
// takes it, and a deletion of a message no row stands for takes it when it
// is PossiblyDelivered, whether handled once it is marked or before that,
// from its send on (deliverNotice). Each message it goes out as there is
// the bot's own from the moment its send returns until its row records it,
// or the row is gone (noticeIDsSending; a deletion of it meanwhile takes no
// possibly delivered reply), and stays so, in the bot's bounded memory of
// them (noteOwnMessages), when that record cannot be written, or will not
// be, its send having panicked, though not when that record's own write
// panics (noticeIDsDone). A send that panics ends its registration as it
// unwinds, what went out noted as the bot's own and its row marked
// PossiblyDelivered first (deliverNotice): a deletion of a message no row
// stands for then takes the row.
func (b *Bot) sendResponse(ctx context.Context, to replyTarget, text string) error {
	notice := b.createMessage(to.conv(), 0, "", "assistant", text, false)
	notice.Aside = true
	if err := b.storeMessage(&notice); err != nil {
		ErrorLogger.Printf("Error storing notice: %v", err)
		return err
	}
	sending := b.noticeIDsSending(to, notice.ID)
	defer b.noticeIDsDone(to.conv(), sending) // by then its row records them, or is gone, or they are noted the bot's own, but for a panic in recordSentIDs' own write
	got, deleted, err := b.deliverNotice(ctx, to, notice, sending)
	if got.text == "" {
		b.dropNotice(notice) // it never went out
		return err
	}
	if got.maybe && deleted != 0 {
		// A deletion handled while the notice was registered (deliverNotice:
		// its send out, or its mark being written) named a message no row
		// stood for: it may be the notice's, as it may be a reply's
		// (discardIfUnplaced). One handled once the row is marked and
		// the registration over finds it itself (possiblyDeliveredRows);
		// one handled in between does both, and this second take finds
		// nothing left to take.
		InfoLogger.Printf("[%s] notice row %d in chat %v may have gone out as message %d, deleted while it was sent", b.config.ID, notice.ID, to.conv(), deleted)
		notice.Text, notice.PossiblyDelivered = got.text, true
		// What of it went out under an id stays on screen with no row
		// standing for it once it is taken: a deletion of that is the
		// bot's own, and takes no possibly delivered reply. Noted here,
		// though notice as held records none of them yet: the noting of
		// what a deletion takes whole (noteOwnTaken) finds them too, in
		// the notice's registration (noticeSentIDs).
		b.noteOwnMessages(to, got.ids...)
		b.applyDeletion(context.Background(), to.conv(), map[int]bool{}, []Message{notice}, nil)
		return err
	}
	if len(got.ids) > 0 && to.businessConnectionID != "" {
		if recErr := b.recordSentIDs(to.conv(), notice.ID, got.ids); recErr != nil {
			b.noteOwnMessages(to, got.ids...) // no row records them: the bot's own, remembered
		}
		notice.TelegramMessageID, notice.TelegramMessageIDs = got.ids[0], got.ids
		b.discardIfDeleted(notice) // a deletion of it handled before
	}
	return err
}

// deliverNotice sends notice, stored as it is about to go out
// (sendResponse), and writes onto its row what of it went out: the text it
// was cut to, and PossiblyDelivered when a message of it may have gone out
// with no id. In a Business chat the notice is registered meanwhile as one
// whose send is out (noticeSending), from before its send until that write
// is done, on every path, a panic included: a deletion of a message no row
// stands for, handled until then, is noted on it, and one handled after
// finds its row marked (possiblyDeliveredRows), so none falls between the
// two, but for a panic: a deletion noted on it then is dropped, as nothing
// reads deleted once the panic unwinds, and the row, marked, is left for a
// later one to take. deleted is the newest message such a deletion named,
// 0 for none (noticeSent). Each message it goes out as joins sending as its
// send returns (deliverTurnText). A panic once its send is under way, which
// leaves no record of what of it went out, notes what sending holds of it
// as the bot's own (noteOwnMessages: those messages stay on screen, and its
// row will record none of them), then marks its row PossiblyDelivered
// (markPossiblyDelivered), both before its registrations end, and goes on:
// a deletion of a message no row stands for then takes it.
func (b *Bot) deliverNotice(ctx context.Context, to replyTarget, notice Message, sending *noticeIDs) (got delivered, deleted int, err error) {
	var out *noticeOut
	if to.businessConnectionID != "" {
		out = b.noticeSending(to.conv()) // a deletion while it is out may be of it
		defer func() { deleted = b.noticeSent(to.conv(), out) }()
	}
	ended := false // true on each return: only a panic leaves it false
	defer func() {
		if !ended {
			// What of it went out under an id stays on screen, and its row
			// will record none of it: the bot's own, noted while its
			// registration still holds it.
			if ids := b.noticeSentIDs(to.conv(), notice.ID); len(ids) > 0 {
				b.noteOwnMessages(to, ids...)
			}
			b.markPossiblyDelivered(notice.ID)
		}
	}()
	got, err = b.deliverTurnText(ctx, nil, sending, to, notice.Text, newFloodBudget())
	if got.text == "" {
		ended = true
		return got, 0, err // it never went out: its row goes (dropNotice)
	}
	went := map[string]any{}
	if got.text != notice.Text {
		went["text"] = got.text
	}
	if got.maybe {
		// It may have gone out with no id: a deletion there of a message no
		// row stands for may be of it.
		went["possibly_delivered"] = true
	}
	if len(went) > 0 {
		// Unscoped: a delete that soft-deleted the row while the send was
		// out, its delete for good still to come, must find it marked too.
		if updErr := b.db.Unscoped().Model(&Message{}).Where("id = ?", notice.ID).Updates(went).Error; updErr != nil {
			ErrorLogger.Printf("[%s] recording what of notice %d went out: %v", b.config.ID, notice.ID, updErr)
		}
	}
	ended = true
	return got, 0, err
}

// markPossiblyDelivered marks notice row row PossiblyDelivered, its send
// having panicked (deliverNotice): a message of it may be on screen with no
// id the bot knows (those it knows the id of are noted as its own by
// then). Unscoped, as deliverNotice's own mark.
func (b *Bot) markPossiblyDelivered(row uint) {
	if err := b.db.Unscoped().Model(&Message{}).Where("id = ?", row).Update("possibly_delivered", true).Error; err != nil {
		ErrorLogger.Printf("[%s] marking notice %d, whose send panicked, possibly delivered: %v", b.config.ID, row, err)
	}
}

// dropNotice deletes the row of a notice that never went out, for good: the
// bot keeps only what it said.
func (b *Bot) dropNotice(notice Message) {
	if err := b.db.Unscoped().Delete(&Message{}, notice.ID).Error; err != nil {
		ErrorLogger.Printf("[%s] deleting the row of notice %d, which never went out: %v", b.config.ID, notice.ID, err)
		return
	}
	b.markErased()
	// The row's videos go with it.
	b.dropVideosOf([]uint{notice.ID}, "its notice never went out")
}

// noticeJoinFailed tells the sender when their message could not be saved
// into the conversation (its row's write failed), as a failed store does; a
// message a /clear removed ends silently.
func (b *Bot) noticeJoinFailed(ctx context.Context, to replyTarget, outcome joinOutcome) {
	if outcome == joinWriteFailed {
		b.sendNotice(ctx, to, "Sorry, I had trouble saving your message.")
	}
}

// sendNotice is sendResponse for a caller that can only log a failure.
func (b *Bot) sendNotice(ctx context.Context, to replyTarget, text string) {
	if err := b.sendResponse(ctx, to, text); err != nil {
		ErrorLogger.Printf("[%s] Error sending response: %s", b.config.ID, loggedError(err))
	}
}

// sendTurnReply sends text, which turn holds whole, as its reply, or as its
// end (sendReply), then files what of the reply reached the user
// (recordDelivered), where the turn's context ended. A reply of a turn a
// clear stopped is neither sent nor filed, and one its connection's disable
// stopped is not sent, what of it went out before filed; one a clear
// of the whole conversation caught before it went out is not either, and
// the caller writes it again (errReplyRedo).
func (b *Bot) sendTurnReply(ctx context.Context, turn *chatTurn, to replyTarget, text string) error {
	return b.sendHeldReply(ctx, turn, to, text, replyWhole)
}

// sendErrorReply is sendTurnReply for turn's error reply, which goes out
// after a lost part of its reply too.
func (b *Bot) sendErrorReply(ctx context.Context, turn *chatTurn, to replyTarget, text string) error {
	return b.sendHeldReply(ctx, turn, to, text, replyError)
}

// sendHeldReply is sendTurnReply for a reply of kind.
func (b *Bot) sendHeldReply(ctx context.Context, turn *chatTurn, to replyTarget, text string, kind replyKind) error {
	_, err := b.sendReply(ctx, turn, to, text, kind)
	return b.fileHeldReply(turn, to, err)
}

// endHeldAnswer ends turn's answer, held whole, whose last send returned err:
// an unfinished one (cut, its error: unfinishedAnswer) is followed by the
// error reply failed makes of cut, unless the answer is to be written again
// or the turn was stopped meanwhile. What went out is filed, once. A part
// lost before the last send is not logged again (errDeliveryBroken).
func (b *Bot) endHeldAnswer(ctx context.Context, turn *chatTurn, to replyTarget, err, cut error, failed func(error) string) error {
	if cut == nil || errors.Is(err, errReplyRedo) || errors.Is(err, errStaleReply) || b.clearedTurn(turn) {
		return b.fileHeldReply(turn, to, err)
	}
	if err != nil && !errors.Is(err, errDeliveryBroken) {
		ErrorLogger.Printf("[%s] sending the finished part of an answer to chat %v: %s", b.config.ID, to.conv(), loggedError(err))
	}
	return b.sendErrorReply(ctx, turn, to, failed(cut))
}

// fileHeldReply files what went out of a reply turn held whole, whose last
// send returned err, and returns what of err its caller is to handle.
func (b *Bot) fileHeldReply(turn *chatTurn, to replyTarget, err error) error {
	if errors.Is(err, errReplyRedo) {
		return err
	}
	b.recordDelivered(turn, to.conv()) // a turn a clear stopped files nothing; one a disable stopped, what went out
	if errors.Is(err, errStaleReply) {
		return nil
	}
	if errors.Is(err, errDeliveryBroken) {
		InfoLogger.Printf("[%s] turn %d for chat %v: its reply's end not sent, a part of it was lost", b.config.ID, turn.seq, to.conv())
		return nil
	}
	return err
}

// noteSent records on turn what of its reply went out (got): its text, and
// the Telegram messages it went out as, which the reply's row records once
// it is filed (recordDelivered), after its last send. A send that
// delivered nothing, of a reply nothing of which reached the user before,
// leaves nothing of the turn shown, though its claim marked it so
// (claimReply): a clear or the owner's hand reply from here on meets a turn
// that showed nothing.
func (b *Bot) noteSent(turn *chatTurn, got delivered) {
	if turn == nil {
		return
	}
	b.turnsMu.Lock()
	defer b.turnsMu.Unlock()
	turn.sentText = joinNonEmpty(turn.sentText, got.text)
	turn.sentIDs = append(turn.sentIDs, got.ids...)
	// Recorded here, they are no longer being sent (noteSending).
	turn.sendingIDs = slices.DeleteFunc(turn.sendingIDs, func(id int) bool { return slices.Contains(got.ids, id) })
	turn.sentMaybe = turn.sentMaybe || got.maybe
	turn.broken = turn.broken || got.lost
	if !turn.reachedLocked() {
		turn.shown = false
	}
}

// replySent is what noteSent recorded of turn's reply so far: its text, the
// messages it went out as, and whether one may have gone out with no id,
// under turnsMu.
func (b *Bot) replySent(turn *chatTurn) delivered {
	if turn == nil {
		return delivered{}
	}
	b.turnsMu.Lock()
	defer b.turnsMu.Unlock()
	return delivered{text: turn.sentText, ids: slices.Clone(turn.sentIDs), maybe: turn.sentMaybe}
}

// recordSentIDs writes the messages the bot's row went out as onto the row
// (TelegramMessageIDs; TelegramMessageID is the first), and onto its copy in
// conversation k's memory, if memory holds one: the two agree on what a
// clear reaches. It returns the row's write's error, logged.
func (b *Bot) recordSentIDs(k convKey, row uint, ids []int) error {
	err := b.db.Unscoped().Model(&Message{}).Where("id = ?", row).Select("TelegramMessageID", "TelegramMessageIDs").
		Updates(&Message{TelegramMessageID: ids[0], TelegramMessageIDs: ids}).Error
	if err != nil {
		ErrorLogger.Printf("[%s] recording the messages row %d went out as: %v", b.config.ID, row, err)
	}
	b.chatMemoriesMu.Lock()
	defer b.chatMemoriesMu.Unlock()
	if mem := b.chatMemories[k]; mem != nil {
		if i := slices.IndexFunc(mem.Messages, func(m Message) bool { return m.ID == row }); i >= 0 {
			mem.Messages[i].TelegramMessageID, mem.Messages[i].TelegramMessageIDs = ids[0], slices.Clone(ids)
		}
	}
	return err
}

// sendSegment sends text as one message to the target, and returns the
// message's Telegram id (0 when Telegram named none).
func (b *Bot) sendSegment(ctx context.Context, to replyTarget, text string) (int, error) {
	return b.sendText(ctx, to, text, nil)
}

// sendText is sendSegment with preview, the message's link preview options,
// nil for Telegram's own choice.
func (b *Bot) sendText(ctx context.Context, to replyTarget, text string, preview *models.LinkPreviewOptions) (int, error) {
	if b.connectionStopped(to.businessConnectionID) {
		ErrorLogger.Printf("[%s] not sending to chat %d: business connection %s %v", b.config.ID, to.chatID, to.businessConnectionID, errConnectionStopped)
		return 0, errConnectionStopped
	}
	params := &bot.SendMessageParams{
		ChatID:                to.chatID,
		MessageThreadID:       to.messageThread(),
		DirectMessagesTopicID: to.directMessagesTopic(),
		BusinessConnectionID:  to.businessConnectionID,
		Text:                  text,
		LinkPreviewOptions:    preview,
	}
	sent, err := b.tgBot.SendMessage(ctx, params)
	if _, flooded := retryAfter(err); flooded {
		// Flood control doing its job, not a failure of the bot's: the
		// delivery waits and sends again, or gives up and says so
		// (withFloodRetries).
		WarnLogger.Printf("[%s] flood control on a send to chat %d with BusinessConnectionID %s: %s",
			b.config.ID, to.chatID, to.businessConnectionID, loggedError(err))
		return 0, err
	}
	if err != nil {
		ErrorLogger.Printf("[%s] Error sending segment to chat %d with BusinessConnectionID %s: %s",
			b.config.ID, to.chatID, to.businessConnectionID, loggedError(err))
		return 0, err
	}
	if sent == nil {
		return 0, nil
	}
	return sent.ID, nil
}

func (b *Bot) sendStats(ctx context.Context, to replyTarget, userID int64, targetUserID int64) {
	if targetUserID == 0 {
		totalUsers, totalMessages, err := b.getStats()
		if err != nil {
			ErrorLogger.Printf("Error fetching stats: %v\n", err)
			if err := b.sendResponse(ctx, to, "Sorry, I couldn't retrieve the stats at this time."); err != nil {
				ErrorLogger.Printf("[%s] Error sending response: %s", b.config.ID, loggedError(err))
			}
			return
		}

		statsMessage := fmt.Sprintf(
			"📊 Bot Statistics:\n\n"+
				"- Total Users: %d\n"+
				"- Total Messages: %d",
			totalUsers,
			totalMessages,
		)

		if b.hasScopeIn(to, userID, ScopeStatsViewAny) {
			type topEntry struct {
				UserID   int64
				MsgCount int64
			}
			var top []topEntry
			if err := b.db.Model(&Message{}).
				Select("user_id, COUNT(*) as msg_count").
				Where("bot_id = ? AND (is_user = ? OR user_role = ?) AND deleted_at IS NULL", b.botID, true, roleBusinessOwner).
				Group("user_id").
				Order("msg_count DESC").
				Limit(3).
				Scan(&top).Error; err != nil {
				ErrorLogger.Printf("Error fetching top users: %v", err)
			} else if len(top) > 0 {
				statsMessage += "\n\n🏆 Most Active Users:"
				for i, entry := range top {
					var u User
					if err := b.db.Select("username").Where("telegram_id = ? AND bot_id = ?", entry.UserID, b.botID).First(&u).Error; err != nil {
						u.Username = fmt.Sprintf("ID:%d", entry.UserID)
					}
					name := u.Username
					if name == "" {
						name = fmt.Sprintf("ID:%d", entry.UserID)
					}
					statsMessage += fmt.Sprintf("\n%d. @%s — %d messages", i+1, name, entry.MsgCount)
				}
			}
		}

		if err := b.sendResponse(ctx, to, statsMessage); err != nil {
			ErrorLogger.Printf("[%s] Error sending stats message: %s", b.config.ID, loggedError(err))
		}
		return
	}

	if targetUserID != userID {
		if !b.hasScopeIn(to, userID, ScopeStatsViewAny) {
			InfoLogger.Printf("User %d attempted to view stats for user %d without permission", userID, targetUserID)
			if err := b.sendResponse(ctx, to, "Permission denied. Only admins and owners can view other users' statistics."); err != nil {
				ErrorLogger.Printf("[%s] Error sending response: %s", b.config.ID, loggedError(err))
			}
			return
		}
	}

	username, messagesIn, messagesOut, totalMessages, err := b.getUserStats(targetUserID)
	if err != nil {
		ErrorLogger.Printf("Error fetching user stats: %v\n", err)
		if err := b.sendResponse(ctx, to, fmt.Sprintf("Sorry, I couldn't retrieve statistics for user ID %d.", targetUserID)); err != nil {
			ErrorLogger.Printf("[%s] Error sending response: %s", b.config.ID, loggedError(err))
		}
		return
	}

	userInfo := fmt.Sprintf("@%s (ID: %d)", username, targetUserID)
	if username == "" {
		userInfo = fmt.Sprintf("User ID: %d", targetUserID)
	}

	statsMessage := fmt.Sprintf(
		"👤 User Statistics for %s:\n\n"+
			"- Messages Sent: %d\n"+
			"- Messages Received: %d\n"+
			"- Total Messages: %d",
		userInfo,
		messagesIn,
		messagesOut,
		totalMessages,
	)

	if err := b.sendResponse(ctx, to, statsMessage); err != nil {
		ErrorLogger.Printf("[%s] Error sending user stats message: %s", b.config.ID, loggedError(err))
	}
}

func (b *Bot) getStats() (int64, int64, error) {
	var totalUsers int64
	if err := b.db.Model(&User{}).Where("bot_id = ?", b.botID).Count(&totalUsers).Error; err != nil {
		return 0, 0, err
	}

	var totalMessages int64
	if err := b.db.Model(&Message{}).Where("bot_id = ?", b.botID).Count(&totalMessages).Error; err != nil {
		return 0, 0, err
	}

	return totalUsers, totalMessages, nil
}

func (b *Bot) getUserStats(userID int64) (string, int64, int64, int64, error) {
	var user User
	err := b.db.Where("telegram_id = ? AND bot_id = ?", userID, b.botID).First(&user).Error
	if err != nil {
		return "", 0, 0, 0, fmt.Errorf("user not found: %w", err)
	}

	// A business owner's own messages, kept as the business side of the
	// conversation (recordOwnerMessage), count as what they sent, as they
	// did when they were stored as user messages, and not as a reply anyone
	// received from the bot.
	var messagesIn int64
	if err := b.db.Model(&Message{}).Where("user_id = ? AND bot_id = ? AND (is_user = ? OR user_role = ?)",
		userID, b.botID, true, roleBusinessOwner).Count(&messagesIn).Error; err != nil {
		return "", 0, 0, 0, err
	}

	var messagesOut int64
	if err := b.db.Model(&Message{}).Where("chat_id IN (SELECT DISTINCT chat_id FROM messages WHERE user_id = ? AND bot_id = ? AND deleted_at IS NULL) AND bot_id = ? AND is_user = ? AND (user_role IS NULL OR user_role <> ?)",
		userID, b.botID, b.botID, false, roleBusinessOwner).Count(&messagesOut).Error; err != nil {
		return "", 0, 0, 0, err
	}

	totalMessages := messagesIn + messagesOut

	return user.Username, messagesIn, messagesOut, totalMessages, nil
}

func isOnlyEmojis(s string) bool {
	for _, r := range s {
		if !isEmoji(r) {
			return false
		}
	}
	return true
}

func isEmoji(r rune) bool {
	return (r >= 0x1F600 && r <= 0x1F64F) ||
		(r >= 0x1F300 && r <= 0x1F5FF) ||
		(r >= 0x1F680 && r <= 0x1F6FF) ||
		(r >= 0x2600 && r <= 0x26FF) ||
		(r >= 0x2700 && r <= 0x27BF)
}

func (b *Bot) sendWhoAmI(ctx context.Context, to replyTarget, userID int64, username string) {
	user, err := b.getOrCreateUser(userID, username, false)
	if err != nil {
		ErrorLogger.Printf("Error getting or creating user: %v", err)
		if err := b.sendResponse(ctx, to, "Sorry, I couldn't retrieve your information."); err != nil {
			ErrorLogger.Printf("[%s] Error sending response: %s", b.config.ID, loggedError(err))
		}
		return
	}

	role, err := b.getRoleByName(user.Role.Name)
	if err != nil {
		ErrorLogger.Printf("Error getting role by name: %v", err)
		if err := b.sendResponse(ctx, to, "Sorry, I couldn't retrieve your role information."); err != nil {
			ErrorLogger.Printf("[%s] Error sending response: %s", b.config.ID, loggedError(err))
		}
		return
	}

	whoAmIMessage := fmt.Sprintf(
		"👤 Your Information:\n\n"+
			"- Username: %s\n"+
			"- Role: %s",
		user.Username,
		role.Name,
	)

	if err := b.sendResponse(ctx, to, whoAmIMessage); err != nil {
		ErrorLogger.Printf("[%s] Error sending /whoami message: %s", b.config.ID, loggedError(err))
	}
}

// screenIncomingMessage stores message, as it arrives in the conversation
// of to, aside (incomingMessage), and returns its row.
func (b *Bot) screenIncomingMessage(message *models.Message, to replyTarget) (Message, error) {
	return b.storeIncoming(message, to, b.incomingMessage(message, to))
}

// incomingMessage is the row message arriving in the conversation of to is
// stored as, not stored yet: aside, until it joins the conversation.
func (b *Bot) incomingMessage(message *models.Message, to replyTarget) Message {
	userRole := "user"

	messageText := message.Text
	if message.Sticker != nil {
		if message.Sticker.Emoji != "" {
			messageText = fmt.Sprintf("Sent a sticker: %s", message.Sticker.Emoji)
		} else {
			messageText = "Sent a sticker."
		}
	}
	if message.Voice != nil {
		messageText = "[Voice message]"
	}

	from := senderOf(message)
	userMessage := b.createMessage(to.conv(), from.id, from.username, userRole, messageText, true)
	userMessage.TelegramMessageID = message.ID

	if message.Sticker != nil {
		userMessage.StickerFileID = message.Sticker.FileID
		userMessage.StickerEmoji = message.Sticker.Emoji
		if message.Sticker.Thumbnail != nil {
			userMessage.StickerPNGFile = message.Sticker.Thumbnail.FileID
		}
	}
	// Intake only stores, aside: the message joins the conversation, and
	// leaves aside, once it is accepted (joinConversation). A handled
	// command, a refused or untranscribed voice note and media the bot does
	// not read never join, and stay aside. A message the rate limit refuses
	// is never stored at all (admitted).
	userMessage.Aside = true
	return userMessage
}

// storeIncoming stores userMessage, message's row as it arrived in the
// conversation of to (incomingMessage), and returns it.
func (b *Bot) storeIncoming(message *models.Message, to replyTarget, userMessage Message) (Message, error) {
	if b.config.DebugScreening {
		start := time.Now()
		defer func() {
			InfoLogger.Printf(
				"[Screen] Incoming: chat=%d user=%d type=%s memory_size=%d duration=%v",
				message.Chat.ID,
				message.From.ID,
				messageType(message),
				len(b.getOrCreateChatMemory(to.conv()).Messages),
				time.Since(start),
			)
		}()
	}

	if err := b.storeMessage(&userMessage); err != nil {
		return Message{}, err
	}
	return userMessage, nil
}

// recordTurnReply stores the bot's message for a turn. It goes into chat
// memory right after the newest message the turn's context included, not at
// the end: a message that arrived while the turn ran is not what this reply
// answers, and it stays after the reply, so the turn that answers it next ends
// with it, as the API requires, instead of with this reply. Only the user
// messages the turn covered are marked answered.
//
// Notices outside a model turn never come here: they are aside (sendResponse).
func (b *Bot) recordTurnReply(turn *chatTurn, k convKey, response string) (Message, error) {
	note := "" // the record of what the turn's last call looked at (turnLookupNote)
	if turn != nil {
		b.markCommitted(turn) // about to be filed and sent: a clear from here on restarts it no more (markCommitted)
		note = b.turnLookupNote(turn)
	}
	frontier, covered, memoryGen := b.contextEnd(turn)
	if b.config.DebugScreening {
		start := time.Now()
		defer func() {
			InfoLogger.Printf(
				"[Screen] Outgoing: chat=%v len=%d memory_size=%d duration=%v",
				k,
				len(response),
				len(b.getOrCreateChatMemory(k).Messages),
				time.Since(start),
			)
		}()
	}

	// Memory first: loaded after the store, it would read the reply from the
	// database and then file it a second time.
	chatMemory := b.getOrCreateChatMemory(k)
	assistantMessage := b.createMessage(k, 0, "", "assistant", response, false)
	// The messages the reply went out as: it is filed once out.
	sent := b.replySent(turn)
	if len(sent.ids) > 0 {
		assistantMessage.TelegramMessageID, assistantMessage.TelegramMessageIDs = sent.ids[0], sent.ids
	}
	assistantMessage.PossiblyDelivered = sent.maybe
	// The record goes on the row and its copy in memory alike, for the
	// model alone (buildContextMessages, appendReply).
	assistantMessage.LookupNote = note
	answered, err := b.fileReply(chatMemory, &assistantMessage, frontier, covered, memoryGen, turn)
	if (err != nil || assistantMessage.ID == 0) && k.businessConnectionID != "" {
		// Not stored (a clear or a deletion stopped it, a clear wants it
		// nowhere, or its write failed), what it went out as is still the
		// bot's own: a deletion of it takes no possibly delivered reply
		// (ownMessages).
		b.noteOwnMessages(replyTarget{chatID: k.chatID, businessConnectionID: k.businessConnectionID}, sent.ids...)
	}
	if err != nil {
		return Message{}, err
	}
	if assistantMessage.ID == 0 {
		b.markAnswered(k, answered) // filed nowhere (replyNowhere), it still answered; a row's marks went with it
	}
	if assistantMessage.ID != 0 {
		if _, whole := b.discardIfDeleted(assistantMessage); !whole { // a deletion of a message it went out as, handled before
			b.discardIfUnplaced(turn, assistantMessage)
		}
	}
	return assistantMessage, nil
}

// markAnswered records when the user messages with these ids were answered
// by a reply of the bot's. A coalesced turn answers the whole batch, so every
// one of them is marked, not just the newest. One the owner's hand reply
// answered first keeps its time, and is the bot's answered message now too
// (StoodDownBy 0).
func (b *Bot) markAnswered(k convKey, ids []uint) {
	if err := b.markAnsweredIn(b.db, k, ids); err != nil {
		ErrorLogger.Printf("Error marking user messages as answered: %v", err)
	}
}

// markAnsweredIn is markAnswered in db, a transaction's, returning its
// error.
func (b *Bot) markAnsweredIn(db *gorm.DB, k convKey, ids []uint) error {
	return b.markRowsIn(db, k, ids, "answered_on IS NULL OR stood_down_by <> 0",
		map[string]any{"answered_on": gorm.Expr("COALESCE(answered_on, ?)", time.Now()), "stood_down_by": 0})
}

// markStoodDown records that the business owner's hand reply handReply
// answered the customer messages with these ids: answered, and by it,
// unless a reply of the bot's answered one first.
func (b *Bot) markStoodDown(k convKey, ids []uint, handReply int) {
	err := b.markRows(k, ids, "answered_on IS NULL", map[string]any{"answered_on": time.Now(), "stood_down_by": handReply})
	if err != nil {
		ErrorLogger.Printf("[%s] marking %d message(s) in chat %v answered by the owner's reply %d: %v", b.config.ID, len(ids), k, handReply, err)
	}
}

// markRows writes set onto the rows of conversation k with these ids that
// match cond, an SQL condition on the row.
func (b *Bot) markRows(k convKey, ids []uint, cond string, set map[string]any) error {
	return b.markRowsIn(b.db, k, ids, cond, set)
}

// markRowsIn is markRows in db, a transaction's.
func (b *Bot) markRowsIn(db *gorm.DB, k convKey, ids []uint, cond string, set map[string]any) error {
	if len(ids) == 0 {
		return nil
	}
	scope, args := b.convScope(k)
	return db.Model(&Message{}).Where(scope, args...).Where("id IN ?", ids).Where("(" + cond + ")").Updates(set).Error
}

// promoteUserToAdmin makes userToPromoteID an admin, when promoterID may
// promote, and sets their admin commands on ctx, its caller's
// (registerAdminCommandsForUser). Only tests call it today: no command
// promotes.
func (b *Bot) promoteUserToAdmin(ctx context.Context, promoterID, userToPromoteID int64) error {
	if !b.hasScope(promoterID, ScopeUserPromote) {
		return errors.New("only admins or owners can promote users to admin")
	}

	userToPromote, err := b.getOrCreateUser(userToPromoteID, "", false)
	if err != nil {
		return err
	}

	var adminRole Role
	if err := b.db.Where("name = ?", "admin").First(&adminRole).Error; err != nil {
		return err
	}

	userToPromote.RoleID = adminRole.ID
	userToPromote.Role = adminRole
	if err := b.db.Save(&userToPromote).Error; err != nil {
		return err
	}

	b.registerAdminCommandsForUser(ctx, userToPromoteID)
	return nil
}
