package drover

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"sync"
	"syscall"

	"github.com/vishvananda/netlink"

	"g5d.dev/drover/internal"
)

const (
	pluginStateName = "network.json"
	pluginMediaType = "application/vnd.docker.plugins.v1+json"
	addressSpace    = "drover"
	gatewayRequest  = "com.docker.network.gateway"
	genericOptions  = "com.docker.network.generic"
	hostLinkPrefix  = "drv"
	peerLinkPrefix  = "drvc"
)

// pluginDir is where Docker looks for plugin sockets.
var pluginDir = "/run/docker/plugins"

// pluginState is what the plugin has told Docker, kept across restarts.
type pluginState struct {
	// Networks are Docker network IDs.
	Networks map[string]pluginNetwork `json:",omitempty"`
	// Endpoints are Docker endpoint IDs.
	Endpoints map[string]pluginEndpoint `json:",omitempty"`
	// Pools are keyed by drover network name.
	Pools map[string]*pluginPool `json:",omitempty"`
}

type pluginNetwork struct{ Name string }

type pluginEndpoint struct {
	Network string
	Address netip.Addr
}

type pluginPool struct {
	Subnet, Block netip.Prefix
	Addresses     []netip.Addr `json:",omitempty"`
}

func readPluginState(dir string) (pluginState, error) {
	var s pluginState
	raw, err := os.ReadFile(filepath.Join(dir, pluginStateName))
	if errors.Is(err, fs.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return s, err
	}
	return s, json.Unmarshal(raw, &s)
}

type netPlugin struct {
	mu   sync.Mutex
	dir  string
	self string
	cfg  internal.WireguardConfig
	st   pluginState
	// links creates and removes endpoint interfaces; tests replace it.
	links endpointLinks
}

type endpointLinks interface {
	add(id string, addr netip.Addr) (peer string, err error)
	remove(id string) error
}

func (p *netPlugin) save() error {
	raw, err := json.Marshal(p.st)
	if err != nil {
		return err
	}
	return internal.WriteAtomic(filepath.Join(p.dir, pluginStateName), raw, 0600)
}

type pluginError struct{ Err, Error string }

func handlePlugin[Req, Resp any](p *netPlugin, f func(Req) (Resp, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req Req
		var resp any
		err := json.NewDecoder(r.Body).Decode(&req)
		if errors.Is(err, io.EOF) {
			err = nil
		}
		if err == nil {
			p.mu.Lock()
			resp, err = f(req)
			p.mu.Unlock()
		}
		w.Header().Set("Content-Type", pluginMediaType)
		if err != nil {
			slog.Error("plugin", "path", r.URL.Path, "err", err)
			resp = pluginError{err.Error(), err.Error()}
		}
		json.NewEncoder(w).Encode(resp)
	}
}

type empty struct{}

