package irc

import (
	"encoding/json"
	"strings"
	"time"

	"github.com/ergochat/irc-go/ircmsg"

	"hop.top/uma/model"
)

// Schemas of the structured data the adapter reports.
const (
	// PayloadSchema is the payload of every message envelope: where the
	// message was posted and what the server and the sender said about it.
	// Claims, never identity.
	PayloadSchema  = "irc.chat.message"
	PayloadVersion = 1
)

// histServSource is the nick Ergo's HistServ replays channel history under.
// Ergo synthesises non-user events (joins, parts) into a CHATHISTORY batch
// as PRIVMSGs from this pseudo-client, so a receiver that trusted the batch
// would report "alice joined the channel" as a message alice sent.
const histServSource = "histserv"

// network is what the connection learned of the server that reading a line
// needs.
type network struct {
	// nick is the nick the server registered the client under, which
	// differs from Config.Nick after a collision.
	nick string
	// chantypes are the channel sigils (ISUPPORT CHANTYPES), prefixes the
	// membership prefix symbols (ISUPPORT PREFIX).
	chantypes, prefixes string
}

const (
	defaultChantypes = "#&"
	defaultPrefixes  = "~&@%+"
)

func (n network) channelTypes() string {
	if n.chantypes == "" {
		return defaultChantypes
	}
	return n.chantypes
}

func (n network) memberPrefixes() string {
	if n.prefixes == "" {
		return defaultPrefixes
	}
	return n.prefixes
}

// isChannel reports whether target names a channel rather than a user.
func (n network) isChannel(target string) bool {
	return target != "" && strings.IndexByte(n.channelTypes(), target[0]) >= 0
}

// statusMessage reports whether target is a channel narrowed to the members
// holding a prefix ("@#ops"), which is not a message to the whole channel.
func (n network) statusMessage(target string) bool {
	return len(target) > 1 && strings.IndexByte(n.memberPrefixes(), target[0]) >= 0 && n.isChannel(target[1:])
}

// line is one message ready for a lane: its envelope, the target it was
// posted to, and where it leaves the receiver cursor.
type line struct {
	env    model.Envelope
	target string
	// channel reports a configured-channel message, which the cursor
	// tracks; a private query or an unconfigured channel does not.
	channel bool
	msgid   string
	at      time.Time
}

// normalize turns one PRIVMSG or NOTICE into an inbound message. ok is false
// for everything that is not a message to report: another command, a
// malformed line, a message of the server, of the client itself or of
// HistServ, a CTCP request, a message to a membership prefix, a message
// without the msgid the adapter keys it on, and, under Config.MentionsOnly,
// a channel message that does not mention the client.
func (x *Instance) normalize(msg ircmsg.Message, net network) (line, bool) {
	switch msg.Command {
	case "PRIVMSG", "NOTICE":
	default:
		return line{}, false
	}
	if len(msg.Params) < 2 || !strings.Contains(msg.Source, "!") {
		// A server speaks without a user mask: its notices are not messages.
		return line{}, false
	}
	nick, to, text := msg.Nick(), msg.Params[0], msg.Params[1]
	if nick == "" || strings.EqualFold(nick, histServSource) || net.statusMessage(to) {
		return line{}, false
	}
	_, msgid := msg.GetTag("msgid")
	if msgid == "" || len(msgid) > 128 || strings.ContainsRune(msgid, ':') {
		return line{}, false
	}
	action := false
	if strings.HasPrefix(text, "\x01") {
		// CTCP: only ACTION ("/me") is a message; the rest are requests and
		// their replies.
		body, ok := strings.CutSuffix(strings.TrimPrefix(text, "\x01"), "\x01")
		verb, rest, _ := strings.Cut(body, " ")
		if !ok || verb != "ACTION" {
			return line{}, false
		}
		text, action = rest, true
	}
	if strings.TrimSpace(text) == "" {
		return line{}, false
	}

	_, account := msg.GetTag("account")
	if !accountPattern.MatchString(account) {
		account = ""
	}
	relay, relayed := parseRelayIdentity(msg)
	if relayed && !accountPattern.MatchString(relay.Bot) {
		return line{}, false
	}
	if x.isSelf(account, nick, relay.Bot, net) {
		return line{}, false
	}

	channel := net.isChannel(to)
	target := fold(nick)
	if channel {
		target = fold(to)
	}
	if strings.ContainsRune(target, ':') || target == "" {
		return line{}, false
	}
	if channel && x.cfg.mentionsOnly() && !mentions(text, net.nick, x.cfg.Nick) {
		return line{}, false
	}

	at := x.now().UTC()
	if ok, v := msg.GetTag("time"); ok {
		if t, err := time.Parse(time.RFC3339Nano, v); err == nil {
			at = t.UTC()
		}
	}
	id := messageID(target, msgid)
	env := model.Envelope{
		EventID: "message:" + id, MessageID: id, Destination: x.cfg.destination(), Kind: model.EnvelopeMessage,
		References: []model.ExternalRef{x.roomRef(target)},
		Content:    model.Content{Parts: []model.Part{{Kind: model.PartText, Text: text}}},
		Audience:   model.Audience{Visibility: model.Public}, OccurredAt: at,
	}
	switch {
	case relayed:
		// The relaying client is who the server authenticated; the relayed
		// nick and bridge are its claims, kept in the payload only.
		env.Sender, env.Assurance, env.SenderKind = x.accountRef(relay.Bot), "verified", model.ContactKindBot
	case account != "":
		env.Sender, env.Assurance = x.accountRef(account), "verified"
	default:
		// A nick is not owned: it is the sender's claim, and a change of nick
		// is a new identity.
		env.Sender, env.Assurance = x.nickRef(nick), "unverified"
	}
	if ok, reply := msg.GetTag("+draft/reply"); ok && reply != "" && len(reply) <= 128 && !strings.ContainsRune(reply, ':') {
		env.InReplyTo = messageID(target, reply)
	}
	env.Payload = payload(msg, target, msgid, nick, account, action, relay, relayed)
	return line{env: env, target: target, channel: channel, msgid: msgid, at: at}, true
}

