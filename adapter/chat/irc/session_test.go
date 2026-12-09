package irc

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"hop.top/uma/model"
	"hop.top/uma/ports"
)

// link records the link reports of a receiver.
type link struct {
	mu  sync.Mutex
	got []bool
}

func (l *link) report(c bool) {
	l.mu.Lock()
	l.got = append(l.got, c)
	l.mu.Unlock()
}

func (l *link) seen() []bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]bool(nil), l.got...)
}

func ended(t *testing.T, result <-chan error) error {
	t.Helper()
	select {
	case err := <-result:
		return err
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not end")
		return nil
	}
}

func TestConnectNegotiatesCapsAndAuthenticates(t *testing.T) {
	r := newRig(t)
	r.srv.set(func(s *fakeServer) { s.saslUser, s.saslPass = testAccount, testPassword })
	var l link
	r.x.ReportReceiver(l.report)
	r.run(t)
	waitFor(t, "the channels to be joined", func() bool { return r.srv.joined("#room", "#other") })

	r.srv.mu.Lock()
	requested, account, nick := append([]string(nil), r.srv.requestedCaps...), r.srv.account, r.srv.nick
	r.srv.mu.Unlock()
	for _, want := range DefaultCaps {
		found := false
		for _, got := range requested {
			found = found || got == want
		}
		if !found {
			t.Errorf("capability %s never requested; asked for %v", want, requested)
		}
	}
	if account != testAccount || nick != testNick {
		t.Errorf("registered %q logged in as %q, want %q as %q", nick, account, testNick, testAccount)
	}
	waitFor(t, "the link to be up", func() bool { return reflect.DeepEqual(l.seen(), []bool{true}) })

	reqs := r.creds.requests()
	if len(reqs) == 0 || reqs[0].Purpose != CredentialPurposeSASL || !reqs[0].Accepts(ports.KindPassword) || reqs[0].Reference != "irc" || reqs[0].Channel != testChannel {
		t.Errorf("first credential request = %+v, want the SASL password of the channel", reqs)
	}
}

func TestAnonymousConnectionAsksNoSASL(t *testing.T) {
	r := newRig(t, func(c *Config) { c.Account = "" })
	r.run(t)
	waitFor(t, "the channels to be joined", func() bool { return r.srv.joined("#room") })
	if r.srv.sent("AUTHENTICATE") {
		t.Error("the client authenticated without an account")
	}
	for _, req := range r.creds.requests() {
		if req.Purpose == CredentialPurposeSASL {
			t.Errorf("SASL credential requested without an account: %+v", req)
		}
	}
	r.srv.push(privmsg("#room", "m1", "", "Alice", "hello"))
	waitFor(t, "the message", func() bool { return len(r.sink.ingresses()) == 1 })
	if s := r.sink.ingresses()[0].Envelope.Sender; s.Namespace != NickNamespace || s.ID != "alice" {
		t.Errorf("sender = %+v, want the nick identity", s)
	}
}

func TestConnectDegradesOnNakedCaps(t *testing.T) {
	r := newRig(t)
	r.srv.set(func(s *fakeServer) { s.ackCaps = map[string]bool{"sasl": true, "message-tags": true} })
	r.run(t)
	waitFor(t, "the channels to be joined", func() bool { return r.srv.joined("#room") })
	// No account-tag, no server-time: messages still arrive, the sender by
	// nick and the time by receipt.
	r.srv.push("@msgid=m1 :Alice!~u@h.irc PRIVMSG #room :still works")
	waitFor(t, "the message", func() bool { return len(r.sink.ingresses()) == 1 })
	env := r.sink.ingresses()[0].Envelope
	if env.Sender.Namespace != NickNamespace || !env.OccurredAt.Equal(testNow) {
		t.Errorf("sender %+v at %s, want the nick and the receipt time", env.Sender, env.OccurredAt)
	}
}

