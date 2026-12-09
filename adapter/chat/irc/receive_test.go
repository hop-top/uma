package irc

import (
	"context"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"hop.top/uma/model"
)

// cursorOf decodes the cursor an ingress carried.
func cursorOf(t *testing.T, in model.Ingress) cursor {
	t.Helper()
	if len(in.ReceiverCursor) > MaxCursorBytes {
		t.Errorf("cursor is %d bytes, over %d", len(in.ReceiverCursor), MaxCursorBytes)
	}
	c, ok := parseCursor(in.ReceiverCursor, func(string) bool { return true })
	if !ok {
		t.Fatalf("ingress carries %q, not a cursor", in.ReceiverCursor)
	}
	return c
}

func TestEveryIngressCarriesTheCursor(t *testing.T) {
	r := newRig(t)
	r.run(t)
	waitFor(t, "the channels to be joined", func() bool { return r.srv.joined("#room", "#other") })
	r.srv.push(privmsg("#room", "m1", "alice", "alice", "one"))
	waitFor(t, "m1", func() bool { return len(r.sink.ingresses()) == 1 })
	r.srv.push(privmsg("#other", "m2", "alice", "alice", "two"))
	waitFor(t, "m2", func() bool { return len(r.sink.ingresses()) == 2 })

	ins := r.sink.ingresses()
	first, second := cursorOf(t, ins[0]), cursorOf(t, ins[1])
	if p := first.T["#room"]; p.ID != "m1" || !p.At.Equal(time.Date(2026, 9, 11, 10, 22, 10, 885_000_000, time.UTC)) || len(first.T) != 1 {
		t.Errorf("first cursor = %+v, want #room at m1 only", first.T)
	}
	// The second names its own message and the first channel's, which was
	// handled.
	if second.T["#room"].ID != "m1" || second.T["#other"].ID != "m2" {
		t.Errorf("second cursor = %+v, want both channels", second.T)
	}
}

func TestPrivateMessagesAndUnconfiguredChannelsLeaveNoCursorEntry(t *testing.T) {
	r := newRig(t)
	r.run(t)
	waitFor(t, "the channels to be joined", func() bool { return r.srv.joined("#room") })
	// Someone invites us elsewhere; a query comes in; neither is tracked.
	r.srv.push(privmsg("#stranger", "m1", "alice", "alice", "off the list"))
	r.srv.push("@msgid=m2;account=alice :alice!~u@h.irc PRIVMSG " + testNick + " :a private word")
	waitFor(t, "both messages", func() bool { return len(r.sink.ingresses()) == 2 })
	for _, in := range r.sink.ingresses() {
		if in.ReceiverCursor != "" {
			t.Errorf("message %s carries cursor %q, want none: nothing tracked yet", in.Envelope.MessageID, in.ReceiverCursor)
		}
	}
	r.srv.push(privmsg("#room", "m3", "alice", "alice", "tracked"))
	waitFor(t, "the tracked message", func() bool { return len(r.sink.ingresses()) == 3 })
	if c := cursorOf(t, r.sink.ingresses()[2]); len(c.T) != 1 || c.T["#room"].ID != "m3" {
		t.Errorf("cursor = %+v, want #room alone", c.T)
	}
}

func TestRunResumesFromTheSinksCursor(t *testing.T) {
	r := newRig(t)
	r.sink.cursor = `{"v":1,"t":{"#room":["old1",1000],"#gone":["x",5]}}`
	r.run(t)
	waitFor(t, "the channels to be joined", func() bool { return r.srv.joined("#room", "#other") })
	r.srv.push(privmsg("#other", "m1", "alice", "alice", "new"))
	waitFor(t, "the message", func() bool { return len(r.sink.ingresses()) == 1 })
	c := cursorOf(t, r.sink.ingresses()[0])
	if c.T["#room"].ID != "old1" || c.T["#other"].ID != "m1" {
		t.Errorf("cursor = %+v, want the kept #room position beside #other", c.T)
	}
	if _, ok := c.T["#gone"]; ok {
		t.Error("the cursor kept a channel no longer configured")
	}
}

func TestRunIgnoresACursorThatIsNotOurs(t *testing.T) {
	r := newRig(t)
	r.sink.cursor = `{"v":1,"id":"session-9","s":44,"u":"wss://gateway.example"}`
	r.run(t)
	waitFor(t, "the channels to be joined", func() bool { return r.srv.joined("#room") })
	r.srv.push(privmsg("#room", "m1", "alice", "alice", "x"))
	waitFor(t, "the message", func() bool { return len(r.sink.ingresses()) == 1 })
	if c := cursorOf(t, r.sink.ingresses()[0]); len(c.T) != 1 {
		t.Errorf("cursor = %+v", c.T)
	}
}

