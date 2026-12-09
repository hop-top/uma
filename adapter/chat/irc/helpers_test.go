package irc

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"math/big"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/ergochat/irc-go/ircmsg"

	"hop.top/uma/adapter"
	"hop.top/uma/model"
	"hop.top/uma/ports"
)

var (
	testTenant  = model.TenantID("irc-test")
	testChannel = model.ChannelRef{Tenant: testTenant, ID: "00000e00-0000-7000-8000-00000000000a"}
	testNow     = time.Date(2026, 9, 11, 10, 0, 0, 0, time.UTC)
)

const (
	testAccount  = "desk"
	testPassword = "sasl-passphrase-3f9a" // #nosec G101 -- test fixture
	testNick     = "desk"
)

// mustParse parses one raw IRC line.
func mustParse(t testing.TB, raw string) ircmsg.Message {
	t.Helper()
	m, err := ircmsg.ParseLine(raw)
	if err != nil {
		t.Fatalf("parse %q: %v", raw, err)
	}
	return m
}

// --- PKI -------------------------------------------------------------------

type pki struct {
	roots  *x509.CertPool
	server tls.Certificate
	client tls.Certificate
}

var (
	pkiOnce sync.Once
	testPKI pki
	pkiErr  error
)

// certs returns a throwaway CA, a server certificate for localhost and
// 127.0.0.1, and a client certificate.
func certs(t testing.TB) pki {
	t.Helper()
	pkiOnce.Do(func() { testPKI, pkiErr = newPKI() })
	if pkiErr != nil {
		t.Fatal(pkiErr)
	}
	return testPKI
}

func newPKI() (pki, error) {
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return pki{}, err
	}
	ca := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "irc test CA"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, ca, ca, &caKey.PublicKey, caKey)
	if err != nil {
		return pki{}, err
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		return pki{}, err
	}
	leaf := func(serial int64, cn string, server bool) (tls.Certificate, error) {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			return tls.Certificate{}, err
		}
		tmpl := &x509.Certificate{
			SerialNumber: big.NewInt(serial), Subject: pkix.Name{CommonName: cn},
			NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
			KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
		}
		if server {
			tmpl.DNSNames, tmpl.IPAddresses = []string{"localhost"}, []net.IP{net.IPv4(127, 0, 0, 1)}
			tmpl.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}
		}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, caCert, &key.PublicKey, caKey)
		if err != nil {
			return tls.Certificate{}, err
		}
		c, err := x509.ParseCertificate(der)
		if err != nil {
			return tls.Certificate{}, err
		}
		return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: c}, nil
	}
	srv, err := leaf(2, "localhost", true)
	if err != nil {
		return pki{}, err
	}
	cli, err := leaf(3, testAccount, false)
	if err != nil {
		return pki{}, err
	}
	roots := x509.NewCertPool()
	roots.AddCert(caCert)
	return pki{roots: roots, server: srv, client: cli}, nil
}

// --- credentials ------------------------------------------------------------

// credHost is the host credential port: it records every request and answers
// with resolve, by purpose.
type credHost struct {
	mu      sync.Mutex
	reqs    []ports.CredentialRequest
	resolve func(ports.CredentialRequest) (ports.Credential, error)
}

func (h *credHost) Resolve(_ context.Context, r ports.CredentialRequest) (ports.Credential, error) {
	h.mu.Lock()
	h.reqs = append(h.reqs, r)
	h.mu.Unlock()
	return h.resolve(r)
}

func (h *credHost) requests() []ports.CredentialRequest {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]ports.CredentialRequest(nil), h.reqs...)
}

// passwordHost answers the SASL purpose with a password and, when
// serverPassword is set, the server password purpose with a secret; the
// latter is otherwise not found.
func passwordHost(serverPassword string) *credHost {
	return &credHost{resolve: func(r ports.CredentialRequest) (ports.Credential, error) {
		switch r.Purpose {
		case CredentialPurposeSASL:
			return ports.Password{User: testAccount, Secret: []byte(testPassword)}, nil
		case CredentialPurposeServerPassword:
			if serverPassword != "" {
				return ports.Secret{Bytes: []byte(serverPassword)}, nil
			}
		}
		return nil, model.NewError(model.NotFound, "no such credential")
	}}
}

// --- sink -------------------------------------------------------------------

// sinkRecorder is an adapter.Sink and adapter.CursorSink that records
// ingresses.
type sinkRecorder struct {
	mu     sync.Mutex
	got    []model.Ingress
	fail   func(model.Ingress) error
	cursor string
	// hold, when set, blocks each Accept until it is closed.
	hold chan struct{}
	// before, when set, runs at the start of each Accept, outside the lock;
	// it may block to hold one message.
	before func(ctx context.Context, in model.Ingress)
}

