package main

import (
	"sync/atomic"
	"time"

	"gorm.io/gorm"
)

type BotModel struct {
	gorm.Model
	Identifier string `gorm:"uniqueIndex"`
	Name       string
	// LastSeenAt is when a process last ran the bot: each running bot sets
	// it as it starts and every heartbeatInterval after (heartbeat); the
	// steward of another process sets it once, the first time it finds the
	// bot run by none it knows of and with no config (user decision D9,
	// orphanSweep). NULL until either did.
	LastSeenAt *time.Time
	// ChosenModel is the model a /set_model chose for the bot (switchModel),
	// which overrides its config's model, at startup and after (loadModel):
	// NULL for none, the config's model then. A /set_model of the config's
	// own model sets it NULL again, and so does a start whose config's
	// model is not the one the choice was made over (ChosenOver,
	// dropStaleChoice): an edit of the config's model takes effect at the
	// next start. Added by AutoMigrate (initDB), NULL in the rows it finds.
	ChosenModel *string
	// ChosenOver is the config's model the choice in ChosenModel was made
	// over, which the /set_model that stored it writes with it
	// (switchModel); NULL with ChosenModel, and on a choice stored before
	// it was, which the next start clears (dropStaleChoice, HC2-2 round 2).
	// Added by AutoMigrate (initDB), NULL in the rows it finds.
	ChosenOver *string
	Configs    []ConfigModel `gorm:"foreignKey:BotID;constraint:OnDelete:CASCADE"`
	Users      []User        `gorm:"foreignKey:BotID;constraint:OnDelete:CASCADE"`
	Messages   []Message     `gorm:"foreignKey:BotID;constraint:OnDelete:CASCADE"`
}

type ConfigModel struct {
	gorm.Model
	BotID           uint   `gorm:"index"`
	MemorySize      int    `json:"memory_size"`
	MessagePerHour  int    `json:"messages_per_hour"`
	MessagePerDay   int    `json:"messages_per_day"`
	TempBanDuration string `json:"temp_ban_duration"`
	SystemPrompts   string `json:"system_prompts"`
	TelegramToken   string `json:"telegram_token"`
	Active          bool   `json:"active"`
}

