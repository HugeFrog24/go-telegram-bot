package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"
)

// canaryTimeout bounds a canary (sendCanary): one that has not begun to
// stream by then failed. The call that started it does not end it; the
// stop of its bot does (runCanary).
const canaryTimeout = 30 * time.Second

// canaryBackOff is how long after a canary that was not accepted the bot
// whose call started it sends no other to its model (canaryFor), whether
// the canary was refused (a 400) or failed (anything else: its key's 429,
// its timeout, its stop). Either is that bot's alone: a 400 is not always
// the model's answer to the system message, since the API also returns one
// "when usage reaches an organization or workspace spend limit you set"
// (its errors page, platform.claude.com/docs/en/api/errors), and each bot
// may carry a key of its own (anthropic_api_key). A 400 within it, at that
// bot, is answered as that canary was, with no request of its own
// (fallBack; I-26); another bot's 400 sends that bot's own canary.
const canaryBackOff = 10 * time.Minute

// canarySystemText is the role:"system" message of the canary
// (canaryParams).
const canarySystemText = "This request checks that the model takes a role:\"system\" message here. Answer in one word."

// systemProofs is what the process has learned, per model, of its taking a
// role:"system" message in the middle of messages (the records of frame
// lookups, placeRecords), from the outcomes of requests alone, for the
// life of the process: main shares one between the bots it runs (as it
// does the peers' registry), and NewBot makes a bot's own.
//
//   - A model is proven once a request to it holding a system message was
//     accepted (its stream began, message_start): a call's own, or a
//     canary's, whichever bot's. A proven model never falls back, at any
//     bot of the process.
//   - Before that, a 400 to a request holding a system message is not
//     taken as a refusal of the system message by itself: a canary
//     (sendCanary) decides, one per model and bot at a time. It runs on its
//     own (runCanary), on the run of the bot whose call started it, bounded
//     by timeout, so no call's end ends it but that bot's stop does, and
//     however it ends, a panic included, it settles.
//   - A canary in flight is its bot's: a 400 at that bot waits for it
//     first, while a 400 at another bot sends that bot's own (canaryFor).
//   - A canary not accepted, refused with a 400 or failed, backs off only
//     the bot whose call started it: for canaryBackOff that bot sends none
//     to the model, and each of its 400s is answered as that canary was,
//     while another bot's 400 sends a canary of its own. A 400 can be the
//     bot's key's rather than the model's (a spend limit: canaryBackOff).
//   - A model is switched once a canary to it was refused with a 400 and
//     the call's retry with the records in their replies then accepted:
//     its requests show every record in its reply (recordsInReplies) from
//     then on, at every bot of the process. Another model's requests are
//     placed as before.
type systemProofs struct {
	mu     sync.Mutex
	models map[anthropic.Model]*systemProof
	// timeout bounds each canary: canaryTimeout, shorter in tests.
	timeout time.Duration
	// beforeCanary, nil but in tests, runs as a canary starts, in its
	// goroutine (runCanary): a test's way to make one panic.
	beforeCanary func()
	// monotonic is the clock the back-off is read off (canaryBackOff): the
	// process's monotonic clock (RealClock.Monotonic), one for every bot,
	// as the proofs are, and which no one sets; a clock tests move.
	monotonic func() time.Duration
}

// systemProof is what systemProofs holds of one model: proven and switched
// for the process; a canary in flight and the last one not accepted for
// each bot, by the identifier of the bot whose call started it.
type systemProof struct {
	proven   bool
	switched bool
	// canary holds each bot's canary in flight to the model, by the
	// identifier of the bot whose call started it; a bot with none in
	// flight has no entry.
	canary map[string]*canaryRun
	// last holds each bot's last canary to the model that was not accepted
	// (refused or failed), by the identifier of the bot whose call started
	// it, with the monotonic reading its back-off ends at: it backs off that
	// bot alone (canaryBackOff, canaryFor).
	last map[string]lastCanary
}

// lastCanary is a bot's last canary to a model that was not accepted (run),
// and the monotonic reading its back-off ends at (canaryBackOff).
type lastCanary struct {
	run   *canaryRun
	until time.Duration
}

// canaryRun is one canary: done is closed once outcome and err are set.
// bot is the identifier of the bot whose call started it (canaryFor).
type canaryRun struct {
	done    chan struct{}
	outcome canaryOutcome
	err     error
	bot     string
}

// canaryOutcome is how a canary ended.
type canaryOutcome int

