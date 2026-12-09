package adapter

import (
	"context"

	"hop.top/uma/model"
)

// SessionFactory is optionally implemented by a Factory whose provider needs
// one live connection that the receiver and the effects share, such as a
// registered chat client that can only send on the connection that is
// joined to the room. It is found by type assertion; a Factory without it is
// opened per use, through Open, as before. A Factory implementing it still
// implements Open, which a host composing factories outside the engine uses.
//
// The engine holds one Session per channel and channel revision in each
// process and attaches every use of the channel to it: a receiver
// connection, a send, a reconcile, a history read. Sessions are not shared
// between processes: several processes sharing a store each hold their own,
// so an adapter using sessions documents what its provider does with
// several connections for one account. The receive lease still gates
// receiving only; a send needs no lease.
type SessionFactory interface {
	// OpenSession returns the shared session of ch. It does no I/O and does
	// not block: the connection is made by the first operation that needs it.
	// ch is the channel as stored; the session is replaced when the channel's
	// revision changes.
	OpenSession(ctx context.Context, ch model.Channel) (Session, error)
}

// Session is one channel's shared provider connection. It is safe for
// concurrent use: attachments are used at once, for example a receiver and
// several sends, and the session serialises what the provider requires.
type Session interface {
	// Attach returns an Instance for one use over the session. deps are this
	// use's and are not kept past the Instance's Close: credentials are
	// resolved through deps.Credentials each time the session dials, never
	// stored. The returned Instance has the interfaces its use needs
	// (Receiver, Sender, Reconciler ...) exactly as an Instance from Open
	// does, and Capabilities and Close as Instance requires.
	//
	// Closing the Instance detaches: it calls release exactly once, however
	// often Close is called, and leaves the connection up. Attach may dial
	// when the connection is down or not yet made, bounded by ctx; a dial
	// failure is a typed *model.Error with the usual retry advice. A failed
	// Attach need not call release: the engine releases it.
	Attach(ctx context.Context, ch model.Channel, deps Dependencies, release func()) (Instance, error)
	// Done is closed when the connection is dead for good, such as a refused
	// credential or a ban: the engine drops the session, and the next use
	// opens a new one. A connection that is merely down and can be redialled
	// is not dead. A nil channel means the session never dies on its own.
	Done() <-chan struct{}
	// Close tears the connection down. The engine calls it once, when no
	// attachment is live: after the idle period, on engine close, after the
	// channel's revision changed or after Done.
	Close(ctx context.Context) error
}
