package irc

import (
	"context"
	"crypto/x509"
	"sync"
	"sync/atomic"

	"github.com/ergochat/irc-go/ircevent"
	"github.com/ergochat/irc-go/ircmsg"

	"hop.top/uma/adapter"
	"hop.top/uma/model"
)

// Session is the shared connection of one channel (adapter.Session): the
// registered IRC connection of one client to one server, held for the
// receiver and for the outbound instances attached to it.
//
// It does no I/O until an operation needs the connection. It then dials,
// negotiates capabilities, authenticates, registers, and joins every
// configured channel; when the connection ends the next operation dials
// again, and joins again, since a server forgets a client's channels with its
// connection. Credentials come from the dialling instance's dependencies at
// each dial and are never kept.
//
// The session is dead for good (Done is closed) when the server refused SASL
// (model.Unauthorized), banned the client, or does not grant message-tags
// (model.Disabled): every later operation returns that error until the engine
// replaces the session. A connection that is merely down is redialled.
//
// Several processes holding sessions for one account hold several
// connections; see the adapter page for what the server does then.
type Session struct {
	channel model.Channel
	cfg     Config

	// timing, backoff, roots and dialAddr are what the instances attached
	// here start with; tests set them before the first Attach.
	timing   timing
	backoff  Backoff
	roots    *x509.CertPool
	dialAddr string

	// life ends with Close and cancels a dial in flight.
	life context.Context
	stop context.CancelFunc
	// dialSem allows one dial at a time; concurrent users wait for it and
	// then find the connection it made.
	dialSem chan struct{}
	// doneCh is closed when the session is dead for good.
	doneCh chan struct{}
	// noTags is set once a server refused message-tags.
	noTags atomic.Bool

	mu     sync.Mutex
	cur    *wire
	fatal  error
	closed bool
	// subs are the subscriptions of every user, registered on each
	// connection; watchers are told of a refused join.
	subs     map[int]*subscription
	nextSub  int
	watchers map[int]func()
	nextWatc int
}

// newSession returns the session of channel, or a validation error for a
// configuration that does not parse.
func newSession(channel model.Channel) (*Session, error) {
	cfg, issues := parseConfig(channel.Configuration)
	if len(issues) > 0 {
		return nil, model.NewError(model.Validation, "invalid channel configuration")
	}
	life, stop := context.WithCancel(context.Background())
	return &Session{
		channel: channel.Clone(), cfg: cfg, timing: defaultTiming, backoff: NewBackoff(),
		life: life, stop: stop, dialSem: make(chan struct{}, 1), doneCh: make(chan struct{}),
		subs: map[int]*subscription{}, watchers: map[int]func(){},
	}, nil
}

// OpenSession returns the shared session of channel (adapter.SessionFactory).
// It performs no I/O.
func (f *Factory) OpenSession(ctx context.Context, channel model.Channel) (adapter.Session, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := checkChannel(channel); err != nil {
		return nil, err
	}
	return newSession(channel)
}

// checkChannel validates the identity of a channel the adapter is given.
func checkChannel(channel model.Channel) error {
	if err := channel.Ref.Validate(); err != nil {
		return err
	}
	if channel.Type != Type {
		return model.NewError(model.Validation, "channel type is not "+string(Type))
	}
	return nil
}

// Attach returns an instance over the session; its Close calls release once
// and leaves the connection up. It does not dial: the first operation that
// needs the connection does, with this instance's credentials.
func (s *Session) Attach(ctx context.Context, ch model.Channel, deps adapter.Dependencies, release func()) (adapter.Instance, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if ch.Ref != s.channel.Ref || ch.Type != Type {
		return nil, model.NewError(model.Validation, "channel is not the session's")
	}
	x := s.instance(deps)
	x.release = release
	return x, nil
}

// Done is closed when the session is dead for good.
func (s *Session) Done() <-chan struct{} { return s.doneCh }

// Close ends the connection with a QUIT, bounded by ctx and the quit
// timing, and refuses every later operation. It is idempotent.
func (s *Session) Close(ctx context.Context) error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	w := s.cur
	s.cur = nil
	s.mu.Unlock()
	s.stop()
	if w != nil {
		w.close(ctx)
	}
	return nil
}

// die records that the session is dead for good, with the error every later
// operation returns.
func (s *Session) die(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fatal == nil {
		s.fatal = err
		close(s.doneCh)
	}
}

// refused reports whether err is a refusal by the server that no redial
// changes: a refused SASL login or a ban.
func refused(err error) bool {
	code := model.CodeOf(err)
	return code == model.Unauthorized || code == model.Disabled
}

// live returns the live connection, nil when there is none, or the error
// every operation returns now.
func (s *Session) live() (*wire, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case s.closed:
		return nil, model.NewError(model.Unavailable, "IRC session is closed")
	case s.fatal != nil:
		return nil, s.fatal
	case s.cur != nil && !s.cur.ended():
		return s.cur, nil
	}
	return nil, nil
}

