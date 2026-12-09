package fakeprovider_test

import (
	"testing"

	"hop.top/uma/adapter"
	"hop.top/uma/conformance"
	"hop.top/uma/examples/fakeprovider"
	"hop.top/uma/model"
)

// The full variant with a session per channel passes the shared adapter
// suite, including the session cases the other variants skip.
func TestAdapterConformanceSessions(t *testing.T) {
	h := harness(fakeprovider.NewFull)
	h.New = func(*testing.T) (adapter.Factory, conformance.Provider) {
		f := fakeprovider.NewSessionFull()
		return f, &sessionProvider{provider: &provider{f: f.Factory}, f: f}
	}
	conformance.RunAdapterSuite(t, h)
}

// sessionProvider is the conformance view of the connections a session
// factory holds.
type sessionProvider struct {
	*provider
	f *fakeprovider.SessionFactory
}

func (p *sessionProvider) Connections(ch model.ChannelRef) int { return p.f.Connections(ch) }

func (p *sessionProvider) Drop(ch model.ChannelRef) error {
	p.f.Drop(ch)
	return nil
}
