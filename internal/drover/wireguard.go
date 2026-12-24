package drover

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
	"golang.zx2c4.com/wireguard/wgctrl"
	"golang.zx2c4.com/wireguard/wgctrl/wgtypes"

	"g5d.dev/drover/internal"
)

const (
	wireguardKeyName = "wireguard.key"
	// meshMTU leaves room for WireGuard's IPv4 overhead inside tailscale's 1280.
	meshMTU = 1220
)

// meshConfig is the mesh this daemon runs; node operations report its port.
var meshConfig = internal.DefaultConfig().Wireguard

// meshAddr places the low 22 bits of a tailscale IPv4 address in prefix, so
// every node derives the same unique address for a peer.
func meshAddr(prefix netip.Prefix, ts netip.Addr) (netip.Addr, error) {
	ts = ts.Unmap()
	if !ts.Is4() || !prefix.Addr().Is4() || prefix.Bits() > 10 {
		return netip.Addr{}, fmt.Errorf("no mesh address for %s in %s", ts, prefix)
	}
	p, t := prefix.Addr().As4(), ts.As4()
	v := binary.BigEndian.Uint32(p[:]) | binary.BigEndian.Uint32(t[:])&(1<<22-1)
	var out [4]byte
	binary.BigEndian.PutUint32(out[:], v)
	return netip.AddrFrom4(out), nil
}

// wireguardKey loads the node's private key, creating it on first use.
func wireguardKey(dir string) (wgtypes.Key, error) {
	file := filepath.Join(dir, wireguardKeyName)
	raw, err := os.ReadFile(file)
	if errors.Is(err, fs.ErrNotExist) {
		k, err := wgtypes.GeneratePrivateKey()
		if err != nil {
			return k, err
		}
		f, err := os.OpenFile(file, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if errors.Is(err, fs.ErrExist) {
			return wireguardKey(dir)
		}
		if err != nil {
			return k, err
		}
		_, err = f.WriteString(k.String() + "\n")
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			os.Remove(file)
		}
		return k, err
	}
	if err != nil {
		return wgtypes.Key{}, err
	}
	k, err := wgtypes.ParseKey(strings.TrimSpace(string(raw)))
	if err != nil {
		return k, fmt.Errorf("%s: %w", file, err)
	}
	return k, nil
}

type meshPeer struct {
	Key  string
	Port int
}

func opWireguardPeer(n nodeCtx, _ none) (meshPeer, error) {
	k, err := wireguardKey(n.dir)
	if err != nil {
		return meshPeer{}, err
	}
	return meshPeer{Key: k.PublicKey().String(), Port: meshConfig.Port}, nil
}

type mesh struct {
	cfg   internal.WireguardConfig
	dir   string
	mu    sync.Mutex
	nodes map[string]netip.Addr
	// peers keeps the last configuration of each node, so a peer that does
	// not answer once keeps its tunnel.
	peers map[string]meshEntry
}

type meshEntry struct {
	pc   wgtypes.PeerConfig
	addr netip.Addr
}

func newMesh(cfg internal.WireguardConfig, dir string) *mesh {
	return &mesh{cfg: cfg, dir: dir, peers: map[string]meshEntry{}}
}

func (m *mesh) addr(node string) (netip.Addr, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	a, ok := m.nodes[strings.ToLower(node)]
	return a, ok
}

func tailscaleIPv4(ips []string) (netip.Addr, bool) {
	for _, s := range ips {
		if a, err := netip.ParseAddr(s); err == nil && a.Is4() {
			return a, true
		}
	}
	return netip.Addr{}, false
}

