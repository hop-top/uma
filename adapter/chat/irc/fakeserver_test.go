package irc

import (
	"bufio"
	"crypto/tls"
	"encoding/base64"
	"net"
	"strings"
	"sync"
	"testing"

	"github.com/ergochat/irc-go/ircmsg"
)

// The lines the fake server speaks are transcribed from Ergo 2.19.1 output
// (probes of SASL and capability negotiation, message tags, NAMES and
// CHATHISTORY paging recorded against it), so the parsers meet the bytes a
// live server sends and not a convenient approximation.
const (
	// capLSFirst is the first of the two CAP LS 302 lines; the '*' parameter
	// marks it continued, the shape Ergo uses when the advertisement does not
	// fit one line.
	capLSFirst = ":ergo.test CAP * LS * :account-notify account-tag away-notify batch cap-notify chghost draft/chathistory draft/multiline=max-bytes=4096,max-lines=100"
	// capLSSecond terminates it. %s is the tail the test chooses: message-tags
	// among the capabilities, or not.
	capLSSecond = ":ergo.test CAP * LS :draft/read-marker draft/relaymsg=/ echo-message extended-join labeled-response %smulti-prefix sasl=PLAIN,EXTERNAL,SCRAM-SHA-256 server-time setname"

	// isupport carries the tokens the receiver reads.
	isupport = "@time=2026-09-11T10:22:00.408Z :ergo.test 005 %s BOT=B CASEMAPPING=ascii CHANTYPES=# CHATHISTORY=1000 NICKLEN=32 PREFIX=(qaohv)~&@%%+ STATUSMSG=~&@%%+ :are supported by this server"
)

// fakeServer is a scripted IRC server on a loopback listener. It answers
// registration faithfully enough for a client to complete a handshake, lets a
// test push lines to the connected client, and records what the client sent.
type fakeServer struct {
	t  *testing.T
	ln net.Listener

	mu sync.Mutex
	// received records every line the client sent; conns counts accepted
	// connections, so a reconnect is observable.
	received []string
	conns    int
	// current is the live server-side connection, so a test can drop it or
	// push to it.
	current net.Conn
	// tags says whether message-tags is advertised; ackCaps limits which
	// requested capabilities are ACKed, nil acking all.
	tags    bool
	ackCaps map[string]bool
	// saslFails refuses every SASL attempt; saslUser and saslPass are what
	// PLAIN must carry, when set.
	saslFails          bool
	saslUser, saslPass string
	// requestedCaps records the capabilities the client asked for, in order.
	requestedCaps []string
	// banned answers registration with a K-line.
	banned bool
	// refuse maps a channel to the numeric its JOIN is refused with.
	refuse map[string]string
	// peerCerts are the client certificates of the live connection (EXTERNAL).
	peerCerts int
	// lingerAfterQuit keeps the connection open after acknowledging QUIT,
	// standing in for a server that never hangs up.
	lingerAfterQuit bool
	// nick is what the client registered; account the account SASL logged
	// it in as.
	nick, account string
	// password is the PASS the client sent.
	password string
	// tlsConfig, when set, makes the listener TLS.
	tlsConfig *tls.Config
	// taken lists the nicks the server answers 433 to.
	taken map[string]bool
	// live is every open server-side connection.
	live map[net.Conn]struct{}
	// onLine reacts to a client line beyond the scripted replies.
	onLine func(s *fakeServer, write func(string), msg ircmsg.Message)
}

// newFakeServer starts a server advertising message-tags that acks everything.
func newFakeServer(t *testing.T) *fakeServer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &fakeServer{t: t, ln: ln, tags: true, live: map[net.Conn]struct{}{}}
	t.Cleanup(s.close)
	go s.accept()
	return s
}

func (s *fakeServer) port() int { return s.ln.Addr().(*net.TCPAddr).Port }

func (s *fakeServer) close() {
	_ = s.ln.Close()
	s.drop()
}

