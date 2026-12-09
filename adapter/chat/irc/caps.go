package irc

import "sort"

// DefaultCaps are the IRCv3 capabilities the receiver asks for on every
// connection. Every one is optional at the server except message-tags, which
// carries the msgid tag the adapter requires (see CapMessageTags): the
// server ACKs what it supports and the receiver degrades on the rest.
var DefaultCaps = []string{
	"sasl",
	"message-tags",
	"account-tag",
	"server-time",
	"echo-message",
	"batch",
	"draft/chathistory",
	"labeled-response",
	"multi-prefix",
	"draft/relaymsg",
}

// Capability names the adapter reasons about by hand, spelled once so a typo
// cannot silently disable a code path.
const (
	// CapMessageTags enables message tags, msgid among them. The adapter
	// requires it: a server without it cannot give a message an identity.
	CapMessageTags = "message-tags"
	// CapAccountTag tags each message with its sender's account.
	CapAccountTag = "account-tag"
	// CapServerTime tags each message with the server's time.
	CapServerTime = "server-time"
	// CapEchoMessage echoes the client's own messages back to it.
	CapEchoMessage = "echo-message"
	// CapLabeledResponse correlates a command with its replies.
	CapLabeledResponse = "labeled-response"
	// CapBatch groups related lines; labeled-response needs it.
	CapBatch = "batch"
	// CapChatHistory replays a target's past messages.
	CapChatHistory = "draft/chathistory"
	// CapRelayMsg tags a bridge-relayed message with the relaying account.
	CapRelayMsg = "draft/relaymsg"
)

// capSet is the negotiated capability set. It is built once per connection
// from the server's CAP ACKs and never mutated, so readers racing a
// reconnect see a complete old set or a complete new one.
type capSet struct {
	// caps maps a granted capability to its advertised value, empty for the
	// many that carry none.
	caps map[string]string
}

// newCapSet copies acked into an immutable set. A nil map yields an empty
// set, so Has and Names never need a nil check.
func newCapSet(acked map[string]string) capSet {
	caps := make(map[string]string, len(acked))
	for name, value := range acked {
		caps[name] = value
	}
	return capSet{caps: caps}
}

// Has reports whether name was negotiated.
func (c capSet) Has(name string) bool {
	_, ok := c.caps[name]
	return ok
}

// Names lists the negotiated capabilities in sorted order.
func (c capSet) Names() []string {
	out := make([]string, 0, len(c.caps))
	for name := range c.caps {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// Value returns the value the server advertised for a capability, and
// whether it was granted at all (`sasl=PLAIN,EXTERNAL`, `draft/relaymsg=/`).
func (c capSet) Value(name string) (string, bool) {
	value, ok := c.caps[name]
	return value, ok
}
