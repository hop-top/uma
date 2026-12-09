package irc

import (
	"context"
	"crypto/x509"
	"sync"
	"sync/atomic"
	"time"

	"hop.top/uma/adapter"
	"hop.top/uma/model"
	"hop.top/uma/ports"
)

// Type is the adapter type key.
const Type = model.TypeIrcChat

// Namespaces of the references the adapter reports. Namespace holds rooms
// (RefKindRoom): a channel, by its folded name, or a private query, by the
// folded nick of the other party. AccountNamespace and NickNamespace are the
// identity namespaces (RefKindUser): the services account the server vouches
// for with account-tag, and the nick of a sender without one. A nick is not
// owned, so an identity keyed on it is weaker (its Assurance is
// "unverified") and a change of nick is a new identity.
const (
	Namespace        = "irc.chat"
	AccountNamespace = "irc.chat.account"
	NickNamespace    = "irc.chat.nick"
	RefKindUser      = "user"
)

// Credential purposes; see the package documentation.
const (
	// CredentialPurposeSASL is the SASL credential: a password for
	// Config.SASLMechanism plain, a client certificate for external.
	CredentialPurposeSASL = "irc.chat.sasl" // #nosec G101 -- purpose name, not a credential
	// CredentialPurposeServerPassword is the optional server password
	// (PASS), a secret. A host that holds none answers model.NotFound or
	// model.Unsupported and the connection registers without one.
	CredentialPurposeServerPassword = "irc.chat.server_password" // #nosec G101 -- purpose name, not a credential
)

// DegradedJoinDenied is the code ReportReceiverDegraded gives while the
// server refuses the join of a configured channel (banned, invite only,
// full, wrong key).
const DegradedJoinDenied = "irc.chat.join_denied"

// Factory is the irc.chat adapter.Factory. It is safe for concurrent use.
type Factory struct{}

// NewFactory returns the adapter factory.
func NewFactory() *Factory { return &Factory{} }

// Capabilities are the declared capabilities.
func Capabilities() []model.Capability {
	return []model.Capability{model.CapabilityReceive}
}

// Describe returns the descriptor.
func (f *Factory) Describe() adapter.Descriptor {
	return adapter.Descriptor{
		Type:                Type,
		ContractMajor:       adapter.ContractMajor,
		ConfigurationSchema: model.Extension{Name: ConfigSchema, Version: ConfigVersion},
		Capabilities:        Capabilities(),
		Events:              []string{model.EventMessageReceived},
		IdentityNamespaces:  []string{AccountNamespace, NickNamespace},
		Maturity:            "experimental",
		Exchange:            adapter.Exchange{MessageIDs: adapter.MessageIDsProvider},
		SenderKinds:         []string{model.ContactKindBot},
	}
}

// Validate checks a channel configuration without I/O.
func (f *Factory) Validate(c model.Extension) []model.ValidationIssue {
	_, issues := parseConfig(c)
	return issues
}

// Open returns an instance bound to channel, over a private session: its Run
// dials its own connection and ends it when Run ends, and its Close closes
// the session. It performs no I/O. The engine uses OpenSession instead, so
// that the receiver and the effects of a channel share one connection.
func (f *Factory) Open(ctx context.Context, channel model.Channel, deps adapter.Dependencies) (adapter.Instance, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := checkChannel(channel); err != nil {
		return nil, err
	}
	s, err := newSession(channel)
	if err != nil {
		return nil, err
	}
	x := s.instance(deps)
	x.private = true
	return x, nil
}

// instance returns an instance over s that uses deps.
func (s *Session) instance(deps adapter.Dependencies) *Instance {
	now := time.Now
	if deps.Clock != nil {
		now = deps.Clock.Now
	}
	return &Instance{
		channel: s.channel.Clone(), cfg: s.cfg, creds: deps.Credentials, observer: deps.Observer, now: now,
		timing: s.timing, backoff: s.backoff, roots: s.roots, dialAddr: s.dialAddr, sess: s,
	}
}