func TestServerWithoutMessageTagsIsDisabled(t *testing.T) {
	r := newRig(t)
	r.srv.set(func(s *fakeServer) { s.tags = false })
	result, _ := r.run(t)
	err := ended(t, result)
	if !model.IsCode(err, model.Disabled) {
		t.Fatalf("Run = %v, want disabled", err)
	}
	if n := r.srv.connections(); n != 1 {
		t.Errorf("%d connections, want no retry of a final refusal", n)
	}
	st, _ := r.x.Capabilities(context.Background())
	if len(st) != 1 || st[0].Name != model.CapabilityReceive || st[0].Available || st[0].Reason != model.Disabled {
		t.Errorf("Capabilities = %+v, want receive unavailable, disabled", st)
	}
}

func TestCapabilitiesAvailableBeforeAnyConnection(t *testing.T) {
	r := newRig(t)
	st, err := r.x.Capabilities(context.Background())
	if err != nil || len(st) != 1 || !st[0].Available || st[0].Reason != "" {
		t.Errorf("Capabilities = %+v, %v, want receive available", st, err)
	}
}

func TestSASLRefusedIsUnauthorized(t *testing.T) {
	r := newRig(t)
	r.srv.set(func(s *fakeServer) { s.saslFails = true })
	result, _ := r.run(t)
	err := ended(t, result)
	if !model.IsCode(err, model.Unauthorized) {
		t.Fatalf("Run = %v, want unauthorized", err)
	}
	if n := r.srv.connections(); n != 1 {
		t.Errorf("%d connections, want no retry of a refused login", n)
	}
	if r.srv.sent("JOIN") {
		t.Error("channels joined after a refused login")
	}
}

func TestWrongPasswordIsUnauthorized(t *testing.T) {
	r := newRig(t)
	r.srv.set(func(s *fakeServer) { s.saslUser, s.saslPass = testAccount, "another-password" })
	result, _ := r.run(t)
	if err := ended(t, result); !model.IsCode(err, model.Unauthorized) {
		t.Fatalf("Run = %v, want unauthorized", err)
	}
}

func TestSASLWithoutTheCapabilityIsUnauthorized(t *testing.T) {
	r := newRig(t)
	r.srv.set(func(s *fakeServer) { s.ackCaps = map[string]bool{"message-tags": true} })
	result, _ := r.run(t)
	if err := ended(t, result); !model.IsCode(err, model.Unauthorized) {
		t.Fatalf("Run = %v, want unauthorized: the server grants no sasl and an account is configured", err)
	}
}

func TestBannedClientIsDisabled(t *testing.T) {
	r := newRig(t)
	r.srv.set(func(s *fakeServer) { s.banned = true })
	result, _ := r.run(t)
	err := ended(t, result)
	if !model.IsCode(err, model.Disabled) {
		t.Fatalf("Run = %v, want disabled", err)
	}
	var me *model.Error
	if !errors.As(err, &me) || me.Retry != model.NoRetry {
		t.Errorf("Run = %#v, want a final error", err)
	}
	if n := r.srv.connections(); n != 1 {
		t.Errorf("%d connections, want no retry of a ban", n)
	}
}

func TestBanAfterRegistrationIsDisabled(t *testing.T) {
	r := newRig(t)
	result, _ := r.run(t)
	waitFor(t, "the channels to be joined", func() bool { return r.srv.joined("#room") })
	r.srv.push("ERROR :Closing Link: desk[127.0.0.1] (K-lined: spam)")
	r.srv.drop()
	if err := ended(t, result); !model.IsCode(err, model.Disabled) {
		t.Fatalf("Run = %v, want disabled", err)
	}
}

func TestServerPasswordIsSentWhenTheHostHoldsOne(t *testing.T) {
	r := newRig(t)
	r.creds.resolve = passwordHost("shared-secret").resolve
	r.run(t)
	waitFor(t, "the channels to be joined", func() bool { return r.srv.joined("#room") })
	r.srv.mu.Lock()
	pw := r.srv.password
	r.srv.mu.Unlock()
	if pw != "shared-secret" {
		t.Errorf("PASS = %q, want the server password", pw)
	}
	r2 := newRig(t)
	r2.run(t)
	waitFor(t, "the channels to be joined", func() bool { return r2.srv.joined("#room") })
	if r2.srv.sent("PASS") {
		t.Error("PASS sent although the host holds no server password")
	}
}

