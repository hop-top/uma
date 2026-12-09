package engine_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"hop.top/uma/adapter"
	"hop.top/uma/internal/engine"
	"hop.top/uma/internal/enginetest"
	"hop.top/uma/model"
)

func sessionChannel(rev model.Revision) model.Channel {
	return model.Channel{
		Ref:  model.ChannelRef{Tenant: enginetest.TenantA, ID: enginetest.ChanOne},
		Type: enginetest.OutKey, CredentialRef: enginetest.CredRef, Revision: rev,
	}
}

func sessionEngine(t *testing.T, mod func(*engine.Config)) (*engine.Engine, *enginetest.SessionFactory) {
	t.Helper()
	sf := enginetest.NewSessionFactory(&enginetest.OutFactory{})
	cfg := enginetest.ValidConfig()
	cfg.Adapters = []adapter.Factory{sf}
	if mod != nil {
		mod(&cfg)
	}
	e := enginetest.MustNew(t, cfg)
	t.Cleanup(func() { _ = e.Close(context.Background()) })
	return e, sf
}

func attach(t *testing.T, e *engine.Engine, sf *enginetest.SessionFactory, ch model.Channel) adapter.Instance {
	t.Helper()
	inst, err := e.AttachSession(t.Context(), sf, ch, adapter.Dependencies{})
	if err != nil {
		t.Fatalf("AttachSession: %v", err)
	}
	return inst
}

func detach(t *testing.T, inst adapter.Instance) {
	t.Helper()
	if err := inst.Close(t.Context()); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

// eventually polls cond: sessions close on their own goroutines.
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(2 * time.Millisecond) {
		if cond() {
			return
		}
	}
	t.Fatalf("timed out waiting for %s", what)
}

// Uses of one channel share one session; detaching leaves the connection up.
func TestSessionIsSharedAndDetachKeepsTheConnection(t *testing.T) {
	e, sf := sessionEngine(t, nil)
	ch := sessionChannel("r1")
	a, b := attach(t, e, sf, ch), attach(t, e, sf, ch)
	if n := len(sf.Sessions()); n != 1 {
		t.Fatalf("sessions = %d, want 1", n)
	}
	if sf.Attached() != 2 || sf.Connections() != 1 || sf.Dials() != 1 {
		t.Fatalf("attached=%d connections=%d dials=%d, want 2/1/1", sf.Attached(), sf.Connections(), sf.Dials())
	}
	detach(t, a)
	detach(t, b)
	detach(t, b) // a second Close detaches nothing more
	s := sf.Sessions()[0]
	if sf.Attached() != 0 || !s.Up() || s.Closed() != 0 {
		t.Fatalf("attached=%d up=%v closed=%d, want a live idle session", sf.Attached(), s.Up(), s.Closed())
	}
	c := attach(t, e, sf, ch)
	defer detach(t, c)
	if len(sf.Sessions()) != 1 || sf.Dials() != 1 {
		t.Fatalf("sessions=%d dials=%d, want the idle session reused", len(sf.Sessions()), sf.Dials())
	}
}

// Channels do not share sessions.
func TestSessionsAreKeyedByChannel(t *testing.T) {
	e, sf := sessionEngine(t, nil)
	other := sessionChannel("r1")
	other.Ref.ID = enginetest.ChanTwo
	a, b := attach(t, e, sf, sessionChannel("r1")), attach(t, e, sf, other)
	defer detach(t, a)
	defer detach(t, b)
	if n := len(sf.Sessions()); n != 2 {
		t.Fatalf("sessions = %d, want one per channel", n)
	}
}

// Concurrent first uses open one session.
func TestSessionConcurrentFirstUseOpensOne(t *testing.T) {
	e, sf := sessionEngine(t, nil)
	ch := sessionChannel("r1")
	var wg sync.WaitGroup
	insts := make([]adapter.Instance, 24)
	for i := range insts {
		wg.Add(1)
		go func() {
			defer wg.Done()
			inst, err := e.AttachSession(t.Context(), sf, ch, adapter.Dependencies{})
			if err != nil {
				t.Errorf("AttachSession: %v", err)
				return
			}
			insts[i] = inst
		}()
	}
	wg.Wait()
	if n := len(sf.Sessions()); n != 1 || sf.Dials() != 1 {
		t.Fatalf("sessions=%d dials=%d, want 1/1", n, sf.Dials())
	}
	for _, inst := range insts {
		if inst != nil {
			detach(t, inst)
		}
	}
	if sf.Attached() != 0 {
		t.Fatalf("attached = %d after every detach", sf.Attached())
	}
}

