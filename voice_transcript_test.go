package main

import (
	"context"
	"errors"
	"testing"

	"github.com/go-telegram/bot/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// T10 (scoped r3 F9): a voice note whose transcript cannot be written is not
// answered as its placeholder, nor dropped silently: its sender is told.
func TestVoice_ATranscriptThatCannotBeWrittenIsNotLostSilently(t *testing.T) { //NOSONAR go:S100 -- underscore separation is idiomatic in Go test names
	stub := newAnthropicStub(t, candleFarmStream())
	b, tg := historyTestBot(t, stub)
	_ = captureErrors(t)
	(&voiceStubs{text: transcript}).install(t, b, b.tgBot.(*MockTelegramClient))
	require.NoError(t, b.db.Callback().Update().Before("gorm:begin_transaction").Register("t10:fail_transcript", func(db *gorm.DB) {
		if set, ok := db.Statement.Dest.(map[string]any); ok && set["text"] == transcript {
			_ = db.AddError(errors.New("disk I/O error"))
		}
	}))

	b.handleUpdate(context.Background(), nil, &models.Update{Message: voiceMessage(123, 40)})
	waitAllIdle(t, b)

	assert.Empty(t, stub.requestBetas(), "not answered as its placeholder")
	assert.Equal(t, []string{"Sorry, I had trouble saving your message."}, sentTexts(tg.sent))
	assert.Empty(t, memoryIn(b, chatKey(123)))
}