func TestCredentialFailureEndsRunBeforeAnyConnection(t *testing.T) {
	r := newRig(t)
	r.creds.resolve = func(ports.CredentialRequest) (ports.Credential, error) {
		return nil, model.NewError(model.Unauthorized, "consent revoked")
	}
	result, _ := r.run(t)
	if err := ended(t, result); !model.IsCode(err, model.Unauthorized) {
		t.Fatalf("Run = %v, want the credential error", err)
	}
	if n := r.srv.connections(); n != 0 {
		t.Errorf("%d connections, want none without a credential", n)
	}
}

func TestTransientCredentialFailureIsRetried(t *testing.T) {
	r := newRig(t)
	good := passwordHost("")
	var mu sync.Mutex
	first := true
	r.creds.resolve = func(req ports.CredentialRequest) (ports.Credential, error) {
		mu.Lock()
		defer mu.Unlock()
		if first {
			first = false
			return nil, model.NewError(model.Unavailable, "store unreachable")
		}
		return good.resolve(req)
	}
	r.run(t)
	waitFor(t, "the channels to be joined after the retry", func() bool { return r.srv.joined("#room") })
}

func TestCredentialsAreResolvedPerConnection(t *testing.T) {
	r := newRig(t)
	r.run(t)
	waitFor(t, "the first connection", func() bool { return r.srv.joined("#room") })
	before := len(r.creds.requests())
	r.srv.drop()
	waitFor(t, "the second connection", func() bool { return r.srv.connections() == 2 && r.srv.count("JOIN #room") == 2 })
	if after := len(r.creds.requests()); after != 2*before {
		t.Errorf("%d credential requests after a reconnect, want %d: one set per connection", after, 2*before)
	}
}

func TestPlaintextCredentialNeverLeavesTheSASLExchange(t *testing.T) {
	r := newRig(t)
	r.run(t)
	waitFor(t, "the channels to be joined", func() bool { return r.srv.joined("#room") })
	for _, l := range r.srv.lines() {
		if strings.Contains(l, testPassword) {
			t.Errorf("client line %q carries the password in the clear", l)
		}
	}
}

// TestReconnectRejoinsEveryChannel pins what desk lacks: a server forgets a
// client's channels with its connection, so every connection joins them all.
func TestReconnectRejoinsEveryChannel(t *testing.T) {
	r := newRig(t)
	var l link
	r.x.ReportReceiver(l.report)
	r.run(t)
	waitFor(t, "the first join", func() bool { return r.srv.joined("#room", "#other") })
	r.srv.push(privmsg("#room", "m1", "alice", "alice", "before"))
	waitFor(t, "the first message", func() bool { return len(r.sink.ingresses()) == 1 })

	r.srv.drop()
	waitFor(t, "the second connection to join again", func() bool {
		return r.srv.connections() == 2 && r.srv.count("JOIN #room") == 2 && r.srv.count("JOIN #other") == 2
	})
	r.srv.push(privmsg("#room", "m2", "alice", "alice", "after"))
	waitFor(t, "the message after the reconnect", func() bool { return len(r.sink.ingresses()) == 2 })
	waitFor(t, "the link to follow the connection", func() bool { return reflect.DeepEqual(l.seen(), []bool{true, false, true}) })
	if got := r.sink.messageIDs(); !reflect.DeepEqual(got, []string{"#room:m1", "#room:m2"}) {
		t.Errorf("messages = %v", got)
	}
	// The retry inside Run went through the backoff, once.
	if d := r.clock.delays(); len(d) != 1 || d[0] != time.Millisecond {
		t.Errorf("backoff waits = %v, want one of the minimum", d)
	}
}