type Message struct {
	gorm.Model
	// idx_messages_bot_timestamp is the range the retention sweep searches
	// (expiredQuery). idx_messages_reload is a conversation's rows by their
	// stamp, the newest first, which a memory's load reads (loadChatHistory)
	// from the index, with no sort, under the memory lock (L1).
	BotID uint `gorm:"index;index:idx_messages_conversation,priority:1;index:idx_messages_bot_timestamp,priority:1;index:idx_messages_reload,priority:1"`
	// idx_messages_uploads is the uploads of the rows that hold any, by
	// chat, which the reconcile reads (heldUploadsQuery) from the index
	// alone.
	ChatID int64 `gorm:"index;index:idx_messages_conversation,priority:3;index:idx_messages_uploads,priority:1,where:image_file_ids IS NOT NULL;index:idx_messages_reload,priority:3"`
	// BusinessConnectionID is the Business connection the message came
	// through or went out on, "" for a direct or group chat: with ChatID and
	// ThreadID it names the message's conversation (convKey). NULL on rows
	// stored before it was, which no conversation loads again (convScope).
	BusinessConnectionID string `gorm:"index;index:idx_messages_conversation,priority:2;index:idx_messages_reload,priority:2"`
	UserID               int64  `gorm:"index"`
	Username             string `gorm:"index"`
	UserRole             string
	Text                 string    `gorm:"type:text"`
	Timestamp            time.Time `gorm:"index;index:idx_messages_bot_timestamp,priority:2;index:idx_messages_reload,priority:5"`
	IsUser               bool
	StickerFileID        string
	StickerPNGFile       string
	StickerEmoji         string
	DeletedAt            gorm.DeletedAt `gorm:"index"`
	AnsweredOn           *time.Time     `gorm:"index"`
	ImageFileIDs         []string       `gorm:"type:text;serializer:json;index:idx_messages_uploads,priority:2"`
	// ImageLabels are the model-facing labels of ImageFileIDs, one for each
	// image in the same order, "" for the default label (Image 1:, ...,
	// contentBlocksForMessage): a watched video's sheet carries its own.
	// NULL for none, as on every photo's row and on rows stored before it
	// was; otherwise exactly as long as ImageFileIDs, which every writer of
	// the images keeps (withoutImages).
	//
	// Written only through gorm's json serializer (a Create, or an Updates
	// that selects the field), never through SQLite's JSON functions
	// (json_insert, json_set, json_object and the like). The compare-and-sets
	// (stripRow, trimAlbumRow, blankDeletedArrival, writeRecord) compare the
	// column byte for byte, image_labels IS ?: against its text as read when
	// they read the row with it (storedJSON, readStored), and otherwise, for
	// a row they stored or read without it, against jsonColumn's marshalling
	// of the row (writtenJSON). Go's encoder writes "<" as \u003c, SQLite's
	// functions as "<", so a value written another way matches only as
	// read: a compare against the marshalling misses, and the writer reads
	// the row again, with its text, and writes on its next try (HC2-31; Task
	// 4 blind #2). Its elements stay plain JSON strings, as Go's encoder
	// writes them: the field's type is never changed, so a stored value
	// re-marshals to its own bytes, and a compare against the marshalling
	// holds on its first try (MediaNote, Task 4 blind r2 #1).
	ImageLabels []string `gorm:"type:text;serializer:json"`
	// MediaNotes are factual notes on media of the row's that the bot did not
	// watch, each naming the item it describes, which must be one the row
	// stands for (J1 for notes, noteCounts, the video store's rule,
	// standsForItem): an item of TelegramMessageIDs when the row lists any,
	// else the row's own TelegramMessageID; never 0. Only such a note counts:
	// it is shown to the model after the images, never to the user, and it
	// keeps a row a deletion leaves nothing else of. A cut or a strip keeps
	// exactly the notes that count on what it leaves and counted on the row
	// before it (cutRow, withoutImages, keepNotes): the deletion of the item
	// takes its note, and so does a strip that takes the item out of the
	// list; a strip that empties the list keeps the note on the row's own
	// message when its list named it, as the row then stands for that
	// message. A note never comes to count: one on an own message the list
	// left out goes with that strip.
	//
	// A note that does not count is a writer's bug. It is never shown and
	// keeps nothing. The next cut or strip that writes its row drops it,
	// logged once by the row's id (logStray); a cut that takes the row whole
	// drops it with the row, unlogged, and memory's cuts (of a copy it
	// holds, of a row it loads while a deletion on it is owed: owedView, or
	// of a message joining it once a deletion of it was handled:
	// placeJoining) drop it from the copy unlogged, by design. But a
	// deletion of its item alone never finds its row: the deletion lookups
	// go by the row's own message and its list (rowsOfMessages, buriedOf),
	// never inside its notes. So on a row no cut or strip reaches, such a
	// note stays in the database until the row goes.
	// NULL for none.
	//
	// Written only through gorm's json serializer, never through SQLite's
	// JSON functions, as ImageLabels is, for the same reason: a note is free
	// text, and a compare of one written another way holds only against its
	// text as read.
	MediaNotes     []MediaNote `gorm:"type:text;serializer:json"`
	FilesCleanedAt *time.Time  `gorm:"index"`
	// UploadsExpireAt is when the Files API drops the row's uploads
	// (ImageFileIDs), for those made with an expiry (uploadExpiry): at the
	// latest, as counted from before they started. NULL for none, and on
	// rows stored before it was.
	UploadsExpireAt *time.Time
	// TelegramMessageID is Telegram's message_id, kept so an edited_message
	// update can find and correct the stored copy. Zero on rows stored before
	// edits were tracked.
	TelegramMessageID int `gorm:"index"`
	// TelegramMessageIDs are the other Telegram messages the row stands for,
	// so a deletion of any of them finds it (deleted_business_messages): for
	// a photo or an album, the message of each image in ImageFileIDs, in the
	// same order (TelegramMessageID is then the one with the caption); for
	// the bot's reply, every message it was sent as. NULL elsewhere, and on
	// rows stored before it was.
	TelegramMessageIDs []int `gorm:"type:text;serializer:json"`
	// AnswersTelegramID is, on the bot's reply, the Telegram message id of
	// the newest message its turn answered (fileReply): a clear sent in the
	// conversation takes the reply when it takes that message, however late
	// the reply went out (user decision D7, clearReach). 0 elsewhere, and on
	// a reply whose turn answered no message with an id; NULL on rows stored
	// before it was.
	AnswersTelegramID int
	// Seq is the message's place in chat memory: a number given when it is
	// put there, higher than every number given before, so a message added
	// after a turn read memory has a higher one than all the turn read. It
	// lives in memory only; a reload gives new ones in load order.
	Seq uint64 `gorm:"-"`
	// ThreadID is the forum topic of the message's conversation (convKey), 0
	// outside a forum supergroup's topics. Stored, as a reload of one topic's
	// conversation loads only its rows; NULL on rows stored before it was.
	ThreadID int `gorm:"index:idx_messages_reload,priority:4"`
	// StoodDownBy is, on a customer message the business owner's hand reply
	// answered (user decision D1), the Telegram message id of that reply: the
	// bot does not answer it too. 0 for any other message, and once a reply
	// of the bot's covers it too, or no surviving hand reply covers it any
	// more (D5). NULL on rows stored before it was.
	StoodDownBy int
	// HandReply marks a business owner's message that is a hand reply: typed
	// by the owner, not an automatic away or greeting message, another bot's
	// message or a bot command. It answers the customer messages sent before
	// it (D1), while it is not deleted.
	HandReply bool `gorm:"default:false"`
	// Aside keeps a stored message out of the conversation: a handled
	// command and its reply, a rate-limited message and its notice, a voice
	// note refused or not transcribed and its notice, media the bot does not
	// read, and any other notice sent outside a model turn. The row stays
	// for stats and the record, but never enters chat memory or the model's
	// context, answers nothing, and a reload skips it.
	Aside bool `gorm:"default:false"`
	// PossiblyDelivered marks a reply or a notice of the bot's a message of
	// which may have reached the chat with no Telegram id the bot knows: its
	// send failed once its request was out (rulings R-b, R-e), or, for a
	// notice, its send panicked (deliverNotice, N4). A reply is filed as any
	// reply; in a Business chat a deletion there of a message the bot has no
	// row of, newer than the one the reply answers (AnswersTelegramID), takes
	// it, from memory as from the database (ruling R-f, revised): that message
	// may be the reply's.
	PossiblyDelivered bool `gorm:"default:false"`
	// LookupNote is, on the bot's reply, the record of the frames the call
	// of the model that wrote it looked at (video Task 7 rounds 2 to 4):
	// its entries alone (lookupRecordSheet, lookupRecordFrame, joined by
	// "; "), refs, times and counts Go formatted, never the frames, a path
	// or an error. Only the model is shown it, wrapped where a request
	// shows it: a role:"system" message right before the reply, or a block
	// after the reply's text, or, on a model that takes system messages
	// where none may stand, not at all (appendReply, placeRecords); it
	// never goes to a user. Its row's copy in memory carries it too
	// (recordTurnReply), and it goes with its row, however the row goes; a
	// row kept for its uploads loses it (keptRowBlank). "" for none; NULL
	// on rows stored before it was.
	LookupNote string `gorm:"type:text"`
}

