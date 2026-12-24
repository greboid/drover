package drover

import (
	"encoding/json"
	"errors"
	"maps"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"g5d.dev/drover/internal"
)

func TestAllocateKeepsAndReuses(t *testing.T) {
	got, err := allocate(map[string]int{"a": 2, "gone": 0, "c": 2}, []string{"a", "b", "c"}, 4)
	if err != nil || !maps.Equal(got, map[string]int{"a": 2, "b": 0, "c": 1}) {
		t.Errorf("allocate = %v, %v", got, err)
	}
	if _, err := allocate(nil, []string{"a", "b"}, 1); err == nil {
		t.Error("allocation beyond limit accepted")
	}
}

func TestAddressMath(t *testing.T) {
	r := netip.MustParsePrefix("10.128.0.0/9")
	if s := networkSubnet(r, 3); s.String() != "10.131.0.0/16" {
		t.Errorf("subnet = %s", s)
	}
	b := nodeBlock(r, 3, 7)
	if b.String() != "10.131.7.0/24" || blockGateway(b).String() != "10.131.7.1" {
		t.Errorf("block = %s, gateway %s", b, blockGateway(b))
	}
}

func netStack(name, config string, nodes ...string) Stack {
	s := each(nodes...)
	s.Config = json.RawMessage(config)
	return s
}

const agentConfig = `{"name":"agent","services":{"agent":{"image":"test","networks":{"mon":null,"default":null}}},
	"networks":{"default":{"name":"agent_default"},"mon":{"name":"mon","driver":"drover"}}}`
const viewerConfig = `{"name":"viewer","services":{"web":{"image":"test","networks":{"mon":null}},"db":{"image":"test"}},
	"networks":{"mon":{"name":"mon","driver":"drover"},"other":{"name":"other","driver":"drover"}}}`

func TestAssignAddresses(t *testing.T) {
	db := database{"agent": netStack("agent", agentConfig, "a", "B"), "viewer": netStack("viewer", viewerConfig, "a")}
	s := stateFile{Coordinators: []string{"a", "b", "c"}}
	if err := assignAddresses(&s, db, internal.DefaultConfig().Wireguard); err != nil {
		t.Fatal(err)
	}
	if !maps.Equal(s.Networks, map[string]int{"mon": 0, "other": 1}) || !maps.Equal(s.Nodes, map[string]int{"a": 0, "b": 1, "c": 2}) {
		t.Errorf("networks %v, nodes %v", s.Networks, s.Nodes)
	}
	delete(db, "viewer")
	if err := assignAddresses(&s, db, internal.DefaultConfig().Wireguard); err != nil || !maps.Equal(s.Networks, map[string]int{"mon": 0}) {
		t.Errorf("after removal: %v, %v", s.Networks, err)
	}
	if got := stackNetworks(database{"viewer": netStack("viewer", viewerConfig, "a")}, "b"); len(got) != 0 {
		t.Errorf("networks on b = %v", got)
	}
	delete(db, "agent")
	if err := assignAddresses(&s, db, internal.DefaultConfig().Wireguard); err != nil || s.Networks != nil || s.Nodes != nil {
		t.Errorf("without networks: %v, %v, %v", s.Networks, s.Nodes, err)
	}
}

func TestCheckNetworks(t *testing.T) {
	for _, n := range []string{
		`{"name":"x","driver":"drover","external":true}`,
		`{"name":"x","driver":"drover","driver_opts":{"a":"b"}}`,
		`{"name":"x","driver":"drover","ipam":{"driver":"default"}}`,
		`{"name":"x","driver":"drover","enable_ipv6":true}`,
		`{"name":"X Y","driver":"drover"}`,
	} {
		s := netStack("p", `{"name":"p","services":{"a":{"image":"t"}},"networks":{"n":`+n+`}}`, "a")
		if _, err := s.project(); err == nil {
			t.Errorf("%s accepted", n)
		}
	}
	if _, err := netStack("viewer", viewerConfig, "a").project(); err != nil {
		t.Error(err)
	}
}

func TestContainerPrefixConfig(t *testing.T) {
	for _, c := range []string{"10.128.0.0/17", "10.128.0.1/9", "fd00::/8"} {
		if _, err := (internal.WireguardConfig{Containers: c}).ContainerPrefix(); err == nil {
			t.Errorf("%s accepted", c)
		}
	}
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "config.yml"), []byte("wireguard: {containers: 10.0.0.0/8}\n"), 0600)
	if _, err := internal.LoadConfig(dir); err == nil || !strings.Contains(err.Error(), "overlaps") {
		t.Errorf("overlapping ranges: %v", err)
	}
}

