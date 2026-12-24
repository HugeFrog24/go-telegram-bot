package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf16"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"golang.org/x/sync/errgroup"
	"gorm.io/gorm"
)

// handleVoiceMessage answers a voice note as its own committed turn.
func (b *Bot) handleVoiceMessage(ctx context.Context, message *models.Message, userMsg Message, to replyTarget, userID int64, username, firstName, lastName string, isPremium bool, languageCode string, messageTime int) {
	if b.connectionDropped(to, "voice note") {
		return
	}
	// In a Business chat business.voice_notes decides, and first: off, the
	// customer gets its refusal whether or not the bot has an ElevenLabs key
	// (on, it has one: validateConfig). Elsewhere a bot with no key
	// understands no voice note, and the tts:use scope decides after that
	// (voiceAllowed).
	business := to.businessConnectionID != ""
	if business && !b.voiceAllowed(to, userID) {
		b.refuseVoice(ctx, to, voiceRefusal(to))
		return
	}
	if b.config.ElevenLabsAPIKey == "" {
		b.refuseVoice(ctx, to, "I don't understand voice messages.")
		return
	}
	if !business && !b.voiceAllowed(to, userID) {
		b.refuseVoice(ctx, to, voiceRefusal(to))
		return
	}
	// A Business chat's cap, as the note's sender states its length and
	// size: over it, it is not even downloaded (voiceOverCap).
	if voiceOverCap(to, message.Voice) {
		InfoLogger.Printf("[%s] voice note %d in chat %v not transcribed: over the cap as its sender states it (%d s, %d bytes)",
			b.config.ID, userMsg.ID, to.conv(), message.Voice.Duration, message.Voice.FileSize)
		b.refuseVoice(ctx, to, voiceTooLong)
		return
	}

	// The note is checked as a media item is (mediaItemLive), before its
	// audio is downloaded, again once it is, and once more as each attempt
	// of its request to ElevenLabs starts to send the audio (transcribeVoice's
	// live, on each attempt's body's first Read; net/http sends the request
	// again on a kept-alive connection that failed before writing it, or one
	// HTTP/2 turned away, and three attempts at most send the audio,
	// speechAttempts): one a clear covers, or a deletion took, by then is
	// not sent there. One taken while its audio goes out, or while
	// ElevenLabs transcribes it, was sent, and is not recalled; the check
	// once its transcript is back drops that.
	if err := b.mediaItemLive(userMsg, message.ID, beforeFetch); err != nil {
		InfoLogger.Printf("[%s] voice note %d in chat %v not transcribed: %v", b.config.ID, userMsg.ID, to.conv(), err)
		return
	}
	// The note is transcribed before it asks for the chat (prepare first), so
	// text sent meanwhile is answered first, by a turn of its own. A disable
	// of its connection meanwhile cancels the transcription, so its audio
	// never goes to ElevenLabs after it.
	transcribeCtx, transcribed := b.connectionWork(ctx, to.businessConnectionID)
	transcript, err := b.withTyping(transcribeCtx, to, func() (string, error) {
		return b.transcribeVoiceUpTo(transcribeCtx, message.Voice.FileID, b.voiceDownloadLimit(to), time.Duration(message.Voice.Duration)*time.Second,
			func() error { return b.mediaItemLive(userMsg, message.ID, beforeUpload) })
	})
	transcribed()
	if b.connectionDropped(to, "voice note") {
		return // disabled while the note was transcribed
	}
	if err := b.mediaItemLive(userMsg, message.ID, beforeUpload); err != nil {
		// Cleared or deleted while its audio downloaded or while an attempt
		// of its request to ElevenLabs connected (none of that attempt's
		// audio was sent; an earlier one an HTTP/2 server turned away may
		// have sent it), or while it was transcribed: its transcript is not
		// stored, no turn starts for it, and nothing is said.
		InfoLogger.Printf("[%s] voice note %d in chat %v dropped: %v", b.config.ID, userMsg.ID, to.conv(), err)
		return
	}
	switch {
	case errors.Is(err, errVoiceCheckPanicked):
		// The transcription's own check panicked as an attempt of its
		// request started to send the audio, on net/http's goroutine
		// (recovered and logged there: liveBody): none of that attempt's
		// audio went out, nor any later one's. Nothing is said, as when a
		// check on this goroutine panics (recoverPanic).
		InfoLogger.Printf("[%s] voice note %d in chat %v not transcribed: its check failed: %v", b.config.ID, userMsg.ID, to.conv(), err)
		return
	case to.businessConnectionID != "" && errors.As(err, new(voiceTooLarge)):
		// Its own download ran past a Business chat's cap
		// (voiceDownloadLimit), whatever length its sender stated: not
		// fetched (getFile named it larger) or cut off there, and none of
		// its audio went to ElevenLabs. ElevenLabs' transcript past
		// media.sttBytes is errTooLarge too, but no voiceTooLarge: the note
		// was sent, and its sender is told it was not understood, below.
		InfoLogger.Printf("[%s] voice note %d in chat %v not transcribed: its download is over the cap: %v", b.config.ID, userMsg.ID, to.conv(), err)
		b.refuseVoice(ctx, to, voiceTooLong)
		return
	case errors.Is(err, errPhotoCleared):
		// The transcription's own check refused the note (transcribeVoice's
		// live: errPhotoCleared, or errItemDeleted, which wraps it) though
		// the check above passed: a note a clear or a deletion took, never
		// one ElevenLabs could not understand. Nothing is said.
		InfoLogger.Printf("[%s] voice note %d in chat %v not transcribed: %v", b.config.ID, userMsg.ID, to.conv(), err)
		return
	}
	if err == nil && strings.TrimSpace(transcript) == "" {
		err = errors.New("empty transcript")
	}
	if err != nil {
		// A note still live whose transcription failed (its download,
		// ElevenLabs' request or answer, an empty transcript), its request
		// sent again past its bound among them (errSpeechResentTooOften):
		// its sender is told.
		ErrorLogger.Printf("[%s] Error transcribing voice message from user %d: %s", b.config.ID, userID, loggedError(err))
		b.refuseVoice(ctx, to, "Sorry, I couldn't understand your voice message.")
		return
	}
	userMsg.Text = transcript
	written := b.db.Model(&Message{}).Where("id = ?", userMsg.ID).Update("text", transcript)
	if err := written.Error; err != nil {
		// The note would join as its placeholder, and its words be lost
		// unsaid: its sender is told instead, as when its row's store fails,
		// and its row stays aside.
		ErrorLogger.Printf("[%s] writing the transcript of voice note %d in chat %v: %v", b.config.ID, userMsg.ID, to.conv(), err)
		b.sendNotice(ctx, to, "Sorry, I had trouble saving your message.")
		return
	}
	if written.RowsAffected == 0 {
		InfoLogger.Printf("[%s] voice note %d in chat %v dropped: a clear deleted it as its transcript was written", b.config.ID, userMsg.ID, to.conv())
		return // no turn for it
	}

	// Voice is a committed media turn: it waits for the chat and is never
	// restarted, so a text sent right after a voice note is answered afterwards.
	deliverCtx := ctx // for the status message: ending the turn does not cancel it
	media, ok := b.beginMediaTurn(ctx, to, userID, userMsg)
	if !ok {
		return // its update's context ended while it waited
	}
	turn := media.turn
	defer b.endTurn(turn)
	ctx = media.ctx

	stopTyping := b.startChatAction(ctx, to, models.ChatActionTyping)
	defer stopTyping()

	// The note joins the conversation only now, as its transcript: until then
	// no other turn could read its placeholder, cover it, or answer it.
	joinedNote, outcome := b.joinMedia(userMsg, &media)
	if outcome != joinOK {
		b.noticeJoinFailed(deliverCtx, to, outcome) // or /clear removed the note first
		return
	}

	// Notes show while the model works. Once it is done, notes end: one still
	// waiting is dropped, so none first appears during speech synthesis. The
	// deferred close removes a status message already shown once the audio,
	// or its text fallback, is out.
	sinks := replySinks{onLookups: b.lookupSink(turn), onCited: b.citedSink(turn)}
	freezeStatus, closeStatus := noStatus, noStatus
	if status := b.startStatusLine(media.ctx, deliverCtx, to); status != nil {
		sinks.onNote = status.note
		freezeStatus, closeStatus = status.freeze, status.close
	}
	defer closeStatus()

	// Switch the indicator once the model is done and synthesis begins, so the
	// client shows "recording audio" rather than "typing" for a voice reply.
	stopRecording := noStatus
	defer func() { stopRecording() }()
	v := voiceAnswer{
		turn: turn, to: to, noteSeq: joinedNote.Seq, freezeStatus: freezeStatus, closeStatus: closeStatus,
		ask: func(ctx context.Context, history []anthropic.BetaMessageParam) (string, error) {
			return b.getAnthropicResponse(ctx, to.conv(), history, false, username, firstName, lastName, isPremium, languageCode, messageTime, sinks)
		},
		failed: func(err error) string { return b.anthropicErrorReplyIn(to, err, userID) },
		speaking: func() {
			stopTyping()
			stopRecording()
			stopRecording = b.startChatAction(ctx, to, models.ChatActionUploadVoice)
		},
	}
	for b.answerVoice(ctx, v) {
		// A clear of the whole conversation caught the answer before it went
		// out: it is written again, from what the clear left (claimReply).
	}
}

// voiceAnswer is what a try at a voice note's answer needs (answerVoice):
// its turn, where it goes, the note's memory sequence, how to ask the model
// and what to say when that fails, its status line's calls, and the switch
// of the chat action to "recording audio".
type voiceAnswer struct {
	turn                      *chatTurn
	to                        replyTarget
	noteSeq                   uint64
	ask                       func(ctx context.Context, history []anthropic.BetaMessageParam) (string, error)
	failed                    func(err error) string
	freezeStatus, closeStatus func()
	speaking                  func()
}

// answerVoice is one try at a voice note's answer: it reads memory up to the
// note, asks the model, and speaks the answer (speakReply), or sends the
// error reply; an unfinished answer (unfinishedAnswer) gets both. It reports
// whether the answer must be written again (errReplyRedo).
func (b *Bot) answerVoice(ctx context.Context, v voiceAnswer) (again bool) {
	contextMessages, unanswered := b.snapshotForMedia(v.turn, b.getOrCreateChatMemory(v.to.conv()), v.noteSeq)
	if !unanswered || b.connectionDropped(v.to, "voice note") {
		return false // its sender's /clear took the note out of memory, or its connection was disabled
	}
	response, err := v.ask(ctx, contextMessages)
	v.freezeStatus()
	if b.clearedTurn(v.turn) {
		return false
	}
	failed := func(err error) string {
		v.closeStatus()
		return v.failed(err) // logs the error (anthropicErrorReplyIn)
	}
	if err != nil && response == "" {
		err = b.sendErrorReply(ctx, v.turn, v.to, failed(err))
	} else {
		v.speaking()
		err = b.endHeldAnswer(ctx, v.turn, v.to, b.speakReply(ctx, v.turn, v.to, response), err, failed)
	}
	if errors.Is(err, errReplyRedo) {
		return true
	}
	if err != nil {
		ErrorLogger.Printf("[%s] sending the answer to a voice note in chat %v: %s", b.config.ID, v.to.conv(), loggedError(err))
	}
	b.sendSources(ctx, v.turn, v.to, v.closeStatus)
	return false
}

// speakReply sends response as turn's voice reply, in pieces the speech
// model takes in one request each (ttsCharLimit), split at paragraph, line
// and word boundaries: a piece is spoken (generateSpeech) and sent as audio
// before the next is spoken. The caller files what went out, once
// (endHeldAnswer). Splitting rather than cutting the reply short keeps every
// word of it; ElevenLabs says to split longer text into several requests. At
// most media.voiceChars of it are spoken, cut at a boundary, and its speech
// and audio sends end within media.voiceTimeout in all. From the first piece
// that cannot be spoken, or whose audio does not go out, in time or at all,
// and past the cap, the rest goes out as text (sendReply). Nothing more goes
// out of a turn a clear or a disable stopped meanwhile (errStaleReply).
// errReplyRedo: a clear of the whole conversation caught the reply before
// any of it went out.
func (b *Bot) speakReply(ctx context.Context, turn *chatTurn, to replyTarget, response string) error {
	spoken := response // what of it is spoken: up to the cap
	if capped := splitText(response, b.media.voiceChars, oneUnit); len(capped) > 1 {
		spoken = response[:capped[0].end]
		InfoLogger.Printf("[%s] voice reply in chat %v is over %d characters: the rest goes out as text", b.config.ID, to.conv(), b.media.voiceChars)
	}
	speech, cancel := context.WithTimeout(ctx, b.media.voiceTimeout)
	defer cancel()
	start := 0 // where the reply not yet out begins
	for _, piece := range splitText(spoken, b.ttsCharLimit(), oneUnit) {
		audio, err := b.generateSpeech(speech, piece.text)
		if b.clearedTurn(turn) {
			return errStaleReply
		}
		if err == nil {
			err = b.sendVoiceReply(speech, turn, to, piece.text, audio)
			switch {
			case err == nil:
				start = piece.end
				continue
			case errors.Is(err, errConnectionStopped):
				return errStaleReply
			case errors.Is(err, errStaleReply), errors.Is(err, errReplyRedo):
				return err
			}
			ErrorLogger.Printf("[%s] Error sending audio to chat %d, falling back to text: %s", b.config.ID, to.chatID, loggedError(err))
		} else {
			ErrorLogger.Printf("[%s] Error generating speech, falling back to text: %s", b.config.ID, loggedError(err))
		}
		_, err = b.sendReply(ctx, turn, to, response[start:], replyWhole)
		return err
	}
	if strings.TrimSpace(response[start:]) != "" {
		_, err := b.sendReply(ctx, turn, to, response[start:], replyWhole) // past the cap
		return err
	}
	return nil
}