func (s *fakeServer) accept() {
	for {
		c, err := s.ln.Accept()
		if err != nil {
			return
		}
		s.mu.Lock()
		cfg := s.tlsConfig
		s.mu.Unlock()
		if cfg != nil {
			c = tls.Server(c, cfg)
		}
		s.mu.Lock()
		s.conns++
		s.current = c
		s.live[c] = struct{}{}
		s.peerCerts = 0
		s.mu.Unlock()
		go s.serve(c)
	}
}

// set runs f under the server's lock, for the knobs above.
func (s *fakeServer) set(f func(*fakeServer)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f(s)
}

// drop closes the live server-side connection, which the client sees as EOF.
func (s *fakeServer) drop() {
	s.mu.Lock()
	c := s.current
	s.mu.Unlock()
	if c != nil {
		_ = c.Close()
	}
}

// dropAll closes every open server-side connection.
func (s *fakeServer) dropAll() {
	s.mu.Lock()
	var all []net.Conn
	for c := range s.live {
		all = append(all, c)
	}
	s.mu.Unlock()
	for _, c := range all {
		_ = c.Close()
	}
}

// open is how many client connections are open now.
func (s *fakeServer) open() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.live)
}

// push writes a line to the live connection.
func (s *fakeServer) push(line string) {
	s.mu.Lock()
	c := s.current
	s.mu.Unlock()
	if c != nil {
		_, _ = c.Write([]byte(line + "\r\n"))
	}
}

func (s *fakeServer) connections() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.conns
}

func (s *fakeServer) lines() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.received...)
}

// sent reports whether the client sent a line containing want.
func (s *fakeServer) sent(want string) bool {
	for _, l := range s.lines() {
		if strings.Contains(l, want) {
			return true
		}
	}
	return false
}

// count reports how many lines the client sent that contain want.
func (s *fakeServer) count(want string) int {
	n := 0
	for _, l := range s.lines() {
		if strings.Contains(l, want) {
			n++
		}
	}
	return n
}

// ready reports that the client has joined every channel of chans on the
// current connection count.
func (s *fakeServer) joined(chans ...string) bool {
	for _, c := range chans {
		if !s.sent("JOIN " + c) {
			return false
		}
	}
	return true
}

func (s *fakeServer) serve(conn net.Conn) {
	defer func() {
		_ = conn.Close()
		s.mu.Lock()
		delete(s.live, conn)
		s.mu.Unlock()
	}()
	reader := bufio.NewReader(conn)
	write := func(line string) { _, _ = conn.Write([]byte(line + "\r\n")) }
	var authenticating string
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			return
		}
		line = strings.TrimRight(line, "\r\n")
		s.mu.Lock()
		s.received = append(s.received, line)
		s.mu.Unlock()
		msg, err := ircmsg.ParseLine(line)
		if err != nil {
			continue
		}
		s.handle(conn, write, msg, &authenticating)
		s.mu.Lock()
		linger := s.lingerAfterQuit
		s.mu.Unlock()
		if strings.EqualFold(msg.Command, "QUIT") && !linger {
			return
		}
	}
}

func (s *fakeServer) handle(conn net.Conn, write func(string), msg ircmsg.Message, authenticating *string) {
	switch strings.ToUpper(msg.Command) {
	case "PASS":
		s.set(func(s *fakeServer) { s.password = lastParam(msg) })
	case "NICK":
		want := lastParam(msg)
		s.mu.Lock()
		taken := s.taken[want]
		if !taken {
			s.nick = want
		}
		s.mu.Unlock()
		if taken {
			write(":ergo.test 433 * " + want + " :Nickname is already in use")
		}
	case "CAP":
		s.handleCap(conn, write, msg)
	case "AUTHENTICATE":
		s.handleAuthenticate(conn, write, msg, authenticating)
	case "JOIN":
		for _, ch := range strings.Split(lastParam(msg), ",") {
			s.mu.Lock()
			numeric, refused := s.refuse[ch]
			nick, account := s.nick, s.account
			s.mu.Unlock()
			if refused {
				write(":ergo.test " + numeric + " " + nick + " " + ch + " :Cannot join channel")
				continue
			}
			tag := ""
			if account != "" {
				tag = "@account=" + account + ";msgid=join1 "
			}
			write(tag + ":" + nick + "!~u@h.irc JOIN " + ch)
		}
	case "PING":
		write(":ergo.test PONG ergo.test :" + lastParam(msg))
	case "QUIT":
		write("ERROR :Bye")
	}
	s.mu.Lock()
	hook := s.onLine
	s.mu.Unlock()
	if hook != nil {
		hook(s, write, msg)
	}
}

