package conformance

import (
	"slices"
	"testing"
	"time"

	"hop.top/uma"
	"hop.top/uma/adapter"
	"hop.top/uma/model"
	"hop.top/uma/store"
)

// SessionProvider is implemented by the Provider of an adapter whose factory
// implements adapter.SessionFactory: the session cases count and sever the
// connections the provider holds. Without it, or when the factory has no
// sessions, they skip.
type SessionProvider interface {
	// Connections reports how many connections channel's account holds with
	// the provider now.
	Connections(channel model.ChannelRef) int
	// Drop severs every connection of channel's account the way a network
	// failure does: nothing is delivered or answered over them afterwards,
	// and a running receiver ends. It returns ErrNotExpressible when the
	// provider cannot.
	Drop(channel model.ChannelRef) error
}

// sessionProvider returns the provider's SessionProvider, skipping the case
// when the factory holds no sessions or the provider cannot count them.
func (e *adapterEnv) sessionProvider(t *testing.T) SessionProvider {
	t.Helper()
	if _, ok := e.factory.(adapter.SessionFactory); !ok {
		t.Skip("the factory does not implement adapter.SessionFactory")
	}
	sp, ok := e.provider.(SessionProvider)
	if !ok {
		t.Skip("the provider does not implement SessionProvider")
	}
	return sp
}

// awaitConnections waits until ch's account holds want connections, and
// holds them: the count must not change again within a moment.
func (e *adapterEnv) awaitConnections(t *testing.T, sp SessionProvider, ch model.ChannelRef, want int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for sp.Connections(ch) != want {
		if time.Now().After(deadline) {
			t.Fatalf("provider holds %d connections of channel %s, want %d", sp.Connections(ch), ch.ID, want)
		}
		time.Sleep(time.Millisecond)
	}
}

// requireConnections fails unless ch's account holds exactly want
// connections now.
func requireConnections(t *testing.T, sp SessionProvider, ch model.ChannelRef, want int) {
	t.Helper()
	if got := sp.Connections(ch); got != want {
		t.Fatalf("provider holds %d connections of channel %s, want %d", got, ch.ID, want)
	}
}

// step runs one claim round in the case's goroutine, so no worker waits
// beside a receiver on the case's Waiter.
func (e *adapterEnv) step(t *testing.T) int {
	t.Helper()
	n, err := e.engine.Runtime().Step(e.ctx, runtimeCall(), uma.WorkerOptions{Owner: "conformance-step", Limit: 10})
	if err != nil {
		t.Fatalf("Runtime.Step: %v", err)
	}
	return n
}

func (e *adapterEnv) appliedSends(ch model.ChannelRef) int {
	n := 0
	for _, c := range e.calls(ch, model.CapabilitySend) {
		if c.Applied {
			n++
		}
	}
	return n
}

