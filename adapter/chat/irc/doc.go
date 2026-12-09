// Package irc is the IRC adapter for uma (type key irc.chat). It speaks the
// protocol itself over a connection it dials with the standard library, and
// parses and builds lines with github.com/ergochat/irc-go, which has no
// dependencies of its own. One channel is one (server, account): the
// connection of one client to one IRC server. The docs/adapters/irc.chat.md
// page of the repository is the reference.
//
// # Capabilities
//
//   - receive: Instance.Run connects over TLS 1.2 or later (plaintext only
//     with Config.AllowPlaintextLoopback, to a loopback host), negotiates
//     the IRCv3 capabilities of DefaultCaps, authenticates with SASL PLAIN
//     or EXTERNAL when the configuration names an account or asks for it,
//     and joins every configured channel on every connection. Messages and
//     notices to those channels, and private messages, are recorded in lanes
//     per target. The instance implements adapter.ReceiverReporter
//     (connected once registered and joined, not connected when the
//     connection ends) and adapter.ReceiverDegradationReporter (code
//     DegradedJoinDenied while the server refuses a configured channel).
//     A server without message-tags ends it disabled: no message of it has a
//     msgid, which the adapter keys every message on.
//
// # Sessions
//
// The Factory implements adapter.SessionFactory: the engine holds one Session
// per channel, which owns the connection (dial, CAP and SASL, a join of every
// configured channel on every connection, a redial on demand) and shares it
// between the receiver and the outbound instances attached to it. Attached
// instances detach on Close and leave the connection up; the session is dead
// (Done) when SASL is refused, the client is banned or the server grants no
// message-tags. Several processes hold one connection each; a nick taken at
// registration falls back to a numeric suffix.
//
// A message is named by "<target>:<msgid>": the target is the folded
// channel name, or for a private message the folded nick of the other party,
// and the msgid is the one the server issued. Channels and private messages
// are rooms (RefKindRoom) for per-room selection; a private message's sender
// is the route for per-contact selection. IRC has no threads: a
// +draft/reply tag becomes Envelope.InReplyTo only.
//
// Identities are keyed on the services account the server vouches for with
// account-tag (namespace irc.chat.account, Assurance "verified") and, for a
// sender without one, on the nick (irc.chat.nick, Assurance "unverified"): a
// nick is not owned and a change of nick is a new identity. A message a
// bridge relays (the server's draft/relaymsg tag) is attributed to the
// relaying client's account, with sender kind bot; the relayed nick and
// service are claims kept in the payload.
//
// Credentials come from ports.Credentials under the channel's credential
// reference, per connection, never kept: CredentialPurposeSASL (a password
// for plain, a client certificate for external) and the optional
// CredentialPurposeServerPassword.
package irc
