package drover

import (
	"cmp"
	"encoding/binary"
	"fmt"
	"maps"
	"net/netip"
	"slices"
	"strings"

	"g5d.dev/drover/internal"
)

const (
	networkDriver = "drover"
	// networkOption names the drover network in a Docker network's options,
	// IPAM options and labels.
	networkOption = "drover.network"
	// Each drover network has a /16 of the container range, and each node a /24 of that.
	networkBits = 16
	blockBits   = 24
	maxNodes    = 1 << (blockBits - networkBits)
	// dnsSuffix ends the names the resolver answers for.
	dnsSuffix = "drover."
)

// checkNetworks rejects drover networks that set what drover controls.
func (p Project) checkNetworks() error {
	for k, n := range p.Networks {
		if n.Driver != networkDriver {
			continue
		}
		if n.External || len(n.Options) > 0 || n.Ipam.Driver != "" || len(n.Ipam.Config) > 0 || len(n.Ipam.Options) > 0 || (n.EnableIPv6 != nil && *n.EnableIPv6) {
			return fmt.Errorf("network %s: a drover network cannot set external, driver_opts, ipam or enable_ipv6", k)
		}
		if !ident.MatchString(n.Name) {
			return fmt.Errorf("network %s: invalid name %q", k, n.Name)
		}
	}
	return nil
}

func (p Project) droverNetworks() map[string]string {
	out := map[string]string{}
	for k, n := range p.Networks {
		if n.Driver == networkDriver {
			out[k] = n.Name
		}
	}
	return out
}

// stackNetworks returns the drover networks of the stacks node runs, or of
// every stack when node is empty.
func stackNetworks(db database, node string) []string {
	var out []string
	for _, s := range db {
		if node != "" && !slices.ContainsFunc(s.targets(), func(h string) bool { return strings.EqualFold(h, node) }) {
			continue
		}
		p, err := s.project()
		if err != nil {
			continue
		}
		out = append(out, slices.Collect(maps.Values(p.droverNetworks()))...)
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// allocate keeps the entries of cur named in want and gives the others the
// lowest free indexes below limit.
func allocate(cur map[string]int, want []string, limit int) (map[string]int, error) {
	out := map[string]int{}
	used := map[int]bool{}
	for _, w := range want {
		if i, ok := cur[w]; ok && i >= 0 && i < limit && !used[i] {
			out[w], used[i] = i, true
		}
	}
	next := 0
	for _, w := range want {
		if _, ok := out[w]; ok {
			continue
		}
		for used[next] {
			next++
		}
		if next >= limit {
			return nil, fmt.Errorf("no address space left for %s; at most %d are supported", w, limit)
		}
		out[w], used[next] = next, true
	}
	return out, nil
}

// assignAddresses numbers the drover networks in db and, while there are
// any, the nodes that may run them.
func assignAddresses(s *stateFile, db database, cfg internal.WireguardConfig) error {
	nets := stackNetworks(db, "")
	if len(nets) == 0 {
		s.Networks, s.Nodes = nil, nil
		return nil
	}
	r, err := containerPrefix(cfg)
	if err != nil {
		return err
	}
	if s.Networks, err = allocate(s.Networks, nets, 1<<(networkBits-r.Bits())); err != nil {
		return err
	}
	var nodes []string
	for _, h := range s.Coordinators {
		nodes = append(nodes, strings.ToLower(h))
	}
	for _, st := range db {
		for _, h := range st.Meta.Placement.Nodes {
			nodes = append(nodes, strings.ToLower(h))
		}
	}
	slices.Sort(nodes)
	s.Nodes, err = allocate(s.Nodes, slices.Compact(nodes), maxNodes)
	return err
}

func containerPrefix(cfg internal.WireguardConfig) (netip.Prefix, error) {
	cfg.Containers = cmp.Or(cfg.Containers, internal.DefaultContainers)
	return cfg.ContainerPrefix()
}

func prefixAt(r netip.Prefix, offset uint32, bits int) netip.Prefix {
	a := r.Addr().As4()
	v := binary.BigEndian.Uint32(a[:]) | offset
	binary.BigEndian.PutUint32(a[:], v)
	return netip.PrefixFrom(netip.AddrFrom4(a), bits)
}

// networkSubnet is network index n's /16 of the container range r.
func networkSubnet(r netip.Prefix, n int) netip.Prefix {
	return prefixAt(r, uint32(n)<<(32-networkBits), networkBits)
}

// nodeBlock is node index i's /24 of network index n.
func nodeBlock(r netip.Prefix, n, i int) netip.Prefix {
	return prefixAt(r, uint32(n)<<(32-networkBits)|uint32(i)<<(32-blockBits), blockBits)
}

// blockGateway is the host's address in a node block, where the resolver listens.
func blockGateway(b netip.Prefix) netip.Addr { return b.Addr().Next() }

type addressPlan struct {
	containers netip.Prefix
	networks   map[string]int
	nodes      map[string]int
}

func newAddressPlan(s stateFile, cfg internal.WireguardConfig) (addressPlan, error) {
	r, err := containerPrefix(cfg)
	return addressPlan{r, s.Networks, s.Nodes}, err
}

func (a addressPlan) subnet(network string) (netip.Prefix, bool) {
	n, ok := a.networks[network]
	if !ok {
		return netip.Prefix{}, false
	}
	return networkSubnet(a.containers, n), true
}

func (a addressPlan) block(network, node string) (netip.Prefix, error) {
	n, ok := a.networks[network]
	if !ok {
		return netip.Prefix{}, fmt.Errorf("drover network %s has no addresses; register a stack that declares it", network)
	}
	i, ok := a.nodes[strings.ToLower(node)]
	if !ok {
		return netip.Prefix{}, fmt.Errorf("node %s has no drover network addresses", node)
	}
	return nodeBlock(a.containers, n, i), nil
}

// blocks lists node's block in every network, for its WireGuard peer.
func (a addressPlan) blocks(node string) []netip.Prefix {
	var out []netip.Prefix
	for _, name := range slices.Sorted(maps.Keys(a.networks)) {
		if b, err := a.block(name, node); err == nil {
			out = append(out, b)
		}
	}
	return out
}