func (p *netPlugin) mux() *http.ServeMux {
	m := http.NewServeMux()
	m.HandleFunc("POST /Plugin.Activate", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", pluginMediaType)
		json.NewEncoder(w).Encode(map[string][]string{"Implements": {"NetworkDriver", "IpamDriver"}})
	})
	ok := func(empty) (empty, error) { return empty{}, nil }
	m.HandleFunc("POST /NetworkDriver.GetCapabilities", handlePlugin(p, func(empty) (any, error) {
		return map[string]string{"Scope": "local", "ConnectivityScope": "local"}, nil
	}))
	m.HandleFunc("POST /NetworkDriver.CreateNetwork", handlePlugin(p, p.createNetwork))
	m.HandleFunc("POST /NetworkDriver.DeleteNetwork", handlePlugin(p, p.deleteNetwork))
	m.HandleFunc("POST /NetworkDriver.CreateEndpoint", handlePlugin(p, p.createEndpoint))
	m.HandleFunc("POST /NetworkDriver.DeleteEndpoint", handlePlugin(p, p.deleteEndpoint))
	m.HandleFunc("POST /NetworkDriver.EndpointOperInfo", handlePlugin(p, func(empty) (any, error) { return map[string]any{"Value": map[string]any{}}, nil }))
	m.HandleFunc("POST /NetworkDriver.Join", handlePlugin(p, p.join))
	m.HandleFunc("POST /NetworkDriver.Leave", handlePlugin(p, p.leave))
	for _, op := range []string{"DiscoverNew", "DiscoverDelete", "ProgramExternalConnectivity", "RevokeExternalConnectivity", "AllocateNetwork", "FreeNetwork"} {
		m.HandleFunc("POST /NetworkDriver."+op, handlePlugin(p, ok))
	}
	m.HandleFunc("POST /IpamDriver.GetCapabilities", handlePlugin(p, func(empty) (any, error) { return map[string]bool{"RequiresMACAddress": false}, nil }))
	m.HandleFunc("POST /IpamDriver.GetDefaultAddressSpaces", handlePlugin(p, func(empty) (any, error) {
		return map[string]string{"LocalDefaultAddressSpace": addressSpace, "GlobalDefaultAddressSpace": addressSpace}, nil
	}))
	m.HandleFunc("POST /IpamDriver.RequestPool", handlePlugin(p, p.requestPool))
	m.HandleFunc("POST /IpamDriver.ReleasePool", handlePlugin(p, p.releasePool))
	m.HandleFunc("POST /IpamDriver.RequestAddress", handlePlugin(p, p.requestAddress))
	m.HandleFunc("POST /IpamDriver.ReleaseAddress", handlePlugin(p, p.releaseAddress))
	return m
}

type ipamData struct {
	AddressSpace string
	Pool         string
}

type createNetworkRequest struct {
	NetworkID string
	Options   map[string]json.RawMessage
	IPv4Data  []ipamData
	IPv6Data  []ipamData
}

func (p *netPlugin) createNetwork(r createNetworkRequest) (empty, error) {
	var opts map[string]string
	if raw, ok := r.Options[genericOptions]; ok {
		json.Unmarshal(raw, &opts)
	}
	name := opts[networkOption]
	pool, ok := p.st.Pools[name]
	if name == "" || !ok || len(r.IPv4Data) != 1 || r.IPv4Data[0].AddressSpace != addressSpace || r.IPv4Data[0].Pool != pool.Subnet.String() {
		return empty{}, errors.New("drover networks are created by drover for the stacks registered on this node; register the stack first")
	}
	if len(r.IPv6Data) > 0 {
		return empty{}, errors.New("drover networks are IPv4 only")
	}
	p.st.Networks = orNew(p.st.Networks)
	p.st.Networks[r.NetworkID] = pluginNetwork{name}
	return empty{}, p.save()
}

func orNew[K comparable, V any](m map[K]V) map[K]V {
	if m == nil {
		return map[K]V{}
	}
	return m
}

type networkRequest struct{ NetworkID string }

func (p *netPlugin) deleteNetwork(r networkRequest) (empty, error) {
	delete(p.st.Networks, r.NetworkID)
	return empty{}, p.save()
}

type endpointRequest struct {
	NetworkID, EndpointID string
	Interface             *struct{ Address string }
}

func (p *netPlugin) createEndpoint(r endpointRequest) (map[string]any, error) {
	if _, ok := p.st.Networks[r.NetworkID]; !ok {
		return nil, fmt.Errorf("unknown network %s", r.NetworkID)
	}
	if r.Interface == nil || r.Interface.Address == "" {
		return nil, errors.New("endpoint has no IPv4 address")
	}
	a, err := netip.ParsePrefix(r.Interface.Address)
	if err != nil {
		return nil, err
	}
	p.st.Endpoints = orNew(p.st.Endpoints)
	p.st.Endpoints[r.EndpointID] = pluginEndpoint{Network: r.NetworkID, Address: a.Addr()}
	return map[string]any{}, p.save()
}

