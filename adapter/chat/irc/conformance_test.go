package irc

import (
	"context"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ergochat/irc-go/ircmsg"

	"hop.top/uma/adapter"
	"hop.top/uma/conformance"
	"hop.top/uma/model"
)

// The adapter passes the shared suite once per way a client's conversations
// divide, against a scripted IRC server on loopback: per room (every peer
// speaks in one channel) and per contact (every peer is a private query).
// IRC has no threads, so per thread is not offered, and the descriptor
// declares receive alone, so the suite's outbound cases do not run. The
// factory holds a session per channel, so the suite's session cases run too:
// those that need an outbound capability skip until one is declared.
func TestAdapterConformance(t *testing.T) {
	for _, mode := range []string{model.ModePerRoom, model.ModePerContact} {
		t.Run(mode, func(t *testing.T) {
			sel := model.Selection{Mode: mode}
			if mode == model.ModePerContact {
				sel = model.Selection{} // the suite's default: per contact, locked to one conversation
			}
			conformance.RunAdapterSuite(t, conformance.AdapterHarness{
				New: func(t *testing.T) (adapter.Factory, conformance.Provider) {
					p := &provider{t: t, mode: mode, accounts: map[model.ChannelRef]*account{}}
					return &recordingFactory{Factory: NewFactory(), p: p}, p
				},
				Capabilities: Capabilities(),
				Selection:    sel,
			})
		})
	}
}

// suiteRoom is the channel the suite's peers speak in under per room.
const suiteRoom = "#room"

// account is one provider account behind a channel: a scripted server, the
// lines queued for the client, and what the adapter handed to a sink.
type account struct {
	name string
	srv  *fakeServer

	mu      sync.Mutex
	queued  []string
	events  map[string]string // msgid -> event ID
	results []conformance.InboundResult
}

type provider struct {
	t    *testing.T
	mode string

	mu       sync.Mutex
	accounts map[model.ChannelRef]*account
}

var (
	_ conformance.SessionProvider = (*provider)(nil)
	_ conformance.FixtureShaper   = (*provider)(nil)
	_ conformance.EventShaper     = (*provider)(nil)
)

// acct returns the account behind ch, starting its server on first use.
func (p *provider) acct(ch model.ChannelRef) *account {
	p.mu.Lock()
	defer p.mu.Unlock()
	a := p.accounts[ch]
	if a != nil {
		return a
	}
	a = &account{name: "uma-" + strconv.Itoa(len(p.accounts)+1), srv: newFakeServer(p.t), events: map[string]string{}}
	a.srv.set(func(s *fakeServer) { s.saslPass = conformance.CredentialSecret })
	a.srv.set(func(s *fakeServer) {
		s.onLine = func(s *fakeServer, write func(string), msg ircmsg.Message) {
			if msg.Command == "JOIN" && strings.EqualFold(lastParam(msg), suiteRoom) {
				a.flush(write)
			}
		}
	})
	p.accounts[ch] = a
	return a
}

// flush writes the queued lines to the client that just joined.
func (a *account) flush(write func(string)) {
	a.mu.Lock()
	lines := a.queued
	a.queued = nil
	a.mu.Unlock()
	for _, l := range lines {
		write(l)
	}
}

func (p *provider) Account(ch model.ChannelRef) conformance.Account {
	a := p.acct(ch)
	cfg := Config{
		Host: "127.0.0.1", Port: a.srv.port(), TLS: boolPtr(false), AllowPlaintextLoopback: true,
		Nick: a.name, Account: a.name, Channels: []string{suiteRoom},
	}
	return conformance.Account{Configuration: cfg.Extension(), CredentialRef: "irc"}
}

func (p *provider) Route(ch model.ChannelRef, peer string) model.ExternalRef {
	x := &Instance{channel: model.Channel{Ref: ch}}
	if p.mode == model.ModePerContact {
		return x.accountRef(peer)
	}
	return x.roomRef(suiteRoom)
}