type fakeLinks struct{ added, removed []string }

func (f *fakeLinks) add(id string, _ netip.Addr) (string, error) {
	f.added = append(f.added, id)
	return "peer-" + id, nil
}
func (f *fakeLinks) remove(id string) error { f.removed = append(f.removed, id); return nil }

func testPlugin(t *testing.T) (*netPlugin, *fakeLinks) {
	dir := t.TempDir()
	st := stateFile{Networks: map[string]int{"mon": 2}, Nodes: map[string]int{"a": 5}, Stacks: database{}}
	raw, _ := json.Marshal(st)
	if err := os.WriteFile(filepath.Join(dir, stateName), raw, 0600); err != nil {
		t.Fatal(err)
	}
	l := &fakeLinks{}
	return &netPlugin{dir: dir, self: "A", cfg: internal.DefaultConfig().Wireguard, links: l}, l
}

func TestPluginLifecycle(t *testing.T) {
	p, links := testPlugin(t)
	if _, err := p.requestPool(poolRequest{Options: map[string]string{}}); err == nil {
		t.Error("pool without a drover network name")
	}
	pool, err := p.requestPool(poolRequest{AddressSpace: addressSpace, Options: map[string]string{networkOption: "mon"}})
	if err != nil || pool["Pool"] != "10.130.0.0/16" {
		t.Fatalf("pool = %v, %v", pool, err)
	}
	gw, err := p.requestAddress(addressRequest{PoolID: "mon", Options: map[string]string{"RequestAddressType": gatewayRequest}})
	if err != nil || gw["Address"] != "10.130.5.1/16" {
		t.Fatalf("gateway = %v, %v", gw, err)
	}
	a1, _ := p.requestAddress(addressRequest{PoolID: "mon"})
	a2, _ := p.requestAddress(addressRequest{PoolID: "mon"})
	if a1["Address"] != "10.130.5.2/16" || a2["Address"] != "10.130.5.3/16" {
		t.Errorf("addresses %v %v", a1, a2)
	}
	if _, err := p.requestAddress(addressRequest{PoolID: "mon", Address: "10.130.6.9"}); err == nil {
		t.Error("address of another node's block accepted")
	}
	p.releaseAddress(addressRequest{PoolID: "mon", Address: "10.130.5.2"})
	if a, _ := p.requestAddress(addressRequest{PoolID: "mon"}); a["Address"] != "10.130.5.2/16" {
		t.Errorf("released address not reused: %v", a)
	}

	generic := func(name string) map[string]json.RawMessage {
		raw, _ := json.Marshal(map[string]string{networkOption: name})
		return map[string]json.RawMessage{genericOptions: raw}
	}
	if _, err := p.createNetwork(createNetworkRequest{NetworkID: "n1", Options: generic("mon"), IPv4Data: []ipamData{{AddressSpace: "LocalDefault", Pool: "172.20.0.0/16"}}}); err == nil {
		t.Error("network with default IPAM accepted")
	}
	if _, err := p.createNetwork(createNetworkRequest{NetworkID: "n1", Options: generic("mon"), IPv4Data: []ipamData{{AddressSpace: addressSpace, Pool: "10.130.0.0/16"}}}); err != nil {
		t.Fatal(err)
	}
	type ep = struct{ Address string }
	if _, err := p.createEndpoint(endpointRequest{NetworkID: "n1", EndpointID: "e1", Interface: &ep{"10.130.5.2/16"}}); err != nil {
		t.Fatal(err)
	}
	j, err := p.join(joinRequest{NetworkID: "n1", EndpointID: "e1"})
	if err != nil || j["InterfaceName"].(map[string]string)["SrcName"] != "peer-e1" {
		t.Fatalf("join = %v, %v", j, err)
	}
	saved, err := readPluginState(p.dir)
	if err != nil {
		t.Fatal(err)
	}
	if e := saved.Endpoints["e1"]; e.Network != "n1" || e.Address != netip.MustParseAddr("10.130.5.2") {
		t.Errorf("saved endpoint = %+v", e)
	}
	p.leave(endpointRequest{NetworkID: "n1", EndpointID: "e1"})
	p.deleteEndpoint(endpointRequest{NetworkID: "n1", EndpointID: "e1"})
	if !slices.Equal(links.added, []string{"e1"}) || len(links.removed) == 0 || len(p.st.Endpoints) != 0 {
		t.Errorf("links %+v, endpoints %v", links, p.st.Endpoints)
	}
}

