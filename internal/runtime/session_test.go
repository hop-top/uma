package runtime_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"hop.top/uma/internal/engine"
	"hop.top/uma/internal/enginetest"
	"hop.top/uma/internal/runtime"
	"hop.top/uma/model"
	"hop.top/uma/store"
)

func sessionEventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(2 * time.Millisecond) {
		if cond() {
			return
		}
	}
	t.Fatalf("timed out waiting for %s", what)
}

// startReceive runs Receive of the rig's channel until the test ends or stop
// is called, and returns stop and the call's result channel.
func startReceive(t *testing.T, r *enginetest.Rig) (stop func(), done <-chan error) {
	t.Helper()
	ctx, cancel := context.WithCancel(r.Ctx)
	res := make(chan error, 1)
	go func() {
		res <- r.RT.Receive(ctx, runtime.Call{Principal: enginetest.PrincipalA(), Call: model.Call{Correlation: "rx"}}, r.Ch.Ref, runtime.ReceiveOptions{})
	}()
	t.Cleanup(cancel)
	return cancel, res
}

// A receiver and the sends of its channel share one connection: one session,
// one dial, and the adapter's Open is never called.
func TestSessionIsSharedByReceiveAndSend(t *testing.T) {
	r, sf := enginetest.NewSessionRig(t, withReconciler)
	stop, done := startReceive(t, r)
	sessionEventually(t, "the receiver to run", func() bool {
		ss := sf.Sessions()
		return len(ss) == 1 && ss[0].Runs() == 1
	})
	a := r.Reply("op-1", "hello")
	if n := r.Step("w"); n != 1 {
		t.Fatalf("executed %d items, want 1", n)
	}
	requireState(t, r.Op(a.Operation.Ref), model.ProviderAccepted, "")
	if got := len(sf.Sessions()); got != 1 || sf.Dials() != 1 || sf.Connections() != 1 {
		t.Fatalf("sessions=%d dials=%d connections=%d, want 1/1/1", got, sf.Dials(), sf.Connections())
	}
	if sf.Attached() != 1 {
		t.Fatalf("attached = %d, want only the receiver", sf.Attached())
	}
	if r.F.Opens != 0 {
		t.Fatalf("Open called %d times, want none for a session factory", r.F.Opens)
	}
	stop()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("Receive = %v, want cancellation", err)
	}
	// The connection outlives the receiver; a later send reuses it.
	if sf.Attached() != 0 || sf.Connections() != 1 {
		t.Fatalf("attached=%d connections=%d after Receive, want an idle live session", sf.Attached(), sf.Connections())
	}
	r.Reply("op-2", "again")
	r.Step("w")
	if sf.Dials() != 1 || len(r.F.ProviderSends()) != 2 {
		t.Fatalf("dials=%d sends=%d, want the connection reused for the second send", sf.Dials(), len(r.F.ProviderSends()))
	}
	if err := r.E.Close(r.Ctx); err != nil {
		t.Fatal(err)
	}
	if sf.Connections() != 0 || sf.Sessions()[0].Closed() != 1 {
		t.Fatalf("connections=%d closed=%d after engine close, want the session closed", sf.Connections(), sf.Sessions()[0].Closed())
	}
}

// A channel with no receiver still sends: the first send opens the session,
// and it closes after the idle period.
func TestSessionSendOnlyOpensAndIdlesOut(t *testing.T) {
	r, sf := enginetest.NewSessionRig(t, func(c *engine.Config, _ *enginetest.OutFactory) { c.SessionIdle = 40 * time.Millisecond })
	a := r.Reply("op-1", "hello")
	r.Step("w")
	requireState(t, r.Op(a.Operation.Ref), model.ProviderAccepted, "")
	if sf.Attached() != 0 {
		t.Fatalf("attached = %d after the send", sf.Attached())
	}
	s := sf.Sessions()[0]
	sessionEventually(t, "the idle session to close", func() bool { return s.Closed() == 1 })
	if sf.Connections() != 0 {
		t.Fatalf("connections = %d after idle close", sf.Connections())
	}
	r.Reply("op-2", "later")
	r.Step("w")
	if len(sf.Sessions()) != 2 || sf.Dials() != 2 {
		t.Fatalf("sessions=%d dials=%d, want a second session for the later send", len(sf.Sessions()), sf.Dials())
	}
}

// A second Receive of a channel is refused by the lease and opens nothing.
func TestSessionReceiveConflictOpensNoSecondSession(t *testing.T) {
	r, sf := enginetest.NewSessionRig(t)
	startReceive(t, r)
	sessionEventually(t, "the receiver to run", func() bool {
		ss := sf.Sessions()
		return len(ss) == 1 && ss[0].Runs() == 1
	})
	err := r.RT.Receive(r.Ctx, runtime.Call{Principal: enginetest.PrincipalA(), Call: model.Call{Correlation: "rx2"}}, r.Ch.Ref, runtime.ReceiveOptions{})
	requireCode(t, err, model.Conflict, "")
	if len(sf.Sessions()) != 1 || sf.Dials() != 1 || sf.Attached() != 1 {
		t.Fatalf("sessions=%d dials=%d attached=%d, want the first receiver's alone", len(sf.Sessions()), sf.Dials(), sf.Attached())
	}
}

