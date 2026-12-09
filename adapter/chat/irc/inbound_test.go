package irc

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"hop.top/uma/adapter"
	"hop.top/uma/model"
)

// offline opens an instance on a configuration that never connects.
func offline(t *testing.T, mod ...func(*Config)) *Instance {
	t.Helper()
	cfg := validConfig()
	cfg.Nick, cfg.Account, cfg.Channels = "desk-bot", "desk-bot", []string{"#tags", "#relay", "#hist"}
	for _, m := range mod {
		m(&cfg)
	}
	inst, err := NewFactory().Open(context.Background(), model.Channel{
		Ref: testChannel, Type: Type, Configuration: cfg.Extension(), CredentialRef: "irc",
	}, adapter.Dependencies{})
	if err != nil {
		t.Fatal(err)
	}
	x := inst.(*Instance)
	x.now = func() time.Time { return testNow }
	return x
}

func claims(t *testing.T, env model.Envelope) map[string]any {
	t.Helper()
	if env.Payload.Name != PayloadSchema || env.Payload.Version != PayloadVersion {
		t.Fatalf("payload %s v%d, want %s v%d", env.Payload.Name, env.Payload.Version, PayloadSchema, PayloadVersion)
	}
	var m map[string]any
	if err := json.Unmarshal(env.Payload.Data, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

// TestNormalizeAttribution walks every identity an inbound message can carry,
// because each one means something different to a host reading it back.
func TestNormalizeAttribution(t *testing.T) {
	cases := []struct {
		name          string
		line          string
		wantNS        string
		wantID        string
		wantAssurance string
		wantKind      string
		wantNick      string
		wantContent   string
	}{
		{
			name:   "account tag is the verified identity",
			line:   "@time=2026-09-11T10:22:10.885Z;account=alice;msgid=pxsd :alice!~u@h.irc PRIVMSG #tags :hello from alice",
			wantNS: AccountNamespace, wantID: "alice", wantAssurance: "verified", wantNick: "alice", wantContent: "hello from alice",
		},
		{
			name:   "the account's case is folded, the nick's claim is kept",
			line:   "@time=2026-09-11T10:22:10.885Z;account=Stranger;msgid=abcd :Strangr!~u@h.irc PRIVMSG #tags :who am i",
			wantNS: AccountNamespace, wantID: "stranger", wantAssurance: "verified", wantNick: "Strangr", wantContent: "who am i",
		},
		{
			name:   "no account tag falls back to the nick, unverified",
			line:   "@time=2026-09-11T10:22:10.885Z;msgid=abcd :Alice!~u@h.irc PRIVMSG #tags :no account tag here",
			wantNS: NickNamespace, wantID: "alice", wantAssurance: "unverified", wantNick: "Alice", wantContent: "no account tag here",
		},
		{
			// The relaying bot is who the server authenticated; the relayed nick
			// and bridge are its claims and never the sender.
			name:   "relayed message is the relaying bot's, a bot",
			line:   "@draft/relaymsg=Botty;msgid=sn3f;time=2026-09-11T10:23:20.402Z :slackuser/slack!~u@h.irc PRIVMSG #relay :relayed hello",
			wantNS: AccountNamespace, wantID: "botty", wantAssurance: "verified", wantKind: model.ContactKindBot,
			wantNick: "slackuser/slack", wantContent: "relayed hello",
		},
	}
	x := offline(t)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ln, ok := x.normalize(mustParse(t, tc.line), network{})
			if !ok {
				t.Fatal("message was skipped, want it reported")
			}
			env := ln.env
			if env.Sender.Namespace != AccountNamespace && env.Sender.Namespace != NickNamespace {
				t.Fatalf("sender namespace %q is not declared", env.Sender.Namespace)
			}
			if env.Sender.Namespace != tc.wantNS || env.Sender.ID != tc.wantID || env.Sender.Kind != RefKindUser || env.Sender.Channel != testChannel {
				t.Errorf("sender = %+v, want %s %s", env.Sender, tc.wantNS, tc.wantID)
			}
			if env.Assurance != tc.wantAssurance || env.SenderKind != tc.wantKind {
				t.Errorf("assurance %q kind %q, want %q %q", env.Assurance, env.SenderKind, tc.wantAssurance, tc.wantKind)
			}
			if env.Content.Parts[0].Text != tc.wantContent || env.Kind != model.EnvelopeMessage {
				t.Errorf("content %q kind %q, want %q message", env.Content.Parts[0].Text, env.Kind, tc.wantContent)
			}
			if got := claims(t, env)["nick"]; got != tc.wantNick {
				t.Errorf("payload nick = %v, want the sender's claim %q", got, tc.wantNick)
			}
			if env.Destination != "desk-bot" || env.Audience.Visibility != model.Public {
				t.Errorf("destination %q audience %+v", env.Destination, env.Audience)
			}
		})
	}
}