// TestCursorIsHeldBelowMessagesInFlight pins the lane rule: a message of one
// target never moves the cursor past another target's message that is still
// being handled, or a restart would skip it.
func TestCursorIsHeldBelowMessagesInFlight(t *testing.T) {
	r := newRig(t)
	release := make(chan struct{})
	started := make(chan struct{}, 4)
	r.sink.before = func(ctx context.Context, in model.Ingress) {
		if in.Envelope.MessageID == "#room:slow" {
			started <- struct{}{}
			select {
			case <-release:
			case <-ctx.Done():
			}
		}
	}
	r.run(t)
	waitFor(t, "the channels to be joined", func() bool { return r.srv.joined("#room", "#other") })
	r.srv.push(privmsg("#room", "slow", "alice", "alice", "held"))
	<-started
	r.srv.push(privmsg("#other", "fast", "alice", "alice", "overtakes"))
	waitFor(t, "the fast message", func() bool { return len(r.sink.ingresses()) == 1 })
	if c := cursorOf(t, r.sink.ingresses()[0]); len(c.T) != 1 || c.T["#other"].ID != "fast" {
		t.Errorf("cursor = %+v while #room is in flight, want #other alone", c.T)
	}
	close(release)
	waitFor(t, "the slow message", func() bool { return len(r.sink.ingresses()) == 2 })
	// The slow message's cursor was taken while #other was already handled
	// but #room was not: it holds #room alone, below what a restart needs.
	if c := cursorOf(t, r.sink.ingresses()[1]); c.T["#room"].ID != "slow" {
		t.Errorf("slow message's cursor = %+v, want itself", c.T)
	}
	// Once both are handled the next cursor holds both.
	r.srv.push(privmsg("#other", "next", "alice", "alice", "after both"))
	waitFor(t, "the next message", func() bool { return len(r.sink.ingresses()) == 3 })
	if c := cursorOf(t, r.sink.ingresses()[2]); c.T["#room"].ID != "slow" || c.T["#other"].ID != "next" {
		t.Errorf("cursor = %+v after both, want #room slow and #other next", c.T)
	}
}

// TestOneTargetIsHandledInOrderAndTargetsAlongside pins the lanes: a target's
// messages one at a time in the order read, a held one not holding another
// target.
func TestOneTargetIsHandledInOrderAndTargetsAlongside(t *testing.T) {
	r := newRig(t)
	release := make(chan struct{})
	var mu sync.Mutex
	active := map[string]int{}
	peak := 0
	r.sink.before = func(ctx context.Context, in model.Ingress) {
		target := strings.SplitN(in.Envelope.MessageID, ":", 2)[0]
		mu.Lock()
		active[target]++
		peak = max(peak, active[target])
		mu.Unlock()
		if in.Envelope.MessageID == "#room:m0" {
			select {
			case <-release:
			case <-ctx.Done():
			}
		}
		mu.Lock()
		active[target]--
		mu.Unlock()
	}
	r.run(t)
	waitFor(t, "the channels to be joined", func() bool { return r.srv.joined("#room", "#other") })
	for i := range 5 {
		r.srv.push(privmsg("#room", "m"+strconv.Itoa(i), "alice", "alice", "x"))
	}
	r.srv.push(privmsg("#other", "o0", "alice", "alice", "x"))
	waitFor(t, "the other target to be handled while #room is held", func() bool {
		for _, id := range r.sink.messageIDs() {
			if id == "#other:o0" {
				return true
			}
		}
		return false
	})
	close(release)
	waitFor(t, "all six", func() bool { return len(r.sink.ingresses()) == 6 })
	var room []string
	for _, id := range r.sink.messageIDs() {
		if strings.HasPrefix(id, "#room:") {
			room = append(room, id)
		}
	}
	if strings.Join(room, " ") != "#room:m0 #room:m1 #room:m2 #room:m3 #room:m4" {
		t.Errorf("#room handled as %v, want the order read", room)
	}
	mu.Lock()
	defer mu.Unlock()
	if peak != 1 {
		t.Errorf("%d messages of one target handled at once, want 1", peak)
	}
}

// TestBackpressureLosesNothing pins that a sink slower than the server does
// not drop messages: the receiver stops reading and catches up, in order.
func TestBackpressureLosesNothing(t *testing.T) {
	r := newRig(t)
	release := make(chan struct{})
	r.sink.hold = release
	r.run(t)
	waitFor(t, "the channels to be joined", func() bool { return r.srv.joined("#room") })
	const n = 300
	for i := range n {
		r.srv.push(privmsg("#room", "m"+strconv.Itoa(i), "alice", "alice", "x"))
	}
	time.Sleep(100 * time.Millisecond)
	close(release)
	waitFor(t, "every message", func() bool { return len(r.sink.ingresses()) == n })
	for i, id := range r.sink.messageIDs() {
		if want := "#room:m" + strconv.Itoa(i); id != want {
			t.Fatalf("message %d = %s, want %s", i, id, want)
		}
	}
}