// sendVoiceReply sends audio, the spoken text, as part of turn's reply, which
// it holds whole (sendClaimed), sent again after a 429 (withFloodRetries);
// the text is noted as gone out once Telegram took the audio, or may have
// (mayHaveReached).
func (b *Bot) sendVoiceReply(ctx context.Context, turn *chatTurn, to replyTarget, text string, audio []byte) error {
	_, err := b.sendClaimed(turn, replyWhole, func(budget *floodBudget) (delivered, error) {
		id, maybe, err := b.withFloodRetries(ctx, budget, func(ctx context.Context) (int, error) { return b.sendAudio(ctx, to, audio) })
		if maybe {
			// It may be out: it counts as sent, and nothing more goes out,
			// its text fallback included, which could repeat it.
			WarnLogger.Printf("[%s] an audio message to chat %v may have reached it before its send failed (%s): it counts as sent",
				b.config.ID, to.conv(), loggedError(err))
			return delivered{text: text, lost: true, maybe: true}, err
		}
		if err != nil {
			return delivered{}, err
		}
		got := delivered{text: text}
		if id != 0 {
			got.ids = []int{id}
		}
		return got, nil
	})
	return err
}

// sendAudio sends audio to the target once, and returns the message's
// Telegram id (0 when Telegram named none); never through a Business
// connection the bot no longer serves.
func (b *Bot) sendAudio(ctx context.Context, to replyTarget, audio []byte) (int, error) {
	if b.connectionStopped(to.businessConnectionID) {
		ErrorLogger.Printf("[%s] not sending audio to chat %d: business connection %s %v", b.config.ID, to.chatID, to.businessConnectionID, errConnectionStopped)
		return 0, errConnectionStopped
	}
	sent, err := b.tgBot.SendAudio(ctx, &bot.SendAudioParams{
		ChatID:                to.chatID,
		MessageThreadID:       to.messageThread(),
		DirectMessagesTopicID: to.directMessagesTopic(),
		BusinessConnectionID:  to.businessConnectionID,
		Audio:                 &models.InputFileUpload{Filename: "response.mp3", Data: bytes.NewReader(audio)},
	})
	if err != nil || sent == nil {
		return 0, err
	}
	return sent.ID, nil
}

// refuseVoice tells the user why a voice note will not be answered. Its row
// stays aside: it never joins the conversation.
func (b *Bot) refuseVoice(ctx context.Context, to replyTarget, notice string) {
	if err := b.sendResponse(ctx, to, notice); err != nil {
		ErrorLogger.Printf("[%s] Error sending voice notice: %s", b.config.ID, loggedError(err))
	}
}

// uploadPhotoFromItem downloads the photo on ctx, then uploads it on a
// context of its own (uploadItemImage). An upload does not start once ctx
// has ended. The photo is checked on its own before its download, again
// before its upload (mediaItemLive), and once more as its upload's journal
// entry is written (live, uploadItemImage): one whose row is cleared, or
// whose own message is deleted, by then is not fetched, or not uploaded
// (errPhotoCleared, errItemDeleted).
func (b *Bot) uploadPhotoFromItem(ctx context.Context, item *models.Message, row Message) (string, error) {
	if err := b.mediaItemLive(row, item.ID, beforeFetch); err != nil {
		return "", err // cleared or deleted before its download: never fetched
	}
	photo := largestPhotoSize(item.Photo)
	data, err := b.downloadTelegramFile(ctx, photo.FileID)
	if err != nil {
		return "", fmt.Errorf("download %s: %w", photo.FileID, err)
	}
	live := func() error {
		if err := b.mediaItemLive(row, item.ID, beforeUpload); err != nil {
			return err // cleared, deleted, or its connection disabled: nothing is uploaded
		}
		if err := ctx.Err(); err != nil {
			// Its album failed, or was cleared, while it was checked: an upload
			// started now would only be deleted again.
			return fmt.Errorf("download %s: %w", photo.FileID, err)
		}
		return nil
	}
	if err := live(); err != nil {
		return "", err
	}
	return b.uploadItemImage(ctx, row, item.ID, data, live)
}

// uploadItemImage uploads data, the JPEG of item itemID of media row row (a
// photo, or a video's sheet), to the Files API on a context of its own:
// once started, an upload is never cut off by ctx (a sibling's failure, or
// a clear, cancels it), as the file could exist on the Files API with an id
// that never comes back. It finishes, or times out. It does not start
// before its journal entry is committed (UploadJournal), and it expires as
// every upload of the bot's does (uploadExpiry).
//
// live is its caller's check of the item (mediaItemLive, and the caller's
// ctx), asked again once the entry is committed, which can take a while:
// an item a clear or a deletion took while its entry was written is not
// uploaded, and its entry is closed, as nothing was sent. live's refusal
// is returned as it is (errPhotoCleared, errItemDeleted). What is left
// between that check and the upload is the request's connect and send: an
// item taken then is uploaded, then deleted again.
//
// An upload that fails for a reason that may pass (uploadAnswer's resend:
// no answer, or one cut short, a 408, 409, 429 or 5xx, or as the answer's
// x-should-retry says) is sent again, uploadAttempts times in all at most,
// within the same photoUploadTimeout, after the wait its answer names, or
// else a backoff (uploadRetryDelay), when that wait fits in what is left of
// it; otherwise, and once that has run out, it is not. Each attempt has a
// nonce, a name and a journal entry of its own, live asked once that entry
// is committed, and is one request, which the SDK's retries never send
// again, nor anything else once the Files API may have taken it
// (upload_retry.go): each file the Files API may store is named by an
// entry of its own. An attempt the Files API refused outright stored
// nothing (uploadAnswer's refused: a 400 to 499 but a 408 or 409), and its
// entry is closed at once; any other failed attempt's (a 2xx answer that
// names no file among them: errNoFileID) stays open, for the reconcile,
// which deletes its file if one was stored, or until its life ends
// (dropStaleJournal). The last attempt's error is returned.
func (b *Bot) uploadItemImage(ctx context.Context, row Message, itemID int, data []byte, live func() error) (string, error) {
	uploadCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), photoUploadTimeout)
	defer cancel()
	for attempt := 1; ; attempt++ {
		nonce, err := newUploadNonce()
		if err != nil {
			return "", err
		}
		filename := formatUploadFilename(b.install, b.botID, row.ChatID, itemID, nonce, "jpg")
		// Its journal entry first, with its name, nonce and all: an upload
		// that never comes back keeps it, for the reconcile; one whose entry
		// is not committed is not made, and fails as any upload does.
		entry, err := b.openJournal(filename)
		if err != nil {
			return "", err
		}
		if err := live(); err != nil {
			b.closeJournalEntries([]uint{entry})
			return "", err
		}
		var answer uploadAnswer
		fileID, err := b.uploadImageToAnthropic(uploadCtx, data, filename, "image/jpeg", answer.watch())
		if err == nil {
			b.uploadLanded(fileID, entry)
			return fileID, nil
		}
		if answer.refused() {
			b.closeJournalEntries([]uint{entry}) // nothing was stored
		}
		if attempt == uploadAttempts || !answer.resend() || !waitToResend(uploadCtx, uploadRetryDelay(answer.res, attempt-1)) {
			return "", err
		}
	}
}

// photoUploadTimeout bounds one photo's upload, its resends with it
// (uploadItemImage), which nothing else cancels.
const photoUploadTimeout = 2 * time.Minute

// mediaRequest is the turn request a media message of userID's to answers
// with: its sender, as the turn's system prompt and context name them.
func mediaRequest(ctx context.Context, to replyTarget, userID int64, username, firstName, lastName string,
	isPremium bool, languageCode string, messageTime int) turnRequest {
	return turnRequest{
		ctx: ctx, userID: userID,
		username: username, firstName: firstName, lastName: lastName,
		languageCode: languageCode, isPremium: isPremium, messageTime: messageTime,
	}.to(to)
}

// handlePhotoMessage answers a single photo as its own committed turn
// (handleMediaItems; items is its message). row is the message stored aside
// on its arrival (storePhotoArrival); its upload is recorded on it by the
// single message's record write (recordMediaRow, recordMedia), and a clear
// that deleted it meanwhile refuses the photo.
func (b *Bot) handlePhotoMessage(
	ctx context.Context,
	items []*models.Message,
	row Message,
	to replyTarget,
	userID int64,
	username, firstName, lastName string,
	isPremium bool,
	languageCode string,
	messageTime int,
) {
	b.handleMediaItems(ctx, items, row, to, mediaRequest(ctx, to, userID, username, firstName, lastName, isPremium, languageCode, messageTime), false, nil)
}

// handleAlbumMessage answers an album, taken off its buffer (flushTaken),
// as its own committed turn (handleMediaItems). row is its message, stored
// aside as its first item arrived (storeAlbumArrival); its items' uploads
// are recorded on it by the album's record write (recordMediaRow,
// recordAlbum), routed so by this caller, never by the row's list, with
// the caption edits the album kept until then (edits; nil: none kept).
func (b *Bot) handleAlbumMessage(ctx context.Context, items []*models.Message, row Message, to replyTarget, req turnRequest, edits *albumEdits) {
	b.handleMediaItems(ctx, items, row, to, req, true, edits)
}

// handleMediaItems uploads items, a photo's or an album's
// (uploadPhotoItems), records them on row (recordMediaRow: an album's by
// the album's write, with edits, its caption edits kept until then), and
// answers it (answerMedia); a clear that deleted the row meanwhile refuses
// it.
func (b *Bot) handleMediaItems(ctx context.Context, items []*models.Message, row Message, to replyTarget, req turnRequest, album bool, edits *albumEdits) {
	if len(items) == 0 || b.connectionDropped(to, "photo") {
		return
	}
	// An album with videos holds its conversation's video job, as a single
	// video does (takeVideoJob), from before its items are fetched until its
	// record write ended, written or not: one conversation's videos are
	// watched and recorded one at a time, in the order they asked, an
	// album's with its other items. Its video items take a slot each, one at
	// a time (prepareAlbumVideo).
	k, holding := to.conv(), false
	if album && slices.ContainsFunc(items, func(m *models.Message) bool { _, ok := b.albumVideo(m); return ok }) {
		if err := b.takeConversationJob(ctx, k); err != nil {
			InfoLogger.Printf("[%s] album row %d in chat %v not answered: its update ended while it waited for its video job", b.config.ID, row.ID, k)
			return
		}
		holding = true
		defer func() {
			if holding {
				b.handOnConversationJob(k)
			}
		}()
	}

	// The Files API uploads depend on nothing the chat's running turn is doing,
	// so they overlap it instead of queueing behind it. On an album this is the
	// longest wait in the bot, and the typing indicator covers it.
	started := b.guardedNow() // the uploads expire no sooner than counted from now
	var up photoUploads
	_, err := b.withTyping(ctx, to, func() (string, error) {
		var err error
		up, err = b.uploadPhotoItems(ctx, items, row, to)
		return "", err
	})
	if err == nil && len(up.fileIDs) == 0 {
		// Every photo of it was deleted before its upload (errItemDeleted):
		// the deletions apply to its row, which goes with its last photo,
		// its caption with it; a deletion owed goes when paid.
		InfoLogger.Printf("[%s] photo message %d in chat %v not uploaded: its photos were deleted", b.config.ID, row.ID, to.conv())
		b.discardIfDeleted(row)
		return
	}
	if err != nil {
		return // its row stays aside
	}
	rec := mediaRecord{images: up.fileIDs, items: up.messageIDs, labels: up.labels, expire: b.uploadsExpireAt(started)}
	if album {
		// The row stands for every item's message: each picture's, and as
		// its own Telegram id the one the caption is on, which an edit
		// names. An edit of it kept until now is its caption.
		rec.album, rec.text, rec.own, rec.edits = true, up.caption, up.captionID, edits
	}
	kept, ok := b.recordMediaRow(ctx, row, rec, to, "photo")
	if holding {
		holding = false
		b.handOnConversationJob(k) // the record write ended: the conversation's next video goes on
	}
	// The album's videos whose items its row no longer lists (its record
	// not written, a deletion meanwhile) go with them.
	if lost := slices.DeleteFunc(slices.Clone(up.videos), func(v Video) bool {
		return ok && slices.Contains(kept.TelegramMessageIDs, v.TelegramMessageID)
	}); len(lost) > 0 {
		b.dropVideos(lost, "its album item's record was not written")
	}
	if !ok {
		return
	}
	b.answerMedia(ctx, kept, to, req, "photo")
}

// recordMediaRow records rec, what a media message's preparation made of it
// (its uploads with their messages and labels, its notes, its caption), on
// row, its row stored aside at its arrival, and returns the row as it is
// kept, once the deletions handled meanwhile are applied to it; false when
// nothing of it is left to answer. A single message's row takes its
// compare-and-set record write (recordMedia), an album's the album's
// (recordAlbum), as rec says (rec.album, its caller's to say), so a caption
// edited during the preparation survives either. The uploads of an album's
// items a deletion took during its write are deleted again: no row holds
// them. Its update's context ended, a write that failed, and a row a clear
// or a deletion took meanwhile each end it: rec's uploads are deleted again
// (no row holds them), and a write that failed is told, as it always was.
// what names the media ("photo", "video") in its logs.
func (b *Bot) recordMediaRow(ctx context.Context, row Message, rec mediaRecord, to replyTarget, what string) (Message, bool) {
	if ctx.Err() != nil {
		// Its update's context ended while it uploaded (the bot is shutting
		// down): no turn can run for it, and no reply would go out. Its row
		// stays aside and unanswered, and its uploads go.
		InfoLogger.Printf("[%s] %s message %d in chat %v dropped: its update ended during its upload", b.config.ID, what, row.ID, to.conv())
		b.compensatingDelete(ctx, 0, rec.images) // not recorded on its row yet
		return Message{}, false
	}
	id := row.ID
	write := b.recordMedia
	if rec.album {
		write = b.recordAlbum
	}
	row, recorded, err := write(row, rec)
	if err == nil && recorded {
		if left := slices.DeleteFunc(slices.Clone(rec.images), func(fid string) bool { return slices.Contains(row.ImageFileIDs, fid) }); len(left) > 0 {
			b.compensatingDelete(ctx, 0, left) // an album's items a deletion took meanwhile: no row holds their uploads
		}
		// A deletion of the album's photos handled during their upload,
		// before the row named them: they go, and the rest goes on.
		kept, whole := b.discardIfDeleted(row)
		return kept, !whole
	}
	b.compensatingDelete(ctx, 0, rec.images) // its row does not hold them
	if err != nil {
		ErrorLogger.Printf("[%s] recording the uploads of %s message %d failed: %v", b.config.ID, what, id, err)
		b.sendNotice(ctx, to, "Sorry, I had trouble saving your message.")
	} else {
		// A /clear, or a deletion (a Business deletion among them), took
		// its row while it was prepared: the record write found none.
		InfoLogger.Printf("[%s] %s message row %d dropped: a clear or a deletion took it before its record was written", b.config.ID, what, id)
	}
	return Message{}, false
}

