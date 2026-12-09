# irc.chat

`irc.chat` is the IRC adapter. One channel is one (server, account): the
connection of one client to one IRC server, logged in as one services account
or as a bare nick. uma holds that connection open, joins the channels the
configuration names, and reports what is said in them and every private
message to the client.

| | |
| --- | --- |
| Key | `irc.chat` |
| Package | `hop.top/uma/adapter/chat/irc`, in the module of the same path |
| Capabilities | `receive` |
| Events | `message.received` |
| Identity namespaces | `irc.chat.account`, `irc.chat.nick` |
| Sender kinds | person, bot |
| Provider permissions | none declared |
| Message IDs and threading | assigned by the server (the `msgid` tag, scoped by target); no email-style threading; selection per room (a channel, or a private query) or per contact (a sender) |
| Reply parent | reported for a message carrying `+draft/reply`: the replied-to message of the same target |
| Interactions | none |
| Maturity | experimental |

The matrix of all adapters is in [Adapters](README.md). This adapter receives
only: sending, history and the rest are not built yet, and the
[Not declared](#not-declared) table says which.

## Who a sender is

**An identity is keyed on the services account, and on the nick only when the
message has no account.** When the server tags a message with the sender's
account (the IRCv3 `account-tag` capability), the sender is that account, in
namespace `irc.chat.account`, with assurance `verified`: the server vouches
for it and an account is stable. A message without the tag (the sender is not
logged in, or the server does not offer `account-tag`) is from the nick, in
namespace `irc.chat.nick`, with assurance `unverified`: a nick is not owned,
anyone may take it when its holder leaves, and a nick change is a new
identity. Both are folded to lowercase (the ASCII casemapping), so `Alice` and
`alice` are one identity. The original nick is a claim in the payload.

A host that wants one contact across a person's nick and account joins the
identities with `Contacts.Merge`; uma does not guess. Keying a sender on the
nick instead of the account, or the reverse, changes which contact a message
reaches, so a change of this keying is announced in the release notes
([Compatibility](../compatibility.md#what-is-not-frozen)).

A message a bridge relays into a channel (the server's `draft/relaymsg`
capability, as Ergo offers it) is shown by the server as coming from
`nick/service`. Its sender here is the **relaying client's account**, with
sender kind `bot`: that is what the server authenticated. The relayed nick and
service are the bridge's claims and live in the payload (`relay`), never in
`Sender`. The `nick/service` shape alone triggers nothing: only the server's
tag does.

## The msgid requirement

Every message is named by the `msgid` the server gives it, which needs the
`message-tags` capability. The adapter declares message IDs as assigned by the
provider (core then treats a repeated ID as a repeated message and an inbound
ID that uma sent as its echo), so it never invents one: a message without a
`msgid` is not reported. A server that does not grant `message-tags` ends the
receiver with `disabled`, which the supervisor does not retry, and the
instance then reports `receive` unavailable with reason `disabled`. Ergo and
the other IRCv3 servers qualify.

## Capabilities and operations

| Capability | Behavior |
| --- | --- |
| `receive` | `Runtime.Receive` runs the receiver: one connection, registered, authenticated and joined, reading `PRIVMSG` and `NOTICE`; see [The connection](#the-connection) |

## Not declared

Reason classes are defined in [Adapters](README.md#why-a-capability-is-not-declared).

| Capability | Reason | Why |
| --- | --- | --- |
| `receive_http` | `provider` | IRC is a connection the client holds open; the server sends no webhook |
| `send` | `not built` | `PRIVMSG` to a channel or a nick, split on the 512-byte line, correlated by `labeled-response` and `echo-message` |
| `start_conversation` | `not built` | A first `PRIVMSG` to a nick, or `JOIN` then send to a channel |
| `reply_recipients` | `provider` | A message goes to its target; there is no cc or blind recipient |
| `edit` | `provider` | IRC has no edit |
| `delete` | `not built` | `draft/message-redaction` (`REDACT`) where the server grants it |
| `react` | `not built` | `+draft/react` through `TAGMSG` where the server grants message tags |
| `receipt` | `provider` | IRC has no delivery or read receipt for a message |
| `membership` | `not built` | `NAMES` for the participants, `JOIN`, `PART`, `KICK` as membership |
| `history` | `not built` | `CHATHISTORY` where the server grants `draft/chathistory`, reported unavailable otherwise |
| `raw_read` | `not built` | Raw read is built for mail only; the provider's whole line is not read |
| `archive` | `provider` | A channel has no archive state |
| `move` | `provider` | A channel has no folders or labels |
| `read_state` | `not built` | `draft/read-marker` (`MARKREAD`) would carry it where granted |
| `flag` | `provider` | IRC has no star or importance |
| `trash` | `provider` | IRC has no trash |
| `reconcile` | `not built` | A lost send is settled from the `echo-message` or a `CHATHISTORY` lookup, never inferred |
| `refetch` | `provider` | IRC messages have no revisions to compare |
| `work_item_act` | `provider` | IRC has no work items |
| `internal_note` | `provider` | IRC has no message that is private to a channel's staff; notes stay in uma |
| `extension_execute` | `not built` | No effect is shipped |
| `extension_query` | `not built` | No read is shipped |
| `stream` | `provider` | IRC has no streaming primitive |
| `send_ephemeral` | `provider` | IRC has no message only one member sees |
| `signal` | `not built` | The `+typing` client tag through `TAGMSG` could carry it |
| `respond` | `provider` | IRC has no interactions |
| `respond_follow_up` | `provider` | IRC has no interactions |
| `probe_permissions` | `not built` | Nothing is probed yet; the server's `JOIN` refusals are reported as a degraded link |

## Permissions

- **Provider.** The server grants no permission uma could list; what the
  account may do is the server's and its channels' own (a ban, an invite-only
  channel, a key). Credential purposes, resolved through `ports.Credentials`
  for every connection and never kept:
  - `irc.chat.sasl`: the SASL credential. For `sasl_mechanism` `plain` a
    password (`ports.Password`; its secret is the passphrase and the login is
    the configuration's `account`); for `external` a client certificate
    (`ports.ClientCert`), presented in the TLS handshake of the connection.
    Absent when the configuration names no account and no mechanism.
  - `irc.chat.server_password`: an optional secret sent as `PASS` before
    registration. A host that holds none answers `not_found` or `unsupported`
    and the connection registers without one; any other error ends the
    connection attempt.
- **uma.** The receiving principal needs `channel.receive`.

## Configuration

`irc.chat.config` version 1, as JSON in the channel configuration. Unknown
fields are refused, so a secret put there by mistake is caught.

| Field | Required | Meaning |
| --- | --- | --- |
| `host` | yes | The server's host name or IP address, without port. TLS verifies the certificate against it |
| `port` | no | Default 6697 with TLS, 6667 without |
| `tls` | no | Default true: TLS 1.2 or later, the certificate verified for `host`. False needs `allow_plaintext_loopback` and a loopback `host` |
| `allow_plaintext_loopback` | no | Permits a plaintext connection to `localhost`, `127.0.0.0/8` or `::1`: a server on the same machine, and tests. No other host is ever dialled in the clear |
| `nick` | yes | The nickname to register. The destination of an inbox is the folded `account` when set, else the folded `nick`: bind the inbox to it |
| `account` | no | The services account to log in as with SASL. Empty connects without authentication (unless `sasl_mechanism` is `external`), and every sender without an account tag is keyed on the nick |
| `sasl_mechanism` | no | `plain` (default when `account` is set) or `external` (the credential is a client certificate; needs TLS) |
| `channels` | no | Channels to join on every connection, at most 10, each a `#` or `&` name of at most 32 printable ASCII characters without comma, colon, quote or backslash. The receiver cursor holds one entry per channel and a cursor is at most 1024 bytes, which these bounds keep |
| `mentions_only` | no | Report a channel message only when it mentions the nick; private messages are always reported. Default false |

## Conversations

| Selection | A conversation is | Its reply route |
| --- | --- | --- |
| per room | a channel, or a private query: a query is a room named by the other party's folded nick | the room |
| per contact | one sender, in channels and in private | the sender (an account, else a nick) |

`per_thread` is not offered: IRC has no thread, and a `per_thread` inbox
refuses every message. `+draft/reply` becomes the reply parent only
(`in_reply_to`).

The inbox is bound to the client's own account (or nick), not to a channel:
the room reference separates conversations inside it. Names are folded with the
ASCII casemapping, which is what servers that use it (Ergo's default) compare
by; a server on `rfc1459` folds `[]\~` too and may name one channel two ways.

## The connection

`Runtime.Receive` calls `Run`, which reads the channel's connection, dialling
and registering it when it is down, until it fails or is stopped. The
connection belongs to the channel's session, not to `Run`; see
[Sharing the connection](#sharing-the-connection). Reconnecting after a
failure is the engine's: it runs `Run` again, over the same session.

- **Dial.** TCP to `host:port`, then TLS 1.2 or later with the server name
  `host` and the system's roots. A plaintext connection happens only for a
  loopback host with `allow_plaintext_loopback`; the configuration is refused
  otherwise.
- **Capabilities.** The receiver asks for `sasl`, `message-tags`,
  `account-tag`, `server-time`, `echo-message`, `batch`, `draft/chathistory`,
  `labeled-response`, `multi-prefix` and `draft/relaymsg`. A server grants
  what it supports and the receiver degrades on the rest: without
  `account-tag` senders are nicks, without `server-time` a message's time is
  its arrival, without `draft/relaymsg` a bridge's messages look like their
  `nick/service` source. `message-tags` is the one it cannot do without; see
  [The msgid requirement](#the-msgid-requirement).
- **SASL.** `PLAIN` with the account and the `irc.chat.sasl` password, or
  `EXTERNAL` with the client certificate. A server that refuses the login, or
  grants no `sasl` when an account is configured, ends the receiver with
  `unauthorized`, never retried.
- **Joining.** Every configured channel is joined on every connection: a
  server forgets a client's channels with its connection. A refused join (a
  ban, invite only, full, a key) reports the link `degraded` with detail
  `irc.chat.join_denied`; the other channels keep working.
- **A ban.** A server that bans the client (a K-line, `465`, an `ERROR` that
  says so) ends the receiver with `disabled`, never retried, and the session
  with it.
- **A lost connection.** The receiver reconnects inside `Run` up to three
  times in a row, after a backoff of one second doubling to thirty, and a
  connection that registered resets the count. Past that `Run` returns
  `unavailable` and the engine reconnects after its own backoff.
- **The link.** The instance reports `connected` once registered and joined
  and `not connected` when the connection ends (`ReceiverStatus.Link`).
- **What is reported.** `PRIVMSG` and `NOTICE` to a configured channel (or any
  channel the client is in), and private messages. Not reported: the client's
  own messages (echoed by `echo-message`, recognized by the account tag or the
  nick), the server's own notices, HistServ's synthetic join lines, CTCP
  requests and replies (a `/me` action is reported as its text, with an
  `action` claim), a message to a membership prefix (`@#ops`), and a message
  without a `msgid`. The text keeps its IRC formatting codes.

## Receiving

Messages are recorded in lanes, one per target: a target's messages one at a
time in the order read, and up to 8 targets at once. A sink refusal that is
retryable, or a denial, ends `Run` with it; any other refusal drops the
message. A reader stalled behind a slow sink holds at most 64 messages and
then stops reading, so nothing is lost; the server may time the connection out
if it stays stalled.

Each ingress carries the receiver cursor: for each configured channel, the
`msgid` and time of the message handled last, as compact JSON (`{"v":1,"t":{"#room":["<msgid>",<unix ms>]}}`).
A message still being handled in one lane is held below: another lane's cursor
never passes it, so a restart cannot skip it. Private messages and channels
outside the configuration have no entry: their number is not bounded. The
cursor stays under 1024 bytes for the largest configuration (10 channels of 32
bytes, `msgid`s of 32 bytes), and a `msgid` longer than that is left out of its
entry, which then holds the time alone. `Run` reads the cursor when it starts
and keeps its entries; it does not yet replay what the server held while the
client was away (history is not built), so a message sent while the receiver
is down is not recovered.

## Sharing the connection

The adapter implements `adapter.SessionFactory`: the engine holds one session
per channel and channel revision in each process, and every use of the channel
attaches to it: the receiver's `Run` and, as they are built, sends, history
reads and reactions. They share one IRC connection, because a server delivers
a client's own lines, answers its commands and applies its channel joins only
on the connection that registered.

- **Opening.** Opening the session and attaching to it perform no I/O. The
  first operation that needs the connection dials it, with the credentials of
  the instance that needs it, resolved at that dial and not kept; a rotated
  credential takes effect at the next dial.
- **Detaching.** Closing an attached instance releases it and leaves the
  connection up, as does the end of `Run`. The engine closes the session
  (a `QUIT`, then the socket) after it has been idle, when the channel's
  revision changes, and when the engine closes.
- **Redialling.** A connection that ends is not the end of the session: the
  next operation dials again and joins every configured channel again, and
  `Run` returns a retryable error at once, as before. Concurrent users of a
  down connection share one dial. A line written on a connection that ended
  is a retryable `unavailable` when it was not written, and an
  `outcome_unknown` when it was written and no answer came: the second is
  reconciled, never resent.
- **Dead for good.** The session reports itself dead, and the engine opens a
  new one at the next use, when the server refused SASL (`unauthorized`),
  banned the client (`disabled`) or does not grant `message-tags`
  (`disabled`). Until then every operation returns that error without
  dialling. A credential the host refuses, a refused connection and a lost
  connection do not kill the session.
- **Inbound lines.** Receiving is a subscription to the connection's lines
  that survives redials, and so are the other users' (replies to a labeled
  command, history batches). A line that arrives while nobody subscribes is
  not kept: what a receiver missed while it was not attached is for history to
  recover (not built).

### Several processes

Sessions are per process. Processes sharing a store each hold their own
session for a channel, so one account has one connection per process, all
registered under the same configured nick and account. What the server does
with that decides whether it works:

- **Ergo with multiclient** (`accounts.multiclient`, on by default) lets
  several connections log in to one account and share its nick, as bouncer
  clients do. This is the supported setup for more than one process: every
  connection receives the channel's messages, each process's receiver records
  them, and core absorbs the repeats because a message's identity is its
  `msgid`.
- **A server without it** refuses the second registration with `433` (nick in
  use). The connection then registers under the nick with a numeric suffix
  appended (`desk_0`, `desk_1`, ...) so that it comes up; it receives the
  channels' messages like the others but a private message addressed to the
  configured nick reaches only the connection that holds it. Where the server
  also ties the nick to the account, or kicks the older session, run one
  process per account.

## Errors

| Provider answer | Code |
| --- | --- |
| SASL refused, or no `sasl` offered with an account configured | `unauthorized`, final |
| Banned: `465`, or an `ERROR` naming a ban or a K-line, G-line or D-line | `disabled`, final |
| No `message-tags` granted | `disabled`, final |
| A credential the host refuses | the host's error, as is |
| Connection refused, dropped, timed out, TLS handshake or certificate failure | `transient`, retried in `Run`, then `unavailable` |

## Limits

| What | Limit |
| --- | --- |
| Configured channels | 10, of at most 32 bytes |
| Handled at once | 8 targets, 64 messages held |
| `msgid` | at most 128 bytes, no colon |
| Line | the server's: 512 bytes and 8191 bytes of tags |

## How it is tested

The shared adapter suite (`conformance.RunAdapterSuite`) runs twice, per room
(every peer speaks in one channel) and per contact (every peer is a private
query), against a scripted IRC server on a loopback listener. The server
answers registration with the capability lines of Ergo 2.19.1 (CAP LS 302 in
two lines, ACK per capability, the `005` tokens), checks the SASL `PLAIN`
payload against the account and the credential the host resolves, and sends the
suite's events as tagged `PRIVMSG` lines when the client joins. An event counts
acknowledged when the receiver handled its message without a refusal. The
descriptor declares `receive` alone, so the suite's outbound cases do not run;
the session cases run when they need nothing outbound (a second receiver is
refused without a connection) and the rest skip until a capability is
declared. The scripted server counts and severs its connections for them.
The suite's private-audience case is not expressible: IRC has no private
channel message.

Package tests cover the session over the same server: no I/O until the first
operation, one connection for a receiver and an outbound instance, the
credentials of whoever dials, a detach that leaves the connection, a redial
that joins every channel again, one dial for concurrent users, the final
conditions that close `Done`, the nick fallback, labeled sends and batches,
and subscriptions across a redial. They also port the cases of the code this
adapter comes from, over the same server: capability negotiation and SASL (a wrong password, no `sasl`, a server
without `message-tags`, a ban at registration and after it), a reconnect that
joins every channel again, retry budget and backoff curve, a cancel that sends
`QUIT` and returns even when the server never hangs up, TLS (the certificate
verified for the host name, an untrusted one, a wrong name and TLS 1.1 refused,
`EXTERNAL` with a client certificate), attribution (account, nick, relayed
message, the relay shape alone as no trigger), every skip, server time, tag
order, the recorded `CHATHISTORY` batch with its HistServ line, a mentions-only
channel, CTCP, and the cursor (held below a message in flight, resumed, its
bound at the largest configuration), lanes and a slow sink losing nothing.

The server is a stand-in written from Ergo's recorded output, not the real
thing. Nothing here has run against a live server, and there are no recorded
exchanges.

## Known limits

- Receive only: sending, history, membership and the rest are not built; see
  [Not declared](#not-declared).
- A message sent while the receiver is down is not recovered; history will
  read it.
- A server without `message-tags` is not served; there is no degraded mode
  with made-up message IDs.
- Names are folded with the ASCII casemapping only.
- Nothing is verified against a live server; the adapter stays experimental
  until traffic is recorded and committed ([Compatibility](../compatibility.md)).
