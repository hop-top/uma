package irc

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"log"
	"net"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ergochat/irc-go/ircevent"
	"github.com/ergochat/irc-go/ircmsg"

	"hop.top/uma/model"
	"hop.top/uma/ports"
)

// Numerics the session reacts to by hand.
const (
	// errYoureBannedCreep (465) ends registration of a banned client.
	errYoureBannedCreep = "465"
	// SASL failures: RPL_LOGGEDOUT, ERR_NICKLOCKED, ERR_SASLFAIL,
	// ERR_SASLTOOLONG, ERR_SASLABORTED.
	rplLoggedOut, errNickLocked, errSASLFail, errSASLTooLong, errSASLAborted = "901", "902", "904", "905", "906"
)

// joinRefusals are the numerics of a refused JOIN: no such channel, too many
// channels, full, invite only, banned, bad key, bad mask, registered nick
// required.
var joinRefusals = []string{"403", "405", "471", "473", "474", "475", "476", "477"}

// banned matches the text of the ERROR a server sends a client it refuses
// by ban: K-line, G-line, D-line or a plain ban.
var banned = regexp.MustCompile(`(?i)\b(banned|[kgd][- :]?lined?|akill)\b`)

// wire is one registered connection: the server it reached, what it granted,
// and how it ends. A Session holds at most one live wire and dials another
// when it ends.
type wire struct {
	sess   *Session
	timing timing
	conn   *ircevent.Connection
	sock   *socket
	caps   capSet
	// done is closed when the connection ends, whoever ended it.
	done chan struct{}
	once sync.Once
	// joinDenied is set once the server refused the join of a configured
	// channel on this connection.
	joinDenied atomic.Bool

	mu sync.Mutex
	// serverError is the text of the last ERROR the server sent; refused
	// that the server refused SASL; sawBan that it answered 465.
	serverError string
	saslRefused bool
	sawBan      bool
}

// socket keeps the raw connection the session dialled, so the session can
// close it itself: ircevent closes a socket only when it loops, and the
// session never does.
type socket struct {
	mu   sync.Mutex
	conn net.Conn
}

func (s *socket) dial(ctx context.Context, network, addr string) (net.Conn, error) {
	c, err := (&net.Dialer{}).DialContext(ctx, network, addr)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	s.conn = c
	s.mu.Unlock()
	return c, nil
}

func (s *socket) close() {
	s.mu.Lock()
	c := s.conn
	s.mu.Unlock()
	if c != nil {
		_ = c.Close()
	}
}

// discardLogger throws away what ircevent logs: its default is stdout, and
// protocol chatter has no place there.
func discardLogger() *log.Logger { return log.New(io.Discard, "", 0) }

// credentials are what one connection resolves, never kept past it.
type credentials struct {
	serverPassword string
	saslPassword   string
	cert           *tls.Certificate
}

// resolve asks the credential port for what the configured mechanism and the
// server password need, per connection.
func (x *Instance) resolve(ctx context.Context) (credentials, error) {
	var out credentials
	switch x.cfg.mechanism() {
	case SASLPlain:
		c, err := x.creds.Resolve(ctx, x.request(CredentialPurposeSASL, ports.KindPassword))
		if err != nil {
			return out, err
		}
		p, ok := c.(ports.Password)
		if !ok || len(p.Secret) == 0 {
			return out, final(model.Unsupported, "credential is not a password")
		}
		out.saslPassword = string(p.Secret)
	case SASLExternal:
		c, err := x.creds.Resolve(ctx, x.request(CredentialPurposeSASL, ports.KindClientCert))
		if err != nil {
			return out, err
		}
		cc, ok := c.(ports.ClientCert)
		if !ok || len(cc.Certificate.Certificate) == 0 {
			return out, final(model.Unsupported, "credential is not a client certificate")
		}
		out.cert = &cc.Certificate
	}
	c, err := x.creds.Resolve(ctx, x.request(CredentialPurposeServerPassword, ports.KindSecret))
	switch {
	case err == nil:
		if s, ok := c.(ports.Secret); ok {
			out.serverPassword = string(s.Bytes)
		}
	case model.IsCode(err, model.NotFound), model.IsCode(err, model.Unsupported):
		// The host holds no server password: the purpose is optional.
	default:
		return out, err
	}
	return out, nil
}

func (x *Instance) request(purpose string, kind ports.CredentialKind) ports.CredentialRequest {
	return ports.CredentialRequest{
		Channel: x.channel.Ref, Reference: x.channel.CredentialRef, Purpose: purpose, Accept: []ports.CredentialKind{kind},
	}
}

// tlsConfig is the TLS configuration of a connection: 1.2 or later, the
// server's certificate verified against the configured host.
func (x *Instance) tlsConfig(cert *tls.Certificate) *tls.Config {
	c := &tls.Config{MinVersion: tls.VersionTLS12, ServerName: x.cfg.Host, RootCAs: x.roots}
	if cert != nil {
		c.Certificates = []tls.Certificate{*cert}
	}
	return c
}

