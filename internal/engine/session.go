package engine

import (
	"context"
	"sync"
	"time"

	"hop.top/uma/adapter"
	"hop.top/uma/model"
)

// DefaultSessionIdle is how long a session with no attachment is kept when
// Config leaves SessionIdle zero: 2 minutes.
const DefaultSessionIdle = 2 * time.Minute

// sessionCloseTimeout bounds one Session.Close.
const sessionCloseTimeout = 5 * time.Second

// SessionIdle returns how long an unattached session is kept, default
// filled.
func (e *Engine) SessionIdle() time.Duration { return e.sessions.idle }

// AttachSession attaches one use of ch to the process's session of the
// channel, opening it through f when the channel has none. The returned
// instance's Close detaches. See adapter.SessionFactory.
//
// Sessions are keyed by channel and channel revision. A session whose
// revision is replaced, that reports itself dead, or that has been idle for
// SessionIdle is closed once no attachment is live; Close of the engine
// closes the idle ones at once and the others as their last attachment
// ends. Once Close has started, no session is opened or attached.
func (e *Engine) AttachSession(ctx context.Context, f adapter.SessionFactory, ch model.Channel, deps adapter.Dependencies) (adapter.Instance, error) {
	return e.sessions.attach(ctx, f, ch, deps)
}

// sessionKey identifies a session: a channel at one revision.
type sessionKey struct {
	ref model.ChannelRef
	rev model.Revision
}

// sessionEntry is one held session and its attachments.
type sessionEntry struct {
	key  sessionKey
	sess adapter.Session

	// Guarded by sessions.mu.
	refs     int
	retired  bool          // replaced, dead or closing: close when refs reach 0
	idleStop func()        // cancels the pending idle timer
	idleTok  *byte         // identifies the pending idle timer
	stopped  chan struct{} // closed when the entry is closed
	gone     bool          // closed and out of the map
}

// sessions is the engine's process-local session pool.
type sessions struct {
	e    *Engine
	idle time.Duration

	mu      sync.Mutex
	m       map[sessionKey]*sessionEntry
	closing bool
}

func newSessions(e *Engine, idle time.Duration) *sessions {
	return &sessions{e: e, idle: idle, m: map[sessionKey]*sessionEntry{}}
}

func (p *sessions) attach(ctx context.Context, f adapter.SessionFactory, ch model.Channel, deps adapter.Dependencies) (adapter.Instance, error) {
	ent, err := p.acquire(ctx, f, ch)
	if err != nil {
		return nil, err
	}
	var once sync.Once
	release := func() { once.Do(func() { p.release(ent) }) }
	inst, err := ent.sess.Attach(ctx, ch.Clone(), deps, release)
	if err != nil {
		release()
		return nil, err
	}
	if inst == nil {
		release()
		return nil, model.NewError(model.Validation, "instance: nil")
	}
	return inst, nil
}

// acquire returns the entry of ch holding one more reference, opening the
// session when there is none. OpenSession does no I/O, so it runs under the
// lock and concurrent first uses share one session.
func (p *sessions) acquire(ctx context.Context, f adapter.SessionFactory, ch model.Channel) (*sessionEntry, error) {
	key := sessionKey{ref: ch.Ref, rev: ch.Revision}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closing {
		return nil, ErrClosed()
	}
	ent, ok := p.m[key]
	if !ok {
		sess, err := f.OpenSession(ctx, ch.Clone())
		if err != nil {
			return nil, err
		}
		if sess == nil {
			return nil, model.NewError(model.Validation, "session: nil")
		}
		ent = &sessionEntry{key: key, sess: sess, stopped: make(chan struct{})}
		p.m[key] = ent
		// A newer revision replaces older sessions of the channel.
		for k, old := range p.m {
			if k.ref == ch.Ref && k != key {
				p.retireLocked(old)
			}
		}
		go p.watch(ent)
	}
	ent.refs++
	p.cancelIdleLocked(ent)
	return ent, nil
}

// watch drops the entry when its session reports itself dead.
func (p *sessions) watch(ent *sessionEntry) {
	select {
	case <-ent.sess.Done():
		p.mu.Lock()
		p.retireLocked(ent)
		p.mu.Unlock()
	case <-ent.stopped:
	}
}

// release ends one attachment.
func (p *sessions) release(ent *sessionEntry) {
	p.mu.Lock()
	ent.refs--
	switch {
	case ent.refs > 0:
		p.mu.Unlock()
	case ent.retired:
		p.mu.Unlock()
		p.closeEntry(ent)
	default:
		p.startIdleLocked(ent)
		p.mu.Unlock()
	}
}

// retireLocked marks ent to close once unattached, and closes it now when it
// already is. The caller holds p.mu and has it on return.
func (p *sessions) retireLocked(ent *sessionEntry) {
	if ent.gone || ent.retired {
		return
	}
	ent.retired = true
	// A retired entry takes no new attachment.
	if p.m[ent.key] == ent {
		delete(p.m, ent.key)
	}
	if ent.refs == 0 {
		p.cancelIdleLocked(ent)
		go p.closeEntry(ent)
	}
}

func (p *sessions) startIdleLocked(ent *sessionEntry) {
	tok := new(byte)
	ent.idleTok = tok
	// A stdlib timer, not the host's Waiter: the Waiter paces workers and
	// receivers, and an idle period is no work for them to see.
	t := time.AfterFunc(p.idle, func() {
		p.mu.Lock()
		if ent.refs == 0 && ent.idleTok == tok && !ent.retired {
			p.retireLocked(ent)
		}
		p.mu.Unlock()
	})
	ent.idleStop = func() { t.Stop() }
}

func (p *sessions) cancelIdleLocked(ent *sessionEntry) {
	if ent.idleStop != nil {
		ent.idleStop()
		ent.idleStop, ent.idleTok = nil, nil
	}
}

// closeEntry closes the entry's session once.
func (p *sessions) closeEntry(ent *sessionEntry) {
	p.mu.Lock()
	if ent.gone {
		p.mu.Unlock()
		return
	}
	ent.gone = true
	close(ent.stopped)
	p.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), sessionCloseTimeout)
	defer cancel()
	_ = ent.sess.Close(ctx)
}

// stop refuses new attachments and closes the sessions with none; the others
// close as their last attachment ends. Engine.Close calls it.
func (p *sessions) stop() {
	p.mu.Lock()
	p.closing = true
	var idle []*sessionEntry
	for _, ent := range p.m {
		ent.retired = true
		p.cancelIdleLocked(ent)
		if ent.refs == 0 {
			idle = append(idle, ent)
		}
	}
	clear(p.m)
	p.mu.Unlock()
	for _, ent := range idle {
		p.closeEntry(ent)
	}
}