// Deliver queues the event as the server would deliver it. IRC has no
// private audience, and an event's destination is the client's own account.
func (p *provider) Deliver(ch model.ChannelRef, ev conformance.InboundEvent) error {
	if ev.Kind != conformance.InboundMessage || ev.Visibility == model.Internal || ev.Interaction != nil || ev.Echo != nil {
		return conformance.ErrNotExpressible
	}
	a := p.acct(ch)
	_, msgid, ok := strings.Cut(ev.MessageID, ":")
	if !ok {
		return conformance.ErrNotExpressible
	}
	if a.srv.open() > 0 {
		a.srv.dropAll()
		deadline := time.Now().Add(5 * time.Second)
		for a.srv.open() > 0 && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
		// Let the client see the connection end before a receiver asks
		// for it.
		time.Sleep(50 * time.Millisecond)
	}
	target := suiteRoom
	if p.mode == model.ModePerContact {
		target = a.name
	}
	line := "@time=" + suiteNow.Format(time.RFC3339Nano) + ";msgid=" + msgid + ";account=" + ev.Sender +
		" :" + ev.Sender + "!~u@h.irc PRIVMSG " + target + " :" + ev.Text
	a.mu.Lock()
	a.events[msgid] = ev.EventID
	a.queued = append(a.queued, line)
	a.mu.Unlock()
	return nil
}

func (p *provider) Inbound(ch model.ChannelRef) []conformance.InboundResult {
	a := p.acct(ch)
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]conformance.InboundResult(nil), a.results...)
}

func (p *provider) Respond(model.ChannelRef, ...conformance.Response) error {
	return conformance.ErrNotExpressible
}

func (p *provider) Calls(model.ChannelRef) []conformance.ProviderCall { return nil }

// Connections is how many connections the account's server holds open now.
func (p *provider) Connections(ch model.ChannelRef) int { return p.acct(ch).srv.open() }

// Drop severs every connection of the account, as a network failure does.
func (p *provider) Drop(ch model.ChannelRef) error {
	p.acct(ch).srv.dropAll()
	return nil
}

func (p *provider) Revoke(model.ChannelRef, model.Capability) error {
	return conformance.ErrNotExpressible
}

var suiteNow = time.Unix(1_700_000_000, 0).UTC()

// ShapeID gives fixture values IRC's forms: a sender is a lowercase account
// name, the destination the channel's own account (an inbound message is
// addressed to whoever it is received as), a room a channel, a message
// "<target>:<msgid>".
func (p *provider) ShapeID(ch model.ChannelRef, kind conformance.FixtureKind, id string) string {
	switch kind {
	case conformance.FixtureDestination:
		return p.acct(ch).name
	case conformance.FixtureRoom:
		return suiteRoom
	case conformance.FixtureMessage:
		return suiteRoom + ":" + id
	}
	return id
}

// ShapeEvent names a message by the target it lands in: the peer, for a
// private query.
func (p *provider) ShapeEvent(_ model.ChannelRef, ev conformance.InboundEvent) conformance.InboundEvent {
	if p.mode == model.ModePerContact && ev.Sender != "" {
		_, id, _ := strings.Cut(ev.MessageID, ":")
		ev.MessageID = ev.Sender + ":" + id
		ev.Room = ev.Sender
	}
	return ev
}

// recordingFactory opens instances that tell the provider what they handed
// to a sink.
type recordingFactory struct {
	adapter.Factory
	p *provider
}

func (f *recordingFactory) Open(ctx context.Context, ch model.Channel, deps adapter.Dependencies) (adapter.Instance, error) {
	inst, err := f.Factory.Open(ctx, ch, deps)
	if err != nil {
		return nil, err
	}
	f.record(ch.Ref, inst.(*Instance))
	return inst, nil
}

// record makes x tell the provider what it handed to a sink.
func (f *recordingFactory) record(ch model.ChannelRef, x *Instance) {
	a := f.p.acct(ch)
	x.handled = func(msgid string, refusal error) {
		a.mu.Lock()
		defer a.mu.Unlock()
		if ev, ok := a.events[msgid]; ok {
			a.results = append(a.results, conformance.InboundResult{EventID: ev, Acked: refusal == nil})
		}
	}
}

func (f *recordingFactory) OpenSession(ctx context.Context, ch model.Channel) (adapter.Session, error) {
	sf, ok := f.Factory.(adapter.SessionFactory)
	if !ok {
		return nil, model.NewError(model.Unsupported, "no sessions")
	}
	s, err := sf.OpenSession(ctx, ch)
	if err != nil {
		return nil, err
	}
	return &recordingSession{Session: s, f: f, ref: ch.Ref}, nil
}

// recordingSession attaches instances that tell the provider what they
// handed to a sink.
type recordingSession struct {
	adapter.Session
	f   *recordingFactory
	ref model.ChannelRef
}

func (s *recordingSession) Attach(ctx context.Context, ch model.Channel, deps adapter.Dependencies, release func()) (adapter.Instance, error) {
	inst, err := s.Session.Attach(ctx, ch, deps, release)
	if err != nil {
		return nil, err
	}
	s.f.record(s.ref, inst.(*Instance))
	return inst, nil
}