// answerMedia answers media message row, recorded and kept
// (recordMediaRow), as its own committed media turn: it waits for the chat
// and is never restarted (beginMediaTurn), joins memory as its row is then
// (joinMedia, asStored: its images, their labels and its notes as
// recorded), and is answered from memory up to it. Uploads a turn that does
// not get to answer it leaves unheld are deleted, its videos with its
// row's. what names the media ("photo", "video") in its logs.
func (b *Bot) answerMedia(ctx context.Context, row Message, to replyTarget, req turnRequest, what string) {
	finalUploaded := row.ImageFileIDs
	// Photos are committed media turns: they wait for the chat and are never
	// restarted.
	media, ok := b.beginMediaTurn(ctx, to, req.userID, row)
	if !ok {
		b.compensatingDelete(ctx, row.ID, finalUploaded) // its update's context ended while it waited
		return
	}
	turn := media.turn

	// The photo joins once; a turn that writes its reply again (claimReply)
	// only reads memory again.
	var joinedPhoto Message
	joined := false
	b.runTurn(turn, media.ctx, req, func(ctx context.Context, out replyOutput) (string, error) {
		if !joined && req.ctx.Err() != nil {
			// Its update's context ended before its turn could read it: as
			// when it ended during the upload, the photo stays aside and
			// unanswered, and its uploads go.
			b.compensatingDelete(ctx, row.ID, finalUploaded)
			return "", errTurnSilent
		}
		var outcome joinOutcome
		if !joined {
			joinedPhoto, outcome = b.joinMedia(row, &media)
			joined = outcome == joinOK
		}
		if !joined {
			// Its row stays aside, unless a clear refused it, which deleted
			// it as it deleted the rest (deleteCleared, deleteSibling), or
			// one that landed during its join's write, whose own delete
			// takes it (keepJoined: if that delete fails, the row is left
			// live, not aside); and its uploads go; but a photo the business
			// owner's hand reply answered keeps them with its row:
			// if that reply is deleted, the photo is answered after all, and
			// if the photo is deleted, or cleared for good, they go with
			// its row.
			if outcome != joinAnswered {
				b.compensatingDelete(ctx, row.ID, finalUploaded)
			}
			b.noticeJoinFailed(req.ctx, to, outcome)
			return "", errTurnSilent
		}

		// The memory the photo just joined, which /clear may have replaced
		// since this turn began.
		contextMessages, unanswered := b.snapshotForMedia(turn, b.getOrCreateChatMemory(to.conv()), joinedPhoto.Seq)
		if !unanswered {
			b.compensatingDelete(ctx, row.ID, finalUploaded) // its sender's /clear took the photo out of memory
			return "", errTurnSilent
		}
		if b.connectionDropped(to, what) {
			return "", errTurnSilent // its row and uploads stay, for the connection's history
		}
		response, err := b.getAnthropicResponse(
			ctx, to.conv(), contextMessages, false,
			req.username, req.firstName, req.lastName, req.isPremium, req.languageCode, req.messageTime,
			out.sinks(),
		)
		if b.clearedTurn(turn) && !b.photoRowLive(row) {
			// A clear deleted the photo's row: its uploads go too. A turn
			// stopped otherwise (its connection disabled) leaves the photo,
			// uploads and all, in the conversation.
			b.compensatingDelete(ctx, row.ID, finalUploaded)
		}
		return response, err
	})
}

// uploadPhotoItems uploads every photo in items to the Files API in parallel
// and returns their file ids with the album caption. On any failure it deletes
// the uploads that did succeed, tells the user, and returns errTurnSilent.
// A failed download cancels the downloads still running, never an upload
// already started (uploadPhotoFromItem): every upload that started has come
// back, with its id or not, before the deletes run.
//
// A photo a /clear deleted is not uploaded (mediaItemLive, checked before
// and after each download, and again as its upload's journal entry is
// written: uploadItemImage); it fails nothing else, and calls off the album's
// other downloads: the uploads already started finish, every one that came
// back is deleted, and nothing is said. An upload already in flight when
// the clear lands is not cancelled by it either: no clear reaches it (that
// would take a registry of each chat's uploads), so it finishes, and the
// compensation after it deletes it (here, or recordMediaRow).
//
// A photo whose own message was deleted by then (errItemDeleted: its
// tombstone, or its deletion owed) is dropped alone: the others go on, and
// it leaves the album, its caption with it, as a photo deleted before the
// album was flushed does (flushTaken).
//
// An album's videos (albumVideo, with video on) are prepared one at a
// time, in item order, beside the photos' uploads (prepareAlbumVideo):
// each gets its picture and label, a deleted one leaves the album as a
// deleted photo does, and one that sees a clear calls off the photos'
// downloads as a photo does. A video item's own failure is its picture,
// never the album's failure; a picture's upload that fails fails the album
// as a photo's does. No item begins once the album failed or was cleared,
// and none already begun is cut off (its update's context alone ends it):
// the album waits for it, then deletes what it uploaded and drops the
// videos it saved.
func (b *Bot) uploadPhotoItems(ctx context.Context, items []*models.Message, row Message, to replyTarget) (photoUploads, error) {
	uploaded, labels := make([]string, len(items)), make([]string, len(items))
	dropped := make([]bool, len(items))
	var cleared atomic.Bool
	g, gctx := errgroup.WithContext(ctx)
	// The downloads' own context: an item that sees a clear calls off the
	// others' downloads, as nothing of the album is uploaded any more, while
	// the uploads already started go on (uploadPhotoFromItem), and are
	// deleted once back.
	downloads, stopDownloads := context.WithCancel(gctx)
	defer stopDownloads()
	for i, item := range items {
		if len(item.Photo) == 0 {
			continue
		}
		i, item := i, item
		g.Go(func() (err error) {
			defer func() {
				if r := recover(); r != nil { // the panic boundary, with the upload failed
					b.logPanic("photo upload", r)
					err = errUploadPanicked
				}
			}()
			fileID, err := b.uploadPhotoFromItem(downloads, item, row)
			switch {
			case errors.Is(err, errItemDeleted):
				dropped[i] = true // that photo alone: the rest of the album goes on
				return nil
			case errors.Is(err, errPhotoCleared):
				cleared.Store(true) // not a failure: the album's uploads already started go on
				stopDownloads()
				return nil
			case err != nil:
				return err
			}
			uploaded[i] = fileID
			return nil
		})
	}
	var videos []Video // the album's videos watched, saved and linked; the video items' goroutine's until the Wait
	if slices.ContainsFunc(items, func(m *models.Message) bool { _, ok := b.albumVideo(m); return ok }) {
		// Each video item is one message to its sender's limits: the album's
		// own admission, as its first item arrived (or at its flush, when a
		// /clear covered that item: admitAtFlush), paid for its photos, or,
		// with none, for its first video item. Once an item is busy, the
		// rest are busy at once: its wait for a slot ran out; its sender's
		// own place in the video line was taken; or, a sender chat's, its
		// wait for the line's shared place ran out, or it gave way there to
		// a job behind its album.
		av := &albumVideoItems{paid: !slices.ContainsFunc(items, func(m *models.Message) bool { return len(m.Photo) > 0 })}
		g.Go(func() (err error) {
			defer func() {
				if r := recover(); r != nil { // the panic boundary, with the album failed
					b.logPanic("album video", r)
					err = errUploadPanicked
				}
			}()
			for i, item := range items {
				w, ok := b.albumVideo(item)
				if !ok {
					continue
				}
				if gctx.Err() != nil || cleared.Load() {
					return nil // the album failed, or was cleared: no item more begins
				}
				pic, err := b.prepareAlbumVideo(ctx, row, item, w, senderOf(item).limitIn(to), av)
				switch {
				case errors.Is(err, errItemDeleted):
					dropped[i] = true // that item alone: the rest of the album goes on
				case errors.Is(err, errPhotoCleared):
					cleared.Store(true)
					stopDownloads()
					return nil
				case err != nil:
					return err
				default:
					uploaded[i], labels[i] = pic.fileID, pic.label
					if pic.video.ID != 0 {
						videos = append(videos, pic.video)
					}
				}
			}
			return nil
		})
	}
	if err := g.Wait(); err != nil || cleared.Load() {
		var successful []string
		for _, fid := range uploaded {
			if fid != "" {
				successful = append(successful, fid)
			}
		}
		b.compensatingDelete(ctx, 0, successful) // no row holds them yet
		if len(videos) > 0 {
			b.dropVideos(videos, "its album was not answered")
		}
		// A clear can land while the album downloads and still not be what
		// failed it first (a download error came back before any item saw
		// the clear): the album is cleared all the same, and nothing is said.
		if cleared.Load() || !b.photoRowLive(row) {
			InfoLogger.Printf("[%s] photo message %d in chat %d not uploaded: a clear deleted it", b.config.ID, row.ID, to.chatID)
			return photoUploads{}, errTurnSilent
		}
		ErrorLogger.Printf("[%s] photo upload failed: %s", b.config.ID, loggedError(err))
		if sendErr := b.sendResponse(ctx, to, "Sorry, I couldn't process one of your images."); sendErr != nil {
			ErrorLogger.Printf("[%s] Error sending photo failure message: %s", b.config.ID, loggedError(sendErr))
		}
		return photoUploads{}, errTurnSilent
	}
	up := keptUploads(items, uploaded, labels, dropped)
	up.videos = videos
	return up, nil
}

// keptUploads is what a photo or an album keeps of items once each is
// prepared (uploadPhotoItems): every item kept with its picture (a photo's
// upload; a video's sheet or its not-watched picture) and its label, in
// item order, and the caption, from whichever item holds it, with the
// message it is on, or else the first item kept, always an item it lists.
// An item dropped as deleted keeps nothing, neither its picture, its
// message nor its caption, and so does one with no picture. A photo's label
// is none (""), and an album whose items have none has no labels (nil).
func keptUploads(items []*models.Message, uploaded, labels []string, dropped []bool) photoUploads {
	var up photoUploads
	labelled := false
	for i, item := range items {
		if dropped[i] || uploaded[i] == "" {
			continue // deleted, or no picture: neither its message nor its caption is kept
		}
		if up.captionID == 0 {
			up.captionID = item.ID
		}
		if item.Caption != "" {
			up.caption, up.captionID = item.Caption, item.ID
		}
		up.fileIDs, up.messageIDs = append(up.fileIDs, uploaded[i]), append(up.messageIDs, item.ID)
		up.labels = append(up.labels, labels[i])
		labelled = labelled || labels[i] != ""
	}
	if !labelled {
		up.labels = nil
	}
	return up
}

// photoUploads is what uploadPhotoItems made of a photo or an album: each
// picture kept, its upload with the Telegram message it came in and its
// label (none, nil, when no item has one), the caption with the message it
// is on (the first kept item's when there is none), and the album's videos
// watched, saved and linked to its row.
type photoUploads struct {
	fileIDs    []string
	messageIDs []int
	labels     []string
	caption    string
	captionID  int
	videos     []Video
}

// respondToChat runs one assistant turn against the chat's current memory and
// streams the reply back. The immediate path goes through here, and the
// debounced flush through the same step (startBatch), so a coalesced turn is
// byte-for-byte the same request as a single-message one: the messages joined
// memory before they were buffered, and the model simply sees more of them.
//
// If a turn is already running for the chat, beginTextTurnLocked decides
// whether this flush is dropped, restarts it, or runs after it; see turn.go.
func (b *Bot) respondToChat(req turnRequest) {
	wantSeq, memoryGen := b.flushWant(req.conv())
	req.memoryGen = memoryGen
	chatMemory := b.getOrCreateChatMemory(req.conv())
	turn, turnCtx, ok := func() (*chatTurn, context.Context, bool) {
		b.turnsMu.Lock()
		defer b.turnsMu.Unlock()
		return b.beginFlushLocked(req, wantSeq, chatMemory)
	}()
	if ok {
		b.runTextTurn(turn, turnCtx, req)
	}
}

// beginFlushLocked registers or collects the text turn for req, which wants
// wantSeq answered (beginTextTurnLocked), and puts the message that produced
// req on record (landText) in the same step. A want of 0 means nothing of the
// user's is in memory, for example because /clear landed after the flush was
// collected: there is nothing to answer. The caller holds turnsMu.
func (b *Bot) beginFlushLocked(req turnRequest, wantSeq uint64, chatMemory *ChatMemory) (*chatTurn, context.Context, bool) {
	defer b.landText(req.conv(), req.joinedSeq)
	if wantSeq == 0 {
		InfoLogger.Printf("[%s] turn: chat %v has no user message to answer; skipping", b.config.ID, req.conv())
		return nil, nil, false
	}
	return b.beginTextTurnLocked(req, wantSeq, chatMemory)
}

// runTextTurn runs a registered text turn: it reads memory and asks the model.
// A flush whose want was read from a memory /clear has since replaced ends
// silently once its snapshot shows the change: the history it was for is gone.
func (b *Bot) runTextTurn(turn *chatTurn, turnCtx context.Context, req turnRequest) {
	b.runTurn(turn, turnCtx, req, func(ctx context.Context, out replyOutput) (string, error) {
		contextMessages, unanswered := b.snapshotForTurn(turn, b.getOrCreateChatMemory(req.conv()))
		if _, _, memoryGen := b.contextEnd(turn); req.memoryGen != 0 && memoryGen != req.memoryGen {
			InfoLogger.Printf("[%s] turn %d for chat %d dropped: its history was cleared", b.config.ID, turn.seq, req.chatID)
			return "", errTurnSilent
		}
		if !unanswered {
			InfoLogger.Printf("[%s] turn %d for chat %d dropped: nothing is left to answer", b.config.ID, turn.seq, req.chatID)
			return "", errTurnSilent
		}
		return b.getAnthropicResponse(
			ctx, req.conv(), contextMessages, req.isEmojiOnly,
			req.username, req.firstName, req.lastName, req.isPremium, req.languageCode, req.messageTime,
			out.sinks(),
		)
	})
}

