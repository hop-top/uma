package enginetest

import (
	"context"
	"sync"
	"testing"

	"hop.top/uma/adapter"
	"hop.top/uma/internal/engine"
	"hop.top/uma/model"
)

// SessionFactory is the session variant of an OutFactory: an
// adapter.SessionFactory whose sessions hold one fake connection that the
// receiver (Run) and every effect share. Sends, reconciles and the rest are
// the wrapped OutFactory's, so a test scripts and reads them as it does for
// any rig; the session adds what only a connection has: dials, drops, a dial
// that fails, a connection that dies for good.
//
// Its descriptor is the wrapped factory's plus receive.
type SessionFactory struct {
	*OutFactory

	mu       sync.Mutex
	sessions []*FakeSession
	openErr  error
}

// NewSessionFactory wraps f.
func NewSessionFactory(f *OutFactory) *SessionFactory { return &SessionFactory{OutFactory: f} }

// NewSessionRig is NewRig with the rig's adapter replaced by its session
// variant.
func NewSessionRig(t *testing.T, opts ...RigOption) (*Rig, *SessionFactory) {
	t.Helper()
	var sf *SessionFactory
	opts = append(opts, func(c *engine.Config, f *OutFactory) {
		sf = NewSessionFactory(f)
		c.Adapters = []adapter.Factory{sf}
	})
	return NewRig(t, opts...), sf
}

// Describe returns the wrapped descriptor with receive added.
func (f *SessionFactory) Describe() adapter.Descriptor {
	d := f.OutFactory.Describe()
	d.Capabilities = append(d.Capabilities, model.CapabilityReceive)
	d.Events = append(d.Events, model.EventMessageReceived)
	d.IdentityNamespaces = append(d.IdentityNamespaces, IngressNS)
	return d
}

// FailOpenSession makes every later OpenSession fail with err.
func (f *SessionFactory) FailOpenSession(err error) {
	f.mu.Lock()
	f.openErr = err
	f.mu.Unlock()
}

// OpenSession opens a session without connecting.
func (f *SessionFactory) OpenSession(_ context.Context, ch model.Channel) (adapter.Session, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.openErr != nil {
		return nil, f.openErr
	}
	s := &FakeSession{f: f, ch: ch, done: make(chan struct{})}
	f.sessions = append(f.sessions, s)
	return s, nil
}

// Sessions returns every session opened so far, in order.
func (f *SessionFactory) Sessions() []*FakeSession {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]*FakeSession(nil), f.sessions...)
}

// Connections is how many connections are up now, across sessions.
func (f *SessionFactory) Connections() int {
	n := 0
	for _, s := range f.Sessions() {
		if s.Up() {
			n++
		}
	}
	return n
}

// Dials is how many connections were made, across sessions.
func (f *SessionFactory) Dials() int {
	n := 0
	for _, s := range f.Sessions() {
		n += s.Dials()
	}
	return n
}

// Attached is how many attachments are live now, across sessions: attached
// and not yet detached.
func (f *SessionFactory) Attached() int {
	n := 0
	for _, s := range f.Sessions() {
		n += s.Attached()
	}
	return n
}

// FakeSession is one channel's session: a connection that is up or down.
type FakeSession struct {
	f  *SessionFactory
	ch model.Channel

	mu       sync.Mutex
	up       bool
	closed   bool
	dialErr  error
	link     chan struct{} // closed when the current connection drops
	dials    int
	attaches int
	releases int
	closes   int
	runs     int
	done     chan struct{}
	dead     bool
}

// Channel is the channel the session was opened for.
func (s *FakeSession) Channel() model.Channel { return s.ch }

// Up reports whether the connection is up.
func (s *FakeSession) Up() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.up
}

// Dials counts the connections made.
func (s *FakeSession) Dials() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.dials
}

// Attached counts the live attachments.
func (s *FakeSession) Attached() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.attaches - s.releases
}

// Attaches counts every attachment made.
func (s *FakeSession) Attaches() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.attaches
}