func (s *sinkRecorder) Accept(ctx context.Context, in model.Ingress) (model.IngressReceipt, error) {
	s.mu.Lock()
	hold, before := s.hold, s.before
	s.mu.Unlock()
	if before != nil {
		before(ctx, in)
	}
	if hold != nil {
		select {
		case <-hold:
		case <-ctx.Done():
			return model.IngressReceipt{}, ctx.Err()
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fail != nil {
		if err := s.fail(in); err != nil {
			return model.IngressReceipt{}, err
		}
	}
	s.got = append(s.got, in)
	if in.ReceiverCursor != "" {
		s.cursor = in.ReceiverCursor
	}
	return model.IngressReceipt{Committed: true, Durable: true}, nil
}

func (s *sinkRecorder) EvaluateInteraction(context.Context, model.InteractionInput) (model.InteractionDecision, error) {
	return model.InteractionDecision{}, nil
}

func (s *sinkRecorder) ReceiverCursor(context.Context) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cursor, nil
}

func (s *sinkRecorder) ingresses() []model.Ingress {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]model.Ingress(nil), s.got...)
}

func (s *sinkRecorder) messageIDs() []string {
	var out []string
	for _, in := range s.ingresses() {
		out = append(out, in.Envelope.MessageID)
	}
	return out
}

var (
	_ adapter.Sink       = (*sinkRecorder)(nil)
	_ adapter.CursorSink = (*sinkRecorder)(nil)
)

// --- rig --------------------------------------------------------------------

// rig is an instance wired to a fake server.
type rig struct {
	srv   *fakeServer
	x     *Instance
	creds *credHost
	cfg   Config
	sink  *sinkRecorder
	clock *testClock
}

// newRig starts a fake server and opens an instance on it, plaintext over
// loopback, logging in as testAccount with a password.
func newRig(t *testing.T, mod ...func(*Config)) *rig {
	t.Helper()
	srv := newFakeServer(t)
	cfg := Config{
		Host: "127.0.0.1", Port: srv.port(), TLS: boolPtr(false), AllowPlaintextLoopback: true,
		Nick: testNick, Account: testAccount, Channels: []string{"#room", "#other"},
	}
	for _, m := range mod {
		m(&cfg)
	}
	creds := passwordHost("")
	r := &rig{srv: srv, cfg: cfg, creds: creds, sink: &sinkRecorder{}, clock: &testClock{}}
	r.x = r.open(t, creds)
	return r
}

func boolPtr(b bool) *bool { return &b }

// open opens a fresh instance of the rig's configuration, as the supervisor
// does for each connection.
func (r *rig) open(t *testing.T, creds *credHost) *Instance {
	t.Helper()
	inst, err := NewFactory().Open(context.Background(), model.Channel{
		Ref: testChannel, Type: Type, Configuration: r.cfg.Extension(), CredentialRef: "irc", Revision: "ch1",
	}, adapter.Dependencies{Credentials: creds})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	x := inst.(*Instance)
	x.timing = timing{dial: 2 * time.Second, keepAlive: 4 * time.Second, quit: 300 * time.Millisecond}
	x.backoff = Backoff{Min: time.Millisecond, Max: 4 * time.Millisecond, Attempts: 2, Clock: r.clock}
	x.now = func() time.Time { return testNow }
	t.Cleanup(func() { _ = x.Close(context.Background()) })
	return x
}

// run starts Run on its own goroutine and returns its result channel and the
// stop function, which cancels it and waits for it to return.
func (r *rig) run(t *testing.T) (result <-chan error, stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	ch := make(chan error, 1)
	fin := make(chan struct{})
	go func() {
		ch <- r.x.Run(ctx, r.sink)
		close(fin)
	}()
	var once sync.Once
	stop = func() {
		once.Do(func() {
			cancel()
			select {
			case <-fin:
			case <-time.After(5 * time.Second):
				t.Error("Run did not return after its context ended")
			}
		})
	}
	t.Cleanup(stop)
	return ch, stop
}

// testClock is a Clock that fires every wait at once and records the delay
// asked for.
type testClock struct {
	mu     sync.Mutex
	waited []time.Duration
}

func (c *testClock) Now() time.Time { return time.Unix(0, 0) }

func (c *testClock) After(d time.Duration) <-chan time.Time {
	c.mu.Lock()
	c.waited = append(c.waited, d)
	c.mu.Unlock()
	ch := make(chan time.Time, 1)
	ch <- time.Unix(0, 0)
	return ch
}

func (c *testClock) delays() []time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]time.Duration(nil), c.waited...)
}

// waitFor polls cond until it holds or the deadline passes.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}