func TestResolverLookup(t *testing.T) {
	db := database{"agent": netStack("agent", agentConfig, "a", "b"), "viewer": netStack("viewer", viewerConfig, "a")}
	r := newResolver(t.TempDir(), "a")
	r.state = func() (database, error) { return db, nil }
	var asked []string
	r.addresses = func(node string, p addressParams) ([]netip.Addr, error) {
		asked = append(asked, node+" "+p.Project+"/"+p.Service+" "+strings.Join(p.Networks, ","))
		if node == "b" {
			return nil, errors.New("down")
		}
		return []netip.Addr{netip.MustParseAddr("10.128.0.9")}, nil
	}
	for _, c := range []struct {
		name  string
		asked []string
		err   error
	}{
		{"agent.agent.drover.", []string{"a agent/agent mon"}, nil},
		{"agent.agent.all.drover.", []string{"a agent/agent mon", "b agent/agent mon"}, nil},
		{"agent.agent.b.drover.", []string{"b agent/agent mon"}, errors.New("down")},
		{"agent.agent.c.drover.", nil, errNoName},
		{"db.viewer.drover.", nil, errNoName},
		{"web.missing.drover.", nil, errNoName},
		{"drover.", nil, errNoName},
	} {
		asked = nil
		_, err := r.lookup(c.name)
		if (err == nil) != (c.err == nil) || (errors.Is(c.err, errNoName) != errors.Is(err, errNoName)) || !slices.Equal(asked, c.asked) {
			t.Errorf("%s: asked %v, %v", c.name, asked, err)
		}
	}
	asked = nil
	if _, err := r.lookup("agent.agent.drover."); err != nil || asked != nil {
		t.Errorf("cached lookup asked %v, %v", asked, err)
	}
}

func TestResolverAllInstances(t *testing.T) {
	db := database{"agent": netStack("agent", agentConfig, "a", "b")}
	r := newResolver(t.TempDir(), "a")
	r.state = func() (database, error) { return db, nil }
	r.addresses = func(node string, _ addressParams) ([]netip.Addr, error) {
		a := map[string]string{"a": "10.128.0.9", "b": "10.128.1.9", "pi": "10.128.2.9"}[node]
		return []netip.Addr{netip.MustParseAddr(a), netip.MustParseAddr(a)}, nil
	}
	check := func(name string, want ...string) {
		t.Helper()
		got, err := r.lookup(name)
		var addrs []netip.Addr
		for _, a := range want {
			addrs = append(addrs, netip.MustParseAddr(a))
		}
		if err != nil || !slices.Equal(got, addrs) {
			t.Fatalf("%s = %v, %v; want %v", name, got, err, addrs)
		}
	}
	check("agent.agent.all.drover.", "10.128.0.9", "10.128.1.9")
	db["agent"] = netStack("agent", agentConfig, "a", "b", "pi")
	clear(r.cache) // Simulate expiry of the DNS cache.
	check("agent.agent.all.drover.", "10.128.0.9", "10.128.1.9", "10.128.2.9")
}

func TestUpstreamServers(t *testing.T) {
	f := filepath.Join(t.TempDir(), "resolv.conf")
	os.WriteFile(f, []byte("nameserver 127.0.0.53\nnameserver ::1\n"), 0600)
	got, err := upstreamServers(f)
	if err != nil || !slices.Equal(got, []string{"127.0.0.53:53", "[::1]:53"}) {
		t.Errorf("upstream = %v, %v", got, err)
	}
}

func TestLoadDeployedPreparesNetworks(t *testing.T) {
	t.Setenv("DROVER_LOCAL_NODE", "a")
	dir := t.TempDir()
	st := stateFile{Networks: map[string]int{"mon": 1}, Nodes: map[string]int{"a": 4}, Stacks: database{}}
	raw, _ := json.Marshal(st)
	os.WriteFile(filepath.Join(dir, stateName), raw, 0600)
	file := filepath.Join(dir, "compose.yml")
	os.WriteFile(file, []byte(`name: viewer
services:
  web: {image: test, networks: [default, mon], dns: [9.9.9.9]}
  db: {image: test}
networks:
  mon: {name: mon, driver: drover}
`), 0600)
	p, err := loadDeployed(t.Context(), nodeCtx{dir: dir}, "viewer", file, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !bool(p.Networks["mon"].External) || !slices.Equal(projectDroverNetworks(p), []string{"mon"}) {
		t.Errorf("networks %+v", p.Networks)
	}
	if got := p.Services["web"].DNS; !slices.Equal(got, []string{"9.9.9.9"}) {
		t.Errorf("web dns = %v", got)
	}
	if got := p.Services["db"].DNS; got != nil {
		t.Errorf("db dns = %v", got)
	}
}
