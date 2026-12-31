package drover

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"

	"codeberg.org/miekg/dns"
	"codeberg.org/miekg/dns/dnsconf"
	"codeberg.org/miekg/dns/dnsutil"
	"github.com/docker/cli/cli/command"
	"github.com/docker/compose/v5/pkg/api"
	"github.com/moby/moby/client"
)

const (
	resolvConf   = "/etc/resolv.conf"
	dnsTTL       = 5
	dnsCacheTime = dnsTTL * time.Second
	dnsTimeout   = 5 * time.Second
	// The server closes an idle TCP connection even while a query on it is being answered.
	dnsIdleTimeout = 3 * dnsTimeout
)

type addressParams struct {
	Project, Service string
	Networks         []string
}

func opNetworkAddresses(n nodeCtx, p addressParams) ([]netip.Addr, error) {
	f := make(client.Filters).Add("label", api.ProjectLabel+"="+p.Project, api.ServiceLabel+"="+p.Service).Add("status", "running")
	return withDocker(n, "ps", func(ctx context.Context, d *command.DockerCli) ([]netip.Addr, error) {
		r, err := d.Client().ContainerList(ctx, client.ContainerListOptions{Filters: f})
		if err != nil {
			return nil, err
		}
		var out []netip.Addr
		for _, c := range r.Items {
			if c.NetworkSettings == nil {
				continue
			}
			for _, name := range p.Networks {
				if e := c.NetworkSettings.Networks[name]; e != nil && e.IPAddress.IsValid() {
					out = append(out, e.IPAddress)
				}
			}
		}
		slices.SortFunc(out, netip.Addr.Compare)
		return slices.Compact(out), nil
	})
}

// resolver answers <service>.<stack>[.<node>].drover with the service's
// addresses on its drover networks. The reserved node selector all includes
// every placement node, even when a local instance exists.
// Other names are forwarded upstream.
// Queries usually arrive through systemd-resolved, so the asker is unknown.
type resolver struct {
	dir, self string
	// state and addresses read what answers come from; tests replace them.
	state     func() (database, error)
	addresses func(node string, p addressParams) ([]netip.Addr, error)

	mu       sync.Mutex
	upstream []string
	servers  map[netip.Addr][]*dns.Server
	cache    map[string]cached
}

type cached struct {
	addrs   []netip.Addr
	expires time.Time
}

func newResolver(dir, self string) *resolver {
	return &resolver{
		dir:   dir,
		self:  self,
		state: func() (database, error) { return loadDB(dir) },
		addresses: func(node string, p addressParams) ([]netip.Addr, error) {
			return call[[]netip.Addr](node, "network.addresses", p)
		},
		servers: map[netip.Addr][]*dns.Server{},
		cache:   map[string]cached{},
	}
}

// listen serves on each of addrs and stops serving elsewhere.
func (r *resolver) listen(addrs []netip.Addr) error {
	upstream, err := upstreamServers(resolvConf)
	r.mu.Lock()
	if err == nil {
		r.upstream = upstream
	}
	r.mu.Unlock()
	var errs []error
	if err != nil {
		errs = append(errs, err)
	}
	for a, srv := range r.servers {
		if !slices.Contains(addrs, a) {
			for _, s := range srv {
				s.Shutdown(context.Background())
			}
			delete(r.servers, a)
		}
	}
	for _, a := range addrs {
		if _, ok := r.servers[a]; ok {
			continue
		}
		hp := netip.AddrPortFrom(a, 53).String()
		pc, err := net.ListenPacket("udp", hp)
		if err != nil {
			errs = append(errs, fmt.Errorf("resolver: %w", err))
			continue
		}
		l, err := net.Listen("tcp", hp)
		if err != nil {
			pc.Close()
			errs = append(errs, fmt.Errorf("resolver: %w", err))
			continue
		}
		srv := []*dns.Server{{PacketConn: pc, Handler: r}, {Listener: l, Handler: r, IdleTimeout: dnsIdleTimeout}}
		for _, s := range srv {
			go s.ListenAndServe()
		}
		r.servers[a] = srv
		slog.Info("resolving", "suffix", dnsSuffix, "addr", hp)
	}
	return errors.Join(errs...)
}

func (r *resolver) stop() { r.listen(nil) }

func upstreamServers(file string) ([]string, error) {
	c, err := dnsconf.FromFile(file)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, s := range c.Servers {
		out = append(out, net.JoinHostPort(s, c.Port))
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("%s lists no nameservers", file)
	}
	return out, nil
}