const (
	// canaryAccepted: its stream began; the model takes a system message.
	canaryAccepted canaryOutcome = iota
	// canaryRefused: a 400, the model's refusal of the system message or
	// one of the key's (a spend limit reached: canaryBackOff); the
	// canaries to the model of the bot whose call started it then back off.
	canaryRefused
	// canaryFailed: anything else (a timeout, a 429, a 5xx, no
	// connection, the bot's stop, a panic): nothing learned of the model;
	// the canaries to it of the bot whose call started it then back off
	// (canaryBackOff).
	canaryFailed
)

func newSystemProofs() *systemProofs {
	return &systemProofs{models: map[anthropic.Model]*systemProof{}, timeout: canaryTimeout, monotonic: RealClock{}.Monotonic}
}

// of is model's entry, made if it has none. Called under p.mu.
func (p *systemProofs) of(model anthropic.Model) *systemProof {
	proof := p.models[model]
	if proof == nil {
		proof = &systemProof{canary: map[string]*canaryRun{}, last: map[string]lastCanary{}}
		p.models[model] = proof
	}
	return proof
}

// prove records that a request to model holding a system message was
// accepted.
func (p *systemProofs) prove(model anthropic.Model) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.of(model).proven = true
}

// isProven reports whether model is proven (prove).
func (p *systemProofs) isProven(model anthropic.Model) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.of(model).proven
}

// isSwitched reports whether model is switched to the records in their
// replies (toReplies).
func (p *systemProofs) isSwitched(model anthropic.Model) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.of(model).switched
}

// toReplies switches model to the records in their replies, unless it is
// proven or switched already, and reports whether it switched now.
func (p *systemProofs) toReplies(model anthropic.Model) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	proof := p.of(model)
	if proof.proven || proof.switched {
		return false
	}
	proof.switched = true
	return true
}

// canaryFor is the canary whose outcome answers a 400 to model at the bot
// whose identifier is bot: bot's own in flight; else, while its back-off
// lasts, bot's last one that was not accepted (settled already: earlier);
// else a new one, bot's, which the caller is to send (start) and which is
// then bot's in flight. Another bot's canary, in flight or settled, answers
// none of bot's 400s. At most one is in flight per model and bot, and none
// starts at bot within canaryBackOff of its own last that was not accepted.
func (p *systemProofs) canaryFor(model anthropic.Model, bot string) (run *canaryRun, start, earlier bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	proof := p.of(model)
	if run := proof.canary[bot]; run != nil {
		return run, false, false
	}
	if last, ok := proof.last[bot]; ok && p.monotonic() < last.until {
		return last.run, false, true
	}
	run = &canaryRun{done: make(chan struct{}), bot: bot}
	proof.canary[bot] = run
	return run, true, false
}

// settle ends run, a canary in flight to model, with its outcome: an
// accepted canary proves the model for the process; one refused or failed
// is the last not accepted of the bot that started it (run.bot), and backs
// off that bot alone from now (canaryBackOff). That bot's next canary to
// model is a new one.
func (p *systemProofs) settle(model anthropic.Model, run *canaryRun, outcome canaryOutcome, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	proof := p.of(model)
	if outcome == canaryAccepted {
		proof.proven = true
	} else {
		proof.last[run.bot] = lastCanary{run: run, until: p.monotonic() + canaryBackOff}
	}
	if proof.canary[run.bot] == run {
		delete(proof.canary, run.bot)
	}
	run.outcome, run.err = outcome, err
	close(run.done)
}