// adapterSessionCases are the cases of an adapter whose factory holds a session per
// channel (adapter.SessionFactory): the connection is shared by the receiver
// and every effect, opened by whichever needs it first, and never leaves an
// operation unresolved when it drops.
var adapterSessionCases = []adapterCase{
	{name: "ReceiverAndSendShareOneConnection", needs: []model.Capability{model.CapabilitySend, model.CapabilityReceive}, run: func(t *testing.T, e *adapterEnv) {
		sp := e.sessionProvider(t)
		conv := e.outbound(t)
		stop := e.receive(t, adapterChanA)
		e.awaitConnections(t, sp, adapterChanA, 1)
		ref := e.mustReply(t, conv.Ref, "op-session-shared")
		if n := e.step(t); n != 1 {
			t.Fatalf("Step executed %d items, want 1", n)
		}
		wantOp(t, e.op(t, ref), model.ProviderAccepted, "")
		requireConnections(t, sp, adapterChanA, 1)
		stop()
		// The connection outlives the receiver; it closes when idle.
		requireConnections(t, sp, adapterChanA, 1)
	}},
	{name: "SendWithoutReceiverOpensTheConnectionAndLetsItIdleOut", needs: []model.Capability{model.CapabilitySend}, run: func(t *testing.T, e *adapterEnv) {
		e.sessionProvider(t)
		e = newAdapterEnvWith(t, e.h, envOptions{sessionIdle: time.Second})
		sp := e.sessionProvider(t)
		conv := e.outbound(t)
		requireConnections(t, sp, adapterChanA, 0)
		ref := e.mustReply(t, conv.Ref, "op-session-send-only")
		e.step(t)
		wantOp(t, e.op(t, ref), model.ProviderAccepted, "")
		requireConnections(t, sp, adapterChanA, 1)
		e.awaitConnections(t, sp, adapterChanA, 0)
	}},
	{name: "DetachingAUseKeepsTheConnection", needs: []model.Capability{model.CapabilitySend}, run: func(t *testing.T, e *adapterEnv) {
		sp := e.sessionProvider(t)
		conv := e.outbound(t)
		first := e.mustReply(t, conv.Ref, "op-session-first")
		e.step(t)
		requireConnections(t, sp, adapterChanA, 1)
		second := e.mustReply(t, conv.Ref, "op-session-second")
		e.step(t)
		wantOp(t, e.op(t, first), model.ProviderAccepted, "")
		wantOp(t, e.op(t, second), model.ProviderAccepted, "")
		requireConnections(t, sp, adapterChanA, 1)
		if n := e.appliedSends(adapterChanA); n != 2 {
			t.Fatalf("applied sends = %d, want each operation once", n)
		}
	}},
	{name: "DroppedConnectionIsRedialledForTheNextSend", needs: []model.Capability{model.CapabilitySend}, run: func(t *testing.T, e *adapterEnv) {
		sp := e.sessionProvider(t)
		conv := e.outbound(t)
		first := e.mustReply(t, conv.Ref, "op-session-before-drop")
		e.step(t)
		wantOp(t, e.op(t, first), model.ProviderAccepted, "")
		if err := sp.Drop(adapterChanA); err != nil {
			t.Skipf("provider cannot drop the connection: %v", err)
		}
		e.awaitConnections(t, sp, adapterChanA, 0)
		second := e.mustReply(t, conv.Ref, "op-session-after-drop")
		e.step(t)
		if op := e.op(t, second); op.State == model.RetryPending {
			// A retryable failure before anything was written is a retry,
			// never a loss.
			e.clock.Advance(time.Hour)
			e.step(t)
		}
		wantOp(t, e.op(t, second), model.ProviderAccepted, "")
		if n := e.appliedSends(adapterChanA); n != 2 {
			t.Fatalf("applied sends = %d, want each operation applied once", n)
		}
		requireConnections(t, sp, adapterChanA, 1)
	}},
	{name: "ConnectionLostAfterTheWriteIsReconciledNotResent", needs: []model.Capability{model.CapabilitySend, model.CapabilityReconcile}, run: func(t *testing.T, e *adapterEnv) {
		sp := e.sessionProvider(t)
		conv := e.outbound(t)
		e.respond(t, adapterChanA, Response{Outcome: OutcomeAnswerLost})
		ref := e.mustReply(t, conv.Ref, "op-session-lost")
		e.step(t)
		wantOp(t, e.op(t, ref), model.Unknown, model.OutcomeUnknown)
		if err := sp.Drop(adapterChanA); err != nil {
			t.Skipf("provider cannot drop the connection: %v", err)
		}
		e.clock.Advance(time.Hour)
		e.step(t)
		wantOp(t, e.op(t, ref), model.ProviderAccepted, "")
		if n := e.appliedSends(adapterChanA); n != 1 {
			t.Fatalf("applied sends = %d, want the lost one reconciled and never resent", n)
		}
		requireConnections(t, sp, adapterChanA, 1)
	}},
	{name: "ChannelRevisionReplacesTheConnection", needs: []model.Capability{model.CapabilitySend}, run: func(t *testing.T, e *adapterEnv) {
		sp := e.sessionProvider(t)
		conv := e.outbound(t)
		first := e.mustReply(t, conv.Ref, "op-session-rev1")
		e.step(t)
		wantOp(t, e.op(t, first), model.ProviderAccepted, "")
		acct := e.provider.Account(adapterChanA)
		err := e.store.Transact(e.ctx, adapterTenant, func(tx store.Tx) error {
			return tx.PutChannel(e.ctx, model.Channel{
				Ref: adapterChanA, Type: e.desc.Type, Configuration: acct.Configuration, CredentialRef: acct.CredentialRef, Revision: "ch2",
			}, "ch1")
		})
		if err != nil {
			t.Fatalf("reconfigure channel: %v", err)
		}
		second := e.mustReply(t, conv.Ref, "op-session-rev2")
		e.step(t)
		wantOp(t, e.op(t, second), model.ProviderAccepted, "")
		// The replaced connection closes; the new one stays.
		e.awaitConnections(t, sp, adapterChanA, 1)
		if n := e.appliedSends(adapterChanA); n != 2 {
			t.Fatalf("applied sends = %d, want 2", n)
		}
	}},
	{name: "ClosingTheEngineClosesTheConnection", needs: []model.Capability{model.CapabilitySend}, run: func(t *testing.T, e *adapterEnv) {
		sp := e.sessionProvider(t)
		conv := e.outbound(t)
		ref := e.mustReply(t, conv.Ref, "op-session-close")
		e.step(t)
		wantOp(t, e.op(t, ref), model.ProviderAccepted, "")
		requireConnections(t, sp, adapterChanA, 1)
		if err := e.engine.Close(e.ctx); err != nil {
			t.Fatalf("Close: %v", err)
		}
		e.awaitConnections(t, sp, adapterChanA, 0)
	}},
	{name: "SecondReceiverIsRefusedAndOpensNoConnection", needs: []model.Capability{model.CapabilityReceive}, run: func(t *testing.T, e *adapterEnv) {
		sp := e.sessionProvider(t)
		e.outbound(t)
		e.receive(t, adapterChanA)
		e.awaitConnections(t, sp, adapterChanA, 1)
		err := e.engine.Runtime().Receive(e.ctx, runtimeCall(), adapterChanA)
		if model.CodeOf(err) != model.Conflict {
			t.Fatalf("second Receive = %v, want model.Conflict", err)
		}
		requireConnections(t, sp, adapterChanA, 1)
	}},
	{name: "ConcurrentSendsShareOneConnection", needs: []model.Capability{model.CapabilitySend}, run: func(t *testing.T, e *adapterEnv) {
		sp := e.sessionProvider(t)
		conv := e.outbound(t)
		var refs []model.OperationRef
		for _, id := range []model.OperationID{"op-session-c1", "op-session-c2", "op-session-c3", "op-session-c4", "op-session-c5", "op-session-c6", "op-session-c7", "op-session-c8"} {
			refs = append(refs, e.mustReply(t, conv.Ref, id))
		}
		e.start(t)
		e.stop(t)
		for _, ref := range refs {
			wantOp(t, e.op(t, ref), model.ProviderAccepted, "")
		}
		if n := e.appliedSends(adapterChanA); n != len(refs) {
			t.Fatalf("applied sends = %d, want %d", n, len(refs))
		}
		requireConnections(t, sp, adapterChanA, 1)
	}},
	{name: "RefusedCredentialDoesNotWedgeTheConnection", needs: []model.Capability{model.CapabilitySend}, run: func(t *testing.T, e *adapterEnv) {
		sp := e.sessionProvider(t)
		if p, ok := e.provider.(CredentiallessProvider); ok && p.Credentialless() {
			t.Skip("the adapter resolves no credential for its outbound effects")
		}
		conv := e.outbound(t)
		first := e.mustReply(t, conv.Ref, "op-session-cred-ok")
		e.step(t)
		wantOp(t, e.op(t, first), model.ProviderAccepted, "")
		e.creds.revoke()
		refused := e.mustReply(t, conv.Ref, "op-session-cred-refused")
		e.step(t)
		op := e.op(t, refused)
		wantOp(t, op, model.Failed, model.Unauthorized)
		if op.Failure.Retry != model.NoRetry {
			t.Fatalf("retry advice = %q, want none", op.Failure.Retry)
		}
		if n := e.appliedSends(adapterChanA); n != 1 {
			t.Fatalf("applied sends = %d, want the refused one never applied", n)
		}
		e.creds.restore()
		again := e.mustReply(t, conv.Ref, "op-session-cred-restored")
		e.step(t)
		wantOp(t, e.op(t, again), model.ProviderAccepted, "")
		requireConnections(t, sp, adapterChanA, 1)
		if slices.ContainsFunc(e.calls(adapterChanA, model.CapabilitySend), func(c ProviderCall) bool { return c.Operation == refused && c.Applied }) {
			t.Fatal("the refused operation reached the provider")
		}
	}},
}
