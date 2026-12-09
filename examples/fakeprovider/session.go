package fakeprovider

import (
	"context"
	"sync"

	"hop.top/uma/adapter"
	"hop.top/uma/model"
)

// SessionFactory is the full variant with a session per channel
// (adapter.SessionFactory): every instance of a channel is an attachment to
// one fake connection that the receiver and the effects share. The
// connection is made by the first attachment, kept when an attachment
// closes and redialled when the next use finds it down. Its provider side
// counts and drops the connections (Connections, Drop).
type SessionFactory struct {
	*Factory

	mu       sync.Mutex
	sessions []*connSession
}

// NewSessionFull returns the session factory of the full variant.
func NewSessionFull() *SessionFactory { return &SessionFactory{Factory: NewFull()} }

// OpenSession returns the session of channel. It makes no connection.
func (f *SessionFactory) OpenSession(_ context.Context, channel model.Channel) (adapter.Session, error) {
	if err := channel.Ref.Validate(); err != nil {
		return nil, err
	}
	if channel.Type != f.v.typ {
		return nil, model.NewError(model.Validation, "channel type is not "+string(f.v.typ))
	}
	s := &connSession{f: f, channel: channel.Clone()}
	f.mu.Lock()
	f.sessions = append(f.sessions, s)
	f.mu.Unlock()
	return s, nil
}

// Connections is how many connections the channel's account holds now,
// across the sessions opened for it.
func (f *SessionFactory) Connections(channel model.ChannelRef) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, s := range f.sessions {
		if s.channel.Ref == channel && s.isUp() {
			n++
		}
	}
	return n
}

// Drop severs every connection of the channel's account: a running receiver
// ends unavailable and the next use dials again.
func (f *SessionFactory) Drop(channel model.ChannelRef) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, s := range f.sessions {
		if s.channel.Ref == channel {
			s.drop()
		}
	}
}

// connSession is one channel's session over one fake connection.
type connSession struct {
	f       *SessionFactory
	channel model.Channel

	mu     sync.Mutex
	up     bool
	closed bool
	link   chan struct{} // closed when the current connection drops
}

func (s *connSession) isUp() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.up
}

func (s *connSession) drop() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dropLocked()
}

func (s *connSession) dropLocked() {
	if s.up {
		s.up = false
		close(s.link)
	}
}

// connect dials when the connection is down and returns the connection's
// drop signal.
func (s *connSession) connect() (<-chan struct{}, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, model.NewError(model.Unavailable, "fake provider session is closed")
	}
	if !s.up {
		s.up, s.link = true, make(chan struct{})
	}
	return s.link, nil
}

// Attach dials when needed and opens an instance over the connection. The
// instance redials before every call that reaches the provider, and its
// Close detaches.
func (s *connSession) Attach(ctx context.Context, channel model.Channel, deps adapter.Dependencies, release func()) (adapter.Instance, error) {
	link, err := s.connect()
	if err != nil {
		return nil, err
	}
	return s.f.open(ctx, channel, deps, func(i *instance) {
		i.onClose, i.dial, i.lost = release, s.redial, link
	})
}

// redial is the instance's dial hook: it only checks that the connection is
// up, redialling when it is not.
func (s *connSession) redial() error {
	_, err := s.connect()
	return err
}

// Done is nil: the fake connection never dies for good.
func (s *connSession) Done() <-chan struct{} { return nil }

// Close ends the connection for good.
func (s *connSession) Close(context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	s.dropLocked()
	return nil
}

var _ adapter.SessionFactory = (*SessionFactory)(nil)