// anthropicErrorReplyIn is the reply to a failed model call for a sender in
// the chat to, and logs the error. The raw error goes only to a sender who
// may change the model (hasScopeIn: in a Business chat no sender may), in
// a private chat with the bot (privateWithBot: the sender's own chat,
// where no one else reads it), outside its topics (a bot with forum topic
// mode): never in a group, a topic or a Business chat. Anyone else, an
// admin in a group included, an anonymous one too (who writes as the
// group, so with the group's id), gets the plain apology and a reference,
// eight hex digits from crypto/rand (errorRef), which the error's log line
// carries too, so the operator can find the error a user quotes.
func (b *Bot) anthropicErrorReplyIn(to replyTarget, err error, userID int64) string {
	if privateWithBot(to) && to.chatID == userID && b.hasScopeIn(to, userID, ScopeModelSet) {
		ErrorLogger.Printf("[%s] model call failed in chat %d, the error shown to its sender: %s", b.config.ID, to.chatID, loggedError(err))
		return b.anthropicErrorReply(err, true)
	}
	ref := errorRef()
	ErrorLogger.Printf("[%s] model call failed in chat %d (ref %s): %s", b.config.ID, to.chatID, ref, loggedError(err))
	return b.anthropicErrorReply(err, false) + " (ref " + ref + ")"
}

// privateWithBot reports whether to is a private chat with the bot, outside
// its topics, by to alone, whatever its caller filled in: a chat not shared
// (a group, a channel or a Business chat: targetFor), with a positive id (a
// group's, a supergroup's, a channel's and a direct-messages chat's are
// negative), no Business connection, and no topic, a direct-messages
// chat's or a forum's.
func privateWithBot(to replyTarget) bool {
	return !to.shared && to.chatID > 0 && to.businessConnectionID == "" && !to.directTopic && to.threadID == 0
}

// anthropicErrorReply is the reply to a failed model call: the raw error
// for a sender who may change the model (isElevated), a plain apology for
// anyone else. An answer cut short (errAnswerCut) or stopped at a limit on
// its length (answerLimitError) is told as that to either.
func (b *Bot) anthropicErrorReply(err error, isElevated bool) string {
	if errors.Is(err, ErrModelNotFound) && isElevated {
		return fmt.Sprintf(
			"⚠️ Model `%s` is no longer available (deprecated or removed by Anthropic).\n"+
				"Use /set_model <model-id> to switch. Current models: https://platform.claude.com/docs/en/about-claude/models/overview",
			b.model(),
		)
	}

	var limit answerLimitError
	if errors.As(err, &limit) {
		switch {
		case !isElevated:
			return "Sorry, my answer reached its length limit before it was finished. Ask me to continue if you want the rest."
		case limit.maxTokens == 0:
			return "⚠️ The answer stopped at the model's context window before it was finished."
		}
		return fmt.Sprintf("⚠️ The answer stopped at max_tokens=%d before it was finished. Ask me to continue, or raise max_tokens.", limit.maxTokens)
	}

	if isElevated {
		var apiErr *anthropic.Error
		if errors.As(err, &apiErr) {
			body := apiErr.RawJSON()
			if len(body) > 800 {
				body = body[:800] + "...(truncated)"
			}
			out := fmt.Sprintf("⚠️ Anthropic API error %d:\n%s", apiErr.StatusCode, body)
			if apiErr.RequestID != "" {
				out += fmt.Sprintf("\nRequest-ID: %s", apiErr.RequestID)
			}
			return out
		}
		if errors.Is(err, errAnswerCut) {
			return "⚠️ Anthropic call failed: " + loggedError(err) // a connection's error, as the log has it
		}
		return fmt.Sprintf("⚠️ Anthropic call failed: %v", err)
	}

	if errors.Is(err, errAnswerCut) {
		return "Sorry, the connection closed before my answer was finished. Please ask again."
	}
	return "I'm sorry, I'm having trouble processing your request right now."
}

func (b *Bot) handleUpdate(ctx context.Context, tgBot *bot.Bot, update *models.Update) {
	defer b.recoverPanic(updateKind(update))
	b.noteUpdateTime(update) // the time Telegram says it is, for the retention sweep's clock check
	if stopped := update.StoppedMessageGeneration; stopped != nil {
		// Drafts stream only in a private chat with the bot: its
		// conversation is the chat, or the topic of it the draft is in.
		b.handleStopGeneration(convKey{chatID: stopped.Chat.ID, threadID: stopped.MessageThreadID}, stopped.DraftID)
		return
	}
	// An update holds at most one of these (Bot API, Update): a
	// business_connection update stands alone.
	if conn := update.BusinessConnection; conn != nil {
		b.handleBusinessConnection(conn, update.ID)
		return
	}
	if deleted := update.DeletedBusinessMessages; deleted != nil {
		// Applied whether or not the bot still serves the connection: it only
		// deletes, and only rows of that connection's own conversation, which
		// exist only if the bot served it once (a customer's deletion after a
		// disconnect still takes their messages); never a row stored before
		// rows carried their connection, whose message IDs may be another
		// chat's numbering. It lays tombstones only for a connection the
		// bot serves.
		b.handleDeletedBusinessMessages(ctx, deleted)
		return
	}
	for _, edited := range []*models.Message{update.EditedMessage, update.EditedBusinessMessage} {
		if edited == nil {
			continue
		}
		// The bot's own Business messages (its status line's edits among
		// them) are no one's to correct.
		ownEcho := edited.BusinessConnectionID != "" && b.sentByThisBot(edited)
		if _, served := b.servedOrDirect(ctx, edited); served && !ownEcho {
			b.handleEditedMessage(ctx, edited)
		}
		return
	}

	var message *models.Message

	if update.Message != nil {
		message = update.Message
	} else if update.BusinessMessage != nil {
		message = update.BusinessMessage
	} else {
		return
	}

	// A message through a Business connection is the business's only if the
	// bot serves that connection: otherwise nothing of it is stored, not
	// even its sender.
	businessConnectionID := message.BusinessConnectionID
	conn, served := b.servedOrDirect(ctx, message)
	if !served {
		return
	}

	if topiclessDirectMessage(message) {
		InfoLogger.Printf("[%s] message %d in direct-messages chat %d names no topic; left unanswered", b.config.ID, message.ID, message.Chat.ID)
		return
	}
	to := targetFor(message, businessConnectionID)

	if message.From == nil {
		return
	}
	// The conversation is in flight while its update is handled: its memory
	// is not unloaded meanwhile. What outlives the handler holds it in its
	// own way (a turn, a batch, an album, a deferred restart).
	defer b.hold(to.conv())()

	chatID := message.Chat.ID
	from := senderOf(message)
	userID := from.id
	username := from.username
	firstName := from.firstName
	lastName := from.lastName
	languageCode := from.languageCode
	isPremium := from.isPremium
	messageTime := message.Date
	text := message.Text

	if businessConnectionID != "" && b.sentByThisBot(message) {
		// One of this bot's own replies, sent on behalf of the business
		// account: it was recorded when it was filed.
		return
	}

	var isOwner bool
	if b.db.Where("telegram_id = ? AND bot_id = ? AND is_owner = ?", userID, b.botID, true).First(&User{}).Error == nil {
		isOwner = true
	}

	user, err := b.getOrCreateUser(userID, username, isOwner)
	if err != nil {
		ErrorLogger.Printf("Error getting or creating user: %v", err)
		return
	}

	if user.Username != username {
		user.Username = username
		if err := b.db.Save(&user).Error; err != nil {
			ErrorLogger.Printf("Error updating user username: %v", err)
		}
	}

	// What the business account itself sends the customer (by hand, or
	// through another bot) is the business side of the conversation:
	// context for later replies, never answered.
	if businessConnectionID != "" && (userID == conn.userID || message.SenderBusinessBot != nil) {
		b.recordOwnerMessage(ctx, message, to, from)
		return
	}
	// In a channel's direct-messages chat, what the channel itself sends (an
	// admin replying on its behalf) is the channel's side of that user's
	// conversation, as the owner's is in a Business chat.
	if to.directTopic && message.SenderChat != nil && message.SenderChat.Type == models.ChatTypeChannel {
		b.recordChannelMessage(message, to, from)
		return
	}
	// Another business the bot serves, writing to this one, is never
	// answered: kept as context, as the other party's words.
	if businessConnectionID != "" && b.peerBusiness(userID, businessConnectionID) {
		b.recordPeerMessage(message, to, from)
		return
	}

	// Media never waits on the text debounce window. Once ready, it runs any
	// text waiting there that it may not answer as a turn of its own first,
	// and takes over a batch of its own sender's (beginMediaTurn). An album
	// buffers its photos, and, with video on, its videos, GIFs and video
	// files (albumVideo); with video off, its photos alone.
	if _, albumVideo := b.albumVideo(message); message.MediaGroupID != "" && (len(message.Photo) > 0 || albumVideo) {
		b.bufferAlbumItem(ctx, message, to, userID, username, firstName, lastName,
			isPremium, languageCode, messageTime)
		return
	}
	// A single video the bot watches (its video feature on: watchesVideo) is
	// media as a photo is, stored aside at its arrival and answered in a
	// committed media turn; with video off it is stored as it always
	// was, below, aside and unanswered.
	w, video := b.watchesVideo(message)
	if len(message.Photo) > 0 || video {
		what := "photo"
		if video {
			what = "video"
		}
		if !b.admitted(ctx, to, from.limitIn(to), b.mediaArrival(message, to, message.ID, nil)) {
			return // refused before anything of it is stored
		}
		row, err := b.storePhotoArrival(message, to)
		if err != nil {
			ErrorLogger.Printf("[%s] store %s message failed: %v", b.config.ID, what, err)
			b.sendNotice(ctx, to, "Sorry, I had trouble saving your message.")
			return
		}
		if _, deleted := b.discardIfGone(row); deleted {
			return // deleted before it was stored, or cleared
		}
		if video {
			b.handleVideoMessage(ctx, w, row, to, mediaRequest(ctx, to, userID, username, firstName, lastName, isPremium, languageCode, messageTime))
			return
		}
		b.handlePhotoMessage(ctx, []*models.Message{message}, row,
			to, userID, username, firstName, lastName,
			isPremium, languageCode, messageTime)
		return
	}

	// A command for another bot is no message to the bot; a command the bot
	// handles is refused, when it is, before anything of it is stored, as any
	// other message is by its sender's rate limit.
	command, elsewhere := handledCommand(message, b.username)
	if elsewhere {
		InfoLogger.Printf("[%s] command for another bot in chat %d ignored", b.config.ID, chatID)
		b.noteRefused(to, message.ID)
		return
	}
	incoming := b.incomingMessage(message, to)
	if command != "" {
		if !b.commandAdmitted(ctx, to, user, from.limitIn(to), command, incoming) {
			return
		}
	} else if !b.admitted(ctx, to, from.limitIn(to), incoming) {
		return
	}
	userMsg, err := b.storeIncoming(message, to, incoming)
	if err != nil {
		ErrorLogger.Printf("Error storing user message: %v", err)
		return
	}
	if _, deleted := b.discardIfDeleted(userMsg); deleted {
		return // deleted before it was stored
	}
	// A message sent before a /clear but handled after it goes as that clear
	// deleted the rest. A command the bot handles still runs: a /clear_hard
	// handled after a later /clear deletes for good what that clear only
	// soft-deleted, and no clear is ever lost to the order a batch's
	// updates happen to be handled in.
	if b.discardIfCleared(userMsg) && command == "" {
		return
	}
	if command != "" {
		b.runCommand(ctx, to, command, message, from)
		return
	}

	if message.Voice != nil {
		b.handleVoiceMessage(ctx, message, userMsg, to, userID, username, firstName, lastName, isPremium, languageCode, messageTime)
		return
	}

	if message.Sticker != nil {
		// A video sticker the bot watches (its video feature on) has its
		// sheet prepared and recorded before its turn; every other sticker,
		// and a video one with video off, is answered as always.
		if w, ok := b.watchesSticker(message); ok {
			b.handleVideoSticker(ctx, w, userMsg, to, message)
			return
		}
		b.runStickerTurn(ctx, to, userMsg, message)
		return
	}

	if text == "" {
		// Media the bot does not read yet never joins: its row stays aside.
		InfoLogger.Printf("Received a non-text message from user %d in chat %d", userID, chatID)
		return
	}

	// The text passed the command and rate-limit checks: it joins the
	// conversation, unless /clear removed it first. Until its batch or turn
	// is on record, media turns wait for it (joinText).
	held, outcome := b.joinText(userMsg)
	if outcome != joinOK {
		b.noticeJoinFailed(ctx, to, outcome)
		return
	}
	defer b.landText(to.conv(), held.Seq) // given up, if nothing put it on record
	req := turnRequest{
		ctx: ctx, userID: userID, isEmojiOnly: isOnlyEmojis(text),
		username: username, firstName: firstName, lastName: lastName,
		isPremium: isPremium, languageCode: languageCode, messageTime: messageTime,
		joinedSeq: held.Seq, firstSeq: held.Seq,
	}.to(to)

	// Plain text is the only thing that debounces: it is what users fragment
	// across several sends, and it is the only kind whose meaning survives being
	// read as one turn.
	if b.config.DebounceWindow() > 0 {
		b.bufferIntake(req)
		return
	}

	b.respondToChat(req)
}

// connectionDropped reports, and logs, that the Business connection a media
// message (what) came through was stopped since its update was let in: its
// work ends there, before any download, upload or model call.
func (b *Bot) connectionDropped(to replyTarget, what string) bool {
	if !b.connectionStopped(to.businessConnectionID) {
		return false
	}
	InfoLogger.Printf("[%s] %s in chat %v dropped: its business connection was disabled", b.config.ID, what, to.conv())
	return true
}

// servedOrDirect is businessServed for an update through Business
// connection id, and serves an update with no connection.
func (b *Bot) servedOrDirect(ctx context.Context, msg *models.Message) (businessConn, bool) {
	if msg.BusinessConnectionID == "" {
		return businessConn{}, true
	}
	return b.businessServed(ctx, msg.BusinessConnectionID, msg.Chat.ID, msg.ID)
}