func TestRetriesEndAsUnavailable(t *testing.T) {
	r := newRig(t)
	r.srv.close() // nothing listens any more
	result, _ := r.run(t)
	err := ended(t, result)
	if !model.IsCode(err, model.Unavailable) || model.CodeOf(err).DefaultRetry() != model.RetrySameOperation {
		t.Fatalf("Run = %v, want a retryable unavailable", err)
	}
	// Attempts 2: two retries, on the curve, then Run gives the connection
	// back to the supervisor.
	if d := r.clock.delays(); !reflect.DeepEqual(d, []time.Duration{time.Millisecond, 2 * time.Millisecond}) {
		t.Errorf("backoff waits = %v, want [1ms 2ms]", d)
	}
}

func TestAnEstablishedConnectionResetsTheRetryBudget(t *testing.T) {
	r := newRig(t)
	r.run(t)
	for i := 1; i <= 4; i++ {
		n := i
		waitFor(t, "connection "+strconv.Itoa(n), func() bool { return r.srv.connections() == n && r.srv.count("JOIN #room") == n })
		r.srv.drop()
	}
	waitFor(t, "the fifth connection", func() bool { return r.srv.connections() >= 5 })
	// Every wait was the first of its run of failures.
	for _, d := range r.clock.delays() {
		if d != time.Millisecond {
			t.Fatalf("backoff waits = %v, want only the minimum: each connection registered", r.clock.delays())
		}
	}
}

func TestCancelSendsQuit(t *testing.T) {
	r := newRig(t)
	result, stop := r.run(t)
	waitFor(t, "the channels to be joined", func() bool { return r.srv.joined("#room") })
	stop()
	if err := ended(t, result); !errors.Is(err, context.Canceled) {
		t.Errorf("Run = %v, want the context's error", err)
	}
	if !r.srv.sent("QUIT") {
		t.Error("the client closed without a QUIT")
	}
}

func TestRunReturnsTheContextsError(t *testing.T) {
	r := newRig(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- r.x.Run(ctx, r.sink) }()
	waitFor(t, "the channels to be joined", func() bool { return r.srv.joined("#room") })
	cancel()
	if err := ended(t, done); !errors.Is(err, context.Canceled) {
		t.Fatalf("Run = %v, want the context's error", err)
	}
}

// TestCloseReturnsWhenTheServerNeverHangsUp pins that a server that
// acknowledges QUIT without closing the socket cannot hold Run.
func TestCloseReturnsWhenTheServerNeverHangsUp(t *testing.T) {
	r := newRig(t)
	r.srv.set(func(s *fakeServer) { s.lingerAfterQuit = true })
	_, stop := r.run(t)
	waitFor(t, "the channels to be joined", func() bool { return r.srv.joined("#room") })
	start := time.Now()
	stop()
	if d := time.Since(start); d > 3*time.Second {
		t.Errorf("Run took %s to return", d)
	}
}

func TestRunRespectsTheContextDuringTheHandshake(t *testing.T) {
	// A server that accepts and never answers.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			t.Cleanup(func() { _ = c.Close() })
		}
	}()
	r := newRig(t, func(c *Config) { c.Port = ln.Addr().(*net.TCPAddr).Port })
	r.x.timing.dial = time.Minute
	r.x.timing.keepAlive = 2 * time.Minute
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- r.x.Run(ctx, r.sink) }()
	time.Sleep(100 * time.Millisecond)
	cancel()
	if err := ended(t, done); !errors.Is(err, context.Canceled) {
		t.Fatalf("Run = %v, want the context's error", err)
	}
}

func TestJoinRefusalIsReportedAsDegraded(t *testing.T) {
	r := newRig(t)
	r.srv.set(func(s *fakeServer) { s.refuse = map[string]string{"#other": "474"} })
	var mu sync.Mutex
	var codes []string
	r.x.ReportReceiverDegraded(func(code string) {
		mu.Lock()
		codes = append(codes, code)
		mu.Unlock()
	})
	r.run(t)
	waitFor(t, "the degraded report", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(codes) > 0 && codes[len(codes)-1] == DegradedJoinDenied
	})
	// The channel that was joined still delivers.
	r.srv.push(privmsg("#room", "m1", "alice", "alice", "still here"))
	waitFor(t, "the message", func() bool { return len(r.sink.ingresses()) == 1 })
}

