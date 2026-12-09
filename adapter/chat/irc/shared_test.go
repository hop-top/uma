package irc

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ergochat/irc-go/ircmsg"

	"hop.top/uma/adapter"
	"hop.top/uma/model"
	"hop.top/uma/ports"
)

// sharedRig is a Session over a fake server, the way the engine holds one:
// instances attach to it and share its connection.
type sharedRig struct {
	srv   *fakeServer
	cfg   Config
	sess  *Session
	clock *testClock
}

func newSharedRig(t *testing.T, mod ...func(*Config)) *sharedRig {
	t.Helper()
	srv := newFakeServer(t)
	cfg := Config{
		Host: "127.0.0.1", Port: srv.port(), TLS: boolPtr(false), AllowPlaintextLoopback: true,
		Nick: testNick, Account: testAccount, Channels: []string{"#room", "#other"},
	}
	for _, m := range mod {
		m(&cfg)
	}
	s, err := NewFactory().OpenSession(context.Background(), model.Channel{
		Ref: testChannel, Type: Type, Configuration: cfg.Extension(), CredentialRef: "irc", Revision: "ch1",
	})
	if err != nil {
		t.Fatalf("OpenSession: %v", err)
	}
	r := &sharedRig{srv: srv, cfg: cfg, sess: s.(*Session), clock: &testClock{}}
	r.sess.timing = timing{dial: 2 * time.Second, keepAlive: 4 * time.Second, quit: 300 * time.Millisecond, label: 500 * time.Millisecond}
	r.sess.backoff = Backoff{Min: time.Millisecond, Max: 4 * time.Millisecond, Attempts: 2, Clock: r.clock}
	t.Cleanup(func() { _ = r.sess.Close(context.Background()) })
	return r
}

// attachment is one attached instance and how often it was released.
type attachment struct {
	*Instance
	released atomic.Int32
}

func (r *sharedRig) attach(t *testing.T, creds *credHost) *attachment {
	t.Helper()
	a := &attachment{}
	inst, err := r.sess.Attach(context.Background(), model.Channel{Ref: testChannel, Type: Type}, adapter.Dependencies{Credentials: creds}, func() { a.released.Add(1) })
	if err != nil {
		t.Fatalf("Attach: %v", err)
	}
	a.Instance = inst.(*Instance)
	a.now = func() time.Time { return testNow }
	t.Cleanup(func() { _ = a.Close(context.Background()) })
	return a
}

