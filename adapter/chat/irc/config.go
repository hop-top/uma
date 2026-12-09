package irc

import (
	"bytes"
	"encoding/json"
	"net"
	"regexp"
	"strconv"
	"strings"

	"hop.top/uma/model"
)

// ConfigSchema and ConfigVersion name the channel configuration.
const (
	ConfigSchema         = string(model.TypeIrcChat) + ".config"
	ConfigVersion uint32 = 1
)

// Bounds of a configuration.
const (
	// MaxChannels bounds Config.Channels. The receiver cursor holds one
	// entry per configured channel and a cursor is at most 1024 bytes.
	MaxChannels = 10
	// MaxChannelNameBytes bounds a configured channel name, sigil included.
	MaxChannelNameBytes = 32
	// DefaultTLSPort and DefaultPlainPort are the ports Config.Port
	// defaults to.
	DefaultTLSPort   = 6697
	DefaultPlainPort = 6667
)

// SASL mechanisms of Config.SASLMechanism.
const (
	SASLPlain    = "plain"
	SASLExternal = "external"
)

// Config is the data of a channel configuration. One channel is one (server,
// account): the connection of one client to one IRC server.
type Config struct {
	// Host is the server's host name or IP address, without port. Required.
	Host string `json:"host"`
	// Port is the server's port; zero is 6697 with TLS, 6667 without.
	Port int `json:"port,omitempty"`
	// TLS connects over TLS 1.2 or later, verifying the server's name
	// against Host. Unset is true. Without it the connection is plaintext,
	// which AllowPlaintextLoopback permits to a loopback host only.
	TLS *bool `json:"tls,omitempty"`
	// AllowPlaintextLoopback permits a plaintext connection (TLS false) to
	// a loopback host (localhost, 127.0.0.0/8, ::1), for a server on the
	// same machine and for tests. No other host is ever dialled in the clear.
	AllowPlaintextLoopback bool `json:"allow_plaintext_loopback,omitempty"`
	// Nick is the nickname to register. Required.
	Nick string `json:"nick"`
	// Account is the services account to log in as with SASL. Empty
	// connects without authentication, unless SASLMechanism is external.
	Account string `json:"account,omitempty"`
	// SASLMechanism is "plain" (the credential irc.chat.sasl is a password)
	// or "external" (it is a client certificate). Empty is plain when
	// Account is set and no authentication otherwise.
	SASLMechanism string `json:"sasl_mechanism,omitempty"`
	// Channels are the channels to join on every connection, at most
	// MaxChannels, each at most MaxChannelNameBytes printable ASCII bytes.
	Channels []string `json:"channels,omitempty"`
	// MentionsOnly reports a channel message only when it mentions the
	// nick; private messages are always reported. Unset is false.
	MentionsOnly *bool `json:"mentions_only,omitempty"`
}

var (
	nickPattern    = regexp.MustCompile("^[A-Za-z\\[\\]\\\\`_^{|}][A-Za-z0-9\\[\\]\\\\`_^{|}-]{0,31}$")
	accountPattern = regexp.MustCompile(`^[\x21-\x7e]{1,64}$`)
	channelPattern = regexp.MustCompile(`^[#&][\x21-\x7e]{1,31}$`)
	hostPattern    = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9.-]{0,251}[A-Za-z0-9])?$`)
)

func (c Config) useTLS() bool { return c.TLS == nil || *c.TLS }

func (c Config) mentionsOnly() bool { return c.MentionsOnly != nil && *c.MentionsOnly }

// port is Port with its default.
func (c Config) port() int {
	switch {
	case c.Port != 0:
		return c.Port
	case c.useTLS():
		return DefaultTLSPort
	}
	return DefaultPlainPort
}

// address is the server's host:port.
func (c Config) address() string { return net.JoinHostPort(c.Host, strconv.Itoa(c.port())) }

// mechanism is SASLMechanism with its default; empty is no authentication.
func (c Config) mechanism() string {
	if c.SASLMechanism == "" && c.Account != "" {
		return SASLPlain
	}
	return c.SASLMechanism
}

// destination is what the channel's inbound messages are addressed to: the
// account the client is logged in as, else its nick.
func (c Config) destination() string {
	if c.Account != "" {
		return fold(c.Account)
	}
	return fold(c.Nick)
}

// Extension returns c as a channel configuration.
func (c Config) Extension() model.Extension {
	data, _ := json.Marshal(c) // a Config always encodes
	return model.Extension{Name: ConfigSchema, Version: ConfigVersion, Data: data}
}

// loopback reports whether host names this machine.
func loopback(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func parseConfig(x model.Extension) (Config, []model.ValidationIssue) {
	var c Config
	if x.Name != ConfigSchema || x.Version != ConfigVersion {
		return c, []model.ValidationIssue{{
			Field: "configuration", Code: string(model.SchemaMismatch),
			Message: "want " + ConfigSchema + " version 1",
		}}
	}
	if len(x.Data) > 0 {
		dec := json.NewDecoder(bytes.NewReader(x.Data))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&c); err != nil || dec.More() {
			return Config{}, []model.ValidationIssue{issue("configuration.data", "must be an irc.chat configuration")}
		}
	}
	var issues []model.ValidationIssue
	bad := func(field, msg string) {
		issues = append(issues, issue("configuration.data."+field, msg))
	}
	if !hostPattern.MatchString(c.Host) && net.ParseIP(c.Host) == nil {
		bad("host", "required: a host name or IP address, without port")
	}
	if c.Port < 0 || c.Port > 65535 {
		bad("port", "must be 1 to 65535")
	}
	if !c.useTLS() && (!c.AllowPlaintextLoopback || !loopback(c.Host)) {
		bad("tls", "false is accepted only with allow_plaintext_loopback and a loopback host")
	}
	if !nickPattern.MatchString(c.Nick) {
		bad("nick", "required: an IRC nickname of at most 32 characters")
	}
	if c.Account != "" && !accountPattern.MatchString(c.Account) {
		bad("account", "must be 1 to 64 printable characters without spaces")
	}
	switch c.SASLMechanism {
	case "", SASLExternal:
	case SASLPlain:
		if c.Account == "" {
			bad("sasl_mechanism", "plain needs account")
		}
	default:
		bad("sasl_mechanism", "must be \"plain\" or \"external\"")
	}
	if c.mechanism() == SASLExternal && !c.useTLS() {
		bad("sasl_mechanism", "external needs a TLS connection: it authenticates with the client certificate")
	}
	if len(c.Channels) > MaxChannels {
		bad("channels", "must list at most 10 channels")
	}
	for i, ch := range c.Channels {
		switch {
		case !channelPattern.MatchString(ch) || strings.ContainsAny(ch, ",:\"\\\x07"):
			bad("channels", "each must be a # or & channel name of at most 32 printable characters, without comma, colon, quote or backslash")
		case duplicate(c.Channels[:i], ch):
			bad("channels", "must not repeat a channel")
		}
	}
	return c, issues
}

// duplicate reports whether names holds name, as IRC compares channels.
func duplicate(names []string, name string) bool {
	for _, n := range names {
		if fold(n) == fold(name) {
			return true
		}
	}
	return false
}

func issue(field, msg string) model.ValidationIssue {
	return model.ValidationIssue{Field: field, Code: string(model.Validation), Message: msg}
}

// fold is IRC's case folding of names under the ASCII casemapping: nicks,
// accounts and channels compare equal by it, and the adapter keys every
// reference on it.
func fold(s string) string {
	b := []byte(s)
	for i, c := range b {
		if c >= 'A' && c <= 'Z' {
			b[i] = c + 'a' - 'A'
		}
	}
	return string(b)
}