// handleEditedMessage applies a Telegram edit to the stored copy of a user
// message: the one in the edit's own conversation (its chat, Business
// connection and topic), with its Telegram message id, from its sender. A
// Business chat shares its chat ID with the customer's private chat with the
// bot, and with their chats with other businesses, so an id alone could name
// a message in another conversation. Edits arrive as edited_message and as
// edited_business_message, each carrying its connection. Mobile clients
// deliver autocorrect fixes as edits within a few seconds of the send, so the
// model should see the corrected text. What happens next depends on where
// the message is:
//
//   - still in its quiet window: the window restarts as if it had just arrived;
//   - being read by a turn that has shown nothing yet: that turn restarts;
//   - already answered, or shown: only the record is corrected.
//
// An edit that leaves its message with no text and no caption is one that
// took its caption away, when the text stored for such a message is its
// caption (captionStored): it is an edit to "", which goes the same way as
// any other, in memory, on the row and for an album in flight, so the model
// never reads the caption again. Where no caption is stored it does nothing.
// It alone is applied to an album's row that no longer lists its own
// message too (a strip took the item's picture): it only takes text away,
// and the text of an album's row is always its own message's caption, or
// none. Any other edit with neither (a sticker's, a live location's, a
// poll's) is dropped: what is stored for those is no caption. So is every
// edit of a user's own voice note, whatever its caption becomes: what is
// stored is its transcript, or its placeholder until it is transcribed.
// The bot's replies that quoted the caption stay, in the chat and in memory.
//
// An edit of the caption of an item of an album whose record is not written
// yet is kept for that write (keepAlbumEdit), which applies it when it
// makes that item the row's own message, and logs it not applied when the
// row as written lists the item otherwise: the row holds what it would had
// the edit come just after the write, whichever of the album's items was
// handled first. That holds once the edited item itself has been handled
// (albumEditsOf looks for it in its album's sent items). An edit handled
// before its own message is lost, as for any message: memory, the albums
// in flight and the rows have nothing of it yet, so it finds nothing to
// edit. Telegram sends the edit after the message, but each update is
// handled on its own goroutine (telegramOptions sets no
// WithNotAsyncHandlers), so the two can be handled in either order when
// they come in one batch of updates.
//
// An edit never puts back what a deletion of its message took. A deletion can
// land after the edit's first look at the tombstones, while the edit is
// applied: memory refuses the edit of a message deleted by then, or whose
// deletion is owed (editInMemory); the row written is the one that still
// stands for the message; and once written, the rows are read again and the
// deletions handled meanwhile applied to them (reapplyDeletions), as to a row
// stored late. An album trimmed of its captioned photo keeps its row and its
// own message (cutRow), so without this the deleted caption, as edited, would
// come back. Every edit's write, in memory and to the row, goes besides only
// to a row that stands for the edited message (standsForItem): one that lists
// items must list it. So a deletion no tombstone remembers (a connection not
// served as it was handled; past the tombstones' bounds, 500 a chat or 30
// minutes; between the edit's look and its write; or a deletion whose rows'
// read again failed) never has the caption it took written back: its trim
// took the message out of the list. Its cost, by design: an album row that a
// strip took the captioned item's picture out of (a dead or expired upload)
// no longer lists that item, and an edit of its caption is refused, but for
// one that takes it away; the row and memory keep the caption they had. A
// row of a single message lists its own message or none, so its edits are
// applied as ever; its deletion takes the row whole, whatever its text, so an
// edit written just before it whose read again fails leaves nothing of it
// either. A message found deleted re-arms no window, restarts no turn and
// costs no rate limit. An edit of a message id of 0 or below, which Telegram
// never sends, is dropped first.
func (b *Bot) handleEditedMessage(ctx context.Context, edited *models.Message) {
	if edited.ID <= 0 {
		// Telegram never sends one: dropped before anything reads or writes,
		// as editRow's update, unlimited, would reach every row of the
		// sender whose own message is 0.
		InfoLogger.Printf("[%s] edit to message %d in chat %v dropped: no message has that id",
			b.config.ID, edited.ID, targetFor(edited, edited.BusinessConnectionID).conv())
		return
	}
	text := edited.Text
	if text == "" {
		text = edited.Caption
	}
	if edited.From == nil || topiclessDirectMessage(edited) {
		return
	}
	from := senderOf(edited)
	to := targetFor(edited, edited.BusinessConnectionID)
	k := to.conv()
	defer b.hold(k)() // in flight while it is applied
	if b.buried(k, edited.ID) {
		return // a deleted message's edit does nothing
	}
	if (text == "" || edited.Voice != nil) && !b.captionStored(k, edited, from.id) {
		return // no caption of it is stored to edit
	}

	// Memory is the gate: only a message still in memory can influence a
	// turn. A conversation whose memory is not loaded (unloaded while idle,
	// or not loaded since a restart) is loaded first when it has the
	// message, so the edit is applied as it would have been; a message
	// memory no longer holds (the window moved past it) has its row
	// corrected all the same (editRow), and acts on nothing. An edit of a
	// chat this bot never stored touches nothing: a business connection
	// delivers every edit on the whole account.
	if b.loadedChatMemory(k) == nil && b.editRow(k, edited.ID, from.id, "", false) {
		b.getOrCreateChatMemory(k)
	}
	msgID, msgSeq, memoryGen, answered, deleted, unlisted := b.editInMemory(k, edited.ID, from.id, text)
	if deleted {
		InfoLogger.Printf("[%s] edit to message %d in chat %v not applied: the message was deleted", b.config.ID, edited.ID, k)
		return
	}
	// Logged when it is not applied: a caption's new text. One taken away
	// is not applied only where none is stored.
	captionText := edited.Text == "" && text != ""
	if unlisted { // memory's copy of its row no longer stands for it, or holds no caption to take away: the edit goes nowhere
		if captionText {
			b.logCaptionEditNotApplied(k, edited.ID, from.id)
		}
		return
	}
	if msgID == 0 {
		if b.keepAlbumEdit(k, edited.ID, from.id, text, edited.EditDate) {
			// Its album's record write takes it: applied when the row is
			// written on its item, logged not applied when the row lists the
			// item otherwise, and dropped when the row lists it not (a
			// deletion took it, or nothing was written).
			return
		}
		if !b.editRow(k, edited.ID, from.id, text, true) && captionText {
			b.logCaptionEditNotApplied(k, edited.ID, from.id)
		}
		return
	}

	if b.editHeldRow(k, msgID, edited.ID, from.id, text) {
		InfoLogger.Printf("[%s] edit to message %d in chat %v acts on nothing: the message was deleted as it was applied", b.config.ID, edited.ID, k)
		return
	}
	if answered || !b.editWouldAct(k, msgSeq) {
		return
	}
	// An edit that would re-arm a quiet window or restart a turn passes its
	// sender's rate limit first: an edit loop costs what the messages would.
	// Over the limit, only the record is corrected, and the sender is not
	// banned for it.
	if !b.editToken(from.limitIn(to)) {
		InfoLogger.Printf("[%s] edit to message %d in chat %v only corrects the record: its sender is over the rate limit",
			b.config.ID, edited.ID, k)
		return
	}

	isEmojiOnly := text != "" && isOnlyEmojis(text)
	if b.touchIntake(k, isEmojiOnly) {
		InfoLogger.Printf("[%s] edit to message %d re-armed the quiet window for chat %v", b.config.ID, edited.ID, k)
		return
	}

	req := turnRequest{
		ctx: ctx, userID: from.id,
		username: from.username, firstName: from.firstName, lastName: from.lastName,
		languageCode: from.languageCode, isPremium: from.isPremium, messageTime: edited.Date,
		isEmojiOnly: isEmojiOnly, memoryGen: memoryGen, joinedSeq: msgSeq, firstSeq: msgSeq,
	}.to(to)
	if b.restartForEdit(req, msgSeq) {
		InfoLogger.Printf("[%s] edit to message %d restarted the running turn for chat %v", b.config.ID, edited.ID, k)
	}
}

// captionStored reports whether what the bot stores as the text of edited's
// message, which senderID sent in conversation k, is its caption. That goes
// by what the message is as edited. A photo's, a video's, a GIF's, a
// file's, an audio file's and paid media's text is its caption or nothing,
// whoever sent it (mediaArrival, storeBusinessSide; a customer's file or
// audio has its caption stored once it is edited). A voice note's is its
// caption only on the business's side or another business's
// (storeBusinessSide), by its row's role: a user's is its transcript. One
// whose row cannot be read counts as a user's, so no transcript is lost. No
// other message has a caption.
func (b *Bot) captionStored(k convKey, edited *models.Message, senderID int64) bool {
	switch {
	case len(edited.Photo) > 0, edited.Video != nil, edited.Animation != nil, edited.Document != nil, edited.Audio != nil, edited.PaidMedia != nil:
		return true
	case edited.Voice != nil:
		var n int64
		if err := b.editedRows(k, edited.ID, senderID).Where("user_role IN ?", []string{roleBusinessOwner, rolePeerBusiness}).Count(&n).Error; err != nil {
			ErrorLogger.Printf("[%s] looking up edited message %d in chat %v: %v", b.config.ID, edited.ID, k, err)
		}
		return n > 0
	}
	return false
}

// editedRows is the rows of the message with Telegram id telegramID that
// senderID sent in conversation k: a user's message, or a business owner's,
// as editInMemory edits.
func (b *Bot) editedRows(k convKey, telegramID int, senderID int64) *gorm.DB {
	scope, args := b.convScope(k)
	return b.db.Model(&Message{}).Where(scope, args...).
		Where("telegram_message_id = ? AND user_id = ? AND (is_user = ? OR user_role = ?)", telegramID, senderID, true, roleBusinessOwner)
}

// takingEdit is those of rows, Telegram message telegramID's, that an edit
// to text writes: the ones that stand for the message (rowListsItem: one
// that lists items must list it); or, for an edit that takes the caption
// away (text ""), which puts nothing on a row, any that still has one.
func takingEdit(rows *gorm.DB, telegramID int, text string) *gorm.DB {
	if text == "" {
		return rows.Where("text <> ''")
	}
	return rows.Where(rowListsItem, telegramID)
}

// editRow is the row of the message with Telegram id telegramID that
// senderID sent in conversation k (editedRows): with apply, its text becomes
// text (the old one marked erased), only on a row that takes the edit
// (takingEdit), and the rows
// written are read again by the same lookup for the deletions handled
// meanwhile (reapplyDeletions); without, it is only looked up. It
// reports whether there is one, and with apply whether it wrote one.
func (b *Bot) editRow(k convKey, telegramID int, senderID int64, text string, apply bool) bool {
	if !apply {
		var n int64
		if err := b.editedRows(k, telegramID, senderID).Limit(1).Count(&n).Error; err != nil {
			ErrorLogger.Printf("[%s] looking up edited message %d in chat %v: %v", b.config.ID, telegramID, k, err)
		}
		return n > 0
	}
	result := takingEdit(b.editedRows(k, telegramID, senderID), telegramID, text).Update("text", text)
	if result.Error != nil {
		ErrorLogger.Printf("[%s] applying edit to message %d in chat %v: %v", b.config.ID, telegramID, k, result.Error)
		return false
	}
	if result.RowsAffected > 0 {
		b.markErased() // the text edited away is in the log
		b.reapplyDeletions(k, telegramID, b.editedRows(k, telegramID, senderID))
	}
	return result.RowsAffected > 0
}

// keepAlbumEdit keeps text, an edit of the caption of Telegram message
// telegramID that senderID sent in conversation k, dated date (Telegram's
// edit_date), when that message is an item of an album in flight there
// whose record is not written yet, for the album's record write
// (albumEdits), and reports whether it kept it: the edit then needs nothing
// more. An edit Telegram dated before one of the same item kept already is
// not kept, and is logged so. A kept edit is also written to the album's
// row, as before, when the row names the message as its own (its first item
// handled came with that caption: storeAlbumArrival), so a row whose record
// is never written holds it, as it did; under the album's lock, so the row
// is never left with an edit older than the one kept. An album whose record
// write ended keeps nothing: the edit goes to the row (editRow).
func (b *Bot) keepAlbumEdit(k convKey, telegramID int, senderID int64, text string, date int) bool {
	edits := b.albumEditsOf(k, telegramID, senderID)
	if edits == nil {
		return false
	}
	edits.mu.Lock()
	defer edits.mu.Unlock()
	if edits.recorded {
		return false
	}
	if was, ok := edits.captions[telegramID]; ok && date < was.date {
		InfoLogger.Printf("[%s] edit to the caption of message %d in chat %v not kept: a later edit of it is kept for its album's record",
			b.config.ID, telegramID, k)
		return true
	}
	if edits.captions == nil {
		edits.captions = map[int]albumEdit{}
	}
	edits.captions[telegramID] = albumEdit{text: text, date: date}
	b.editRow(k, telegramID, senderID, text, true) // the row's own message's alone, as before
	InfoLogger.Printf("[%s] edit to the caption of message %d in chat %v kept for its album's record", b.config.ID, telegramID, k)
	return true
}

// logCaptionEditNotApplied logs, by the row's id and the message's alone,
// an edit of the caption of Telegram message telegramID that senderID sent
// in conversation k that wrote no row (editRow): the message is an item of
// an album's row other than the one its caption is on, the row's own
// message (an album keeps one caption, and an edit of another item's is
// not applied, as before); or it is the row's own message, which the row's
// list no longer names (rowListsItem: a strip took its picture, or a
// deletion its item). An edit of a message no row stands for logs nothing
// (a Business connection delivers every edit on the whole account).
func (b *Bot) logCaptionEditNotApplied(k convKey, telegramID int, senderID int64) {
	scope, args := b.convScope(k)
	var rows []Message
	if err := b.db.Select("id", "telegram_message_id").Where(scope, args...).
		Where("user_id = ? AND ((telegram_message_id IS NOT ? AND EXISTS (SELECT 1 FROM json_each("+rowItemsJSON+") WHERE json_each.value = ?)) "+
			"OR (telegram_message_id = ? AND NOT "+rowListsItem+"))", senderID, telegramID, telegramID, telegramID, telegramID).
		Limit(1).Find(&rows).Error; err != nil || len(rows) == 0 {
		return
	}
	if rows[0].TelegramMessageID == telegramID {
		InfoLogger.Printf("[%s] edit to the caption of message %d in chat %v not applied: album row %d no longer lists it",
			b.config.ID, telegramID, k, rows[0].ID)
		return
	}
	InfoLogger.Printf("[%s] edit to the caption of message %d in chat %v not applied: it is an item of album row %d other than the row's own message",
		b.config.ID, telegramID, k, rows[0].ID)
}