// fallBack reports whether a call whose request to model, holding a
// role:"system" message, was refused with a 400 (streamErr) retries once
// with the records in their replies (getAnthropicResponse): only when the
// model is not proven and this bot's canary to it is refused with a 400
// too. A proven model, a canary accepted, a canary that failed some other
// way, or a call that ended while it waited for the canary: no fallback,
// and the call fails with streamErr. Each outcome is logged. The bot's
// canary in flight to the model is the one each such call of the bot waits
// for; the call that finds none starts one (runCanary), on its bot's run,
// which goes on if that call ends, and waits for it as the bot's other
// calls do: until it ends, or the call does. Another bot's canary, in
// flight or settled, it neither waits for nor reads (canaryFor). Within the
// back-off of the bot's last canary that was not accepted, the call sends
// none: that one's outcome answers the call at once, a refusal with the
// retry, a failure with none, its line naming this bot's last canary. Its
// lines write each error as loggedError does.
func (b *Bot) fallBack(ctx context.Context, k convKey, model anthropic.Model, streamErr error) bool {
	refused := fmt.Sprintf("[%s] a request to %s holding a role:\"system\" message was refused (chat %v): %s", b.config.ID, model, k, loggedError(streamErr))
	if b.proofs.isProven(model) {
		ErrorLogger.Printf("%s; %s took one since the process started, so the refusal is the request's own: no fallback", refused, model)
		return false
	}
	run, start, earlier := b.proofs.canaryFor(model, b.config.ID)
	if start {
		go b.runCanary(b.runContext(), model, run)
	}
	canary := "the canary to " + string(model)
	if earlier { // settled already: no wait
		canary = fmt.Sprintf("this bot's last canary to %s (it sends none again within %v of it)", model, canaryBackOff)
	} else {
		select {
		case <-run.done:
		case <-ctx.Done():
			ErrorLogger.Printf("%s; the call ended before %s came back: no fallback", refused, canary)
			return false
		}
	}
	switch {
	case run.outcome == canaryAccepted:
		ErrorLogger.Printf("%s; %s took one, so the refusal is the request's own: no fallback", refused, canary)
		return false
	case run.outcome == canaryFailed:
		ErrorLogger.Printf("%s; %s failed (%s): no fallback", refused, canary, loggedError(run.err))
		return false
	case b.proofs.isProven(model):
		ErrorLogger.Printf("%s; %s was refused, but %s took one since: no fallback", refused, canary, model)
		return false
	}
	ErrorLogger.Printf("%s; %s was refused too (%s): retrying once with the records in their replies", refused, canary, loggedError(run.err))
	return true
}

// runCanary sends run, the bot's canary in flight to model (sendCanary), in
// a goroutine of its own, on ctx, the run of the bot whose call started it
// (runContext): no call's end cancels it, and the bot's stop does, the
// canary then failed. It settles run however the send ends: a panic in it
// is recovered, logged (logPanic) and settles run as failed, so no caller
// waits on it for good; its bot's canaries to the model then back off as
// after any canary not accepted (canaryBackOff), another bot's not. The
// process goes on.
func (b *Bot) runCanary(ctx context.Context, model anthropic.Model, run *canaryRun) {
	outcome, err := canaryFailed, errors.New("the canary panicked")
	defer func() {
		if r := recover(); r != nil {
			b.logPanic("the canary to "+string(model), r)
		}
		b.proofs.settle(model, run, outcome, err)
	}()
	if b.proofs.beforeCanary != nil {
		b.proofs.beforeCanary()
	}
	outcome, err = b.sendCanary(ctx, model)
}

// sendCanary sends the canary to model (canaryParams), on the bot's own
// client (its key), within the proofs' timeout and with no retry, and
// reports how it ended: accepted once its stream began, refused on a 400,
// failed otherwise. A 400 is refused whatever it says: the model's refusal
// of the system message, or one of the key's (a spend limit reached:
// canaryBackOff), which is why a refusal backs off its own bot alone.
func (b *Bot) sendCanary(ctx context.Context, model anthropic.Model) (canaryOutcome, error) {
	ctx, cancel := context.WithTimeout(ctx, b.proofs.timeout)
	defer cancel()
	stream := b.anthropicClient.Beta.Messages.NewStreaming(ctx, canaryParams(model), option.WithMaxRetries(0))
	defer func() { _ = stream.Close() }()
	for stream.Next() {
		if stream.Current().Type == "message_start" {
			return canaryAccepted, nil
		}
	}
	err := stream.Err()
	var apiErr *anthropic.Error
	switch {
	case errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusBadRequest:
		return canaryRefused, err
	case err == nil:
		return canaryFailed, errors.New("the stream ended before it began")
	}
	return canaryFailed, err
}

// canaryParams is the canary to model: [user, system, assistant, user], a
// system message where the API takes one, and nothing of any chat's, with
// max_tokens 1, no tools, no system prompt, thinking and betas left to
// the model's defaults.
func canaryParams(model anthropic.Model) anthropic.BetaMessageNewParams {
	return anthropic.BetaMessageNewParams{
		Model:     model,
		MaxTokens: 1,
		Messages: []anthropic.BetaMessageParam{
			anthropic.NewBetaUserMessage(anthropic.NewBetaTextBlock("Hello.")),
			{OfSystem: &anthropic.BetaSystemMessageParam{
				Content: []anthropic.BetaSystemMessageParamContentUnion{{OfText: &anthropic.BetaTextBlockParam{Text: canarySystemText}}},
			}},
			{OfAssistant: &anthropic.BetaAssistantMessageParam{
				Content: []anthropic.BetaContentBlockParamUnion{anthropic.NewBetaTextBlock("Hello.")},
			}},
			anthropic.NewBetaUserMessage(anthropic.NewBetaTextBlock("One word, please.")),
		},
	}
}