// Instance is one use of a channel over its Session: the receiver, or an
// outbound operation.
type Instance struct {
	channel  model.Channel
	cfg      Config
	creds    ports.Credentials
	observer ports.Observer
	now      func() time.Time
	// timing bounds a connection and backoff paces the connections of one
	// Run; roots, when set, are the certificate authorities the server's
	// certificate is verified against instead of the system's, and dialAddr
	// the address dialled instead of the configured one. Tests only, the
	// last two.
	timing   timing
	backoff  Backoff
	roots    *x509.CertPool
	dialAddr string
	// report and degrade are the supervisor's receiver link functions, set
	// before Run.
	report  atomic.Pointer[func(bool)]
	degrade atomic.Pointer[func(string)]
	// handled, when set, is told of each message the receiver handled: its
	// msgid and the sink's refusal, nil when it was recorded. Tests only.
	handled func(msgid string, refusal error)
	// sess is the connection this instance shares with the others of the
	// channel. private marks an instance from Open, which owns sess;
	// release is the engine's detach of an attached one.
	sess    *Session
	private bool
	release func()

	mu     sync.Mutex
	closed bool
}

// timing bounds one connection.
type timing struct {
	// dial bounds a connection attempt, registration included; keepAlive is
	// how often an idle connection is pinged, at least dial; quit is how
	// long a clean QUIT may take before the socket is closed.
	dial, keepAlive, quit time.Duration
	// label bounds the wait for a labeled answer.
	label time.Duration
}

var defaultTiming = timing{dial: 30 * time.Second, keepAlive: 2 * time.Minute, quit: 3 * time.Second, label: 10 * time.Second}

// ReportReceiver takes the function Run tells the host whether the
// connection is up through (adapter.ReceiverReporter).
func (x *Instance) ReportReceiver(report func(connected bool)) { x.report.Store(&report) }

// ReportReceiverDegraded takes the function Run tells the host that a
// configured channel cannot be joined through
// (adapter.ReceiverDegradationReporter).
func (x *Instance) ReportReceiverDegraded(report func(code string)) { x.degrade.Store(&report) }

// link tells the host the connection is up or not; it is advisory.
func (x *Instance) link(connected bool) {
	if f := x.report.Load(); f != nil {
		(*f)(connected)
	}
}

// degraded tells the host what is failing, "" for nothing; it is advisory.
func (x *Instance) degraded(code string) {
	if f := x.degrade.Load(); f != nil {
		(*f)(code)
	}
}

// Capabilities reports every declared capability available but receive on a
// server that refused message-tags, which the session learned when it dialled:
// without it no message carries a msgid and none can be reported, reason
// model.Disabled.
func (x *Instance) Capabilities(context.Context) ([]model.CapabilityStatus, error) {
	var out []model.CapabilityStatus
	for _, c := range Capabilities() {
		s := model.CapabilityStatus{Name: c, Available: true}
		if c == model.CapabilityReceive && x.sess != nil && x.sess.noTags.Load() {
			s.Available, s.Reason = false, model.Disabled
		}
		out = append(out, s)
	}
	return out, nil
}

// Close closes the instance; it is idempotent. An attached instance detaches:
// it calls its release once and the connection stays up. The instance of Open
// closes its private session. A closed instance's Run fails with
// model.Unavailable.
func (x *Instance) Close(ctx context.Context) error {
	x.mu.Lock()
	first := !x.closed
	x.closed = true
	x.mu.Unlock()
	if !first {
		return nil
	}
	if x.release != nil {
		x.release()
	}
	if x.private {
		return x.sess.Close(ctx)
	}
	return nil
}

func (x *Instance) isClosed() bool {
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.closed
}

// ready checks that the instance can connect.
func (x *Instance) ready() error {
	switch {
	case x.isClosed():
		return model.NewError(model.Unavailable, "instance closed")
	case x.creds == nil:
		return final(model.Unavailable, "no credentials port")
	}
	return nil
}

var (
	_ adapter.Factory  = (*Factory)(nil)
	_ adapter.Receiver = (*Instance)(nil)

	_ adapter.ReceiverReporter            = (*Instance)(nil)
	_ adapter.ReceiverDegradationReporter = (*Instance)(nil)
)