func (r *resolver) ServeDNS(ctx context.Context, w dns.ResponseWriter, q *dns.Msg) {
	// The server has only unpacked the question.
	if err := q.Unpack(); err != nil {
		dnsutil.SetReply(q).Rcode = dns.RcodeFormatError
		io.Copy(w, q)
		return
	}
	qname, qtype := dnsutil.Question(q)
	name := strings.ToLower(qname)
	if name != dnsSuffix && !strings.HasSuffix(name, "."+dnsSuffix) {
		io.Copy(w, r.forward(ctx, w, q))
		return
	}
	m := dnsutil.SetReply(q)
	m.Authoritative = true
	addrs, err := r.lookup(name)
	switch {
	case errors.Is(err, errNoName):
		m.Rcode = dns.RcodeNameError
	case err != nil:
		slog.Error("resolver", "name", name, "err", err)
		m.Rcode = dns.RcodeServerFailure
	case qtype == dns.TypeA || qtype == dns.TypeANY:
		for _, a := range addrs {
			m.Answer = append(m.Answer, addressRecord(qname, a))
		}
	}
	io.Copy(w, m)
}

func addressRecord(name string, a netip.Addr) *dns.A {
	return &dns.A{Hdr: dns.Header{Name: name, Class: dns.ClassINET, TTL: dnsTTL}, Addr: a}
}

func (r *resolver) forward(ctx context.Context, w dns.ResponseWriter, q *dns.Msg) *dns.Msg {
	r.mu.Lock()
	upstream := r.upstream
	r.mu.Unlock()
	c := dns.NewClient()
	c.Dialer.Timeout = dnsTimeout
	c.ReadTimeout = dnsTimeout
	for _, u := range upstream {
		if resp, _, err := c.Exchange(ctx, q, dnsutil.Network(w), u); err == nil {
			return resp
		}
	}
	m := dnsutil.SetReply(q)
	m.Rcode = dns.RcodeServerFailure
	return m
}

var errNoName = errors.New("no such name")

func (r *resolver) lookup(name string) ([]netip.Addr, error) {
	labels := strings.Split(strings.TrimSuffix(name, "."+dnsSuffix), ".")
	if len(labels) < 2 || len(labels) > 3 {
		return nil, errNoName
	}
	service, stack, node := labels[0], labels[1], ""
	if len(labels) == 3 {
		node = labels[2]
	}
	db, err := r.state()
	if err != nil {
		return nil, err
	}
	s, ok := db[stack]
	if !ok {
		return nil, errNoName
	}
	p, err := s.project()
	if err != nil {
		return nil, errNoName
	}
	svc, ok := p.Services[service]
	if !ok {
		return nil, errNoName
	}
	nets := p.droverNetworks()
	var svcNets []string
	for _, k := range slices.Sorted(maps.Keys(svc.Networks)) {
		if n, ok := nets[k]; ok {
			svcNets = append(svcNets, n)
		}
	}
	if len(svcNets) == 0 {
		return nil, errNoName
	}
	targets := s.targets()
	switch {
	case node == "all":
		// Keep every target, including the local node.
	case node != "":
		i := slices.IndexFunc(targets, func(h string) bool { return strings.EqualFold(h, node) })
		if i < 0 {
			return nil, errNoName
		}
		targets = targets[i : i+1]
	case slices.ContainsFunc(targets, func(h string) bool { return strings.EqualFold(h, r.self) }):
		targets = []string{r.self}
	}
	key := strings.Join(append([]string{name}, svcNets...), " ")
	r.mu.Lock()
	c, ok := r.cache[key]
	r.mu.Unlock()
	if ok && time.Now().Before(c.expires) {
		return c.addrs, nil
	}
	var out []netip.Addr
	var errs []error
	for _, h := range targets {
		a, err := r.addresses(h, addressParams{stack, service, svcNets})
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", h, err))
		}
		out = append(out, a...)
	}
	if len(out) == 0 && len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	if node == "all" {
		slices.SortFunc(out, netip.Addr.Compare)
		out = slices.Compact(out)
		if len(errs) > 0 {
			slog.Warn("resolver: partial all-instance answer", "name", name, "err", errors.Join(errs...))
		}
	}
	r.mu.Lock()
	maps.DeleteFunc(r.cache, func(_ string, c cached) bool { return time.Now().After(c.expires) })
	r.cache[key] = cached{out, time.Now().Add(dnsCacheTime)}
	r.mu.Unlock()
	return out, nil
}