func TestMessagesFlowToTheSink(t *testing.T) {
	r := newRig(t)
	r.run(t)
	waitFor(t, "the channels to be joined", func() bool { return r.srv.joined("#room") })
	r.srv.push(privmsg("#room", "m1", "alice", "alice", "to the room"))
	r.srv.push(privmsg("#other", "m2", "", "bob", "to the other"))
	r.srv.push("@msgid=m3;account=alice :alice!~u@h.irc PRIVMSG " + testNick + " :a private word")
	// Our own message, echoed, and a notice of the server: neither is one.
	r.srv.push(privmsg("#room", "m4", testAccount, testNick, "my own echo"))
	r.srv.push(":ergo.test NOTICE " + testNick + " :server notice")
	waitFor(t, "three messages", func() bool { return len(r.sink.ingresses()) == 3 })
	time.Sleep(50 * time.Millisecond)
	got := map[string]model.Envelope{}
	for _, in := range r.sink.ingresses() {
		got[in.Envelope.MessageID] = in.Envelope
	}
	if len(got) != 3 || got["#room:m1"].Sender.ID != "alice" || got["#other:m2"].Sender.Namespace != NickNamespace || got["alice:m3"].Sender.ID != "alice" {
		t.Errorf("messages = %v", r.sink.messageIDs())
	}
}

func TestMessagesTagsRequiredNotNegotiatedIsNotReported(t *testing.T) {
	r := newRig(t)
	r.run(t)
	waitFor(t, "the channels to be joined", func() bool { return r.srv.joined("#room") })
	r.srv.push(":alice!~u@h.irc PRIVMSG #room :no tags, no msgid")
	r.srv.push(privmsg("#room", "m1", "alice", "alice", "tagged"))
	waitFor(t, "the tagged message", func() bool { return len(r.sink.ingresses()) == 1 })
	if got := r.sink.messageIDs(); len(got) != 1 || got[0] != "#room:m1" {
		t.Errorf("messages = %v, want only the tagged one", got)
	}
}

func TestRunNeedsACredentialsPortAndAnOpenInstance(t *testing.T) {
	r := newRig(t)
	r.x.creds = nil
	if err := r.x.Run(context.Background(), r.sink); !model.IsCode(err, model.Unavailable) {
		t.Errorf("Run without credentials = %v, want unavailable", err)
	}
	r.x.creds = r.creds
	if err := r.x.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := r.x.Run(context.Background(), r.sink); !model.IsCode(err, model.Unavailable) {
		t.Errorf("Run on a closed instance = %v, want unavailable", err)
	}
}

// --- TLS ----------------------------------------------------------------------

func tlsRig(t *testing.T, mod func(*fakeServer), cfg ...func(*Config)) *rig {
	t.Helper()
	p := certs(t)
	r := newRig(t, append([]func(*Config){func(c *Config) {
		c.Host, c.TLS, c.AllowPlaintextLoopback = "localhost", nil, false
	}}, cfg...)...)
	r.srv.set(func(s *fakeServer) {
		s.tlsConfig = &tls.Config{Certificates: []tls.Certificate{p.server}, ClientAuth: tls.RequestClientCert}
		if mod != nil {
			mod(s)
		}
	})
	r.x.roots = p.roots
	return r
}

func TestTLSConnectionVerifiesTheServer(t *testing.T) {
	r := tlsRig(t, nil)
	r.run(t)
	waitFor(t, "the channels to be joined over TLS", func() bool { return r.srv.joined("#room") })
}