// payload is the provider payload of a message: claims, never identity.
func payload(msg ircmsg.Message, target, msgid, nick, account string, action bool, relay relayIdentity, relayed bool) model.Extension {
	data := map[string]any{
		"target": target, "msgid": msgid, "command": msg.Command, "nick": nick, "format": "text/irc",
	}
	if account != "" {
		data["account"] = account
	}
	if action {
		data["action"] = true
	}
	if ok, reply := msg.GetTag("+draft/reply"); ok && reply != "" {
		data["reply_to"] = reply
	}
	if relayed {
		r := map[string]string{"nick": relay.Nick, "bot": relay.Bot}
		if relay.Service != "" {
			r["service"] = relay.Service
		}
		data["relay"] = r
	}
	b, _ := json.Marshal(data)
	return model.Extension{Name: PayloadSchema, Version: PayloadVersion, Data: b}
}

// isSelf reports whether a message came from the client itself, or from the
// relaying client it is: with echo-message the server echoes the client's own
// messages back, and without this every message it sent would be reported as
// a sender's. The account is the reliable signal; the nick is checked too
// because a message carries no account tag when account-tag was not
// negotiated.
func (x *Instance) isSelf(account, nick, relayBot string, n network) bool {
	for _, a := range []string{account, relayBot} {
		if a != "" && x.cfg.Account != "" && strings.EqualFold(a, x.cfg.Account) {
			return true
		}
	}
	return strings.EqualFold(nick, x.cfg.Nick) || (n.nick != "" && strings.EqualFold(nick, n.nick))
}

// mentions reports whether text addresses one of the nicks: as a word, as
// IRC clients highlight, ignoring case.
func mentions(text string, nicks ...string) bool {
	lower := strings.ToLower(text)
	for _, nick := range nicks {
		if nick == "" {
			continue
		}
		n := strings.ToLower(nick)
		for from := 0; ; {
			i := strings.Index(lower[from:], n)
			if i < 0 {
				break
			}
			i += from
			end := i + len(n)
			if (i == 0 || !nickByte(lower[i-1])) && (end == len(lower) || !nickByte(lower[end])) {
				return true
			}
			from = i + 1
		}
	}
	return false
}

// nickByte reports whether c may be part of a nick.
func nickByte(c byte) bool {
	switch {
	case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		return true
	}
	return strings.IndexByte("[]\\`_^{|}-", c) >= 0
}
