package vipdns

import (
	"net/netip"
	"testing"

	"github.com/miekg/dns"
)

// A name registered in its search-domain form answers that form alone: the bare name is not
// the agent's to answer (the engine does, with the sibling's own container), so it is relayed
// as before (here: no upstream, SERVFAIL), and another name in the domain stays NXDOMAIN.
func TestSearchDomainFormAnswersOnlyItself(t *testing.T) {
	s := New(Config{})
	defer s.Close()
	l := &listener{}
	net := "berth-env_a"
	l.network.Store(&net)
	names := map[string]netip.Addr{"api.agent.berth.internal": netip.MustParseAddr("10.9.0.5"), "db": netip.MustParseAddr("10.9.0.6")}
	l.names.Store(&names)
	ask := func(q string) *dns.Msg {
		m := new(dns.Msg)
		m.SetQuestion(dns.Fqdn(q), dns.TypeA)
		return s.resolve(l, m, false)
	}
	if r := ask("api.agent.berth.internal"); r.Rcode != dns.RcodeSuccess || len(r.Answer) != 1 || r.Answer[0].(*dns.A).A.String() != "10.9.0.5" {
		t.Errorf("search form: %v", r)
	}
	if r := ask("api"); len(r.Answer) != 0 {
		t.Errorf("the bare name must not be answered: %v", r)
	}
	if r := ask("other.agent.berth.internal"); r.Rcode != dns.RcodeNameError {
		t.Errorf("unknown search candidate: rcode %d", r.Rcode)
	}
	// The existing bare registration still answers both forms.
	for _, q := range []string{"db", "db.agent.berth.internal"} {
		if r := ask(q); len(r.Answer) != 1 {
			t.Errorf("%s: %v", q, r)
		}
	}
}