func TestUntrustedCertificateIsRefused(t *testing.T) {
	r := tlsRig(t, nil)
	r.x.roots = nil // the system's roots do not know the test CA
	result, _ := r.run(t)
	err := ended(t, result)
	if !model.IsCode(err, model.Unavailable) {
		t.Fatalf("Run = %v, want the connections reported as failing", err)
	}
	if r.srv.sent("NICK") || r.srv.sent("AUTHENTICATE") {
		t.Error("the client registered with a server it could not verify")
	}
}

func TestWrongServerNameIsRefused(t *testing.T) {
	// The certificate names localhost and 127.0.0.1; the host the client
	// verifies it against is one it does not name.
	r := tlsRig(t, nil)
	r.x.cfg.Host = "irc.example.invalid"
	r.x.cfg.Port = r.srv.port()
	r.x.dialAddr = "127.0.0.1:" + strconv.Itoa(r.srv.port())
	result, _ := r.run(t)
	if err := ended(t, result); !model.IsCode(err, model.Unavailable) {
		t.Fatalf("Run = %v, want the connections reported as failing", err)
	}
	if r.srv.sent("NICK") {
		t.Error("the client registered under a certificate for another name")
	}
}

func TestTLSBelowOnePointTwoIsRefused(t *testing.T) {
	// The server speaks nothing newer than TLS 1.1; Go's server refuses that
	// unless its minimum is lowered as well.
	r := tlsRig(t, func(s *fakeServer) {
		s.tlsConfig.MinVersion, s.tlsConfig.MaxVersion = tls.VersionTLS10, tls.VersionTLS11
	})
	result, _ := r.run(t)
	if err := ended(t, result); !model.IsCode(err, model.Unavailable) {
		t.Fatalf("Run = %v, want the connections reported as failing", err)
	}
	if r.srv.sent("NICK") {
		t.Error("the client registered over TLS 1.1")
	}
}

func TestTLSConfigIsOnePointTwoWithTheHostName(t *testing.T) {
	x := offline(t, func(c *Config) { c.Host = "irc.example.org" })
	c := x.tlsConfig(nil)
	if c.MinVersion != tls.VersionTLS12 || c.ServerName != "irc.example.org" || c.InsecureSkipVerify {
		t.Errorf("tls config = min %x name %q skip %v", c.MinVersion, c.ServerName, c.InsecureSkipVerify)
	}
}

func TestSASLExternalPresentsTheClientCertificate(t *testing.T) {
	p := certs(t)
	r := tlsRig(t, nil, func(c *Config) { c.SASLMechanism = SASLExternal })
	r.creds.resolve = func(req ports.CredentialRequest) (ports.Credential, error) {
		if req.Purpose == CredentialPurposeSASL {
			if !req.Accepts(ports.KindClientCert) || req.Accepts(ports.KindPassword) {
				return nil, model.NewError(model.Unsupported, "want a client certificate")
			}
			return ports.ClientCert{Certificate: p.client}, nil
		}
		return nil, model.NewError(model.NotFound, "none")
	}
	r.run(t)
	waitFor(t, "the channels to be joined", func() bool { return r.srv.joined("#room") })
	r.srv.mu.Lock()
	account, certs := r.srv.account, r.srv.peerCerts
	r.srv.mu.Unlock()
	if account != testAccount || certs != 1 {
		t.Errorf("logged in as %q with %d certificates, want the certificate's identity", account, certs)
	}
	if !r.srv.sent("AUTHENTICATE EXTERNAL") {
		t.Error("the client did not ask for EXTERNAL")
	}
	for _, l := range r.srv.lines() {
		if strings.Contains(l, "AUTHENTICATE PLAIN") {
			t.Error("the client fell back to PLAIN")
		}
	}
}

func TestSASLExternalWithPasswordCredentialIsRefused(t *testing.T) {
	r := tlsRig(t, nil, func(c *Config) { c.SASLMechanism = SASLExternal })
	result, _ := r.run(t) // the default host answers a password
	if err := ended(t, result); !model.IsCode(err, model.Unsupported) {
		t.Fatalf("Run = %v, want unsupported: a password is no client certificate", err)
	}
	if r.srv.connections() != 0 {
		t.Error("connected without a client certificate")
	}
}