// The connection is down when the send starts and cannot be redialled: the
// provider saw nothing, the failure is retryable and the operation applies
// once when the connection is back.
func TestSessionDownBeforeWriteIsRetriedOnce(t *testing.T) {
	r, sf := enginetest.NewSessionRig(t)
	r.Reply("op-1", "first")
	r.Step("w")
	s := sf.Sessions()[0]
	s.Drop()
	s.FailDial(model.NewError(model.Unavailable, "dial refused"))
	b := r.Reply("op-2", "second")
	r.Step("w")
	requireState(t, r.Op(b.Operation.Ref), model.RetryPending, model.Unavailable)
	if n := len(r.F.ProviderSends()); n != 1 {
		t.Fatalf("provider sends = %d, want the first only: nothing was written", n)
	}
	s.FailDial(nil)
	r.Clock.Advance(time.Hour)
	r.Step("w")
	requireState(t, r.Op(b.Operation.Ref), model.ProviderAccepted, "")
	if n := len(r.F.ProviderSends()); n != 2 {
		t.Fatalf("provider sends = %d, want each operation applied once", n)
	}
	if len(sf.Sessions()) != 1 || s.Dials() != 2 {
		t.Fatalf("sessions=%d dials=%d, want one session redialled once", len(sf.Sessions()), s.Dials())
	}
}

// The connection is lost after the line was written: the answer is unknown,
// and reconcile runs over the same session, redialled, before any resend.
func TestSessionLostAfterWriteIsReconciledOverTheSession(t *testing.T) {
	r, sf := enginetest.NewSessionRig(t, withReconciler)
	r.F.Respond(lostAnswer)
	a := r.Reply("op-1", "hello")
	r.Step("w")
	requireState(t, r.Op(a.Operation.Ref), model.Unknown, model.OutcomeUnknown)
	sf.Sessions()[0].Drop()
	r.Step("w")
	requireState(t, r.Op(a.Operation.Ref), model.ProviderAccepted, "")
	if got := r.F.Calls(); len(got) != 2 || got[0] != "send" || got[1] != "reconcile" {
		t.Fatalf("calls = %v, want one send then one reconcile", got)
	}
	if len(sf.Sessions()) != 1 || sf.Dials() != 2 {
		t.Fatalf("sessions=%d dials=%d, want the one session redialled for the reconcile", len(sf.Sessions()), sf.Dials())
	}
}

// A changed channel revision gets a new session; the old one closes.
func TestSessionChannelRevisionOpensNewSession(t *testing.T) {
	r, sf := enginetest.NewSessionRig(t)
	r.Reply("op-1", "first")
	r.Step("w")
	next := r.Ch
	next.Revision = "ch1b"
	err := r.E.Store().Transact(r.Ctx, enginetest.TenantA, func(tx store.Tx) error {
		return tx.PutChannel(r.Ctx, next, r.Ch.Revision)
	})
	if err != nil {
		t.Fatal(err)
	}
	r.Reply("op-2", "second")
	r.Step("w")
	ss := sf.Sessions()
	if len(ss) != 2 || ss[1].Channel().Revision != "ch1b" {
		t.Fatalf("sessions = %d, want a second for the new revision", len(ss))
	}
	sessionEventually(t, "the replaced session to close", func() bool { return ss[0].Closed() == 1 })
	if ss[1].Closed() != 0 || !ss[1].Up() {
		t.Fatal("the current session is not live")
	}
}

// A refused credential is the call's failure and leaves the shared
// connection usable.
func TestSessionRefusedCredentialIsFinalAndKeepsTheSession(t *testing.T) {
	r, sf := enginetest.NewSessionRig(t, withCredentialResolution)
	r.Creds.Revoked = true
	a := r.Reply("op-1", "hello")
	r.Step("w")
	requireState(t, r.Op(a.Operation.Ref), model.Failed, model.Unauthorized)
	if len(r.F.ProviderSends()) != 0 || sf.Connections() != 1 || sf.Attached() != 0 {
		t.Fatalf("sends=%d connections=%d attached=%d, want nothing sent and the session live and detached", len(r.F.ProviderSends()), sf.Connections(), sf.Attached())
	}
	// Restored, the next send uses the same connection.
	r.Creds.Revoked = false
	b := r.Reply("op-2", "again")
	r.Step("w")
	requireState(t, r.Op(b.Operation.Ref), model.ProviderAccepted, "")
	if sf.Dials() != 1 {
		t.Fatalf("dials = %d, want the connection kept across the refusal", sf.Dials())
	}
}
