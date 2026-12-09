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

// Open returns an instance bound to channel. It performs no I/O.
func (f *Factory) Open(ctx context.Context, channel model.Channel, deps adapter.Dependencies) (adapter.Instance, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := channel.Ref.Validate(); err != nil {
		return nil, err
	}
	if channel.Type != Type {
		return nil, model.NewError(model.Validation, "channel type is not "+string(Type))
	}
	cfg, issues := parseConfig(channel.Configuration)
	if len(issues) > 0 {
		return nil, model.NewError(model.Validation, "invalid channel configuration")
	}
	now := time.Now
	if deps.Clock != nil {
		now = deps.Clock.Now
	}
	return &Instance{
		channel: channel.Clone(), cfg: cfg, creds: deps.Credentials, observer: deps.Observer, now: now,
		timing: defaultTiming, backoff: NewBackoff(),
	}, nil
}

// Instance is one open channel.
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
	// noTags is set once a server refused message-tags: no message of it has
	// an identity, so receive is unavailable.
	noTags atomic.Bool

	mu     sync.Mutex
	closed bool
}

// timing bounds one connection.
type timing struct {
	// dial bounds a connection attempt, registration included; keepAlive is
	// how often an idle connection is pinged, at least dial; quit is how
	// long a clean QUIT may take before the socket is closed.
	dial, keepAlive, quit time.Duration
}

var defaultTiming = timing{dial: 30 * time.Second, keepAlive: 2 * time.Minute, quit: 3 * time.Second}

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
// server that refused message-tags, which this instance learned in Run:
// without it no message carries a msgid and none can be reported, reason
// model.Disabled.
func (x *Instance) Capabilities(context.Context) ([]model.CapabilityStatus, error) {
	var out []model.CapabilityStatus
	for _, c := range Capabilities() {
		s := model.CapabilityStatus{Name: c, Available: true}
		if c == model.CapabilityReceive && x.noTags.Load() {
			s.Available, s.Reason = false, model.Disabled
		}
		out = append(out, s)
	}
	return out, nil
}

// Close closes the instance; it is idempotent. A closed instance's Run fails
// with model.Unavailable.
func (x *Instance) Close(context.Context) error {
	x.mu.Lock()
	x.closed = true
	x.mu.Unlock()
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
