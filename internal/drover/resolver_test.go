package drover

import (
	"context"
	"io"
	"net"
	"net/netip"
	"testing"

	"codeberg.org/miekg/dns"
	"codeberg.org/miekg/dns/dnsutil"
)

// serveDNS serves h over UDP and TCP on one loopback port.
func serveDNS(t *testing.T, h dns.Handler) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	pc, err := net.ListenPacket("udp", l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []*dns.Server{{PacketConn: pc, Handler: h}, {Listener: l, Handler: h}} {
		started := make(chan struct{})
		s.NotifyStartedFunc = func(context.Context) { close(started) }
		go s.ListenAndServe()
		<-started
		t.Cleanup(func() { s.Shutdown(context.Background()) })
	}
	return l.Addr().String()
}

func TestResolverServeDNS(t *testing.T) {
	upstream := serveDNS(t, dns.HandlerFunc(func(_ context.Context, w dns.ResponseWriter, q *dns.Msg) {
		q.Unpack()
		size, do := q.UDPSize, q.Security
		m := dnsutil.SetReply(q)
		if size != 4096 || !do {
			m.Rcode = dns.RcodeRefused
		}
		// Larger than a reply without EDNS may be.
		for range 60 {
			m.Answer = append(m.Answer, addressRecord(m.Question[0].Header().Name, netip.MustParseAddr("192.0.2.1")))
		}
		io.Copy(w, m)
	}))
	unused, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	dead := unused.Addr().String()
	unused.Close()

	db := database{"agent": netStack("agent", agentConfig, "a")}
	r := newResolver(t.TempDir(), "a")
	r.state = func() (database, error) { return db, nil }
	r.addresses = func(string, addressParams) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("10.128.0.9")}, nil
	}
	addr := serveDNS(t, r)

	for _, c := range []struct {
		name     string
		qtype    uint16
		upstream []string
		rcode    uint16
		answers  int
		first    string
	}{
		{"Agent.agent.drover.", dns.TypeA, nil, dns.RcodeSuccess, 1, "10.128.0.9"},
		{"agent.agent.drover.", dns.TypeANY, nil, dns.RcodeSuccess, 1, "10.128.0.9"},
		{"agent.agent.drover.", dns.TypeAAAA, nil, dns.RcodeSuccess, 0, ""},
		{"missing.agent.drover.", dns.TypeA, nil, dns.RcodeNameError, 0, ""},
		{"example.com.", dns.TypeA, []string{upstream}, dns.RcodeSuccess, 60, "192.0.2.1"},
		{"example.com.", dns.TypeA, []string{dead, upstream}, dns.RcodeSuccess, 60, "192.0.2.1"},
		{"example.com.", dns.TypeA, []string{dead}, dns.RcodeServerFailure, 0, ""},
	} {
		r.mu.Lock()
		r.upstream = c.upstream
		r.mu.Unlock()
		for _, network := range []string{"udp", "tcp"} {
			q := dns.NewMsg(c.name, c.qtype)
			q.UDPSize, q.Security = 4096, true
			m, _, err := dns.NewClient().Exchange(t.Context(), q, network, addr)
			if err != nil {
				t.Errorf("%s %s via %v: %v", network, c.name, c.upstream, err)
				continue
			}
			if m.Rcode != c.rcode || len(m.Answer) != c.answers || m.Question[0].Header().Name != c.name {
				t.Errorf("%s %s via %v = %v", network, c.name, c.upstream, m)
				continue
			}
			if c.answers > 0 && m.Answer[0].(*dns.A).Addr.String() != c.first {
				t.Errorf("%s %s = %v", network, c.name, m.Answer[0])
			}
		}
	}
}