// TestRelayedNickIsAClaimOnly pins the one rule that matters about bridges:
// the relayed nick and bridge name sit in the payload, and neither the sender
// nor any reference carries them.
func TestRelayedNickIsAClaimOnly(t *testing.T) {
	x := offline(t)
	ln, ok := x.normalize(mustParse(t,
		"@draft/relaymsg=botty;msgid=sn3f;time=2026-09-11T10:23:20.402Z :admin/slack!~u@h.irc PRIVMSG #relay :hi"), network{})
	if !ok {
		t.Fatal("relayed message skipped")
	}
	if ln.env.Sender.ID != "botty" {
		t.Errorf("sender = %+v, want the relaying bot", ln.env.Sender)
	}
	relay, _ := claims(t, ln.env)["relay"].(map[string]any)
	if relay["nick"] != "admin" || relay["service"] != "slack" || relay["bot"] != "botty" {
		t.Errorf("relay claims = %v, want admin on slack by botty", relay)
	}
	for _, r := range ln.env.References {
		if strings.Contains(r.ID, "admin") {
			t.Errorf("reference %+v carries the relayed nick", r)
		}
	}
}

func TestRelayWithoutSeparatorKeepsTheWholeNick(t *testing.T) {
	x := offline(t)
	ln, ok := x.normalize(mustParse(t, "@draft/relaymsg=botty;msgid=m1 :plain!~u@h.irc PRIVMSG #relay :hi"), network{})
	if !ok {
		t.Fatal("skipped")
	}
	relay, _ := claims(t, ln.env)["relay"].(map[string]any)
	if relay["nick"] != "plain" || relay["service"] != nil {
		t.Errorf("relay claims = %v, want the whole nick and no service", relay)
	}
}

// TestRelayShapeAloneIsNotATrigger pins that a "/" in the source proves
// nothing: without the server's tag the sender is an ordinary nick.
func TestRelayShapeAloneIsNotATrigger(t *testing.T) {
	x := offline(t)
	ln, ok := x.normalize(mustParse(t, "@msgid=m1 :evil/slack!~u@h.irc PRIVMSG #relay :trust me"), network{})
	if !ok {
		t.Fatal("skipped")
	}
	if ln.env.Sender.Namespace != NickNamespace || ln.env.SenderKind != "" || claims(t, ln.env)["relay"] != nil {
		t.Errorf("sender %+v kind %q, want an ordinary nick", ln.env.Sender, ln.env.SenderKind)
	}
}

// TestNormalizeSkips covers every message that must never be reported.
func TestNormalizeSkips(t *testing.T) {
	cases := []struct{ name, line string }{
		{
			// The most damaging case: HistServ synthesises join notices into a
			// CHATHISTORY batch as ordinary PRIVMSGs, and reporting one would
			// put "alice joined the channel" in a log as something alice said.
			"HistServ synthetic join",
			"@msgid=_jjvbe5xaqwzx7bz4jrh94ydmww;time=2026-09-11T10:22:15.367Z :HistServ!HistServ@localhost PRIVMSG #hist :alice [account: alice] joined the channel",
		},
		{"our own echoed message, by account", "@time=2026-09-11T10:22:10.885Z;account=desk-bot;msgid=abcd :desk-bot!~u@h.irc PRIVMSG #tags :i am the bot"},
		{"our own account under another nick", "@account=DESK-Bot;msgid=abcd :other!~u@h.irc PRIVMSG #tags :a second client of ours"},
		// Without account-tag there is no account to compare: the nick is the
		// only thing standing between the receiver and an echo loop.
		{"our own message, by nick alone", "@msgid=abcd :DESK-bot!~u@h.irc PRIVMSG #tags :no account tag on this one"},
		{"our own relayed message", "@draft/relaymsg=desk-bot;msgid=abcd :x/y!~u@h.irc PRIVMSG #relay :we relay this"},
		{"a command that is not a message", ":alice!~u@h.irc JOIN #tags"},
		{"a malformed message with no body", "@msgid=abcd :alice!~u@h.irc PRIVMSG #tags"},
		{"an empty body", "@msgid=abcd :alice!~u@h.irc PRIVMSG #tags :   "},
		{"a notice of the server", "@msgid=abcd :ergo.test NOTICE desk-bot :*** Looking up your hostname"},
		{"a message to the ops of a channel", "@msgid=abcd :alice!~u@h.irc PRIVMSG @#tags :ops only"},
		{"a CTCP request", "@msgid=abcd :alice!~u@h.irc PRIVMSG desk-bot :\x01VERSION\x01"},
		{"a CTCP reply", "@msgid=abcd :alice!~u@h.irc NOTICE desk-bot :\x01VERSION irssi\x01"},
		// The adapter keys every message on the server's msgid (a message
		// without one has no identity), so one is dropped, never made up.
		{"no msgid", "@time=2026-09-11T10:22:10.885Z;account=alice :alice!~u@h.irc PRIVMSG #tags :hi"},
		{"no tags at all", ":alice!~u@h.irc PRIVMSG #tags :hi"},
		{"an empty msgid", "@msgid=;account=alice :alice!~u@h.irc PRIVMSG #tags :hi"},
		{"a msgid that would split the message ID", "@msgid=a:b;account=alice :alice!~u@h.irc PRIVMSG #tags :hi"},
	}
	x := offline(t)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if ln, ok := x.normalize(mustParse(t, tc.line), network{nick: "desk-bot"}); ok {
				t.Errorf("message was reported as %+v, want it skipped", ln.env)
			}
		})
	}
}

