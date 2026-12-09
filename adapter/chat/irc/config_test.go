package irc

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"hop.top/uma/model"
)

func validConfig() Config {
	return Config{Host: "irc.example.org", Nick: "desk", Account: "desk", Channels: []string{"#room"}}
}

func TestConfigValidates(t *testing.T) {
	cases := []struct {
		name string
		mod  func(*Config)
		want string // field of the first issue, "" for none
	}{
		{"valid", func(*Config) {}, ""},
		{"valid ip host", func(c *Config) { c.Host = "192.0.2.7" }, ""},
		{"no account, no sasl", func(c *Config) { c.Account = "" }, ""},
		{"external without account", func(c *Config) { c.Account, c.SASLMechanism = "", SASLExternal }, ""},
		{"no host", func(c *Config) { c.Host = "" }, "host"},
		{"host with port", func(c *Config) { c.Host = "irc.example.org:6697" }, "host"},
		{"host with scheme", func(c *Config) { c.Host = "ircs://irc.example.org" }, "host"},
		{"port out of range", func(c *Config) { c.Port = 70000 }, "port"},
		{"negative port", func(c *Config) { c.Port = -1 }, "port"},
		{"no nick", func(c *Config) { c.Nick = "" }, "nick"},
		{"nick with space", func(c *Config) { c.Nick = "de sk" }, "nick"},
		{"nick starting with digit", func(c *Config) { c.Nick = "1desk" }, "nick"},
		{"nick too long", func(c *Config) { c.Nick = strings.Repeat("a", 33) }, "nick"},
		{"account with space", func(c *Config) { c.Account = "de sk" }, "account"},
		{"plaintext remote", func(c *Config) { c.TLS = boolPtr(false); c.AllowPlaintextLoopback = true }, "tls"},
		{"plaintext without the flag", func(c *Config) { c.Host = "127.0.0.1"; c.TLS = boolPtr(false) }, "tls"},
		{"plaintext loopback ip", func(c *Config) {
			c.Host, c.TLS, c.AllowPlaintextLoopback = "127.0.0.1", boolPtr(false), true
		}, ""},
		{"plaintext localhost", func(c *Config) {
			c.Host, c.TLS, c.AllowPlaintextLoopback = "localhost", boolPtr(false), true
		}, ""},
		{"plaintext ipv6 loopback", func(c *Config) {
			c.Host, c.TLS, c.AllowPlaintextLoopback = "::1", boolPtr(false), true
		}, ""},
		{"unknown mechanism", func(c *Config) { c.SASLMechanism = "scram" }, "sasl_mechanism"},
		{"plain without account", func(c *Config) { c.Account, c.SASLMechanism = "", SASLPlain }, "sasl_mechanism"},
		{"external in the clear", func(c *Config) {
			c.Host, c.TLS, c.AllowPlaintextLoopback, c.SASLMechanism = "127.0.0.1", boolPtr(false), true, SASLExternal
		}, "sasl_mechanism"},
		{"ten channels", func(c *Config) { c.Channels = numbered(10) }, ""},
		{"eleven channels", func(c *Config) { c.Channels = numbered(11) }, "channels"},
		{"channel without sigil", func(c *Config) { c.Channels = []string{"room"} }, "channels"},
		{"channel with comma", func(c *Config) { c.Channels = []string{"#a,#b"} }, "channels"},
		{"channel with space", func(c *Config) { c.Channels = []string{"#a b"} }, "channels"},
		{"channel too long", func(c *Config) { c.Channels = []string{"#" + strings.Repeat("a", 32)} }, "channels"},
		{"channel at the bound", func(c *Config) { c.Channels = []string{"#" + strings.Repeat("a", 31)} }, ""},
		{"channel with a quote", func(c *Config) { c.Channels = []string{`#a"b`} }, "channels"},
		{"channel repeated by case", func(c *Config) { c.Channels = []string{"#Room", "#room"} }, "channels"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := validConfig()
			tc.mod(&c)
			issues := NewFactory().Validate(c.Extension())
			switch {
			case tc.want == "" && len(issues) > 0:
				t.Fatalf("issues = %+v, want none", issues)
			case tc.want != "" && (len(issues) == 0 || !strings.HasSuffix(issues[0].Field, "."+tc.want)):
				t.Fatalf("issues = %+v, want one on %s", issues, tc.want)
			}
		})
	}
}

func numbered(n int) []string {
	var out []string
	for i := range n {
		out = append(out, "#c"+string(rune('a'+i)))
	}
	return out
}

func TestConfigRefusesUnknownFieldsAndSchemas(t *testing.T) {
	f := NewFactory()
	ext := validConfig().Extension()
	ext.Data = []byte(`{"host":"irc.example.org","nick":"desk","server_password":"x"}`)
	if issues := f.Validate(ext); len(issues) == 0 || issues[0].Field != "configuration.data" {
		t.Errorf("unknown field: issues = %+v, want one on configuration.data", issues)
	}
	ext.Data = []byte(`{"host":"irc.example.org","nick":"desk"} {}`)
	if issues := f.Validate(ext); len(issues) == 0 {
		t.Error("trailing data accepted")
	}
	for _, x := range []model.Extension{
		{Name: "irc.chat.config", Version: 2, Data: []byte(`{}`)},
		{Name: "discord.chat.config", Version: 1, Data: []byte(`{}`)},
	} {
		if issues := f.Validate(x); len(issues) != 1 || issues[0].Code != string(model.SchemaMismatch) {
			t.Errorf("%s v%d: issues = %+v, want a schema mismatch", x.Name, x.Version, issues)
		}
	}
}

func TestConfigDefaults(t *testing.T) {
	c := validConfig()
	if !c.useTLS() || c.port() != 6697 {
		t.Errorf("default = tls %v port %d, want tls on 6697", c.useTLS(), c.port())
	}
	c.TLS = boolPtr(false)
	if c.port() != 6667 {
		t.Errorf("plaintext default port = %d, want 6667", c.port())
	}
	c.Port = 7000
	if c.port() != 7000 || c.address() != "irc.example.org:7000" {
		t.Errorf("port %d address %q, want the configured port", c.port(), c.address())
	}
	if validConfig().mentionsOnly() {
		t.Error("mentions_only defaults to false")
	}
	switch c := validConfig(); {
	case c.mechanism() != SASLPlain:
		t.Errorf("mechanism with an account = %q, want plain", c.mechanism())
	case func() bool { c.Account = ""; return c.mechanism() != "" }():
		t.Error("mechanism without an account or a choice must be none")
	}
}

func TestConfigRoundTrips(t *testing.T) {
	c := validConfig()
	c.MentionsOnly = boolPtr(true)
	var back Config
	if err := json.Unmarshal(c.Extension().Data, &back); err != nil {
		t.Fatal(err)
	}
	if back.Host != c.Host || !back.mentionsOnly() || !slices.Equal(back.Channels, c.Channels) {
		t.Errorf("round trip = %+v, want %+v", back, c)
	}
}

func TestDestinationIsAccountElseNick(t *testing.T) {
	c := validConfig()
	c.Account, c.Nick = "Desk", "Bot"
	if got := c.destination(); got != "desk" {
		t.Errorf("destination = %q, want the folded account", got)
	}
	c.Account = ""
	if got := c.destination(); got != "bot" {
		t.Errorf("destination = %q, want the folded nick", got)
	}
}