// wire returns the live connection, dialling it on x's credentials and
// timing when it is down, bounded by ctx. Concurrent callers share one dial.
func (s *Session) wire(ctx context.Context, x *Instance) (*wire, error) {
	if w, err := s.live(); w != nil || err != nil {
		return w, err
	}
	select {
	case s.dialSem <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	defer func() { <-s.dialSem }()
	if w, err := s.live(); w != nil || err != nil {
		return w, err
	}
	return s.dial(ctx, x)
}

// dial makes a new connection and registers it as the current one.
func (s *Session) dial(ctx context.Context, x *Instance) (*wire, error) {
	creds, err := x.resolve(ctx)
	if err != nil {
		return nil, err
	}
	dctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer context.AfterFunc(s.life, cancel)()
	w, err := x.connect(dctx, s, creds)
	if err != nil {
		if s.life.Err() != nil {
			return nil, model.NewError(model.Unavailable, "IRC session is closed")
		}
		if refused(err) {
			s.die(err)
		}
		return nil, err
	}
	if !w.caps.Has(CapMessageTags) {
		s.noTags.Store(true)
		err := final(model.Disabled, "the server does not grant message-tags: no message has a msgid")
		s.die(err)
		w.close(ctx)
		return nil, err
	}
	s.noTags.Store(false)
	w.join(s.cfg.Channels)

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		w.close(ctx)
		return nil, model.NewError(model.Unavailable, "IRC session is closed")
	}
	// Subscriptions added while the handshake ran.
	s.registerLocked(w)
	s.cur = w
	s.mu.Unlock()
	go s.watchWire(context.WithoutCancel(ctx), w)
	return w, nil
}

// watchWire forgets w when it ends, and kills the session when the end was
// the server's ban.
func (s *Session) watchWire(ctx context.Context, w *wire) {
	<-w.done
	s.mu.Lock()
	if s.cur == w {
		s.cur = nil
	}
	closed := s.closed
	s.mu.Unlock()
	if closed {
		return
	}
	if err := w.classify(ctx, nil); refused(err) {
		s.die(err)
	}
}

// --- subscriptions ----------------------------------------------------------

// subscription is one user's interest in inbound lines, kept across
// connections.
type subscription struct {
	// command is the IRC command or numeric, empty for a batch subscription;
	// batchType is the batch type, empty for a command one.
	command   string
	batchType string
	fn        func(ircmsg.Message)
	batchFn   func([]ircmsg.Message)
	// regs is where it is registered; guarded by Session.mu.
	regs map[*wire]ircevent.CallbackID
}

// subscribe calls fn for every inbound line of the given command or numeric,
// on every connection of the session, until the returned function is called.
// fn runs on the connection's reader: it must not block for long.
func (s *Session) subscribe(cmd string, fn func(ircmsg.Message)) (cancel func()) {
	return s.addSub(&subscription{command: cmd, fn: fn})
}

// subscribeBatch calls fn once per completed batch of the given type (every
// type when empty), with the batch's lines flattened in order. Lines of a
// batch no subscription claims reach the command subscriptions one by one.
func (s *Session) subscribeBatch(typ string, fn func([]ircmsg.Message)) (cancel func()) {
	return s.addSub(&subscription{batchType: typ, batchFn: fn})
}

func (s *Session) addSub(sub *subscription) func() {
	sub.regs = map[*wire]ircevent.CallbackID{}
	s.mu.Lock()
	s.nextSub++
	key := s.nextSub
	s.subs[key] = sub
	if s.cur != nil {
		s.register(s.cur, sub)
	}
	s.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			s.mu.Lock()
			defer s.mu.Unlock()
			delete(s.subs, key)
			for w, id := range sub.regs {
				w.conn.RemoveCallback(id)
			}
			clear(sub.regs)
		})
	}
}

// register puts sub on w once. The caller holds s.mu.
func (s *Session) register(w *wire, sub *subscription) {
	if _, ok := sub.regs[w]; ok {
		return
	}
	if sub.batchFn != nil {
		wanted, fn := sub.batchType, sub.batchFn
		sub.regs[w] = w.conn.AddBatchCallback(func(b *ircevent.Batch) bool {
			if !batchMatches(b, wanted) {
				return false
			}
			fn(flatten(b))
			return true
		})
		return
	}
	sub.regs[w] = w.conn.AddCallback(sub.command, sub.fn)
}

// registerAll puts every subscription on w, before its handshake.
func (s *Session) registerAll(w *wire) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.registerLocked(w)
}

func (s *Session) registerLocked(w *wire) {
	for _, sub := range s.subs {
		s.register(w, sub)
	}
}

// watchJoin calls fn whenever the server refuses the join of a configured
// channel, until the returned function is called.
func (s *Session) watchJoin(fn func()) (cancel func()) {
	s.mu.Lock()
	s.nextWatc++
	key := s.nextWatc
	s.watchers[key] = fn
	s.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			s.mu.Lock()
			delete(s.watchers, key)
			s.mu.Unlock()
		})
	}
}

func (s *Session) fireJoinDenied() {
	s.mu.Lock()
	fns := make([]func(), 0, len(s.watchers))
	for _, fn := range s.watchers {
		fns = append(fns, fn)
	}
	s.mu.Unlock()
	for _, fn := range fns {
		fn()
	}
}

var _ adapter.SessionFactory = (*Factory)(nil)
var _ adapter.Session = (*Session)(nil)