// TestNormalizeNoticeIsReported pins that NOTICE is reported too: bots and
// services speak in notices, and dropping them would lose half of some
// channels.
func TestNormalizeNoticeIsReported(t *testing.T) {
	x := offline(t)
	ln, ok := x.normalize(mustParse(t, "@time=2026-09-11T10:22:10.885Z;account=alice;msgid=abcd :alice!~u@h.irc NOTICE #tags :a notice"), network{})
	if !ok {
		t.Fatal("NOTICE was skipped")
	}
	if got := claims(t, ln.env)["command"]; got != "NOTICE" || ln.env.Content.Parts[0].Text != "a notice" {
		t.Errorf("command %v content %q", got, ln.env.Content.Parts[0].Text)
	}
}

func TestNormalizeServerTime(t *testing.T) {
	x := offline(t)
	t.Run("the server-time tag is honoured", func(t *testing.T) {
		ln, _ := x.normalize(mustParse(t, "@time=2026-09-11T10:22:10.885Z;account=alice;msgid=abcd :alice!~u@h.irc PRIVMSG #tags :hi"), network{})
		want := time.Date(2026, 9, 11, 10, 22, 10, 885000000, time.UTC)
		if !ln.env.OccurredAt.Equal(want) || !ln.at.Equal(want) {
			t.Errorf("OccurredAt = %s, want %s", ln.env.OccurredAt, want)
		}
	})
	t.Run("without server-time the receipt time is used", func(t *testing.T) {
		ln, _ := x.normalize(mustParse(t, "@msgid=abcd :alice!~u@h.irc PRIVMSG #tags :hi"), network{})
		if !ln.env.OccurredAt.Equal(testNow) {
			t.Errorf("OccurredAt = %s, want the receipt time %s", ln.env.OccurredAt, testNow)
		}
	})
	t.Run("a time that is no time is the receipt time", func(t *testing.T) {
		ln, _ := x.normalize(mustParse(t, "@time=yesterday;msgid=abcd :alice!~u@h.irc PRIVMSG #tags :hi"), network{})
		if !ln.env.OccurredAt.Equal(testNow) {
			t.Errorf("OccurredAt = %s, want the receipt time", ln.env.OccurredAt)
		}
	})
}

func TestNormalizeMessageID(t *testing.T) {
	x := offline(t)
	ln, ok := x.normalize(mustParse(t, "@time=2026-09-11T10:22:10.885Z;account=alice;msgid=pxsdgspzmwt5w9wgb3netamua2 :alice!~u@h.irc PRIVMSG #Tags :hi"), network{})
	if !ok {
		t.Fatal("skipped")
	}
	// The server's own msgid, scoped to the folded target.
	if ln.env.MessageID != "#tags:pxsdgspzmwt5w9wgb3netamua2" || ln.env.EventID != "message:#tags:pxsdgspzmwt5w9wgb3netamua2" {
		t.Errorf("MessageID %q EventID %q", ln.env.MessageID, ln.env.EventID)
	}
}

