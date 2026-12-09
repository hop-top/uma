package irc

import (
	"context"
	"sync"

	"github.com/ergochat/irc-go/ircmsg"

	"hop.top/uma/adapter"
	"hop.top/uma/model"
)

const (
	// laneQueue is how many messages are read ahead of the receiver, and
	// how many it holds, waiting or being handled; past either it stops
	// reading until it catches up.
	laneQueue = 64
	// lanes is how many messages are handled at once: one target's one at
	// a time, in the order read, and up to lanes targets side by side.
	lanes = 8
)

// Run connects, joins the configured channels and hands every message
// addressed to them, and every private message, to sink until ctx ends,
// which it returns.
//
// A connection negotiates the IRCv3 capabilities of DefaultCaps and
// authenticates with SASL when the configuration names an account. A server
// that does not grant message-tags ends Run with model.Disabled: without it
// no message has a msgid. A refused SASL login ends it with
// model.Unauthorized, a server that banned the client with model.Disabled;
// none is retried. Every channel is joined again on every connection, since
// a server forgets a client's channels with its connection.
//
// Messages are recorded in lanes: those of one target one at a time, in the
// order read, and up to lanes targets at once. Each ingress carries the
// receiver cursor: the position, per configured channel, of the message
// handled last, with messages still being handled held below. A sink refusal
// that is retryable, or a denial, ends Run with it: the engine reconnects
// after a retryable one and stops on a denial. Any other refusal drops the
// message.
//
// A connection that drops is retried within Run, after a backoff, up to
// Backoff.Attempts times in a row; then Run ends as model.Unavailable for the
// engine to reconnect after its own backoff.
func (x *Instance) Run(ctx context.Context, sink adapter.Sink) error {
	if err := x.ready(); err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	r := &receiver{
		x: x, sink: sink, results: make(chan laneResult),
		lanes: map[string]*lane{}, tracked: map[string]string{},
	}
	for _, ch := range x.cfg.Channels {
		r.tracked[fold(ch)] = ch
	}
	if cs, ok := sink.(adapter.CursorSink); ok {
		if c, err := cs.ReceiverCursor(ctx); err == nil {
			if cur, ok := parseCursor(c, func(ch string) bool { _, ok := r.tracked[ch]; return ok }); ok {
				r.done = cur
			}
		}
	}
	defer r.wg.Wait()
	defer cancel()
	return r.run(ctx)
}

// receiver is one Run.
type receiver struct {
	x    *Instance
	sink adapter.Sink
	// results carries the end of each message's handling.
	results chan laneResult
	wg      sync.WaitGroup

	// tracked maps the folded name of each configured channel to its
	// configured spelling; done is the position of the messages handled.
	tracked map[string]string
	done    cursor
	net     network

	// lanes, ready, running and held: the lanes of the targets with messages
	// waiting or being handled, those that may start next, and the counts of
	// messages handled now and held.
	lanes         map[string]*lane
	ready         []*lane
	running, held int
}

// lane is the messages of one target waiting their turn; busy while one of
// them is handled.
type lane struct {
	key   string
	queue []line
	busy  bool
}

// laneResult ends one message on its lane, with the sink's refusal, if any.
type laneResult struct {
	lane    *lane
	line    line
	refusal error
}

func (r *receiver) run(ctx context.Context) error {
	failures := 0
	for {
		established, err := r.connection(ctx)
		if err != nil {
			return err
		}
		if established {
			failures = 0
		} else if failures++; r.x.backoff.Done(failures) {
			return model.NewError(model.Unavailable, "IRC connections keep failing")
		}
		if !r.x.backoff.Wait(max(failures, 1), ctx.Done()) {
			return ctx.Err()
		}
	}
}