// connect dials, negotiates capabilities, authenticates and registers, with
// the credentials the caller resolved for this dial. The subscriptions of
// sess are registered before the handshake, so no line after registration
// escapes them. The returned error is a *model.Error, or the context's.
func (x *Instance) connect(ctx context.Context, sess *Session, creds credentials) (*wire, error) {
	w := &wire{sess: sess, timing: x.timing, sock: &socket{}, done: make(chan struct{})}
	addr := x.cfg.address()
	if x.dialAddr != "" {
		addr = x.dialAddr
	}
	conn := &ircevent.Connection{
		Server: addr, Nick: x.cfg.Nick, User: x.cfg.Nick, RealName: x.cfg.Nick,
		RequestCaps: DefaultCaps, Password: creds.serverPassword,
		Timeout: x.timing.dial, KeepAlive: x.timing.keepAlive,
		// The adapter reconnects itself, never ircevent: the session
		// redials on demand and owns the re-JOIN of every channel, and the
		// receiver owns the retry budget.
		ReconnectFreq: time.Second, Log: discardLogger(), DialContext: w.sock.dial,
	}
	if x.cfg.useTLS() {
		conn.UseTLS, conn.TLSConfig = true, x.tlsConfig(creds.cert)
	}
	switch x.cfg.mechanism() {
	case SASLPlain:
		conn.UseSASL, conn.SASLMech, conn.SASLLogin, conn.SASLPassword = true, "PLAIN", x.cfg.Account, creds.saslPassword
	case SASLExternal:
		conn.UseSASL, conn.SASLMech = true, "EXTERNAL"
	}
	w.conn = conn
	w.watch()
	sess.registerAll(w)

	if err := connectWithContext(ctx, conn, w.sock); err != nil {
		w.sock.close()
		return nil, w.classify(ctx, err)
	}
	w.caps = newCapSet(conn.AcknowledgedCaps())
	return w, nil
}

// watch registers the callbacks that observe the connection's own state.
func (s *wire) watch() {
	c := s.conn
	c.AddCallback("ERROR", func(m ircmsg.Message) {
		s.mu.Lock()
		s.serverError = strings.Join(m.Params, " ")
		s.mu.Unlock()
	})
	c.AddCallback(errYoureBannedCreep, func(ircmsg.Message) {
		s.mu.Lock()
		s.sawBan = true
		s.mu.Unlock()
	})
	for _, n := range []string{rplLoggedOut, errNickLocked, errSASLFail, errSASLTooLong, errSASLAborted} {
		c.AddCallback(n, func(ircmsg.Message) {
			s.mu.Lock()
			s.saslRefused = true
			s.mu.Unlock()
		})
	}
	for _, n := range joinRefusals {
		c.AddCallback(n, func(ircmsg.Message) {
			s.joinDenied.Store(true)
			s.sess.fireJoinDenied()
		})
	}
	c.AddDisconnectCallback(func(ircmsg.Message) { s.end() })
}

// end marks the connection ended.
func (s *wire) end() { s.once.Do(func() { close(s.done) }) }

// ended reports whether the connection has ended.
func (s *wire) ended() bool {
	select {
	case <-s.done:
		return true
	default:
		return false
	}
}

// connectWithContext runs conn.Connect while honouring ctx: ircevent's
// Connect is synchronous and bounded by its own timeout, so a cancelled
// context closes the half-open socket instead of waiting that timeout out.
func connectWithContext(ctx context.Context, conn *ircevent.Connection, sock *socket) error {
	errCh := make(chan error, 1)
	go func() { errCh <- conn.Connect() }()
	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
		sock.close()
		// Drain so the goroutine cannot outlive us holding the connection.
		<-errCh
		return ctx.Err()
	}
}

// classify maps the failure of a connection attempt, or its end, to the
// error Run returns or retries after. A server that refused SASL is
// model.Unauthorized, one that banned the client model.Disabled, both final;
// anything else is retryable.
func (s *wire) classify(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	s.mu.Lock()
	refused, ban, text := s.saslRefused, s.sawBan, s.serverError
	s.mu.Unlock()
	switch {
	case refused:
		return final(model.Unauthorized, "the server refused SASL authentication")
	case errors.Is(err, ircevent.SASLFailed):
		return final(model.Unauthorized, "the server does not offer SASL authentication")
	case ban || banned.MatchString(text):
		return final(model.Disabled, "the server banned the client")
	}
	if _, ok := errors.AsType[*tls.CertificateVerificationError](err); ok {
		return model.NewError(model.Transient, "the server's certificate is not trusted")
	}
	if _, ok := errors.AsType[x509.UnknownAuthorityError](err); ok {
		return model.NewError(model.Transient, "the server's certificate is not trusted")
	}
	return model.NewError(model.Transient, "IRC connection failed")
}

// network is what the connection learned of the server.
func (s *wire) network() network {
	is := s.conn.ISupport()
	n := network{nick: s.conn.CurrentNick(), chantypes: is["CHANTYPES"]}
	if _, symbols, ok := strings.Cut(is["PREFIX"], ")"); ok {
		n.prefixes = symbols
	}
	return n
}

// join joins every channel, on this connection: a server forgets a client's
// channels with its connection.
func (s *wire) join(channels []string) {
	for _, ch := range channels {
		_ = s.conn.Join(ch)
	}
}

// close ends the connection: a QUIT, then the socket once the server has had
// time to hang up, or ctx ends, or none.
func (s *wire) close(ctx context.Context) {
	s.conn.Quit()
	t := time.NewTimer(s.timing.quit)
	defer t.Stop()
	select {
	case <-s.done:
	case <-t.C:
	case <-ctx.Done():
	}
	s.sock.close()
	s.end()
}
