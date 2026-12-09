package irc

import (
	"strings"

	"github.com/ergochat/irc-go/ircmsg"
)

const (
	// relayTag is the message tag a server sets on a bridge-relayed
	// message: the account of the privileged relaying client.
	relayTag = "draft/relaymsg"
	// relaySeparator joins the relayed nick and the bridge in the source of
	// a relayed message ("nick/service"). The server reserves it: no client
	// registers a nick containing it.
	relaySeparator = "/"
)

// relayIdentity is the real sender behind a bridge-relayed message.
type relayIdentity struct {
	// Nick is the relayed user's nick on the far side of the bridge: a
	// claim of the bridge.
	Nick string
	// Service labels the bridge ("discord", "matrix"): a claim of the
	// bridge.
	Service string
	// Bot is the account of the relaying client on this server: what the
	// server authenticated.
	Bot string
}

// parseRelayIdentity decodes a bridge-relayed message.
//
// The trigger is the server-set draft/relaymsg tag and nothing else. Its
// value is the account of the privileged relaying client. The "nick/service"
// shape of the source is a claim by that client, read only after the tag has
// established the message is genuinely relayed: the shape alone must never
// be the trigger.
//
// A relayed source without a separator yields the whole nick and an empty
// service rather than being rejected: the tag already proved the message is
// relayed, and dropping it would lose a real message over a cosmetic shape.
func parseRelayIdentity(msg ircmsg.Message) (relayIdentity, bool) {
	present, bot := msg.GetTag(relayTag)
	if !present || bot == "" {
		return relayIdentity{}, false
	}
	id := relayIdentity{Nick: msg.Nick(), Bot: bot}
	if nick, service, ok := strings.Cut(id.Nick, relaySeparator); ok {
		id.Nick, id.Service = nick, service
	}
	return id, true
}