// editHeldRow writes an edit's text, text, onto row msgID, whose copy in
// conversation k's memory editInMemory edited, of the message telegramID
// that senderID sent: only while the row still stands for that message (a
// deletion that took it out of an album's row before its uploads zeroes the
// row's own message, cutRow; one that took it out of the album's list, once
// recorded, leaves the row's own message but not its list: rowListsItem;
// either way the write then finds nothing, or, an edit that takes the
// caption away, puts nothing back: takingEdit). The row written
// is read again by its id for the deletions handled meanwhile
// (reapplyDeletions). It reports whether the message is deleted by now: its
// edit then acts on nothing.
func (b *Bot) editHeldRow(k convKey, msgID uint, telegramID int, senderID int64, text string) (deleted bool) {
	scope, args := b.convScope(k)
	row := b.db.Model(&Message{}).Where(scope, args...).
		Where("id = ? AND telegram_message_id = ? AND user_id = ?", msgID, telegramID, senderID)
	result := takingEdit(row, telegramID, text).Update("text", text)
	if result.Error != nil {
		ErrorLogger.Printf("[%s] applying edit to message %d in chat %v: %v", b.config.ID, telegramID, k, result.Error)
	} else {
		b.markErased() // the text edited away is in the log
	}
	if result.RowsAffected > 0 {
		b.reapplyDeletions(k, telegramID, b.db.Where(scope, args...).Where("id = ?", msgID))
	}
	return b.buried(k, telegramID)
}

// reapplyDeletions reads again, live (the default scope: a row a clear
// deleted meanwhile is left as the clear left it), the rows an edit of
// Telegram message telegramID in conversation k just wrote, by written,
// with their JSON columns as read (readStored), and passes each to
// discardIfDeletedAsRead: a deletion of the message handled since the
// edit's look at the tombstones is applied to the text the edit wrote, as
// to a row stored late, its trim's first compare holding the columns as
// stored, so a value no writer here makes matches on that first try. A
// deletion that lays its tombstone after this reads the rows after the
// edit's write, and its own trim (trimAlbumRow) takes the text written.
// Its caller holds no memory lock; it writes only through
// discardIfDeletedAsRead.
func (b *Bot) reapplyDeletions(k convKey, telegramID int, written *gorm.DB) {
	rows, stored, err := readStored(written)
	if err != nil {
		ErrorLogger.Printf("[%s] reading the row of edited message %d in chat %v again: %v", b.config.ID, telegramID, k, err)
		return
	}
	for _, row := range rows {
		b.discardIfDeletedAsRead(row, stored)
	}
}

// editInMemory applies an edit to the memory copy of the user message with
// Telegram id telegramID that senderID sent, in conversation k, under the
// memory lock, and reports that message: its row id (0 when memory does not
// hold it), sequence, memory generation, and whether a reply already covers
// it. It changes nothing, and reports deleted, for a message a deletion
// left its tombstone for since the edit's first look (under the memory lock
// as placeJoining checks it), or one whose deletion is owed: an edited copy
// that owedView would hide, or whose text it would change, as a deletion
// owed, purge, trim or unread deletion does. It changes nothing either, and
// reports unlisted, for a copy that no longer stands for the message
// (standsForItem: its list leaves it out): the edit goes nowhere, neither
// to memory nor to the row, whose list a cut or a strip of the message took
// it out of too, or will. An edit that takes the caption away (text "") is
// applied to such a copy all the same, and is reported so only when the
// copy has none.
func (b *Bot) editInMemory(k convKey, telegramID int, senderID int64, text string) (msgID uint, msgSeq, memoryGen uint64, answered, deleted, unlisted bool) {
	b.chatMemoriesMu.Lock()
	defer b.chatMemoriesMu.Unlock()
	if b.buried(k, telegramID) {
		return 0, 0, 0, false, true, false
	}
	mem, exists := b.chatMemories[k]
	if !exists {
		return 0, 0, 0, false, false, false
	}
	for i := len(mem.Messages) - 1; i >= 0; i-- {
		m := &mem.Messages[i]
		if (!m.IsUser && !ownerSide(*m)) || m.TelegramMessageID != telegramID || m.UserID != senderID {
			continue
		}
		if text == "" && m.Text == "" {
			return 0, 0, 0, false, false, true
		}
		edited := *m
		edited.Text = cmp.Or(text, m.Text) // a caption taken away: a deletion owed would take it too
		if view, ok := b.owedView(k, edited); !ok || view.Text != edited.Text {
			return 0, 0, 0, false, true, false
		}
		if text != "" && !standsForItem(*m, telegramID) {
			return 0, 0, 0, false, false, true
		}
		m.Text = text
		// A business owner's message answers nothing and waits for nothing:
		// its edit only corrects the record.
		return m.ID, m.Seq, mem.generation, ownerSide(*m) || m.Seq <= mem.answeredThrough.Load(), false, false
	}
	return 0, 0, 0, false, false, false
}

// handleStopGeneration routes Telegram's stopped_message_generation update,
// sent when the user taps Stop under a streaming draft.
func (b *Bot) handleStopGeneration(k convKey, draftID int) {
	if b.stopTurn(k, draftID) {
		InfoLogger.Printf("[%s] user stopped generation in chat %v (draft %d)", b.config.ID, k, draftID)
		return
	}
	InfoLogger.Printf("[%s] stop for chat %v ignored: draft %d is not the running turn", b.config.ID, k, draftID)
}

// handledCommands are the commands the bot answers itself. Any other /command
// is ordinary text for the model.
var handledCommands = map[string]bool{
	"/stats": true, "/whoami": true, "/clear": true, "/clear_hard": true, "/set_model": true,
}

// handledCommand is the command the bot handles itself that message starts
// with, or "" when there is none. A command anywhere else ("what does /stats
// do?") is part of what the user is saying, and goes to the model as text.
//
// A command addressed to a bot by name counts only when the name is this
// bot's, botUsername, compared without regard to case: /stats@thisbot is
// /stats. elsewhere
// reports a message that starts with a command addressed to another bot, or
// to any bot while this one's name is unknown: in a group with several bots
// it is meant for that one, so it is neither run nor answered as text.
func handledCommand(message *models.Message, botUsername string) (command string, elsewhere bool) {
	var byteAt []int
	for _, entity := range message.Entities {
		if entity.Type != "bot_command" || entity.Offset != 0 {
			continue
		}
		if byteAt == nil {
			byteAt = utf16ByteOffsets(message.Text)
		}
		name, addressee, addressed := strings.Cut(entityText(message.Text, byteAt, entity.Offset, entity.Length), "@")
		if addressed && (botUsername == "" || !strings.EqualFold(addressee, botUsername)) {
			return "", true
		}
		if handledCommands[name] {
			return name, false
		}
	}
	return "", false
}

// utf16ByteOffsets maps each UTF-16 code unit position in text, and its end,
// to a byte offset: Telegram measures entities in UTF-16 code units. A
// position inside a surrogate pair maps to -1.
func utf16ByteOffsets(text string) []int {
	byteAt := make([]int, 0, len(text)+1)
	for i, r := range text {
		byteAt = append(byteAt, i)
		if utf16.RuneLen(r) == 2 {
			byteAt = append(byteAt, -1)
		}
	}
	return append(byteAt, len(text))
}

// entityText is the trimmed text of the entity at offset and length (UTF-16
// units), or "" when the range is out of bounds or splits a character. The
// check cannot overflow, however large the values Telegram, or anyone
// posing as it, sends.
func entityText(text string, byteAt []int, offset, length int) string {
	n := len(byteAt) - 1
	if offset < 0 || length <= 0 || offset > n || length > n-offset {
		return ""
	}
	start, end := byteAt[offset], byteAt[offset+length]
	if start < 0 || end < 0 {
		return ""
	}
	return strings.TrimSpace(text[start:end])
}

// elevatedInBusiness reports whether command, as text has it, is a form
// that needs a scope its sender, userID, does not have in the Business chat
// to (hasScopeIn): another user's statistics or history, or the model. In a
// Business chat such a form is kept aside, never run, and gets no reply, not
// even a refusal; elsewhere it is never so, and is refused with a
// notice when its sender lacks the scope.
func (b *Bot) elevatedInBusiness(to replyTarget, command, text string, userID int64) bool {
	if to.businessConnectionID == "" {
		return false
	}
	scope := elevatedScope(command, text, userID, to.chatID)
	return scope != "" && !b.hasScopeIn(to, userID, scope)
}

// elevatedScope is the scope a form of a handled command needs beyond its
// sender's own (userID, in chat chatID), or "" for none: /set_model;
// /stats user with another user's ID; /clear or /clear_hard with any
// arguments but the sender's own ID, and this chat's.
func elevatedScope(command, text string, userID, chatID int64) string {
	parts := strings.Fields(text)
	switch command {
	case "/set_model":
		return ScopeModelSet
	case "/stats":
		if len(parts) >= 3 && parts[1] == "user" && parts[2] != strconv.FormatInt(userID, 10) {
			return ScopeStatsViewAny
		}
	case "/clear", "/clear_hard":
		target, chat, errReply := parseClearArgs(command, parts)
		if errReply == "" && (target == 0 || target == userID && (chat == 0 || chat == chatID)) {
			return ""
		}
		if command == "/clear_hard" {
			return ScopeHistoryClearHardAny
		}
		return ScopeHistoryClearAny
	}
	return ""
}

// runCommand answers a handled command from from. The command and every
// reply here are aside: they never join the conversation.
func (b *Bot) runCommand(ctx context.Context, to replyTarget, command string, message *models.Message, from profile) {
	userID, username, text := from.id, from.username, message.Text
	reply := func(notice string) {
		if err := b.sendResponse(ctx, to, notice); err != nil {
			ErrorLogger.Printf("[%s] Error sending response: %s", b.config.ID, loggedError(err))
		}
	}
	switch command {
	case "/stats":
		parts := strings.Fields(text)
		switch {
		case len(parts) <= 1:
			b.sendStats(ctx, to, userID, 0)
		case parts[1] == "user":
			targetUserID := userID
			if len(parts) >= 3 {
				var parseErr error
				if targetUserID, parseErr = strconv.ParseInt(parts[2], 10, 64); parseErr != nil {
					InfoLogger.Printf("User %d provided invalid user ID format (%d bytes)", userID, len(parts[2])) // its length alone: the argument is the sender's text
					reply("Invalid user ID format. Usage: /stats user [user_id]")
					return
				}
			}
			b.sendStats(ctx, to, userID, targetUserID)
		default:
			reply("Invalid command format. Usage: /stats or /stats user [user_id]")
		}
	case "/whoami":
		b.sendWhoAmI(ctx, to, userID, username)
	case "/clear", "/clear_hard":
		targetUserID, targetChatID, errReply := parseClearArgs(command, strings.Fields(text))
		if errReply != "" {
			InfoLogger.Printf("User %d sent invalid arguments to %s: %s", userID, command, errReply)
			reply(errReply)
			return
		}
		b.clearChatHistory(ctx, to, from, targetUserID, targetChatID, command == "/clear_hard", message.ID)
	case "/set_model":
		b.setModel(text, userID, reply)
	}
}

// model is the bot's Anthropic model: the one a /set_model chose and the
// bot's row holds, or its config's when none (loadModel). Turns read it
// while a /set_model may set it, so under modelMu.
func (b *Bot) model() string {
	b.modelMu.RLock()
	defer b.modelMu.RUnlock()
	return b.config.Model
}

// useModel makes model the bot's Anthropic model in memory alone, stored
// nowhere, until the next restart or /set_model: the tests' way to pick
// one.
func (b *Bot) useModel(model string) {
	b.modelMu.Lock()
	defer b.modelMu.Unlock()
	b.config.Model = model
}

// loadModel makes the bot's model the one its row holds (BotModel's
// ChosenModel, a /set_model's choice), or its config's when the row holds
// none, and returns the model the row holds, "" for none. modelMu is held
// across the read of the row, so the model a turn reads is the row's or
// the one before it, never a model of no row's (read under the model's
// lock). Nothing takes modelMu while it holds the database's connection
// (no transaction reads the model), so holding modelMu across the read
// cannot deadlock. On an error the model in memory is left as it was.
func (b *Bot) loadModel() (string, error) {
	b.modelMu.Lock()
	defer b.modelMu.Unlock()
	var row BotModel
	if err := b.db.Select("chosen_model").Where("id = ?", b.botID).Take(&row).Error; err != nil {
		return "", fmt.Errorf("reading the bot's model: %w", err)
	}
	if row.ChosenModel == nil || *row.ChosenModel == "" {
		b.config.Model = b.configModel
		return "", nil
	}
	b.config.Model = *row.ChosenModel
	return *row.ChosenModel, nil
}

// dropStaleChoice clears the /set_model choice the bot's row holds
// (ChosenModel) when the config's model is not the one it was made over
// (ChosenOver): the operator edited the config's model since, or the choice
// was stored before the model it was made over was (NULL). The edit then
// takes effect, and one warning names the choice, the model it was made
// over ("(not recorded)" for NULL) and the config's now, each quoted (%q,
// strconv.Quote): a choice stored before modelIDPattern may hold any
// text, and a config's model is the operator's, so an escape or a new
// line in either is written escaped, and the warning is one line that
// drives no terminal and forges no other. A choice made over the config's
// model as it is stays. Run at startup, before loadModel and before any
// /set_model can run.
func (b *Bot) dropStaleChoice() error {
	var row BotModel
	if err := b.db.Select("chosen_model", "chosen_over").Where("id = ?", b.botID).Take(&row).Error; err != nil {
		return fmt.Errorf("reading the bot's model choice: %w", err)
	}
	if row.ChosenModel == nil || *row.ChosenModel == "" || (row.ChosenOver != nil && *row.ChosenOver == b.configModel) {
		return nil
	}
	over := "(not recorded)"
	if row.ChosenOver != nil {
		over = strconv.Quote(*row.ChosenOver)
	}
	if err := b.db.Model(&BotModel{}).Where("id = ?", b.botID).
		UpdateColumns(map[string]any{"chosen_model": nil, "chosen_over": nil}).Error; err != nil {
		return fmt.Errorf("clearing the bot's model choice: %w", err)
	}
	WarnLogger.Printf("[%s] the stored /set_model choice %q, made over the config's model %s, is cleared: the config's model is now %q, and applies",
		b.config.ID, *row.ChosenModel, over, b.configModel)
	return nil
}

// errModelNotStored is a /set_model whose choice the database did not take:
// nothing changed.
var errModelNotStored = errors.New("the database did not store the model")