// MediaNote is a note on one item of a message row's media that the bot did
// not watch (Message.MediaNotes), such as "[Video 2:13, 48 MB: not watched —
// over the 20 MB limit]": TelegramMessageID is the item's message, one its
// row stands for (Message.MediaNotes): the row's own, or a listed item's.
//
// Its JSON is part of the compare-and-sets (stripRow, trimAlbumRow,
// blankDeletedArrival, the record write): each compares media_notes byte for
// byte, against its text as read when it read the row with it (storedJSON),
// or else against jsonColumn's marshalling of the row (writtenJSON). A stored
// value that does not re-marshal to the same bytes (keys in another order,
// a field more) matches only as read: a compare against the marshalling
// misses, and the writer reads the row again and writes on its next try
// (HC2-31, HC2-32; Task 4 blind r2 #1). Fields are therefore only ever
// appended, each with omitempty, and its tags are never renamed or
// reordered, so a compare against the marshalling holds on its first try;
// TestJSONColumns_AStoredValueReMarshalsToItsBytes pins the encoding of
// today's rows.
type MediaNote struct {
	TelegramMessageID int    `json:"id"`
	Note              string `json:"note"`
}

// Video is a video file a conversation sent, kept for lookups (video_store.go)
// until it expires: a video, a GIF, a round video or a video file. Its record
// names it within its bot and conversation (BotID and the conversation's key,
// as on Message) by Ref, "v1", "v2" and so on in the order they were saved,
// never given twice in one conversation (saveVideo). Its file is
// <videoRoot>/<BotID>/<conversation>/<Ref>/video.<ext> (videoRelDir).
//
// A video deleted for good (its message deleted, or never linked to one) is
// a tombstone: its directory removed, the record soft-deleted and stripped to
// its bot, conversation and Ref, the times too (videoTombstone), only so its
// Ref is never given again; a conversation keeps one at most, its newest.
type Video struct {
	gorm.Model
	BotID                uint   `gorm:"uniqueIndex:idx_video_ref,priority:1;index:idx_videos_bot_message,priority:1"`
	BusinessConnectionID string `gorm:"uniqueIndex:idx_video_ref,priority:2"`
	ChatID               int64  `gorm:"uniqueIndex:idx_video_ref,priority:3"`
	ThreadID             int    `gorm:"uniqueIndex:idx_video_ref,priority:4"`
	Ref                  string `gorm:"uniqueIndex:idx_video_ref,priority:5"`
	// MessageID is the stored Message row that shows its sheet, 0 until it is
	// linked (linkVideoToMessage); TelegramMessageID is the Telegram message
	// it came in, an album's item's own, which a deletion of that item finds
	// it by. idx_videos_bot_message is a bot's videos by their row: a delete
	// of rows reads their videos off it (videosOfRows), and the sweep its
	// unlinked ones (E10).
	MessageID         uint `gorm:"index:idx_videos_bot_message,priority:2"`
	TelegramMessageID int
	// Kind is the Telegram media it came as: "video", "animation",
	// "video_note" or "document".
	Kind string
	// Path is the file, "" once it is deleted: expired, evicted for the
	// store's cap, or the video deleted for good.
	Path          string
	Duration      float64
	Width, Height int
	SizeBytes     int64
	// KeyframeGap is the video's longest keyframe gap, in seconds, as its
	// intake's scan found it in the file's own packet flags and timestamps
	// (keyframeGapOf; HC2-9), and its whole length when the scan failed:
	// for an ordinary video the most of it a frame lookup has to decode
	// before the stretch it reads, for a file made to pass the check no
	// bound on that (maxLookupKeyframeGap: a screen, not a bound). A lookup
	// of a video whose gap is over maxLookupKeyframeGap is refused
	// (lookup), and its label says it has none (videoLabel). NULL on a
	// video's record means the record was stored before the column was,
	// or by an older binary, which writes no such column, run again after
	// a rollback: its lookups are allowed, until it expires. A tombstone
	// keeps none (videoTombstone).
	KeyframeGap *float64
	// ExpiresAt is when its lookups end and its file goes (the video
	// block's retention_hours from when it was saved).
	ExpiresAt time.Time `gorm:"index"`
}

