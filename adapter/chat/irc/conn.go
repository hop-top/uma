package irc

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/ergochat/irc-go/ircevent"
	"github.com/ergochat/irc-go/ircmsg"

	"hop.top/uma/model"
)

// This file is the session's line API, which what the adapter does over the
// shared connection is built on: send a line, send a line and await the
// server's labeled answer, subscribe to inbound lines. Every operation takes
// the connection from Instance.wire, which dials when it is down; none keeps
// the connection past the call.
//
// Errors tell a caller whether a line may have reached the server:
//   - errNotWritten (model.Unavailable, retryable): nothing was written, the
//     operation is safe to retry as it is.
//   - errAnswerLost (model.OutcomeUnknown): the line was written and no
//     answer came, because the connection ended or the server stayed
//     silent; the operation must be reconciled, never resent blindly.
//   - the context's error, when ctx ended first (after a write the outcome is
//     as unknown as for errAnswerLost; the caller knows whether it wrote).
var (
	errNotWritten = model.NewError(model.Unavailable, "IRC line was not written")
	errAnswerLost = model.NewError(model.OutcomeUnknown, "IRC connection ended before the answer")
)

// unlabeledWindow is how long the fallback for a server without
// labeled-response keeps collecting lines. It has no protocol backing: the
// lines it returns may include unrelated traffic and miss late replies, so a
// caller of sendLabeled must tolerate a partial set when the server grants no
// labels (wire.labeled reports it).
const unlabeledWindow = 2 * time.Second

// wire returns the live connection, dialling it with this instance's
// credentials when it is down.
func (x *Instance) wire(ctx context.Context) (*wire, error) {
	if err := x.ready(); err != nil {
		return nil, err
	}
	return x.sess.wire(ctx, x)
}

// send writes one line, with the given tags, and returns without waiting.
func (x *Instance) send(ctx context.Context, tags map[string]string, cmd string, params ...string) error {
	w, err := x.wire(ctx)
	if err != nil {
		return err
	}
	return w.send(ctx, tags, cmd, params...)
}

// sendLabeled writes one line and returns the lines the server answers it
// with: the labeled response, a batch flattened in order, or the single
// labeled line.
func (x *Instance) sendLabeled(ctx context.Context, tags map[string]string, cmd string, params ...string) ([]ircmsg.Message, error) {
	w, err := x.wire(ctx)
	if err != nil {
		return nil, err
	}
	return w.sendLabeled(ctx, tags, cmd, params...)
}

// subscribe is Session.subscribe for this instance's session.
func (x *Instance) subscribe(cmd string, fn func(ircmsg.Message)) (cancel func()) {
	return x.sess.subscribe(cmd, fn)
}

// subscribeBatch is Session.subscribeBatch for this instance's session.
func (x *Instance) subscribeBatch(typ string, fn func([]ircmsg.Message)) (cancel func()) {
	return x.sess.subscribeBatch(typ, fn)
}

// labeled reports whether the server granted labeled-response, which
// sendLabeled correlates answers with.
func (w *wire) labeled() bool {
	return w.caps.Has(CapLabeledResponse) && w.caps.Has(CapBatch)
}

// send writes one line.
func (w *wire) send(ctx context.Context, tags map[string]string, cmd string, params ...string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if w.ended() {
		return errNotWritten
	}
	if err := w.conn.SendWithTags(tags, cmd, params...); err != nil {
		return errNotWritten
	}
	return nil
}

// sendLabeled writes one line and awaits its answer, up to timing.label.
func (w *wire) sendLabeled(ctx context.Context, tags map[string]string, cmd string, params ...string) ([]ircmsg.Message, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if w.ended() {
		return nil, errNotWritten
	}
	if !w.labeled() {
		return w.collectUnlabeled(ctx, tags, cmd, params)
	}
	ctx, cancel := context.WithTimeout(ctx, w.timing.label)
	defer cancel()

	type result struct {
		batch   *ircevent.Batch
		err     error
		written bool
	}
	res := make(chan result, 1)
	go func() {
		var r result
		r.written = true
		done := make(chan struct{})
		err := w.conn.SendWithLabel(func(b *ircevent.Batch) {
			r.batch = b
			close(done)
		}, tags, cmd, params...)
		if err != nil {
			res <- result{err: errNotWritten}
			return
		}
		select {
		case <-done:
			if r.batch == nil {
				r.err = errAnswerLost
			}
		case <-w.done:
			r.err = errAnswerLost
		case <-ctx.Done():
			r.err = errAnswerLost
		}
		res <- r
	}()
	select {
	case r := <-res:
		if r.err != nil {
			return nil, r.err
		}
		return flatten(r.batch), nil
	case <-ctx.Done():
		return nil, errAnswerLost
	}
}

// collectUnlabeled is the best-effort path for a server without
// labeled-response: it writes the line and gathers every line that arrives
// during unlabeledWindow.
func (w *wire) collectUnlabeled(ctx context.Context, tags map[string]string, cmd string, params []string) ([]ircmsg.Message, error) {
	var (
		mu        sync.Mutex
		collected []ircmsg.Message
	)
	id := w.conn.AddRawCallback(func(_ string, m ircmsg.Message, err error) {
		if err != nil {
			return
		}
		mu.Lock()
		collected = append(collected, m)
		mu.Unlock()
	})
	defer w.conn.RemoveCallback(id)
	if err := w.send(ctx, tags, cmd, params...); err != nil {
		return nil, err
	}
	t := time.NewTimer(unlabeledWindow)
	defer t.Stop()
	select {
	case <-t.C:
	case <-w.done:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	mu.Lock()
	defer mu.Unlock()
	if len(collected) == 0 {
		return nil, errAnswerLost
	}
	return append([]ircmsg.Message(nil), collected...), nil
}

// flatten renders a batch as the flat sequence of its lines but the BATCH
// markers, in order, descending into nested batches.
func flatten(b *ircevent.Batch) []ircmsg.Message {
	if b == nil {
		return nil
	}
	if b.Command != "BATCH" {
		return []ircmsg.Message{b.Message}
	}
	var out []ircmsg.Message
	for _, item := range b.Items {
		out = append(out, flatten(item)...)
	}
	return out
}

// batchMatches reports whether a completed batch is of the wanted type: the
// BATCH start line is `BATCH +<id> <type> [params...]`.
func batchMatches(b *ircevent.Batch, wanted string) bool {
	if b == nil || b.Command != "BATCH" {
		return false
	}
	if wanted == "" {
		return true
	}
	return len(b.Params) >= 2 && strings.EqualFold(b.Params[1], wanted)
}