// modelIDPattern is what a /set_model's model ID must be (setModel): ASCII
// letters, digits, '.', '-', '_', ':' and '@', starting with a letter or a
// digit, at most 128 bytes. The API's model IDs and aliases fit it, and so
// do a cloud's forms of them ("anthropic.claude-...-v1:0",
// "claude-...@20250514"); text a sender could put in the bot's replies,
// its log or its database as a model does not.
var modelIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:@-]{0,127}$`)

// switchModel stores model as the bot's choice in its row (ChosenModel),
// with the config's model it is made over (ChosenOver), or clears both when
// model is its config's own (cleared), then makes the bot's model the
// row's (loadModel). One step under setModelMu: a /set_model at a time, so
// the model in memory is the last one stored. It never writes the config
// file. A store that fails is errModelNotStored, and nothing changed; one
// that succeeds whose read-back fails returns that error: the row holds
// the choice, or none, which the bot runs from its next start, while
// memory keeps the model it had.
func (b *Bot) switchModel(model string) (cleared bool, err error) {
	b.setModelMu.Lock()
	defer b.setModelMu.Unlock()
	cleared = model == b.configModel
	var chosen, over any // NULL: the choice cleared
	if !cleared {
		chosen, over = model, b.configModel
	}
	stored := b.db.Model(&BotModel{}).Where("id = ?", b.botID).
		UpdateColumns(map[string]any{"chosen_model": chosen, "chosen_over": over})
	if stored.Error != nil {
		return cleared, fmt.Errorf("%w: %w", errModelNotStored, stored.Error)
	}
	if stored.RowsAffected != 1 {
		return cleared, fmt.Errorf("%w: the bot's row %d is not there", errModelNotStored, b.botID)
	}
	_, err = b.loadModel()
	return cleared, err
}

// setModel handles /set_model, answering through reply with what happened:
// the model stored, the choice cleared back to the config's model, or,
// when the database did not take it, nothing changed. An argument that is
// the config's own model is taken first, whether or not modelIDPattern
// takes it (a gateway's "vendor/model"): word for word, the argument and
// the config's model each compared after strings.Fields, one space between
// their words, so a run of spaces or a no-break space in the model is
// typed as one space (a model with a space at its ends the load refuses:
// validateConfig); it switches to the model as the config file writes it,
// which clears the choice. Any other argument that is not one model ID
// (modelIDPattern: a space in it, a quote, a leading '-', a '/', over 128
// bytes) is refused, with nothing stored, and logged by its length alone.
func (b *Bot) setModel(text string, userID int64, reply func(string)) {
	if !b.hasScope(userID, ScopeModelSet) {
		reply("Permission denied. Only admins and owners can change the model.")
		return
	}
	parts := strings.Fields(text)
	if len(parts) < 2 || strings.TrimSpace(parts[1]) == "" {
		reply("Usage: /set_model <model-id>")
		return
	}
	arg := strings.Join(parts[1:], " ")
	newModel := arg
	switch {
	case arg == strings.Join(strings.Fields(b.configModel), " "):
		// The config's own model, taken before the pattern, its words
		// compared as the argument's are, and run as the file writes it:
		// the way back to it is open, whatever spaces it holds.
		newModel = b.configModel
	case len(parts) > 2 || !modelIDPattern.MatchString(arg):
		InfoLogger.Printf("[%s] /set_model by user %d refused: its argument (%d bytes) is not a model ID", b.config.ID, userID, len(arg))
		reply("❌ Nothing changed: that is not a model ID. A model ID is ASCII letters, digits, `.`, `-`, `_`, `:` and `@`, starts with a letter or a digit, and is at most 128 bytes. Usage: /set_model <model-id>")
		return
	}
	cleared, err := b.switchModel(newModel)
	switch {
	case errors.Is(err, errModelNotStored):
		ErrorLogger.Printf("[%s] /set_model by user %d: %v", b.config.ID, userID, err)
		reply(fmt.Sprintf("❌ Nothing changed: the model could not be stored. The bot still uses `%s`.", b.model()))
	case err != nil && cleared:
		ErrorLogger.Printf("[%s] /set_model by user %d: the choice cleared, but %v", b.config.ID, userID, err)
		reply(fmt.Sprintf("⚠️ The stored choice is cleared, so the config file's model `%s` applies, but reading it back failed: the bot uses `%s` until it restarts.", newModel, b.model()))
	case err != nil:
		ErrorLogger.Printf("[%s] /set_model by user %d: stored, but %v", b.config.ID, userID, err)
		reply(fmt.Sprintf("⚠️ `%s` is stored for this bot, but reading it back failed: the bot uses `%s` until it restarts.", newModel, b.model()))
	case cleared:
		InfoLogger.Printf("[%s] model %s, the config's, by user %d: the stored choice is cleared", b.config.ID, newModel, userID)
		reply(fmt.Sprintf("✅ Model set to `%s`, the config file's own: the stored choice is cleared, so the config file's model applies from now on.", newModel))
	default:
		InfoLogger.Printf("[%s] model %s stored by user %d (the config's is %s)", b.config.ID, newModel, userID, b.configModel)
		reply(fmt.Sprintf("✅ Model set to `%s` and stored for this bot: it stays after a restart. `/set_model %s` goes back to the config file's model.", newModel, b.configModel))
	}
}

func (b *Bot) sendRateLimitExceededMessage(ctx context.Context, to replyTarget) {
	if err := b.sendResponse(ctx, to, "Rate limit exceeded. Please try again later."); err != nil {
		ErrorLogger.Printf("[%s] Error sending rate limit exceeded message: %s", b.config.ID, loggedError(err))
	}
}

// runStickerTurn answers a sticker as its own committed turn, after any turn
// already running on the chat. The sticker joins the conversation inside
// that turn, so no other turn can read or cover it. A video sticker's sheet,
// uploaded before its turn (handleVideoSticker), goes as a photo's uploads
// go when its turn does not get to answer it (answerMedia): its update's
// context ended while it waited, it did not join (but for a hand reply that
// answered it, which keeps it with its row), its sender's /clear took it
// out of memory, or a clear deleted its row (handleStickerMessage); a
// disabled connection keeps it, for the connection's history. Any other
// sticker has no upload to delete.
func (b *Bot) runStickerTurn(ctx context.Context, to replyTarget, userMsg Message, message *models.Message) {
	media, ok := b.beginMediaTurn(ctx, to, userMsg.UserID, userMsg)
	if !ok {
		b.dropStickerSheet(ctx, userMsg) // its update's context ended while it waited
		return
	}
	turn := media.turn
	defer b.endTurn(turn)
	joinedSticker, outcome := b.joinMedia(userMsg, &media)
	if outcome != joinOK {
		if outcome != joinAnswered {
			b.dropStickerSheet(ctx, userMsg)
		}
		b.noticeJoinFailed(ctx, to, outcome) // or /clear removed the sticker first
		return
	}
	// A sticker answers in emoji, unless it took over text of its sender's
	// that was not emoji only.
	emojiOnly := media.folded == nil || media.folded.allEmojiOnly
	for {
		contextMessages, unanswered := b.snapshotForMedia(turn, b.getOrCreateChatMemory(to.conv()), joinedSticker.Seq)
		if !unanswered {
			b.dropStickerSheet(ctx, userMsg) // its sender's /clear took the sticker out of memory
			return
		}
		if b.connectionDropped(to, "sticker") {
			return // its connection was disabled: its row and its sheet stay, for the connection's history
		}
		if !b.handleStickerMessage(media.ctx, turn, to, userMsg, message, contextMessages, emojiOnly) {
			return
		}
		// A clear of the whole conversation caught the answer before it went
		// out: it is written again, from what the clear left (claimReply).
	}
}

// handleStickerMessage answers the sticker from contextMessages, and reports
// whether the answer must be written again (errReplyRedo). A failed call gets
// a stock answer; an unfinished answer (unfinishedAnswer) what there is of it
// and the error reply, or that alone.
func (b *Bot) handleStickerMessage(ctx context.Context, turn *chatTurn, to replyTarget, userMessage Message, message *models.Message, contextMessages []anthropic.BetaMessageParam, emojiOnly bool) (again bool) {
	response, err := b.generateStickerResponse(ctx, to, userMessage, contextMessages, emojiOnly, replySinks{onLookups: b.lookupSink(turn), onCited: b.citedSink(turn)})
	if b.clearedTurn(turn) {
		if len(userMessage.ImageFileIDs) > 0 && !b.photoRowLive(userMessage) {
			// A clear deleted the sticker's row: its sheet's upload goes too. A
			// turn stopped otherwise (its connection disabled) leaves it.
			b.dropStickerSheet(ctx, userMessage)
		}
		return false
	}
	cut := unfinishedAnswer(err)
	if err != nil && !cut {
		ErrorLogger.Printf("[%s] Error generating sticker response: %s", b.config.ID, loggedError(err))
		b.forgetCited(turn) // the call's text is dropped for one of these
		if message.Sticker.IsAnimated {
			response = "Wow, that's a cool animated sticker!"
		} else if message.Sticker.IsVideo {
			response = "Interesting video sticker!"
		} else {
			response = "That's a cool sticker!"
		}
	}

	if cut {
		_, sendErr := b.sendReply(ctx, turn, to, response, replyWhole) // nothing, when nothing was finished
		err = b.endHeldAnswer(ctx, turn, to, sendErr, err, func(err error) string {
			return b.anthropicErrorReplyIn(to, err, userMessage.UserID)
		})
	} else {
		err = b.sendTurnReply(ctx, turn, to, response)
	}
	if errors.Is(err, errReplyRedo) {
		return true
	}
	if err != nil {
		ErrorLogger.Printf("[%s] Error sending response: %s", b.config.ID, loggedError(err))
	}
	b.sendSources(ctx, turn, to, noStatus)
	return false
}

// dropStickerSheet deletes the upload of video sticker sticker's sheet, the
// one its row recorded (handleVideoSticker), when its turn does not get to
// answer it (runStickerTurn); nothing for a sticker without one.
func (b *Bot) dropStickerSheet(ctx context.Context, sticker Message) {
	if len(sticker.ImageFileIDs) > 0 {
		b.compensatingDelete(ctx, sticker.ID, sticker.ImageFileIDs)
	}
}

func (b *Bot) generateStickerResponse(ctx context.Context, to replyTarget, message Message, contextMessages []anthropic.BetaMessageParam, emojiOnly bool, sinks replySinks) (string, error) {
	stopTyping := b.startChatAction(ctx, to, models.ChatActionTyping)
	defer stopTyping()

	if message.StickerFileID != "" {
		messageTime := int(message.Timestamp.Unix())
		return b.getAnthropicResponse(ctx, message.conv(), contextMessages, emojiOnly, message.Username, "", "", false, "", messageTime, sinks)
	}

	return "Hmm, that's interesting!", nil
}

// parseClearArgs reads the optional [user_id] [chat_id] arguments shared by /clear
// and /clear_hard. On a malformed argument it returns the usage reply for the
// caller to send, naming command so each variant shows its own usage line.
func parseClearArgs(command string, parts []string) (targetUserID, targetChatID int64, errReply string) {
	var err error
	if len(parts) > 1 {
		if targetUserID, err = strconv.ParseInt(parts[1], 10, 64); err != nil {
			return 0, 0, fmt.Sprintf("Invalid user ID format. Usage: %s [user_id] [chat_id]", command)
		}
	}
	if len(parts) > 2 {
		if targetChatID, err = strconv.ParseInt(parts[2], 10, 64); err != nil {
			return 0, 0, fmt.Sprintf("Invalid chat ID format. Usage: %s [user_id] [chat_id]", command)
		}
	}
	return targetUserID, targetChatID, ""
}

// anonymousClearRefused answers an anonymous admin's bare /clear in a group:
// Telegram sends every anonymous admin as the group itself, so the bot cannot
// tell whose messages are whose.
const anonymousClearRefused = "Anonymous admins can't clear only their own messages: Telegram shows them all as the group. Post as yourself to /clear, or ask a bot admin to clear the chat."

// deleteClearedRows deletes the rows of a cleared scope the clear reaches
// (clearReach: up to its cutoff, none sent after it): soft, or with
// /clear_hard permanently, files included. pending are those of the files
// that could not be deleted yet (hardDeleteScope).
func (b *Bot) deleteClearedRows(ctx context.Context, hard bool, reach clearReach, query string, args ...any) (pending undeleted, err error) {
	if hard {
		return b.hardDeleteScope(ctx, reach, query, args...)
	}
	return undeleted{}, reach.rows(b.db.Where(query, args...)).Delete(&Message{}).Error
}

// pendingDeletionNote is what a clear's confirmation adds when uploads it
// deleted could not be deleted from the Files API yet (each counted once,
// however often the clear's steps met it): the truth. For those recorded
// for the cleanup job (FileCleanup), that their deletion goes on; for
// those handed to it untried, past the inline pace's wait, that it is
// queued; for those whose record could not be stored either, only that
// they could not be deleted.
func pendingDeletionNote(u undeleted) string {
	return countedNote(u.pending, " One uploaded file could not be deleted yet: its deletion is pending and will be retried.",
		" %d uploaded files could not be deleted yet: their deletion is pending and will be retried.") +
		countedNote(u.queued, " One uploaded file is not deleted yet: its deletion is queued.",
			" %d uploaded files are not deleted yet: their deletion is queued.") +
		countedNote(u.lost, " One uploaded file could not be deleted.", " %d uploaded files could not be deleted.")
}

// countedNote is one when files names one file, many (with their count)
// when it names more, and "" for none; each file is counted once.
func countedNote(files []string, one, many string) string {
	distinct := make(map[string]bool, len(files))
	for _, fid := range files {
		distinct[fid] = true
	}
	switch n := len(distinct); n {
	case 0:
		return ""
	case 1:
		return one
	default:
		return fmt.Sprintf(many, n)
	}
}

// clearChatHistory runs /clear or /clear_hard. Every branch checks its own
// scope (history:clear:own and history:clear:any; for /clear_hard,
// history:clear_hard:own and history:clear_hard:any). A bare clear reaches
// only the conversation it was sent in (convKey: its chat, its Business
// connection, its forum topic):
//
//   - bare (or naming the sender, and this chat or none) in a private chat
//     with the bot: the whole conversation, which is the sender's own
//     history (own);
//   - bare in a chat other people share (a group, a supergroup, a channel,
//     a Business chat): the whole conversation (any), or else the sender's
//     own messages there (own; clearOwnMessages);
//   - /clear <user_id> [chat_id]: that user's own rows, in every conversation
//     with that chat ID (every Business connection's and every topic's) or in
//     every chat, never anyone else's (any; clearUserMessages); a form that
//     covers the user's private chat with the bot (the conversation with
//     their ID and no connection) clears that one whole. A Business chat
//     with the user as the customer has the same chat ID, but only their
//     own rows go there: the business owner's messages and the bot's
//     Business replies stay.
//
// A role without the scope a branch needs is refused, and so is an anonymous
// admin's clear of their own messages in a shared chat: Telegram sends every
// anonymous admin as the group itself, so theirs cannot be told apart.
//
// msgID is the /clear command's Telegram message, in the conversation it
// clears: a message of the senders it covers sent before it but handled
// after it is cleared too (siblingCleared). An admin's /clear <user_id>
// form sent in a group, a supergroup or a channel keeps what the user sent
// after it in every conversation of that chat (clearSent), as any clear
// sent there; in the chats it is not sent in it has no such message, and
// covers only rows stored before its cutoff. Sent in a private chat it
// keeps nothing there: a private chat holds no one's messages but its own
// user's, and the forms clear the user's own private chat only when it is
// not the chat they are sent in (the user's /clear there is their own: the
// first branch below).
func (b *Bot) clearChatHistory(ctx context.Context, to replyTarget, from profile, targetUserID int64, targetChatID int64, hardDelete bool, msgID int) {
	currentUserID := from.id
	mark := clearMark{msgID: msgID, hard: hardDelete}
	ownScope, anyScope := ScopeHistoryClearOwn, ScopeHistoryClearAny
	if hardDelete {
		ownScope, anyScope = ScopeHistoryClearHardOwn, ScopeHistoryClearHardAny
	}
	if targetUserID == 0 || (targetUserID == currentUserID && (targetChatID == 0 || targetChatID == to.chatID)) {
		switch {
		case to.shared && b.hasScopeIn(to, currentUserID, anyScope):
			b.clearWholeChat(ctx, to, currentUserID, mark)
		case !b.hasScopeIn(to, currentUserID, ownScope):
			InfoLogger.Printf("User %d attempted to clear their history without the %s scope", currentUserID, ownScope)
			b.sendNotice(ctx, to, "Permission denied. Your role can't clear chat history.")
		case to.shared && from.anonymous:
			InfoLogger.Printf("[%s] anonymous admin's own clear in chat %v refused", b.config.ID, to.conv())
			b.sendNotice(ctx, to, anonymousClearRefused)
		case to.shared:
			b.clearOwnMessages(ctx, to, currentUserID, mark)
		default:
			b.clearWholeChat(ctx, to, currentUserID, mark)
		}
		return
	}

	if !b.hasScopeIn(to, currentUserID, anyScope) {
		InfoLogger.Printf("User %d attempted to clear history for user %d without permission", currentUserID, targetUserID)
		b.sendNotice(ctx, to, "Permission denied. Only admins and owners can clear other users' histories.")
		return
	}
	var targetUser User
	if err := b.db.Where("telegram_id = ? AND bot_id = ?", targetUserID, b.botID).First(&targetUser).Error; err != nil {
		ErrorLogger.Printf("Error finding target user %d: %v", targetUserID, err)
		b.sendNotice(ctx, to, fmt.Sprintf("User with ID %d not found.", targetUserID))
		return
	}
	var cutoff uint
	var pending, more undeleted
	var err error
	// The target's private chat with the bot (the conversation with their ID
	// and no Business connection) is wholly theirs: a form that covers it
	// clears it whole, the bot's replies, which echo what was deleted,
	// included. A Business chat with the target as the customer has the same
	// chat ID but is shared with the business: there, as in a group, a
	// supergroup or a channel, only the target's own rows go. Only a user
	// has a private chat with the bot: a negative ID is a sender chat (a
	// channel posting in a group, or the group itself for its anonymous
	// admins), whose ID is the chat's own or no chat's, so only that
	// sender's rows go.
	if targetUserID > 0 && (targetChatID == 0 || targetChatID == targetUserID) {
		cutoff, pending, err = b.clearDirectChat(ctx, hardDelete, targetUserID)
	}
	if err == nil {
		var sentIn clearSent
		if to.shared { // a group, a supergroup or a channel: the forms never run in a Business chat
			sentIn = clearSent{chat: chatConn{conn: to.businessConnectionID, chatID: to.chatID}, msgID: msgID}
		}
		cutoff, more, err = b.clearUserMessages(ctx, hardDelete, userClear{userID: targetUserID, chatID: targetChatID, sentIn: sentIn})
		pending = pending.with(more)
	}
	if !b.clearSucceeded(ctx, to, err) {
		return
	}
	InfoLogger.Printf("User %d cleared the messages (hard=%v) of user %d in chat %d (0: every chat) up to message %d",
		currentUserID, hardDelete, targetUserID, targetChatID, cutoff)
	confirmation := fmt.Sprintf("Chat history for user with ID %d has been cleared.", targetUserID)
	if targetUser.Username != "" {
		confirmation = fmt.Sprintf("Chat history for user @%s (ID: %d) has been cleared.", targetUser.Username, targetUserID)
	}
	b.sendNotice(ctx, to, confirmation+pendingDeletionNote(pending))
}

// clearWholeChat clears the chat /clear was sent in, everyone's messages and
// the bot's: in one step the conversation is replaced and its turn cancelled
// before any row goes (beginClear), then the rows up to the cutoff go.
func (b *Bot) clearWholeChat(ctx context.Context, to replyTarget, userID int64, mark clearMark) {
	hardDelete := mark.hard
	cutoff, pending, err := b.clearChat(ctx, hardDelete, to.conv(), mark)
	if err == nil {
		// The chat's rows from before rows carried their conversation: a
		// private chat's, and a group's that has no topics, are all the
		// conversation's; in a forum, or in a channel's direct-messages
		// chat, which keys a conversation per user's topic as a forum does
		// per topic, or a Business chat, which shares its chat ID with the
		// customer's private chat, only the clearer's own can be told apart.
		whole := !to.shared || (to.businessConnectionID == "" && !to.forumChat && !to.directTopic)
		var more undeleted
		more, err = b.clearLegacyRows(ctx, hardDelete, cutoff, legacyRows{chatID: to.chatID, userID: userID, whole: whole})
		pending = pending.with(more)
	}
	if !b.clearSucceeded(ctx, to, err) {
		return
	}
	InfoLogger.Printf("User %d cleared chat history (hard=%v) in chat %v up to message %d",
		userID, hardDelete, to.conv(), cutoff)
	b.sendNotice(ctx, to, "Your chat history has been cleared."+pendingDeletionNote(pending))
}

// clearChat clears conversation k whole, everyone's messages and the bot's,
// files too for a hard clear: beginClear's one step, then the rows up to its
// cutoff. pending are the files that could not be deleted yet.
func (b *Bot) clearChat(ctx context.Context, hardDelete bool, k convKey, mark clearMark) (cutoff uint, pending undeleted, err error) {
	cutoff, release, err := b.beginClearHolding(func(convKey) bool { return false }, k, mark)
	if err != nil {
		return 0, undeleted{}, err
	}
	defer func() { release(err == nil) }()
	scope, args := b.convScope(k)
	scope, args = b.leavingAlbums(k, mark.msgID, scope, args)
	pending, err = b.deleteClearedRows(ctx, hardDelete, clearReach{through: cutoff, msgID: mark.msgID}, scope, args...)
	return cutoff, pending, err
}

// leavingAlbums is a clear's scope, query and args, narrowed to leave the
// rows of conversation k's albums in flight that the clear, sent there as
// Telegram message msgID, leaves: those sent after it, by their items
// (albumsSentAfter), whose rows may not name them yet. Those rows are one
// argument, a JSON array of their ids, however many there are: one argument
// each would fail the clear past SQLite's limit of 32,766 in a statement,
// and a failed clear keeps its memory pinned.
func (b *Bot) leavingAlbums(k convKey, msgID int, query string, args []any) (string, []any) {
	if keep := b.albumsSentAfter(k, msgID); len(keep) > 0 {
		ids, _ := json.Marshal(keep) // a []uint always marshals
		return query + " AND id NOT IN (SELECT value FROM json_each(?))", append(args, string(ids))
	}
	return query, args
}

// clearDirectChat clears user's private chat with the bot whole, for an
// admin's /clear <user_id>: every conversation of it (the chat outside
// topics and each of its topics), everyone's messages and the bot's, in one
// step (beginClear), then their rows up to its cutoff. pending are the
// files that could not be deleted yet.
func (b *Bot) clearDirectChat(ctx context.Context, hardDelete bool, user int64) (cutoff uint, pending undeleted, err error) {
	inChat := func(k convKey) bool { return k.businessConnectionID == "" && k.chatID == user }
	cutoff, release, err := b.beginClearHolding(inChat, convKey{chatID: user}, clearMark{hard: hardDelete})
	if err != nil {
		return 0, undeleted{}, err
	}
	defer func() { release(err == nil) }()
	pending, err = b.deleteClearedRows(ctx, hardDelete, clearReach{through: cutoff},
		"bot_id = ? AND business_connection_id = ? AND chat_id = ?", b.botID, "", user)
	if err != nil {
		return 0, pending, err
	}
	// Its rows from before rows carried their conversation go whole too,
	// the bot's old replies among them.
	more, err := b.clearLegacyRows(ctx, hardDelete, cutoff, legacyRows{chatID: user, whole: true})
	return cutoff, pending.with(more), err
}

// legacyRows is the scope of a clear among a chat's rows stored before rows
// carried their conversation (a NULL business_connection_id, which no
// conversation loads: convScope): the rows of one user in it, or with whole
// every row in it, the bot's replies included.
type legacyRows struct {
	chatID, userID int64
	whole          bool
}

// clearLegacyRows deletes the legacy rows of scope l up to cutoff, as a clear
// deletes the rest: soft, or for a hard clear permanently, rows soft-deleted
// before included, with their Files API uploads. They are in no memory.
//
// A private chat with the bot had one conversation then as now: a clear of
// it takes its legacy rows whole, the bot's old replies included, though
// some of those may be old Business replies to the same customer, which
// had the same chat ID and cannot be told apart. pending are the files that
// could not be deleted yet.
func (b *Bot) clearLegacyRows(ctx context.Context, hardDelete bool, cutoff uint, l legacyRows) (pending undeleted, err error) {
	query, args := "bot_id = ? AND business_connection_id IS NULL AND chat_id = ?", []any{b.botID, l.chatID}
	if !l.whole {
		query, args = query+" AND user_id = ?", append(args, l.userID)
	}
	return b.deleteClearedRows(ctx, hardDelete, clearReach{through: cutoff}, query, args...)
}

// clearOwnMessages is a bare /clear or /clear_hard in a chat other people
// share from someone with only the :own scope: their own messages in this
// chat go (clearUserMessages), and the conversation goes on for everyone else.
func (b *Bot) clearOwnMessages(ctx context.Context, to replyTarget, userID int64, mark clearMark) {
	k, hardDelete := to.conv(), mark.hard
	cutoff, pending, err := b.clearUserMessages(ctx, hardDelete, userClear{userID: userID, conv: &k, mark: mark})
	if err == nil {
		var more undeleted
		more, err = b.clearLegacyRows(ctx, hardDelete, cutoff, legacyRows{chatID: to.chatID, userID: userID})
		pending = pending.with(more)
	}
	if !b.clearSucceeded(ctx, to, err) {
		return
	}
	InfoLogger.Printf("User %d cleared their own messages (hard=%v) in chat %v up to message %d",
		userID, hardDelete, k, cutoff)
	b.sendNotice(ctx, to, "Your messages in this chat were cleared."+pendingDeletionNote(pending))
}

// clearUserMessages deletes the user's own rows (user_id = c.userID) in the
// conversations c covers, from the database and from memory, up to the
// cutoff beginUserClear takes. In that same step a running turn and a
// waiting batch that hold their messages are dealt with
// (stopForRemovalLocked): one answering only their messages, or their own
// media message, ends silently; one that also answers others, or that read
// one of their messages, restarts without them if it has shown nothing, or
// else finishes with its reply stored aside; a waiting batch of theirs alone
// is dropped. An admin's form leaves the rows the user sent after it in the
// chat it was sent in (clearSent: its own delete there), and deletes the
// rest up to the cutoff. pending are the files that could not be deleted
// yet.
func (b *Bot) clearUserMessages(ctx context.Context, hardDelete bool, c userClear) (cutoff uint, pending undeleted, err error) {
	c.hard = hardDelete
	cutoff, err = b.beginUserClear(c)
	if err != nil {
		return 0, undeleted{}, err
	}
	query, args := c.rows(b)
	if c.conv != nil {
		query, args = b.leavingAlbums(*c.conv, c.mark.msgID, query, args)
	}
	if s := c.sentIn; s.msgID != 0 && (c.chatID == 0 || c.chatID == s.chat.chatID) {
		// The chat it was sent in, every conversation of it, keeps what was
		// sent after it; the rest, legacy rows (no connection) included, goes
		// by the cutoff alone.
		here, hereArgs := query+" AND business_connection_id = ? AND chat_id = ?", append(slices.Clone(args), s.chat.conn, s.chat.chatID)
		for _, k := range b.albumConvs(s) {
			here, hereArgs = b.leavingAlbums(k, s.msgID, here, hereArgs)
		}
		pending, err = b.deleteClearedRows(ctx, hardDelete, clearReach{through: cutoff, msgID: s.msgID}, here, hereArgs...)
		query, args = query+" AND NOT (business_connection_id IS ? AND chat_id = ?)", append(slices.Clone(args), s.chat.conn, s.chat.chatID)
	}
	if err == nil {
		var more undeleted
		more, err = b.deleteClearedRows(ctx, hardDelete, clearReach{through: cutoff, msgID: c.mark.msgID}, query, args...)
		pending = pending.with(more)
	}
	if err != nil {
		b.userClearFailed(c, cutoff) // its cutoff kept for the process's life
		return 0, pending, err
	}
	return cutoff, pending, nil
}

// clearSucceeded reports whether a clear's err is nil, and otherwise tells
// the user it failed.
func (b *Bot) clearSucceeded(ctx context.Context, to replyTarget, err error) bool {
	if err == nil {
		return true
	}
	ErrorLogger.Printf("Error clearing chat history: %v", err)
	b.sendNotice(ctx, to, "Sorry, I couldn't clear the chat history.")
	return false
}