type ChatMemory struct {
	Messages []Message
	Size     int

	// generation tells this memory from the one /clear replaced: a turn files
	// its reply only into the memory it read (fileReply), and a flush only
	// runs in the memory it read its want from. Set once, when the memory is
	// created.
	generation uint64

	// clearedThrough is the highest message id a clear sent elsewhere (an
	// admin's form) that created this memory, or one it replaced, deleted
	// (beginClear), 0 for a memory loaded from the database. A message at or
	// below it predates the clear and never joins.
	clearedThrough uint

	// clearedHard is the highest cutoff among the /clear_hard commands that
	// set or raised clearedThrough, 0 for none: a message at or below it that
	// never joined goes for good (deletedHard).
	clearedHard uint

	// sentClear is what the newest clear of the whole conversation sent in
	// it (handled last, whatever its message) reaches (beginClearWhere): a
	// message it reaches was deleted, and never joins; one sent after it
	// does (V1).
	sentClear clearReach

	// userCutoffs holds, per sender, what the newest /clear of their own
	// messages in this chat reaches (beginUserClear): a message of theirs it
	// reaches was deleted, and never joins. Kept as long as the memory, like
	// clearedThrough; guarded by chatMemoriesMu.
	userCutoffs map[int64]clearReach

	// clearedBefore are the /clear commands of the whole conversation, by
	// their Telegram messages: the one that created this memory, and those
	// that created the memories it replaced; userClearedBefore are, per
	// sender, the /clear commands sent here of their messages alone: their
	// own, and an admin's /clear <user_id> [chat_id] (beginUserClear, blind
	// G1 F3). A message of a sender such a clear covers (anyone's, for a
	// whole clear) sent before the command but handled after it, which no
	// row cutoff covers, was cleared all the same (siblingCleared, R1).
	// Guarded by chatMemoriesMu.
	clearedBefore     clearMarks
	userClearedBefore map[int64]clearMarks

	// handReplyID is the Telegram message id of the newest hand reply of the
	// business owner's in this conversation that is not deleted, 0 for none:
	// a customer message sent before it was answered by it (D1, S4), and
	// joins no later. Guarded by chatMemoriesMu.
	handReplyID int

	// answeredThrough is the highest sequence a model turn's recorded reply
	// covered: every answerable user message at or below it has been
	// answered. A message the owner's hand reply answered is no answerable
	// message (StoodDownBy): it never moves this. Written under
	// chatMemoriesMu; read under turnsMu too, where a text flush checks it
	// without taking the memory lock.
	answeredThrough atomic.Uint64

	// trimmedThrough is the highest sequence of a user message the window
	// trimmed out of this memory (trimLocked). A message a turn read
	// unanswered that is gone from memory since counts for what its reply
	// answers when at or below it (trimmedOf, HC2-67a), and for what a clear
	// or a deletion that runs meanwhile judges the turn by
	// (stopForRemovalLocked, scoped G1 F1). Guarded by chatMemoriesMu.
	trimmedThrough uint64

	// pinnedSeq is the media message that joined and that its turn has not
	// read yet (joinMedia, snapshotForMedia): the window's trim never drops
	// it. One at a time, as one turn holds the chat; 0 for none.
	pinnedSeq atomic.Uint64

	// lastUsed is the bot clock's monotonic reading when the memory was last
	// used (loadedChatMemory, getOrCreateChatMemory, a hold's release): the
	// idle sweep and the cap go by it (L1).
	lastUsed atomic.Int64

	// clearedAt is the monotonic reading of the newest clear that set the
	// memory's clear state, and clearFailed whether a clear's delete failed:
	// its clears are then kept, and it stays loaded, for the process's life
	// (L1, unloadLocked). Guarded by chatMemoriesMu.
	clearedAt   time.Duration
	clearFailed bool

	// filings is how many replies are being filed into this memory with
	// their rows still being written (fileReply, H8), and filingStamp the
	// latest of their stamps: a message joining at the end meanwhile is
	// stamped after it (stampAt). Guarded by chatMemoriesMu.
	filings     int
	filingStamp time.Time
}