// connection runs one connection until it ends. established reports that it
// registered; a nil error with it means the connection ended in a way worth
// retrying, an error ends Run. The connection is the session's: it is dialled
// here when it is down, and left up when Run ends (an instance from Open
// closes its own).
func (r *receiver) connection(ctx context.Context) (established bool, err error) {
	cctx, cancel := context.WithCancel(ctx)
	defer cancel()
	events := make(chan ircmsg.Message, laneQueue)
	post := func(m ircmsg.Message) {
		select {
		case events <- m:
		case <-cctx.Done():
		}
	}
	// Subscribed before the connection is asked for, so a connection this
	// receiver dials loses no line after its join.
	sess := r.x.sess
	for _, cmd := range []string{"PRIVMSG", "NOTICE"} {
		defer sess.subscribe(cmd, post)()
	}
	w, err := sess.wire(ctx, r.x)
	if err != nil {
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		if code := model.CodeOf(err); code.DefaultRetry() != model.RetrySameOperation {
			return false, err
		}
		return false, nil
	}
	defer func() {
		r.x.link(false)
		cancel()
		if r.x.private {
			w.close(context.WithoutCancel(ctx))
		}
	}()
	r.net = w.network()
	// A refused join is reported as it happens and, for one that happened
	// before this receiver looked, from the connection's own record.
	var mu sync.Mutex
	report := func() {
		mu.Lock()
		defer mu.Unlock()
		if w.joinDenied.Load() {
			r.x.degraded(DegradedJoinDenied)
		} else {
			r.x.degraded("")
		}
	}
	defer sess.watchJoin(report)()
	report()
	r.x.link(true)

	for {
		in := events
		if r.held >= laneQueue {
			in = nil
		}
		select {
		case <-ctx.Done():
			return true, ctx.Err()
		case <-w.done:
			return true, w.classifyEnd(ctx)
		case res := <-r.results:
			if err := r.finish(ctx, res); err != nil {
				return true, err
			}
		case m := <-in:
			if ln, ok := r.x.normalize(m, r.net); ok {
				r.dispatch(ctx, ln)
			}
		}
	}
}

// classifyEnd is the error a connection that ended under the receiver ends
// Run with: none, to retry, unless the server banned the client.
func (s *wire) classifyEnd(ctx context.Context) error {
	if err := s.classify(ctx, nil); model.CodeOf(err).DefaultRetry() != model.RetrySameOperation {
		return err
	}
	return nil
}

// dispatch puts ln in its lane and starts what may start.
func (r *receiver) dispatch(ctx context.Context, ln line) {
	l := r.lanes[ln.target]
	if l == nil {
		l = &lane{key: ln.target}
		r.lanes[ln.target] = l
	}
	l.queue = append(l.queue, ln)
	r.held++
	if !l.busy && len(l.queue) == 1 {
		r.ready = append(r.ready, l)
	}
	r.startReady(ctx)
}

// startReady handles the next message of each ready lane while fewer than
// lanes are being handled.
func (r *receiver) startReady(ctx context.Context) {
	for r.running < lanes && len(r.ready) > 0 {
		l := r.ready[0]
		r.ready = r.ready[1:]
		ln := l.queue[0]
		l.queue = l.queue[1:]
		l.busy = true
		r.running++
		cur := r.cursorFor(ln)
		r.wg.Go(func() {
			res := laneResult{lane: l, line: ln, refusal: r.x.handle(ctx, r.sink, ln, cur)}
			select {
			case r.results <- res:
			case <-ctx.Done():
			}
		})
	}
}

// cursorFor is the receiver cursor of ln's ingress: the position of every
// configured channel's message handled last, and ln's own once recorded.
// Messages of other lanes still being handled are not in it, so a restart
// from it replays them; core absorbs what it receives twice.
func (r *receiver) cursorFor(ln line) string {
	c := r.done.clone()
	if _, ok := r.tracked[ln.target]; ok && ln.channel {
		c.set(ln.target, ln.msgid, ln.at)
	}
	return c.encode()
}

// finish ends one message's handling: the next of its lane becomes ready, and
// a refusal that is retryable, or a denial, ends Run with it.
func (r *receiver) finish(ctx context.Context, res laneResult) error {
	l, ln := res.lane, res.line
	r.running--
	r.held--
	l.busy = false
	if h := r.x.handled; h != nil {
		h(ln.msgid, res.refusal)
	}
	if res.refusal != nil {
		code := model.CodeOf(res.refusal)
		if code.DefaultRetry() == model.RetrySameOperation || code == model.Unauthorized {
			return res.refusal
		}
	}
	if _, ok := r.tracked[ln.target]; ok && ln.channel {
		r.done.set(ln.target, ln.msgid, ln.at)
	}
	if len(l.queue) > 0 {
		r.ready = append(r.ready, l)
	} else {
		delete(r.lanes, l.key)
	}
	r.startReady(ctx)
	return nil
}

// handle records one message and returns the sink's refusal, if any.
func (x *Instance) handle(ctx context.Context, sink adapter.Sink, ln line, cur string) error {
	in := model.Ingress{Envelope: ln.env, ReceiverCursor: cur}
	if c := model.CorrelationID("irc-" + ln.env.EventID); c.Validate() == nil {
		in.Correlation = c
	}
	_, err := sink.Accept(ctx, in)
	if ctx.Err() != nil {
		return nil
	}
	return err
}