// sync brings up the interface with gateways beside the mesh address
// and configures a peer for each other coordinator, routing the prefixes
// blocks returns for it. Peers that cannot be reached are reported in the error.
func (m *mesh) sync(ctx context.Context, self string, coordinators []string, blocks func(string) []netip.Prefix, gateways []netip.Prefix) error {
	prefix, err := m.cfg.Prefix()
	if err != nil {
		return err
	}
	ts, err := internal.TailscaleState(ctx)
	if err != nil {
		return err
	}
	if ts.Self == nil {
		return errors.New("tailscale has no self node")
	}
	own, ok := tailscaleIPv4(ts.Self.TailscaleIPs)
	if !ok {
		return errors.New("tailscale has no IPv4 address")
	}
	addr, err := meshAddr(prefix, own)
	if err != nil {
		return err
	}
	key, err := wireguardKey(m.dir)
	if err != nil {
		return err
	}
	if err = ensureInterface(m.cfg.Interface, netip.PrefixFrom(addr, prefix.Bits()), gateways); err != nil {
		return err
	}
	var errs []error
	want := map[string]bool{}
	for _, name := range coordinators {
		name = strings.ToLower(name)
		if name == strings.ToLower(self) {
			continue
		}
		want[name] = true
		e, err := m.peer(ctx, prefix, name)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		m.peers[name] = e
	}
	maps.DeleteFunc(m.peers, func(n string, _ meshEntry) bool { return !want[n] })
	for n, e := range m.peers {
		e.pc.AllowedIPs = []net.IPNet{*prefixNet(netip.PrefixFrom(e.addr, 32))}
		for _, b := range blocks(n) {
			e.pc.AllowedIPs = append(e.pc.AllowedIPs, *prefixNet(b))
		}
		m.peers[n] = e
	}
	if err = configureDevice(m.cfg.Interface, key, m.cfg.Port, m.peers); err != nil {
		return err
	}
	nodes := map[string]netip.Addr{}
	for n, e := range m.peers {
		nodes[n] = e.addr
	}
	m.mu.Lock()
	m.nodes = nodes
	m.mu.Unlock()
	return errors.Join(errs...)
}

func (m *mesh) peer(ctx context.Context, prefix netip.Prefix, name string) (meshEntry, error) {
	hostPort, err := resolveNode(ctx, name)
	if err != nil {
		return meshEntry{}, err
	}
	ap, err := netip.ParseAddrPort(hostPort)
	if err != nil {
		return meshEntry{}, fmt.Errorf("%s: %w", name, err)
	}
	a, err := meshAddr(prefix, ap.Addr())
	if err != nil {
		return meshEntry{}, fmt.Errorf("%s: %w", name, err)
	}
	info, err := call[meshPeer](name, "wireguard.peer", none{})
	if err != nil {
		return meshEntry{}, err
	}
	pub, err := wgtypes.ParseKey(info.Key)
	if err != nil {
		return meshEntry{}, fmt.Errorf("%s: wireguard key: %w", name, err)
	}
	pc := wgtypes.PeerConfig{
		PublicKey:         pub,
		ReplaceAllowedIPs: true,
		Endpoint:          net.UDPAddrFromAddrPort(netip.AddrPortFrom(ap.Addr().Unmap(), uint16(info.Port))),
	}
	return meshEntry{pc, a}, nil
}

func prefixNet(p netip.Prefix) *net.IPNet {
	return &net.IPNet{IP: p.Addr().AsSlice(), Mask: net.CIDRMask(p.Bits(), p.Addr().BitLen())}
}

// ensureInterface creates the WireGuard link if needed and leaves it up with
// addr and gateways as its only addresses. Gateways add no subnet route, as
// ensureRoute covers the container range.
func ensureInterface(name string, addr netip.Prefix, gateways []netip.Prefix) error {
	link, err := netlink.LinkByName(name)
	if _, missing := err.(netlink.LinkNotFoundError); missing {
		if err = netlink.LinkAdd(&netlink.Wireguard{Name: name, MTU: meshMTU}); err != nil {
			return fmt.Errorf("create %s: %w", name, err)
		}
		slog.Info("created wireguard interface", "name", name)
		link, err = netlink.LinkByName(name)
	}
	if err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	if link.Type() != "wireguard" {
		return fmt.Errorf("%s is a %s link, not wireguard", name, link.Type())
	}
	want := []netlink.Addr{{IPNet: prefixNet(addr)}}
	for _, g := range gateways {
		want = append(want, netlink.Addr{IPNet: prefixNet(g), Flags: unix.IFA_F_NOPREFIXROUTE})
	}
	have, err := netlink.AddrList(link, netlink.FAMILY_ALL)
	if err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	for _, a := range have {
		if !slices.ContainsFunc(want, a.Equal) {
			if err = netlink.AddrDel(link, &a); err != nil {
				return fmt.Errorf("%s: remove %s: %w", name, a.IPNet, err)
			}
		}
	}
	for i := range want {
		if err = netlink.AddrReplace(link, &want[i]); err != nil {
			return fmt.Errorf("%s: address %s: %w", name, want[i].IPNet, err)
		}
	}
	if link.Attrs().MTU != meshMTU {
		if err = netlink.LinkSetMTU(link, meshMTU); err != nil {
			return fmt.Errorf("%s: mtu: %w", name, err)
		}
	}
	if err = netlink.LinkSetUp(link); err != nil {
		return fmt.Errorf("%s: up: %w", name, err)
	}
	return nil
}