func (p *netPlugin) deleteEndpoint(r endpointRequest) (empty, error) {
	delete(p.st.Endpoints, r.EndpointID)
	err := p.links.remove(r.EndpointID)
	return empty{}, errors.Join(err, p.save())
}

type joinRequest struct {
	NetworkID, EndpointID string
}

func (p *netPlugin) join(r joinRequest) (map[string]any, error) {
	e, ok := p.st.Endpoints[r.EndpointID]
	if !ok {
		return nil, fmt.Errorf("unknown endpoint %s", r.EndpointID)
	}
	peer, err := p.links.add(r.EndpointID, e.Address)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"InterfaceName":         map[string]string{"SrcName": peer, "DstPrefix": "eth"},
		"DisableGatewayService": true,
	}, nil
}

func (p *netPlugin) leave(r endpointRequest) (empty, error) {
	return empty{}, p.links.remove(r.EndpointID)
}

type poolRequest struct {
	AddressSpace, Pool, SubPool string
	Options                     map[string]string
	V6                          bool
}

func (p *netPlugin) requestPool(r poolRequest) (map[string]any, error) {
	name := r.Options[networkOption]
	if r.V6 {
		return nil, errors.New("drover networks are IPv4 only")
	}
	if name == "" || r.SubPool != "" || (r.AddressSpace != "" && r.AddressSpace != addressSpace) {
		return nil, errors.New("drover addresses are assigned only to networks drover creates")
	}
	st, err := readState(p.dir)
	if err != nil {
		return nil, err
	}
	plan, err := newAddressPlan(st, p.cfg)
	if err != nil {
		return nil, err
	}
	block, err := plan.block(name, p.self)
	if err != nil {
		return nil, err
	}
	subnet, _ := plan.subnet(name)
	if r.Pool != "" && r.Pool != subnet.String() {
		return nil, fmt.Errorf("drover network %s uses %s, not %s", name, subnet, r.Pool)
	}
	p.st.Pools = orNew(p.st.Pools)
	if old, ok := p.st.Pools[name]; !ok || old.Subnet != subnet || old.Block != block {
		p.st.Pools[name] = &pluginPool{Subnet: subnet, Block: block}
	}
	return map[string]any{"PoolID": name, "Pool": subnet.String()}, p.save()
}

type poolIDRequest struct{ PoolID string }

func (p *netPlugin) releasePool(r poolIDRequest) (empty, error) {
	delete(p.st.Pools, r.PoolID)
	return empty{}, p.save()
}

type addressRequest struct {
	PoolID, Address string
	Options         map[string]string
}

func (p *netPlugin) requestAddress(r addressRequest) (map[string]any, error) {
	pool, ok := p.st.Pools[r.PoolID]
	if !ok {
		return nil, fmt.Errorf("unknown pool %s", r.PoolID)
	}
	reply := func(a netip.Addr) (map[string]any, error) {
		return map[string]any{"Address": netip.PrefixFrom(a, pool.Subnet.Bits()).String()}, p.save()
	}
	gw := blockGateway(pool.Block)
	if r.Options["RequestAddressType"] == gatewayRequest {
		return reply(gw)
	}
	if r.Address != "" {
		a, err := netip.ParseAddr(r.Address)
		if err != nil {
			return nil, err
		}
		if !pool.Block.Contains(a) || a == gw || a == pool.Block.Addr() {
			return nil, fmt.Errorf("%s is not a container address of this node in %s", a, pool.Block)
		}
		if slices.Contains(pool.Addresses, a) {
			return nil, fmt.Errorf("%s is in use", a)
		}
		pool.Addresses = append(pool.Addresses, a)
		return reply(a)
	}
	for a := gw.Next(); pool.Block.Contains(a.Next()); a = a.Next() {
		if !slices.Contains(pool.Addresses, a) {
			pool.Addresses = append(pool.Addresses, a)
			return reply(a)
		}
	}
	return nil, fmt.Errorf("no free addresses in %s", pool.Block)
}

