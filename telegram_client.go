package main

import (
	"context"

	"github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
)

type TelegramClient interface {
	SendMessage(ctx context.Context, params *bot.SendMessageParams) (*models.Message, error)
	SendMessageDraft(ctx context.Context, params *bot.SendMessageDraftParams) (bool, error)
	EditMessageText(ctx context.Context, params *bot.EditMessageTextParams) (*models.Message, error)
	DeleteMessage(ctx context.Context, params *bot.DeleteMessageParams) (bool, error)
	DeleteBusinessMessages(ctx context.Context, params *bot.DeleteBusinessMessagesParams) (bool, error)
	GetBusinessConnection(ctx context.Context, params *bot.GetBusinessConnectionParams) (*models.BusinessConnection, error)
	SendAudio(ctx context.Context, params *bot.SendAudioParams) (*models.Message, error)
	SendChatAction(ctx context.Context, params *bot.SendChatActionParams) (bool, error)
	SetMyCommands(ctx context.Context, params *bot.SetMyCommandsParams) (bool, error)
	GetFile(ctx context.Context, params *bot.GetFileParams) (*models.File, error)
	FileDownloadLink(f *models.File) string
	Start(ctx context.Context)
}

// maskedTelegram is the Telegram client the bot holds (b.tgBot, as
// initTelegramBot makes it): client, each of whose calls returns its error,
// if any, wrapped in tokenMasked with the bot's token, so no log line, no
// error and no wrap of one shows the token in a form tokenMasker masks,
// whatever an answer's page quotes (go-telegram's error for an answer that
// does not decode quotes its body, and a proxy's page may echo the
// request's path). errors.Is and errors.As see the error as go-telegram
// returned it (tokenMasked unwraps). FileDownloadLink and Start are
// client's own: a file's link holds the token by design (a download masks
// its own errors: withoutLink), and what fails in Start's run goes to the
// errors handler (logTelegramError). A test's mock client
// (MockTelegramClient) is not wrapped.
type maskedTelegram struct {
	client TelegramClient
	token  string
}

// masked is err wrapped in tokenMasked with c's token, nil for nil.
func (c maskedTelegram) masked(err error) error {
	if err == nil {
		return nil
	}
	return tokenMasked{err: err, token: c.token}
}

func (c maskedTelegram) SendMessage(ctx context.Context, params *bot.SendMessageParams) (*models.Message, error) {
	sent, err := c.client.SendMessage(ctx, params)
	return sent, c.masked(err)
}

func (c maskedTelegram) SendMessageDraft(ctx context.Context, params *bot.SendMessageDraftParams) (bool, error) {
	ok, err := c.client.SendMessageDraft(ctx, params)
	return ok, c.masked(err)
}

func (c maskedTelegram) EditMessageText(ctx context.Context, params *bot.EditMessageTextParams) (*models.Message, error) {
	edited, err := c.client.EditMessageText(ctx, params)
	return edited, c.masked(err)
}

func (c maskedTelegram) DeleteMessage(ctx context.Context, params *bot.DeleteMessageParams) (bool, error) {
	ok, err := c.client.DeleteMessage(ctx, params)
	return ok, c.masked(err)
}

func (c maskedTelegram) DeleteBusinessMessages(ctx context.Context, params *bot.DeleteBusinessMessagesParams) (bool, error) {
	ok, err := c.client.DeleteBusinessMessages(ctx, params)
	return ok, c.masked(err)
}

func (c maskedTelegram) GetBusinessConnection(ctx context.Context, params *bot.GetBusinessConnectionParams) (*models.BusinessConnection, error) {
	conn, err := c.client.GetBusinessConnection(ctx, params)
	return conn, c.masked(err)
}

func (c maskedTelegram) SendAudio(ctx context.Context, params *bot.SendAudioParams) (*models.Message, error) {
	sent, err := c.client.SendAudio(ctx, params)
	return sent, c.masked(err)
}

func (c maskedTelegram) SendChatAction(ctx context.Context, params *bot.SendChatActionParams) (bool, error) {
	ok, err := c.client.SendChatAction(ctx, params)
	return ok, c.masked(err)
}

func (c maskedTelegram) SetMyCommands(ctx context.Context, params *bot.SetMyCommandsParams) (bool, error) {
	ok, err := c.client.SetMyCommands(ctx, params)
	return ok, c.masked(err)
}

func (c maskedTelegram) GetFile(ctx context.Context, params *bot.GetFileParams) (*models.File, error) {
	file, err := c.client.GetFile(ctx, params)
	return file, c.masked(err)
}

func (c maskedTelegram) FileDownloadLink(f *models.File) string { return c.client.FileDownloadLink(f) }

func (c maskedTelegram) Start(ctx context.Context) { c.client.Start(ctx) }