// peerChanges returns what turns the peers have into want. Peers that already
// match are left out, as replacing one drops its session.
func peerChanges(have []wgtypes.Peer, want map[string]meshEntry) []wgtypes.PeerConfig {
	allowed := func(ips []net.IPNet) string {
		out := make([]string, len(ips))
		for i, ip := range ips {
			out[i] = ip.String()
		}
		slices.Sort(out)
		return strings.Join(out, " ")
	}
	endpoint := func(a *net.UDPAddr) netip.AddrPort {
		if a == nil {
			return netip.AddrPort{}
		}
		ap := a.AddrPort()
		return netip.AddrPortFrom(ap.Addr().Unmap(), ap.Port())
	}
	current, wanted := map[wgtypes.Key]wgtypes.Peer{}, map[wgtypes.Key]bool{}
	for _, e := range want {
		wanted[e.pc.PublicKey] = true
	}
	var out []wgtypes.PeerConfig
	for _, p := range have {
		current[p.PublicKey] = p
		if !wanted[p.PublicKey] {
			out = append(out, wgtypes.PeerConfig{PublicKey: p.PublicKey, Remove: true})
		}
	}
	for _, n := range slices.Sorted(maps.Keys(want)) {
		pc := want[n].pc
		p, ok := current[pc.PublicKey]
		if !ok || endpoint(p.Endpoint) != endpoint(pc.Endpoint) || allowed(p.AllowedIPs) != allowed(pc.AllowedIPs) {
			out = append(out, pc)
		}
	}
	return out
}

func configureDevice(name string, key wgtypes.Key, port int, peers map[string]meshEntry) error {
	c, err := wgctrl.New()
	if err != nil {
		return err
	}
	defer c.Close()
	dev, err := c.Device(name)
	if err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	changes := peerChanges(dev.Peers, peers)
	if len(changes) == 0 && dev.PrivateKey == key && dev.ListenPort == port {
		return nil
	}
	err = c.ConfigureDevice(name, wgtypes.Config{PrivateKey: &key, ListenPort: &port, Peers: changes})
	if err != nil {
		return fmt.Errorf("configure %s: %w", name, err)
	}
	return nil
}

func interfaceExists(name string) bool {
	_, err := netlink.LinkByName(name)
	return err == nil
}

// ensureRoute sends dst through the interface, where WireGuard picks the peer.
func ensureRoute(name string, dst netip.Prefix) error {
	link, err := netlink.LinkByName(name)
	if err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	if err = netlink.RouteReplace(&netlink.Route{LinkIndex: link.Attrs().Index, Dst: prefixNet(dst), Scope: netlink.SCOPE_LINK}); err != nil {
		return fmt.Errorf("%s: route %s: %w", name, dst, err)
	}
	return nil
}

func removeInterface(name string) error {
	link, err := netlink.LinkByName(name)
	if _, missing := err.(netlink.LinkNotFoundError); missing {
		return nil
	}
	if err != nil {
		return err
	}
	if link.Type() != "wireguard" {
		return nil
	}
	if err = netlink.LinkDel(link); err != nil {
		return fmt.Errorf("remove %s: %w", name, err)
	}
	slog.Info("removed wireguard interface", "name", name)
	return nil
}
