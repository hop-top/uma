package irc

import (
	"strings"
	"testing"
	"time"
)

var at = time.Date(2026, 9, 11, 10, 22, 10, 885_000_000, time.UTC)

func TestCursorRoundTrips(t *testing.T) {
	var c cursor
	c.set("#room", "pxsdgspzmwt5w9wgb3netamua2", at)
	c.set("#other", "tzh4zj7fxnxamv9yndgbiwi2re", at.Add(time.Second))
	enc := c.encode()
	got, ok := parseCursor(enc, func(string) bool { return true })
	if !ok {
		t.Fatalf("parseCursor(%q) refused its own encoding", enc)
	}
	if got.T["#room"].ID != "pxsdgspzmwt5w9wgb3netamua2" || !got.T["#room"].At.Equal(at) {
		t.Errorf("#room = %+v, want its message and time", got.T["#room"])
	}
	if !got.T["#other"].At.Equal(at.Add(time.Second)) {
		t.Errorf("#other = %+v", got.T["#other"])
	}
}

func TestCursorEmptyEncodesToNothing(t *testing.T) {
	if got := (cursor{}).encode(); got != "" {
		t.Errorf("empty cursor = %q, want none", got)
	}
}

func TestCursorKeepsOnlyConfiguredChannels(t *testing.T) {
	var c cursor
	c.set("#room", "a1", at)
	c.set("#gone", "b2", at)
	got, ok := parseCursor(c.encode(), func(ch string) bool { return ch == "#room" })
	if !ok || len(got.T) != 1 || got.T["#room"].ID != "a1" {
		t.Errorf("parsed %+v, want only #room", got)
	}
}

func TestCursorRefusesWhatIsNotOurs(t *testing.T) {
	for name, s := range map[string]string{
		"empty":         "",
		"not json":      "session-1",
		"wrong version": `{"v":2,"t":{"#room":["a1",1]}}`,
		"bad entry":     `{"v":1,"t":{"#room":"a1"}}`,
		"bad time":      `{"v":1,"t":{"#room":["a1",-5]}}`,
		"bad id":        `{"v":1,"t":{"#room":["a b",1]}}`,
		"discord":       `{"v":1,"id":"s","s":3,"u":"wss://x"}`,
	} {
		if c, ok := parseCursor(s, func(string) bool { return true }); ok && len(c.T) > 0 {
			t.Errorf("%s: parsed %+v, want refused", name, c)
		}
	}
}

func TestCursorKeepsTimeWhenTheIDIsNotAKeeper(t *testing.T) {
	var c cursor
	c.set("#room", strings.Repeat("x", 33), at)
	if p := c.T["#room"]; p.ID != "" || !p.At.Equal(at) {
		t.Errorf("entry = %+v, want the time without the oversize ID", p)
	}
	c.set("#room", "has space", at)
	if p := c.T["#room"]; p.ID != "" {
		t.Errorf("entry = %+v, want no ID of an odd shape", p)
	}
}

// TestCursorWorstCaseFitsTheBound pins the budget: the most channels, of the
// longest names, with the longest IDs and latest times, stay under what an
// ingress may carry.
func TestCursorWorstCaseFitsTheBound(t *testing.T) {
	var c cursor
	for i := range MaxChannels {
		name := "#" + strings.Repeat(string(rune('a'+i)), MaxChannelNameBytes-1)
		c.set(name, strings.Repeat("Z", 32), time.UnixMilli(9_999_999_999_999))
	}
	enc := c.encode()
	if len(enc) > MaxCursorBytes {
		t.Fatalf("worst-case cursor is %d bytes, over the %d bound", len(enc), MaxCursorBytes)
	}
	if got, ok := parseCursor(enc, func(string) bool { return true }); !ok || len(got.T) != MaxChannels {
		t.Errorf("worst case did not round trip: %v %d", ok, len(got.T))
	}
	t.Logf("worst-case cursor: %d of %d bytes", len(enc), MaxCursorBytes)
}

func TestCursorCloneIsIndependent(t *testing.T) {
	var c cursor
	c.set("#room", "a1", at)
	d := c.clone()
	d.set("#room", "b2", at)
	if c.T["#room"].ID != "a1" {
		t.Error("clone shares its map")
	}
}