// An unattached session closes after the idle period, and the next use opens
// another.
func TestSessionClosesAfterIdle(t *testing.T) {
	e, sf := sessionEngine(t, func(c *engine.Config) { c.SessionIdle = 20 * time.Millisecond })
	ch := sessionChannel("r1")
	detach(t, attach(t, e, sf, ch))
	s := sf.Sessions()[0]
	eventually(t, "the idle session to close", func() bool { return s.Closed() == 1 })
	if s.Up() {
		t.Fatal("closed session still connected")
	}
	inst := attach(t, e, sf, ch)
	defer detach(t, inst)
	if len(sf.Sessions()) != 2 {
		t.Fatalf("sessions = %d, want a new one after the idle close", len(sf.Sessions()))
	}
}

// An attachment ends the idle period: the session survives past the time it
// would have expired, and the period starts again at the last detach.
func TestSessionAttachmentEndsTheIdlePeriod(t *testing.T) {
	e, sf := sessionEngine(t, func(c *engine.Config) { c.SessionIdle = 60 * time.Millisecond })
	ch := sessionChannel("r1")
	detach(t, attach(t, e, sf, ch))
	again := attach(t, e, sf, ch)
	time.Sleep(200 * time.Millisecond)
	s := sf.Sessions()[0]
	if s.Closed() != 0 || len(sf.Sessions()) != 1 {
		t.Fatalf("closed=%d sessions=%d, want the attached session untouched", s.Closed(), len(sf.Sessions()))
	}
	detach(t, again)
	eventually(t, "the idle period to run again from the last detach", func() bool { return s.Closed() == 1 })
}

// A session with an attachment left is not idle.
func TestSessionAttachedSessionDoesNotIdleOut(t *testing.T) {
	e, sf := sessionEngine(t, func(c *engine.Config) { c.SessionIdle = 20 * time.Millisecond })
	ch := sessionChannel("r1")
	a, b := attach(t, e, sf, ch), attach(t, e, sf, ch)
	detach(t, a)
	time.Sleep(120 * time.Millisecond)
	s := sf.Sessions()[0]
	if s.Closed() != 0 {
		t.Fatal("session with an attachment live idled out")
	}
	detach(t, b)
	eventually(t, "the session to idle out after the last detach", func() bool { return s.Closed() == 1 })
}

// A session that reports itself dead is dropped: the next use opens a new
// one, and the dead one closes once its last attachment ends.
func TestSessionDoneEvictsAndClosesAfterLastDetach(t *testing.T) {
	e, sf := sessionEngine(t, nil)
	ch := sessionChannel("r1")
	held := attach(t, e, sf, ch)
	dead := sf.Sessions()[0]
	dead.Kill()
	var next adapter.Instance
	eventually(t, "a new session after the old one died", func() bool {
		inst, err := e.AttachSession(t.Context(), sf, ch, adapter.Dependencies{})
		if err != nil {
			return false // the dead session, not yet dropped
		}
		if len(sf.Sessions()) == 2 {
			next = inst
			return true
		}
		detach(t, inst)
		return false
	})
	if dead.Closed() != 0 {
		t.Fatal("dead session closed with an attachment live")
	}
	detach(t, held)
	eventually(t, "the dead session to close", func() bool { return dead.Closed() == 1 })
	detach(t, next)
	if live := sf.Sessions()[1]; live.Closed() != 0 || !live.Up() {
		t.Fatalf("the new session closed=%d up=%v, want live", live.Closed(), live.Up())
	}
}