func (s *fakeServer) handleCap(conn net.Conn, write func(string), msg ircmsg.Message) {
	if len(msg.Params) == 0 {
		return
	}
	switch strings.ToUpper(msg.Params[0]) {
	case "LS":
		s.mu.Lock()
		tail := ""
		if s.tags {
			tail = "message-tags "
		}
		s.mu.Unlock()
		write(capLSFirst)
		write(strings.Replace(capLSSecond, "%s", tail, 1))
	case "REQ":
		if len(msg.Params) < 2 {
			return
		}
		name := msg.Params[1]
		s.mu.Lock()
		s.requestedCaps = append(s.requestedCaps, name)
		allowed := (s.ackCaps == nil || s.ackCaps[name]) && (name != "message-tags" || s.tags)
		s.mu.Unlock()
		if allowed {
			write(":ergo.test CAP * ACK " + name)
		} else {
			write(":ergo.test CAP * NAK " + name)
		}
	case "END":
		s.mu.Lock()
		banned, nick := s.banned, s.nick
		s.mu.Unlock()
		if banned {
			write(":ergo.test 465 " + nick + " :You are banned from this server (K-lined)")
			write("ERROR :Closing Link: desk[127.0.0.1] (You are banned from this server)")
			_ = conn.Close()
			return
		}
		write(":ergo.test 001 " + nick + " :Welcome to the ErgoTest IRC Network " + nick)
		write(strings.Replace(isupport, "%s", nick, 1))
		write(":ergo.test 376 " + nick + " :End of MOTD command")
	}
}

func (s *fakeServer) handleAuthenticate(conn net.Conn, write func(string), msg ircmsg.Message, mech *string) {
	arg := lastParam(msg)
	s.mu.Lock()
	fails, user, pass, nick := s.saslFails, s.saslUser, s.saslPass, s.nick
	s.mu.Unlock()
	fail := func() { write(":ergo.test 904 " + nick + " :SASL authentication failed") }
	succeed := func(account string) {
		s.set(func(s *fakeServer) { s.account = account })
		write(":ergo.test 900 " + nick + " " + nick + "!~u@h.irc " + account + " :You are now logged in as " + account)
		write(":ergo.test 903 " + nick + " :Authentication successful")
	}
	switch {
	case arg == "PLAIN" || arg == "EXTERNAL":
		*mech = arg
		write("AUTHENTICATE +")
	case fails:
		fail()
	case *mech == "PLAIN":
		raw, err := base64.StdEncoding.DecodeString(arg)
		if err != nil {
			fail()
			return
		}
		parts := strings.Split(string(raw), "\x00")
		if len(parts) != 3 || (user != "" && (parts[0] != user || parts[1] != user)) || (pass != "" && parts[2] != pass) {
			fail()
			return
		}
		succeed(parts[1])
	case *mech == "EXTERNAL":
		tc, ok := conn.(*tls.Conn)
		if !ok || arg != "+" {
			fail()
			return
		}
		certs := tc.ConnectionState().PeerCertificates
		if len(certs) == 0 {
			fail()
			return
		}
		s.set(func(s *fakeServer) { s.peerCerts = len(certs) })
		succeed(certs[0].Subject.CommonName)
	default:
		fail()
	}
}

// lastParam returns a message's trailing parameter, or an empty string.
func lastParam(msg ircmsg.Message) string {
	if len(msg.Params) == 0 {
		return ""
	}
	return msg.Params[len(msg.Params)-1]
}

// privmsg renders a channel message as the server delivers it to another
// client, with the tags of the probes.
func privmsg(target, msgid, account, nick, text string) string {
	tags := "@time=2026-09-11T10:22:10.885Z;msgid=" + msgid
	if account != "" {
		tags += ";account=" + account
	}
	return tags + " :" + nick + "!~u@h.irc PRIVMSG " + target + " :" + text
}