// roleBusinessOwner is the UserRole of a message the business account itself
// sent in one of its Business chats (recordOwnerMessage): the business side of
// the conversation, as the bot's replies are, but written by a person.
const roleBusinessOwner = "business_owner"

// rolePeerBusiness is the UserRole of a message another business the bot
// serves sent into one of its Business chats (recordPeerMessage, R4): the
// other party's words, kept as context but never answered, so two
// businesses the bot serves cannot keep it answering itself.
const rolePeerBusiness = "peer_business"

const (
	ScopeStatsViewOwn        = "stats:view:own"
	ScopeStatsViewAny        = "stats:view:any"
	ScopeHistoryClearOwn     = "history:clear:own"
	ScopeHistoryClearAny     = "history:clear:any"
	ScopeHistoryClearHardOwn = "history:clear_hard:own"
	ScopeHistoryClearHardAny = "history:clear_hard:any"
	ScopeModelSet            = "model:set"
	ScopeUserPromote         = "user:promote"
	ScopeTTSUse              = "tts:use"
)

type Scope struct {
	gorm.Model
	Name string `gorm:"uniqueIndex"`
}

type Role struct {
	gorm.Model
	Name   string  `gorm:"uniqueIndex"`
	Scopes []Scope `gorm:"many2many:role_scopes;"`
}

type User struct {
	gorm.Model
	BotID      uint  `gorm:"uniqueIndex:idx_user_bot;index"`
	TelegramID int64 `gorm:"uniqueIndex:idx_user_bot;not null"`
	Username   string
	RoleID     uint
	Role       Role `gorm:"foreignKey:RoleID"`
	IsOwner    bool `gorm:"default:false"`
}

func (User) TableName() string {
	return "users"
}
