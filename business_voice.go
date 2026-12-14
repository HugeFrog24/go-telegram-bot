package main

import (
	"time"

	"github.com/go-telegram/bot/models"
)

// A customer's voice note in a Business chat (HC2-66): answered only with
// business.voice_notes on, and then only up to a cap. Telegram's Voice.Duration
// is the length its sender's client states, so the cap holds against the
// bytes too: a note stated longer than businessVoiceMaxLength, or larger
// than businessVoiceMaxBytes, is refused before its download, and the
// download itself stops past businessVoiceMaxBytes. 1 MiB holds about two
// minutes at 70 kbps, well above a voice note's usual Opus bitrate; a file
// encoded at a lower bitrate can still hold more than two minutes under it.
const (
	businessVoiceMaxLength = 2 * time.Minute
	businessVoiceMaxBytes  = 1 << 20
)

// The notices a customer's voice note can get in a Business chat: with
// business.voice_notes off, and over the cap with it on. The second is the
// controller's wording, which the owner has yet to confirm: it is written
// here alone.
const (
	voiceOffInBusiness = "I can't listen to voice messages here. Please type your message."
	voiceTooLong       = "That voice message is too long for me. Please keep it under 2 minutes, or type your message."
)

// voiceAllowed reports whether a voice note userID sent in the chat to is
// answered: in a Business chat, where every sender is a customer (T8), when
// business.voice_notes is on; elsewhere, when the sender has the tts:use
// scope.
func (b *Bot) voiceAllowed(to replyTarget, userID int64) bool {
	if to.businessConnectionID != "" {
		return b.config.Business != nil && b.config.Business.VoiceNotes
	}
	return b.hasScope(userID, ScopeTTSUse)
}

// voiceRefusal is what a sender whose voice note voiceAllowed refuses in the
// chat to is told.
func voiceRefusal(to replyTarget) string {
	if to.businessConnectionID != "" {
		return voiceOffInBusiness
	}
	return "You don't have permission to use voice features."
}

// voiceOverCap reports whether voice, sent in the chat to, is over the cap
// as its sender states it: in a Business chat, longer than
// businessVoiceMaxLength or, its size given, larger than
// businessVoiceMaxBytes. Elsewhere there is no cap.
func voiceOverCap(to replyTarget, voice *models.Voice) bool {
	return to.businessConnectionID != "" &&
		(time.Duration(voice.Duration)*time.Second > businessVoiceMaxLength || voice.FileSize > businessVoiceMaxBytes)
}

// voiceDownloadLimit is the most bytes a voice note's download in the chat
// to may take: businessVoiceMaxBytes in a Business chat, else the media
// budget's (media.downloadBytes).
func (b *Bot) voiceDownloadLimit(to replyTarget) int64 {
	if to.businessConnectionID != "" {
		return businessVoiceMaxBytes
	}
	return b.media.downloadBytes
}