// run starts Run of a on its own goroutine, like rig.run.
func (a *attachment) run(t *testing.T, sink adapter.Sink) (result <-chan error, stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	ch := make(chan error, 1)
	fin := make(chan struct{})
	go func() {
		ch <- a.Run(ctx, sink)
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

// ends waits until the client has seen w end.
func ends(t *testing.T, w *wire) {
	t.Helper()
	select {
	case <-w.done:
	case <-time.After(5 * time.Second):
		t.Fatal("the client never saw the connection end")
	}
}

func closed(c <-chan struct{}) bool {
	select {
	case <-c:
		return true
	default:
		return false
	}
}

func TestOpenSessionDoesNoIO(t *testing.T) {
	r := newSharedRig(t)
	a := r.attach(t, passwordHost(""))
	st, err := a.Capabilities(context.Background())
	if err != nil || len(st) != 1 || !st[0].Available {
		t.Fatalf("Capabilities = %+v, %v", st, err)
	}
	time.Sleep(50 * time.Millisecond)
	if n := r.srv.connections(); n != 0 {
		t.Errorf("%d connections after OpenSession, Attach and Capabilities, want none", n)
	}
	if closed(r.sess.Done()) {
		t.Error("Done closed on a session that never dialled")
	}
}

func TestOpenSessionRefusesWhatOpenRefuses(t *testing.T) {
	f := NewFactory()
	ch := model.Channel{Ref: testChannel, Type: Type, Configuration: model.Extension{Name: ConfigSchema, Version: ConfigVersion}}
	if _, err := f.OpenSession(context.Background(), ch); !model.IsCode(err, model.Validation) {
		t.Errorf("OpenSession of an empty configuration = %v, want validation", err)
	}
	ch.Type = "other.chat"
	if _, err := f.OpenSession(context.Background(), ch); !model.IsCode(err, model.Validation) {
		t.Errorf("OpenSession of another type = %v, want validation", err)
	}
}

func TestReceiverAndOutboundInstanceShareOneConnection(t *testing.T) {
	r := newSharedRig(t)
	recv, out := r.attach(t, passwordHost("")), r.attach(t, passwordHost(""))
	sink := &sinkRecorder{}
	recv.run(t, sink)
	waitFor(t, "the channels to be joined", func() bool { return r.srv.joined("#room", "#other") })

	wr, err := recv.wire(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	wo, err := out.wire(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if wr != wo {
		t.Error("the outbound instance got another connection than the receiver's")
	}
	if n := r.srv.connections(); n != 1 {
		t.Errorf("%d connections, want one shared", n)
	}
}

func TestFirstOperationDialsWithTheCallersCredentials(t *testing.T) {
	r := newSharedRig(t)
	creds := passwordHost("")
	outbound := r.attach(t, creds)
	if _, err := outbound.wire(context.Background()); err != nil {
		t.Fatal(err)
	}
	if reqs := creds.requests(); len(reqs) == 0 || reqs[0].Purpose != CredentialPurposeSASL {
		t.Errorf("credential requests = %+v, want the dialling instance's SASL one", reqs)
	}
	if n := r.srv.connections(); n != 1 {
		t.Errorf("%d connections, want 1", n)
	}
}

func TestRedialUsesTheCredentialsOfWhoeverNeedsTheConnection(t *testing.T) {
	r := newSharedRig(t)
	first, second := passwordHost(""), passwordHost("")
	a, b := r.attach(t, first), r.attach(t, second)
	w, err := a.wire(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	before := len(first.requests())
	waitFor(t, "the first join", func() bool { return r.srv.joined("#room", "#other") })
	r.srv.dropAll()
	ends(t, w)
	if _, err := b.wire(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(second.requests()) == 0 {
		t.Error("the redial did not use the credentials of the instance that needed it")
	}
	if got := len(first.requests()); got != before {
		t.Errorf("the first instance's credentials were resolved again (%d -> %d)", before, got)
	}
	waitFor(t, "the channels to be joined again", func() bool { return r.srv.count("JOIN #room") == 2 && r.srv.count("JOIN #other") == 2 })
}

func TestClosingAnAttachmentReleasesOnceAndKeepsTheConnection(t *testing.T) {
	r := newSharedRig(t)
	a := r.attach(t, passwordHost(""))
	if _, err := a.wire(context.Background()); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if err := a.Close(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if n := a.released.Load(); n != 1 {
		t.Errorf("release called %d times, want once", n)
	}
	time.Sleep(100 * time.Millisecond)
	if n := r.srv.open(); n != 1 {
		t.Errorf("%d connections open after detaching, want the one kept", n)
	}
	if r.srv.sent("QUIT") {
		t.Error("detaching sent a QUIT")
	}
	if _, err := a.wire(context.Background()); !model.IsCode(err, model.Unavailable) {
		t.Errorf("a closed instance's wire = %v, want unavailable", err)
	}
}

func TestEndingRunLeavesTheConnectionAndANewRunReusesIt(t *testing.T) {
	r := newSharedRig(t)
	a := r.attach(t, passwordHost(""))
	sink := &sinkRecorder{}
	_, stop := a.run(t, sink)
	waitFor(t, "the channels to be joined", func() bool { return r.srv.joined("#room") })
	stop()
	time.Sleep(100 * time.Millisecond)
	if r.srv.sent("QUIT") || r.srv.open() != 1 {
		t.Fatalf("Run ending closed the shared connection (open %d)", r.srv.open())
	}

	b := r.attach(t, passwordHost(""))
	var l link
	b.ReportReceiver(l.report)
	b.run(t, sink)
	waitFor(t, "the link", func() bool { return reflect.DeepEqual(l.seen(), []bool{true}) })
	r.srv.push(privmsg("#room", "m1", "alice", "alice", "again"))
	waitFor(t, "the message over the kept connection", func() bool { return len(sink.ingresses()) == 1 })
	if n, j := r.srv.connections(), r.srv.count("JOIN #room"); n != 1 || j != 1 {
		t.Errorf("%d connections, %d joins of #room, want the first connection reused", n, j)
	}
}

func TestSessionCloseQuitsTheConnectionAndRefusesWork(t *testing.T) {
	r := newSharedRig(t)
	a := r.attach(t, passwordHost(""))
	if _, err := a.wire(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := r.sess.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !r.srv.sent("QUIT") {
		t.Error("Close sent no QUIT")
	}
	waitFor(t, "the connection to close", func() bool { return r.srv.open() == 0 })
	if _, err := a.wire(context.Background()); !model.IsCode(err, model.Unavailable) {
		t.Errorf("wire after Close = %v, want unavailable", err)
	}
	if err := r.sess.Close(context.Background()); err != nil {
		t.Errorf("second Close = %v", err)
	}
}

func TestDroppedConnectionIsRedialledOnDemand(t *testing.T) {
	r := newSharedRig(t)
	a := r.attach(t, passwordHost(""))
	w, err := a.wire(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the first join", func() bool { return r.srv.joined("#room", "#other") })
	r.srv.dropAll()
	ends(t, w)
	if closed(r.sess.Done()) {
		t.Fatal("a dropped connection is down, not dead: Done closed")
	}
	if _, err := a.wire(context.Background()); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "every channel joined on the new connection", func() bool {
		return r.srv.connections() == 2 && r.srv.count("JOIN #room") == 2 && r.srv.count("JOIN #other") == 2
	})
}

func TestConcurrentUsersShareOneDial(t *testing.T) {
	r := newSharedRig(t)
	var wg sync.WaitGroup
	ws := make([]*wire, 8)
	for i := range ws {
		a := r.attach(t, passwordHost(""))
		wg.Go(func() {
			w, err := a.wire(context.Background())
			if err != nil {
				t.Error(err)
			}
			ws[i] = w
		})
	}
	wg.Wait()
	for _, w := range ws {
		if w != ws[0] {
			t.Fatal("concurrent users got different connections")
		}
	}
	if n := r.srv.connections(); n != 1 {
		t.Errorf("%d connections for 8 concurrent users, want 1", n)
	}
}

func TestDoneFiresOnTheFinalConditions(t *testing.T) {
	cases := []struct {
		name string
		set  func(*fakeServer)
		want model.ErrorCode
	}{
		{"SASL refused", func(s *fakeServer) { s.saslFails = true }, model.Unauthorized},
		{"banned", func(s *fakeServer) { s.banned = true }, model.Disabled},
		{"no message-tags", func(s *fakeServer) { s.tags = false }, model.Disabled},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := newSharedRig(t)
			r.srv.set(c.set)
			a := r.attach(t, passwordHost(""))
			_, err := a.wire(context.Background())
			if !model.IsCode(err, c.want) {
				t.Fatalf("wire = %v, want %s", err, c.want)
			}
			select {
			case <-r.sess.Done():
			case <-time.After(2 * time.Second):
				t.Fatal("Done not closed")
			}
			n := r.srv.connections()
			if _, err := a.wire(context.Background()); !model.IsCode(err, c.want) {
				t.Errorf("wire on a dead session = %v, want %s", err, c.want)
			}
			if got := r.srv.connections(); got != n {
				t.Errorf("a dead session dialled again (%d -> %d)", n, got)
			}
		})
	}
}

func TestBanAfterRegistrationEndsTheSession(t *testing.T) {
	r := newSharedRig(t)
	a := r.attach(t, passwordHost(""))
	if _, err := a.wire(context.Background()); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the channels to be joined", func() bool { return r.srv.joined("#room", "#other") })
	r.srv.push("ERROR :Closing Link: desk[127.0.0.1] (K-lined: spam)")
	r.srv.drop()
	select {
	case <-r.sess.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("Done not closed after a ban")
	}
	if _, err := a.wire(context.Background()); !model.IsCode(err, model.Disabled) {
		t.Errorf("wire = %v, want disabled", err)
	}
}

func TestRefusedCredentialIsTheCallsErrorNotTheSessions(t *testing.T) {
	r := newSharedRig(t)
	bad := &credHost{resolve: func(ports.CredentialRequest) (ports.Credential, error) {
		return nil, model.NewError(model.Unauthorized, "consent revoked")
	}}
	a, b := r.attach(t, bad), r.attach(t, passwordHost(""))
	if _, err := a.wire(context.Background()); !model.IsCode(err, model.Unauthorized) {
		t.Fatalf("wire = %v, want the credential error", err)
	}
	if closed(r.sess.Done()) {
		t.Error("a refused credential killed the session")
	}
	if _, err := b.wire(context.Background()); err != nil {
		t.Errorf("a good credential after a refused one: %v", err)
	}
}

func TestNickCollisionFallsBackToASuffixedNick(t *testing.T) {
	r := newSharedRig(t)
	r.srv.set(func(s *fakeServer) { s.taken = map[string]bool{testNick: true} })
	a := r.attach(t, passwordHost(""))
	sink := &sinkRecorder{}
	a.run(t, sink)
	waitFor(t, "the channels to be joined", func() bool { return r.srv.joined("#room") })
	r.srv.mu.Lock()
	nick := r.srv.nick
	r.srv.mu.Unlock()
	if nick == testNick || !strings.HasPrefix(nick, testNick+"_") {
		t.Fatalf("registered as %q, want %q with a suffix", nick, testNick)
	}
	w, err := a.wire(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got := w.network().nick; got != nick {
		t.Errorf("the connection's nick = %q, want %q", got, nick)
	}
	// A private message to the suffixed nick is received: it is the
	// connection's own nick.
	r.srv.push(privmsg(nick, "p1", "alice", "alice", "psst"))
	waitFor(t, "the private message", func() bool { return len(sink.ingresses()) == 1 })
}

func TestSendAndSendLabeled(t *testing.T) {
	r := newSharedRig(t)
	r.srv.set(func(s *fakeServer) {
		s.onLine = func(s *fakeServer, write func(string), msg ircmsg.Message) {
			switch {
			case msg.Command == "PRIVMSG" && lastParam(msg) == "hello":
				// echo-message: the sender's own line, with its label.
				write("@label=" + labelOf(msg) + ";msgid=e1 :desk!~u@h.irc PRIVMSG #room :hello")
			case msg.Command == "CHATHISTORY":
				write("@label=" + labelOf(msg) + " :ergo.test BATCH +h1 chathistory #room")
				write("@batch=h1;msgid=h-a :alice!~u@h.irc PRIVMSG #room :one")
				write("@batch=h1;msgid=h-b :alice!~u@h.irc PRIVMSG #room :two")
				write(":ergo.test BATCH -h1")
			}
		}
	})
	a := r.attach(t, passwordHost(""))
	ctx := context.Background()

	got, err := a.sendLabeled(ctx, nil, "PRIVMSG", "#room", "hello")
	if err != nil || len(got) != 1 || got[0].Command != "PRIVMSG" || lastParam(got[0]) != "hello" {
		t.Fatalf("sendLabeled(PRIVMSG) = %v, %v, want the echoed line", got, err)
	}
	if _, v := got[0].GetTag("msgid"); v != "e1" {
		t.Errorf("answer msgid = %q", v)
	}

	got, err = a.sendLabeled(ctx, nil, "CHATHISTORY", "LATEST", "#room", "*", "10")
	if err != nil || len(got) != 2 || lastParam(got[0]) != "one" || lastParam(got[1]) != "two" {
		t.Fatalf("sendLabeled(CHATHISTORY) = %v, %v, want the batch flattened in order", got, err)
	}

	if err := a.send(ctx, map[string]string{"+draft/reply": "e1"}, "PRIVMSG", "#room", "plain"); err != nil {
		t.Fatalf("send: %v", err)
	}
	waitFor(t, "the line with its tag", func() bool { return r.srv.sent("+draft/reply=e1 PRIVMSG #room plain") })
	if r.srv.count("label=") != 2 {
		t.Errorf("%d labeled lines, want only the two sendLabeled ones", r.srv.count("label="))
	}
}

func labelOf(msg ircmsg.Message) string {
	_, l := msg.GetTag("label")
	return l
}

func TestSendLabeledAnswerLostIsOutcomeUnknown(t *testing.T) {
	r := newSharedRig(t)
	a := r.attach(t, passwordHost(""))
	// A server that never answers: the wait ends at the label timeout.
	if _, err := a.sendLabeled(context.Background(), nil, "PING", "x"); !errors.Is(err, errAnswerLost) {
		t.Errorf("silent server: sendLabeled = %v, want answer lost", err)
	}
	// A connection that ends while the answer is awaited.
	b := r.attach(t, passwordHost(""))
	r.srv.set(func(s *fakeServer) {
		s.onLine = func(s *fakeServer, _ func(string), msg ircmsg.Message) {
			if msg.Command == "PRIVMSG" {
				s.drop()
			}
		}
	})
	start := time.Now()
	_, err := b.sendLabeled(context.Background(), nil, "PRIVMSG", "#room", "bye")
	if !errors.Is(err, errAnswerLost) {
		t.Errorf("dropped connection: sendLabeled = %v, want answer lost", err)
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Errorf("took %s to notice the connection ended", d)
	}
	if model.CodeOf(errAnswerLost) != model.OutcomeUnknown {
		t.Error("answer lost is not outcome unknown")
	}
}

func TestSendOnAConnectionThatEndedWritesNothing(t *testing.T) {
	r := newSharedRig(t)
	a := r.attach(t, passwordHost(""))
	w, err := a.wire(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	r.srv.dropAll()
	<-w.done
	if err := w.send(context.Background(), nil, "PRIVMSG", "#room", "x"); !errors.Is(err, errNotWritten) {
		t.Errorf("send on a dead connection = %v, want not written", err)
	}
	if _, err := w.sendLabeled(context.Background(), nil, "PRIVMSG", "#room", "x"); !errors.Is(err, errNotWritten) {
		t.Errorf("sendLabeled on a dead connection = %v, want not written", err)
	}
	if model.CodeOf(errNotWritten).DefaultRetry() != model.RetrySameOperation {
		t.Error("a line not written is not retryable")
	}
}

func TestSubscribeSurvivesReconnectsAndCancels(t *testing.T) {
	r := newSharedRig(t)
	a := r.attach(t, passwordHost(""))
	var mu sync.Mutex
	var texts []string
	cancel := a.subscribe("PRIVMSG", func(m ircmsg.Message) {
		mu.Lock()
		texts = append(texts, lastParam(m))
		mu.Unlock()
	})
	seen := func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), texts...)
	}
	w, err := a.wire(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	r.srv.push(privmsg("#room", "m1", "alice", "alice", "one"))
	waitFor(t, "the first line", func() bool { return len(seen()) == 1 })

	r.srv.dropAll()
	ends(t, w)
	if _, err := a.wire(context.Background()); err != nil {
		t.Fatal(err)
	}
	r.srv.push(privmsg("#room", "m2", "alice", "alice", "two"))
	waitFor(t, "the line after the redial", func() bool { return len(seen()) == 2 })

	cancel()
	cancel()
	r.srv.push(privmsg("#room", "m3", "alice", "alice", "three"))
	r.srv.push(privmsg("#room", "m4", "alice", "alice", "four"))
	time.Sleep(100 * time.Millisecond)
	if got := seen(); !reflect.DeepEqual(got, []string{"one", "two"}) {
		t.Errorf("lines = %v, want none after cancel", got)
	}
}

func TestSubscribeBatchGetsTheFlattenedBatch(t *testing.T) {
	r := newSharedRig(t)
	a := r.attach(t, passwordHost(""))
	got := make(chan []ircmsg.Message, 1)
	a.subscribeBatch("chathistory", func(ms []ircmsg.Message) { got <- ms })
	if _, err := a.wire(context.Background()); err != nil {
		t.Fatal(err)
	}
	r.srv.push(":ergo.test BATCH +h2 chathistory #room")
	r.srv.push("@batch=h2;msgid=a :alice!~u@h.irc PRIVMSG #room :one")
	r.srv.push(":ergo.test BATCH -h2")
	select {
	case ms := <-got:
		if len(ms) != 1 || lastParam(ms[0]) != "one" {
			t.Errorf("batch = %v", ms)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("no batch")
	}
}

func TestSendLabeledWithoutLabeledResponseCollectsAWindow(t *testing.T) {
	r := newSharedRig(t)
	r.srv.set(func(s *fakeServer) {
		s.ackCaps = map[string]bool{"sasl": true, "message-tags": true}
		s.onLine = func(s *fakeServer, write func(string), msg ircmsg.Message) {
			if msg.Command == "PRIVMSG" {
				write(":desk!~u@h.irc PRIVMSG #room :" + lastParam(msg))
			}
		}
	})
	a := r.attach(t, passwordHost(""))
	w, err := a.wire(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if w.labeled() {
		t.Fatal("the server granted labeled-response")
	}
	got, err := a.sendLabeled(context.Background(), nil, "PRIVMSG", "#room", "hi")
	if err != nil || len(got) == 0 {
		t.Fatalf("sendLabeled = %v, %v, want the lines of the window", got, err)
	}
}

func TestOpenedInstanceOwnsItsConnection(t *testing.T) {
	r := newRig(t)
	r.run(t)
	waitFor(t, "the channels to be joined", func() bool { return r.srv.joined("#room") })
	if err := r.x.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the private connection to close", func() bool { return r.srv.sent("QUIT") })
}