// Closed counts the Close calls of the session.
func (s *FakeSession) Closed() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closes
}

// Runs counts the receiver runs started over the session.
func (s *FakeSession) Runs() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.runs
}

// FailDial makes later dials fail with err; nil makes them succeed.
func (s *FakeSession) FailDial(err error) {
	s.mu.Lock()
	s.dialErr = err
	s.mu.Unlock()
}

// Drop takes the connection down: a running receiver returns unavailable and
// the next use dials again.
func (s *FakeSession) Drop() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dropLocked()
}

func (s *FakeSession) dropLocked() {
	if s.up {
		s.up = false
		close(s.link)
	}
}

// Kill makes the session dead for good: Done closes and the connection drops.
func (s *FakeSession) Kill() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dropLocked()
	if !s.dead {
		s.dead = true
		close(s.done)
	}
}

// connect makes the connection when it is down. A dial counts when it
// succeeds.
func (s *FakeSession) connect() (chan struct{}, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case s.closed || s.dead:
		return nil, model.NewError(model.Unavailable, "session closed")
	case s.up:
		return s.link, nil
	case s.dialErr != nil:
		return nil, s.dialErr
	}
	s.up, s.link = true, make(chan struct{})
	s.dials++
	return s.link, nil
}

// Attach connects when down and returns an instance over the session.
func (s *FakeSession) Attach(_ context.Context, ch model.Channel, deps adapter.Dependencies, release func()) (adapter.Instance, error) {
	if _, err := s.connect(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	s.attaches++
	s.mu.Unlock()
	base := &OutInstance{F: s.f.OutFactory, channel: ch, creds: deps.Credentials}
	return &sessionInstance{OutInstance: base, s: s, release: release}, nil
}

// Done is closed by Kill.
func (s *FakeSession) Done() <-chan struct{} { return s.done }

// Close takes the connection down for good.
func (s *FakeSession) Close(context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closes++
	s.closed = true
	s.dropLocked()
	return nil
}

// sessionInstance is one attachment: the wrapped OutInstance over the
// session's connection. Close detaches.
type sessionInstance struct {
	*OutInstance
	s       *FakeSession
	release func()
	once    sync.Once
}

// Capabilities adds receive to the wrapped instance's.
func (i *sessionInstance) Capabilities(ctx context.Context) ([]model.CapabilityStatus, error) {
	out, err := i.OutInstance.Capabilities(ctx)
	return append(out, model.CapabilityStatus{Name: model.CapabilityReceive, Available: true}), err
}

// Close detaches; the connection stays up.
func (i *sessionInstance) Close(context.Context) error {
	i.once.Do(func() {
		i.s.mu.Lock()
		i.s.releases++
		i.s.mu.Unlock()
		i.release()
	})
	return nil
}

// Send redials when the connection is down; a dial failure is the call's
// failure and the provider saw nothing.
func (i *sessionInstance) Send(ctx context.Context, r adapter.SendRequest) (adapter.Outcome, error) {
	if _, err := i.s.connect(); err != nil {
		return adapter.Outcome{}, err
	}
	return i.OutInstance.Send(ctx, r)
}

// Reconcile is the wrapped reconciler's, over a connection redialled when
// down.
func (i *sessionInstance) Reconcile(ctx context.Context, r adapter.ReconcileRequest) (adapter.Outcome, error) {
	if _, err := i.s.connect(); err != nil {
		return adapter.Outcome{}, err
	}
	return (&OutReconciler{i.OutInstance}).Reconcile(ctx, r)
}

// Run reads the connection until the context ends or the connection drops,
// which it reports as unavailable.
func (i *sessionInstance) Run(ctx context.Context, _ adapter.Sink) error {
	link, err := i.s.connect()
	if err != nil {
		return err
	}
	i.s.mu.Lock()
	i.s.runs++
	i.s.mu.Unlock()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-link:
		return model.NewError(model.Unavailable, "connection dropped")
	}
}
