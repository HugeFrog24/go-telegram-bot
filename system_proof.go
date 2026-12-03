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
// stream by then failed. It is the canary's only bound: the call that
// started it does not end it (runCanary).
const canaryTimeout = 30 * time.Second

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
//     accepted (its stream began, message_start): a call's own, or the
//     canary's. A proven model never falls back.
//   - Before that, a 400 to a request holding a system message is not
//     taken as a refusal of the system message by itself: the canary
//     (sendCanary) decides, one per model at a time. It runs on its own
//     (runCanary), bounded by timeout alone, so no call's end ends it, and
//     however it ends, a panic included, it settles.
//   - A model is switched once its canary was refused with a 400 and the
//     call's retry with the records in their replies then accepted: its
//     requests show every record in its reply (recordsInReplies) from then
//     on. Another model's requests are placed as before.
type systemProofs struct {
	mu     sync.Mutex
	models map[anthropic.Model]*systemProof
	// timeout bounds each canary: canaryTimeout, shorter in tests.
	timeout time.Duration
	// beforeCanary, nil but in tests, runs as a canary starts, in its
	// goroutine (runCanary): a test's way to make one panic.
	beforeCanary func()
}

// systemProof is what systemProofs holds of one model.
type systemProof struct {
	proven   bool
	switched bool
	// canary is the canary in flight to the model, nil when none.
	canary *canaryRun
}

// canaryRun is one canary: done is closed once outcome and err are set.
type canaryRun struct {
	done    chan struct{}
	outcome canaryOutcome
	err     error
}

// canaryOutcome is how a canary ended.
type canaryOutcome int

const (
	// canaryAccepted: its stream began; the model takes a system message.
	canaryAccepted canaryOutcome = iota
	// canaryRefused: a 400.
	canaryRefused
	// canaryFailed: anything else (a timeout, a 429, a 5xx, no
	// connection, the call ended): nothing learned.
	canaryFailed
)

func newSystemProofs() *systemProofs {
	return &systemProofs{models: map[anthropic.Model]*systemProof{}, timeout: canaryTimeout}
}

// of is model's entry, made if it has none. Called under p.mu.
func (p *systemProofs) of(model anthropic.Model) *systemProof {
	proof := p.models[model]
	if proof == nil {
		proof = &systemProof{}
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

// canaryFor is the canary in flight to model, and whether the caller is to
// send it (start): true when none was in flight, which makes this one so.
// At most one is in flight per model.
func (p *systemProofs) canaryFor(model anthropic.Model) (run *canaryRun, start bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	proof := p.of(model)
	if proof.canary != nil {
		return proof.canary, false
	}
	proof.canary = &canaryRun{done: make(chan struct{})}
	return proof.canary, true
}

// settle ends run, model's canary in flight, with its outcome: an accepted
// canary proves the model. The next canary to model is a new one.
func (p *systemProofs) settle(model anthropic.Model, run *canaryRun, outcome canaryOutcome, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	proof := p.of(model)
	if outcome == canaryAccepted {
		proof.proven = true
	}
	if proof.canary == run {
		proof.canary = nil
	}
	run.outcome, run.err = outcome, err
	close(run.done)
}

// fallBack reports whether a call whose request to model, holding a
// role:"system" message, was refused with a 400 (streamErr) retries once
// with the records in their replies (getAnthropicResponse): only when the
// model is not proven and its canary is refused with a 400 too. A proven
// model, a canary accepted, a canary that failed some other way, or a call
// that ended while it waited for the canary: no fallback, and the call
// fails with streamErr. Each outcome is logged. The canary in flight to
// the model is the one every such call waits for; the call that finds none
// starts one (runCanary), which goes on if that call ends, and waits for
// it as every other call does: until it ends, or the call does.
func (b *Bot) fallBack(ctx context.Context, k convKey, model anthropic.Model, streamErr error) bool {
	refused := fmt.Sprintf("[%s] a request to %s holding a role:\"system\" message was refused (chat %v): %v", b.config.ID, model, k, streamErr)
	if b.proofs.isProven(model) {
		ErrorLogger.Printf("%s; %s took one since the process started, so the refusal is the request's own: no fallback", refused, model)
		return false
	}
	run, start := b.proofs.canaryFor(model)
	if start {
		go b.runCanary(context.WithoutCancel(ctx), model, run)
	}
	select {
	case <-run.done:
	case <-ctx.Done():
		ErrorLogger.Printf("%s; the call ended before the canary to %s came back: no fallback", refused, model)
		return false
	}
	switch {
	case run.outcome == canaryAccepted:
		ErrorLogger.Printf("%s; the canary to %s took one, so the refusal is the request's own: no fallback", refused, model)
		return false
	case run.outcome == canaryFailed:
		ErrorLogger.Printf("%s; the canary to %s failed (%v): no fallback", refused, model, run.err)
		return false
	case b.proofs.isProven(model):
		ErrorLogger.Printf("%s; the canary to %s was refused, but %s took one since: no fallback", refused, model, model)
		return false
	}
	ErrorLogger.Printf("%s; the canary to %s was refused too (%v): retrying once with the records in their replies", refused, model, run.err)
	return true
}

// runCanary sends run, the canary in flight to model (sendCanary), in a
// goroutine of its own, on ctx, which no call's end cancels
// (context.WithoutCancel of the starting call's: its values alone), and
// settles run however the send ends: a panic in it is recovered, logged
// (logPanic) and settles run as failed, so no caller waits on it for good
// and the next 400 sends a new canary. The process goes on.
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

// sendCanary sends the canary to model (canaryParams), within the proofs'
// timeout and with no retry, and reports how it ended: accepted once its
// stream began, refused on a 400, failed otherwise.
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