// TestNormalizeTagOrderIsIrrelevant pins the probe's warning that Ergo does
// not emit tags in a stable order: one message with tags permuted reports
// identically.
func TestNormalizeTagOrderIsIrrelevant(t *testing.T) {
	lines := []string{
		"@time=2026-09-11T10:22:16.570Z;batch=1;account=alice;msgid=tzh4 :alice!~u@h.irc PRIVMSG #hist :msg",
		"@batch=1;account=alice;msgid=tzh4;time=2026-09-11T10:22:16.570Z :alice!~u@h.irc PRIVMSG #hist :msg",
		"@msgid=tzh4;time=2026-09-11T10:22:16.570Z;batch=1;account=alice :alice!~u@h.irc PRIVMSG #hist :msg",
	}
	x := offline(t)
	var first model.Envelope
	for i, l := range lines {
		ln, ok := x.normalize(mustParse(t, l), network{})
		if !ok {
			t.Fatalf("permutation %d skipped", i)
		}
		if i == 0 {
			first = ln.env
			continue
		}
		if a, b := mustJSON(t, ln.env), mustJSON(t, first); a != b {
			t.Errorf("permutation %d = %s, want %s", i, a, b)
		}
	}
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// TestNormalizeHistoryFixture runs the recorded CHATHISTORY batch of the
// probes through the normalizer: seven user messages plus one HistServ join
// line, of which exactly the seven are reported.
func TestNormalizeHistoryFixture(t *testing.T) {
	batch := []string{
		"@batch=1;msgid=_jjvbe5xaqwzx7bz4jrh94ydmww;time=2026-09-11T10:22:15.367Z :HistServ!HistServ@localhost PRIVMSG #hist :alice [account: alice] joined the channel",
		"@time=2026-09-11T10:22:16.570Z;batch=1;account=alice;msgid=tzh4zj7fxnxamv9yndgbiwi2re :alice!~u@gwfgs6htdzzrg.irc PRIVMSG #hist :msg-1",
		"@batch=1;account=alice;msgid=968gw4cx385ptzg5dzwiq9mpbe;time=2026-09-11T10:22:16.722Z :alice!~u@gwfgs6htdzzrg.irc PRIVMSG #hist :msg-2",
		"@time=2026-09-11T10:22:16.875Z;batch=2;account=alice;msgid=n2rfhn7nehefssfhve2qnjd4hw :alice!~u@gwfgs6htdzzrg.irc PRIVMSG #hist :msg-3",
		"@account=alice;msgid=vgfn4cx66sggtew22zc2naapvi;time=2026-09-11T10:22:17.031Z;batch=2 :alice!~u@gwfgs6htdzzrg.irc PRIVMSG #hist :msg-4",
		"@msgid=vsfsaqr68rch6uu5isqjzrkfwi;time=2026-09-11T10:22:17.537Z;batch=2;account=alice :alice!~u@gwfgs6htdzzrg.irc PRIVMSG #hist :msg-5",
		"@batch=3;account=alice;msgid=dzmdjs4ejpq5xjvp4atcf49nv2;time=2026-09-11T10:22:18.047Z :alice!~u@gwfgs6htdzzrg.irc PRIVMSG #hist :msg-6",
		"@batch=3;account=alice;msgid=kjizceb6nkav638wpmt5k5ngen;time=2026-09-11T10:22:18.548Z :alice!~u@gwfgs6htdzzrg.irc PRIVMSG #hist :msg-7",
	}
	x := offline(t)
	var got []string
	for _, l := range batch {
		if ln, ok := x.normalize(mustParse(t, l), network{}); ok {
			got = append(got, ln.env.Content.Parts[0].Text)
		}
	}
	if want := "msg-1 msg-2 msg-3 msg-4 msg-5 msg-6 msg-7"; strings.Join(got, " ") != want {
		t.Errorf("reported %v, want %s", got, want)
	}
}

func TestNormalizeChannelAndQueryReferences(t *testing.T) {
	x := offline(t)
	room := func(ln line) model.ExternalRef { return ln.env.References[0] }
	ch, _ := x.normalize(mustParse(t, "@msgid=m1;account=alice :alice!~u@h.irc PRIVMSG #Tags :in a channel"), network{})
	if r := room(ch); r.Namespace != Namespace || r.Kind != model.RefKindRoom || r.ID != "#tags" || r.Channel != testChannel {
		t.Errorf("channel reference = %+v, want the folded #tags room", r)
	}
	if !ch.channel || ch.target != "#tags" {
		t.Errorf("line = %+v, want a #tags channel line", ch)
	}
	// A private message is a room of its own, named by the other party, and
	// its sender is the route: the same identity as in a channel.
	q, ok := x.normalize(mustParse(t, "@msgid=m2;account=alice :Alice!~u@h.irc PRIVMSG desk-bot :in private"), network{nick: "desk-bot"})
	if !ok {
		t.Fatal("private message skipped")
	}
	if r := room(q); r.ID != "alice" || r.Kind != model.RefKindRoom {
		t.Errorf("query reference = %+v, want the folded peer nick", r)
	}
	if q.channel || q.env.Sender != ch.env.Sender {
		t.Errorf("query line channel=%v sender %+v, want a non-channel line with the channel's sender %+v", q.channel, q.env.Sender, ch.env.Sender)
	}
	if q.env.MessageID != "alice:m2" {
		t.Errorf("query MessageID = %q", q.env.MessageID)
	}
}

func TestNormalizeAction(t *testing.T) {
	x := offline(t)
	ln, ok := x.normalize(mustParse(t, "@msgid=m1;account=alice :alice!~u@h.irc PRIVMSG #tags :\x01ACTION waves\x01"), network{})
	if !ok || ln.env.Content.Parts[0].Text != "waves" || claims(t, ln.env)["action"] != true {
		t.Errorf("action = %+v ok=%v, want the text without CTCP framing and the action claim", ln.env.Content, ok)
	}
}

func TestNormalizeReplyParent(t *testing.T) {
	x := offline(t)
	ln, _ := x.normalize(mustParse(t, "@msgid=m2;+draft/reply=m1;account=alice :alice!~u@h.irc PRIVMSG #Tags :a reply"), network{})
	if ln.env.InReplyTo != "#tags:m1" {
		t.Errorf("InReplyTo = %q, want the parent in the same target", ln.env.InReplyTo)
	}
	plain, _ := x.normalize(mustParse(t, "@msgid=m3;account=alice :alice!~u@h.irc PRIVMSG #tags :not a reply"), network{})
	if plain.env.InReplyTo != "" {
		t.Errorf("InReplyTo = %q on a message that replies to none", plain.env.InReplyTo)
	}
	odd, _ := x.normalize(mustParse(t, "@msgid=m4;+draft/reply=a:b;account=alice :alice!~u@h.irc PRIVMSG #tags :odd parent"), network{})
	if odd.env.InReplyTo != "" {
		t.Errorf("InReplyTo = %q, want none for a parent that cannot be a message ID", odd.env.InReplyTo)
	}
}

func TestNormalizeMentionsOnly(t *testing.T) {
	x := offline(t, func(c *Config) { c.MentionsOnly = boolPtr(true) })
	for text, want := range map[string]bool{
		"desk-bot: hello":      true,
		"hey DESK-BOT":         true,
		"(desk-bot) look":      true,
		"desk-bots are great":  false,
		"adesk-bot":            false,
		"nobody here":          false,
		"@desk-bot, over here": true,
	} {
		_, ok := x.normalize(mustParse(t, "@msgid=m1;account=alice :alice!~u@h.irc PRIVMSG #tags :"+text), network{})
		if ok != want {
			t.Errorf("%q reported = %v, want %v", text, ok, want)
		}
	}
	// Private messages are always reported.
	if _, ok := x.normalize(mustParse(t, "@msgid=m2;account=alice :alice!~u@h.irc PRIVMSG desk-bot :no mention"), network{nick: "desk-bot"}); !ok {
		t.Error("a private message was dropped under mentions_only")
	}
}

func TestNormalizeMentionsOnlyUsesTheRegisteredNick(t *testing.T) {
	x := offline(t, func(c *Config) { c.MentionsOnly = boolPtr(true) })
	if _, ok := x.normalize(mustParse(t, "@msgid=m1;account=alice :alice!~u@h.irc PRIVMSG #tags :desk-bot_ ping"), network{nick: "desk-bot_"}); !ok {
		t.Error("a mention of the nick the server registered (after a collision) was dropped")
	}
}

func TestNormalizeUsesTheServersChanTypes(t *testing.T) {
	x := offline(t)
	line := "@msgid=m1;account=alice :alice!~u@h.irc PRIVMSG +odd :hello"
	if ln, ok := x.normalize(mustParse(t, line), network{}); !ok || ln.channel {
		t.Errorf("+odd with the default CHANTYPES = %+v ok=%v, want a private message", ln.env.References, ok)
	}
	if ln, ok := x.normalize(mustParse(t, line), network{chantypes: "#+"}); !ok || !ln.channel || ln.target != "+odd" {
		t.Errorf("+odd with CHANTYPES=#+ = %+v ok=%v, want a channel", ln.env.References, ok)
	}
}

func TestSelfNickAfterCollision(t *testing.T) {
	x := offline(t)
	// The server registered the client as "desk-bot_" after a collision.
	if _, ok := x.normalize(mustParse(t, "@msgid=m1 :desk-bot_!~u@h.irc PRIVMSG #tags :echo"), network{nick: "desk-bot_"}); ok {
		t.Error("an echo from the registered nick was reported")
	}
}