func (p *netPlugin) releaseAddress(r addressRequest) (empty, error) {
	pool, ok := p.st.Pools[r.PoolID]
	a, err := netip.ParseAddr(r.Address)
	if !ok || err != nil {
		return empty{}, nil
	}
	pool.Addresses = slices.DeleteFunc(pool.Addresses, func(b netip.Addr) bool { return a == b })
	return empty{}, p.save()
}

// vethLinks attaches each endpoint to the host through a veth pair, with a
// host route to its address. The host side answers ARP for every other address.
type vethLinks struct{}

func linkNames(id string) (host, peer string) {
	return hostLinkPrefix + id[:min(len(id), 12)], peerLinkPrefix + id[:min(len(id), 11)]
}

func (vethLinks) add(id string, addr netip.Addr) (string, error) {
	host, peer := linkNames(id)
	if l, err := netlink.LinkByName(host); err == nil {
		netlink.LinkDel(l)
	}
	attrs := netlink.NewLinkAttrs()
	attrs.Name, attrs.MTU = host, meshMTU
	v := &netlink.Veth{LinkAttrs: attrs, PeerName: peer}
	if err := netlink.LinkAdd(v); err != nil {
		return "", fmt.Errorf("create %s: %w", host, err)
	}
	fail := func(err error) (string, error) {
		netlink.LinkDel(v)
		return "", err
	}
	pl, err := netlink.LinkByName(peer)
	if err != nil {
		return fail(err)
	}
	if err = netlink.LinkSetMTU(pl, meshMTU); err != nil {
		return fail(err)
	}
	if err = os.WriteFile("/proc/sys/net/ipv4/conf/"+host+"/proxy_arp", []byte("1"), 0644); err != nil {
		return fail(err)
	}
	hl, err := netlink.LinkByName(host)
	if err != nil {
		return fail(err)
	}
	if err = netlink.LinkSetUp(hl); err != nil {
		return fail(err)
	}
	dst := prefixNet(netip.PrefixFrom(addr, 32))
	if err = netlink.RouteReplace(&netlink.Route{LinkIndex: hl.Attrs().Index, Dst: dst, Scope: netlink.SCOPE_LINK}); err != nil {
		return fail(fmt.Errorf("route %s: %w", addr, err))
	}
	return peer, nil
}

func (vethLinks) remove(id string) error {
	host, _ := linkNames(id)
	l, err := netlink.LinkByName(host)
	if _, missing := err.(netlink.LinkNotFoundError); missing {
		return nil
	}
	if err != nil {
		return err
	}
	return netlink.LinkDel(l)
}

// runPlugin serves the network and IPAM driver until stopped. It runs
// outside the daemon so Docker can reach it while restoring containers.
func runPlugin(args []string, dir string) error {
	if len(args) != 0 {
		return errors.New(usage)
	}
	setupLogging()
	cfg, err := internal.LoadConfig(dir)
	if err != nil {
		return err
	}
	st, err := readPluginState(dir)
	if err != nil {
		return err
	}
	p := &netPlugin{dir: dir, self: localName(), cfg: cfg.Wireguard, st: st, links: vethLinks{}}
	if err = os.MkdirAll(pluginDir, 0755); err != nil {
		return err
	}
	sock := filepath.Join(pluginDir, networkDriver+".sock")
	if err = os.Remove(sock); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	l, err := net.Listen("unix", sock)
	if err != nil {
		return err
	}
	defer l.Close()
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)
	srv := &http.Server{Handler: p.mux()}
	go func() {
		<-stop
		srv.Close()
	}()
	slog.Info("network plugin listening", "socket", sock, "endpoints", len(slices.Collect(maps.Keys(st.Endpoints))))
	notifyReady()
	if err = srv.Serve(l); errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}