// A new channel revision replaces the session; the old one closes when its
// last attachment ends, not before.
func TestSessionRevisionChangeReplacesSession(t *testing.T) {
	e, sf := sessionEngine(t, nil)
	old := attach(t, e, sf, sessionChannel("r1"))
	fresh := attach(t, e, sf, sessionChannel("r2"))
	ss := sf.Sessions()
	if len(ss) != 2 || ss[0].Channel().Revision != "r1" || ss[1].Channel().Revision != "r2" {
		t.Fatalf("sessions = %d, want one per revision", len(ss))
	}
	if ss[0].Closed() != 0 {
		t.Fatal("replaced session closed with an attachment live")
	}
	detach(t, old)
	eventually(t, "the replaced session to close", func() bool { return ss[0].Closed() == 1 })
	detach(t, fresh)
	if ss[1].Closed() != 0 {
		t.Fatal("current session closed")
	}
	again := attach(t, e, sf, sessionChannel("r2"))
	defer detach(t, again)
	if len(sf.Sessions()) != 2 {
		t.Fatalf("sessions = %d, want the current revision's session reused", len(sf.Sessions()))
	}
}

// Close closes idle sessions at once, lets attached ones finish and closes
// them with the last attachment, and refuses new attachments.
func TestSessionCloseOrder(t *testing.T) {
	e, sf := sessionEngine(t, nil)
	idleCh := sessionChannel("r1")
	idleCh.Ref.ID = enginetest.ChanTwo
	detach(t, attach(t, e, sf, idleCh))
	held := attach(t, e, sf, sessionChannel("r1"))
	idle, busy := sf.Sessions()[0], sf.Sessions()[1]
	if err := e.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	if idle.Closed() != 1 {
		t.Fatalf("idle session closed %d times at engine close, want 1", idle.Closed())
	}
	if busy.Closed() != 0 {
		t.Fatal("attached session closed under its user")
	}
	_, err := e.AttachSession(t.Context(), sf, sessionChannel("r1"), adapter.Dependencies{})
	enginetest.RequireCode(t, err, model.Unavailable, "engine closed")
	detach(t, held)
	if busy.Closed() != 1 || idle.Closed() != 1 {
		t.Fatalf("closed idle=%d busy=%d, want each once after the last detach", idle.Closed(), busy.Closed())
	}
}

// A failed attach holds no reference, and a failed OpenSession no session.
func TestSessionFailedAttachReleases(t *testing.T) {
	e, sf := sessionEngine(t, nil)
	ch := sessionChannel("r1")
	detach(t, attach(t, e, sf, ch))
	s := sf.Sessions()[0]
	s.Drop()
	s.FailDial(model.NewError(model.Unavailable, "dial refused"))
	_, err := e.AttachSession(t.Context(), sf, ch, adapter.Dependencies{})
	enginetest.RequireCode(t, err, model.Unavailable, "dial refused")
	if sf.Attached() != 0 {
		t.Fatalf("attached = %d after a failed attach", sf.Attached())
	}
	s.FailDial(nil)
	inst := attach(t, e, sf, ch)
	defer detach(t, inst)
	if len(sf.Sessions()) != 1 || !s.Up() || s.Dials() != 2 {
		t.Fatalf("sessions=%d up=%v dials=%d, want the session redialled", len(sf.Sessions()), s.Up(), s.Dials())
	}

	failing := enginetest.NewSessionFactory(&enginetest.OutFactory{})
	failing.FailOpenSession(model.NewError(model.Unavailable, "no session"))
	_, err = e.AttachSession(t.Context(), failing, sessionChannel("r9"), adapter.Dependencies{})
	enginetest.RequireCode(t, err, model.Unavailable, "no session")
	failing.FailOpenSession(nil)
	again, err := e.AttachSession(t.Context(), failing, sessionChannel("r9"), adapter.Dependencies{})
	if err != nil {
		t.Fatalf("attach after a failed open: %v", err)
	}
	detach(t, again)
	if len(failing.Sessions()) != 1 {
		t.Fatalf("sessions = %d, want one after the retry", len(failing.Sessions()))
	}
}

func TestNewSessionIdle(t *testing.T) {
	cfg := enginetest.ValidConfig()
	cfg.SessionIdle = -1
	_, err := engine.New(cfg)
	enginetest.RequireCode(t, err, model.Validation, "Config.SessionIdle: must not be negative")

	cfg.SessionIdle = 0
	if got := enginetest.MustNew(t, cfg).SessionIdle(); got != engine.DefaultSessionIdle {
		t.Fatalf("zero idle = %v, want the default %v", got, engine.DefaultSessionIdle)
	}
	cfg.SessionIdle = time.Second
	if got := enginetest.MustNew(t, cfg).SessionIdle(); got != time.Second {
		t.Fatalf("idle = %v, want 1s", got)
	}
}