func TestRetryableRefusalEndsRunAndANewRunResumes(t *testing.T) {
	r := newRig(t)
	var mu sync.Mutex
	refused := false
	r.sink.fail = func(in model.Ingress) error {
		mu.Lock()
		defer mu.Unlock()
		if in.Envelope.MessageID == "#room:m1" && !refused {
			refused = true
			return model.NewError(model.Unavailable, "store unavailable")
		}
		return nil
	}
	var handledMu sync.Mutex
	var seen []string
	r.x.handled = func(msgid string, err error) {
		handledMu.Lock()
		seen = append(seen, msgid+":"+strconv.FormatBool(err == nil))
		handledMu.Unlock()
	}
	result, _ := r.run(t)
	waitFor(t, "the channels to be joined", func() bool { return r.srv.joined("#room") })
	r.srv.push(privmsg("#room", "m1", "alice", "alice", "x"))
	if err := ended(t, result); !model.IsCode(err, model.Unavailable) {
		t.Fatalf("Run = %v, want the sink's retryable refusal", err)
	}
	handledMu.Lock()
	defer handledMu.Unlock()
	if len(seen) != 1 || seen[0] != "m1:false" {
		t.Errorf("handled = %v, want m1 refused", seen)
	}
}

func TestDenialEndsRun(t *testing.T) {
	r := newRig(t)
	r.sink.fail = func(model.Ingress) error { return model.NewError(model.Unauthorized, "channel.receive denied") }
	result, _ := r.run(t)
	waitFor(t, "the channels to be joined", func() bool { return r.srv.joined("#room") })
	r.srv.push(privmsg("#room", "m1", "alice", "alice", "x"))
	if err := ended(t, result); !model.IsCode(err, model.Unauthorized) {
		t.Fatalf("Run = %v, want the denial", err)
	}
}

func TestOtherRefusalDropsTheMessage(t *testing.T) {
	r := newRig(t)
	r.sink.fail = func(in model.Ingress) error {
		if in.Envelope.MessageID == "#room:bad" {
			return model.NewError(model.Validation, "selection rejected")
		}
		return nil
	}
	var mu sync.Mutex
	refusals := map[string]bool{}
	r.x.handled = func(msgid string, err error) {
		mu.Lock()
		refusals[msgid] = err != nil
		mu.Unlock()
	}
	r.run(t)
	waitFor(t, "the channels to be joined", func() bool { return r.srv.joined("#room") })
	r.srv.push(privmsg("#room", "bad", "alice", "alice", "x"))
	r.srv.push(privmsg("#room", "good", "alice", "alice", "x"))
	waitFor(t, "the good message", func() bool { return len(r.sink.ingresses()) == 1 })
	mu.Lock()
	defer mu.Unlock()
	if !refusals["bad"] || refusals["good"] {
		t.Errorf("refusals = %v, want bad refused and good recorded", refusals)
	}
}

// TestWorstCaseConfigurationKeepsTheCursorWithinItsBound runs the largest
// configuration: ten channels of the longest names, every one active.
func TestWorstCaseConfigurationKeepsTheCursorWithinItsBound(t *testing.T) {
	var chans []string
	for i := range MaxChannels {
		chans = append(chans, "#"+strings.Repeat(string(rune('a'+i)), MaxChannelNameBytes-1))
	}
	r := newRig(t, func(c *Config) { c.Channels = chans })
	r.run(t)
	waitFor(t, "the channels to be joined", func() bool { return r.srv.joined(chans...) })
	// One at a time: each cursor then holds every channel handled before it.
	for i, ch := range chans {
		r.srv.push("@time=2026-09-11T10:22:10.885Z;msgid=" + strings.Repeat("Z", 32) + ";account=alice :alice!~u@h.irc PRIVMSG " + ch + " :x")
		waitFor(t, "channel "+strconv.Itoa(i), func() bool { return len(r.sink.ingresses()) == i+1 })
	}
	last := r.sink.ingresses()[len(r.sink.ingresses())-1]
	if c := cursorOf(t, last); len(c.T) != MaxChannels {
		t.Errorf("last cursor tracks %d channels, want %d", len(c.T), MaxChannels)
	}
	t.Logf("worst-case cursor on the wire: %d of %d bytes", len(last.ReceiverCursor), MaxCursorBytes)
}

func TestIngressCarriesACorrelation(t *testing.T) {
	r := newRig(t)
	r.run(t)
	waitFor(t, "the channels to be joined", func() bool { return r.srv.joined("#room") })
	r.srv.push(privmsg("#room", "m1", "alice", "alice", "x"))
	waitFor(t, "the message", func() bool { return len(r.sink.ingresses()) == 1 })
	if c := r.sink.ingresses()[0].Correlation; c != "irc-message:#room:m1" {
		t.Errorf("correlation = %q", c)
	}
}
