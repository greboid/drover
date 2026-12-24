package drover

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"g5d.dev/drover/internal"
)

func TestPing(t *testing.T) {
	lo := netip.MustParseAddr("127.0.0.1")
	got, err := opNetworkProbe(localCtx(), probeParams{Targets: []probeTarget{{lo, lo}, {lo, netip.MustParseAddr("127.0.0.2")}, {netip.MustParseAddr("192.0.2.1"), lo}}})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(got[0].Error, "permission denied") {
		t.Skip("ICMP sockets are not permitted")
	}
	if !got[0].OK() || got[0].RTT <= 0 || !got[1].OK() {
		t.Errorf("loopback: %+v", got)
	}
	if got[2].OK() {
		t.Error("pinged from an address the host does not have")
	}
	if _, err := opNetworkProbe(localCtx(), probeParams{Targets: []probeTarget{{lo, netip.IPv6Loopback()}}}); err == nil {
		t.Error("IPv6 target accepted")
	}
}

func TestNetworksList(t *testing.T) {
	previous := meshConfig
	meshConfig.Interface = "drovertest"
	t.Cleanup(func() { meshConfig = previous })
	fakeDocker(t, func(w http.ResponseWriter, r *http.Request, path string) {
		switch path {
		case "/networks":
			replyJSON(w, []map[string]any{
				{"Name": "web_default", "Driver": "bridge", "Labels": map[string]string{"com.docker.compose.project": "web"}, "IPAM": map[string]any{"Config": []map[string]any{{"Subnet": "172.20.0.0/16"}}}},
				{"Name": "host", "Driver": "host"},
			})
		case "/containers/json":
			if r.URL.Query().Get("all") != "1" {
				t.Error("stopped containers left out")
			}
			replyJSON(w, []map[string]any{
				{"Id": "vpn", "Names": []string{"/vpn"}, "State": "running", "NetworkSettings": map[string]any{"Networks": map[string]any{"web_default": map[string]any{"IPAddress": "172.20.0.2"}}},
					"Ports": []map[string]any{{"IP": "0.0.0.0", "PublicPort": 80, "PrivatePort": 8080, "Type": "tcp"}, {"PrivatePort": 9, "Type": "tcp"}}},
				{"Id": "app", "Names": []string{"/app"}, "State": "running", "HostConfig": map[string]any{"NetworkMode": "container:vpn"}},
				{"Id": "old", "Names": []string{"/old"}, "State": "exited", "NetworkSettings": map[string]any{"Networks": map[string]any{"web_default": map[string]any{"IPAddress": ""}}}},
			})
		default:
			unexpected(w, r)
		}
	})
	got, err := opNetworksList(localCtx(), none{})
	if err != nil {
		t.Fatal(err)
	}
	if got.Mesh != nil || got.MeshError != "" {
		t.Errorf("mesh %+v %s", got.Mesh, got.MeshError)
	}
	if len(got.Networks) != 2 || got.Networks[1].Project != "web" || (networkRow{Subnets: got.Networks[1].Subnets}).Subnet() != "172.20.0.0/16" {
		t.Errorf("networks %+v", got.Networks)
	}
	app, old, vpn := got.Containers[0], got.Containers[1], got.Containers[2]
	if app.Shares != "vpn" || !app.on("web_default") || len(old.Endpoints) != 1 || len(old.Endpoints[0].Addrs) != 0 || len(vpn.Ports) != 1 || vpn.Ports[0].Public != 80 {
		t.Errorf("containers %+v", got.Containers)
	}
}

func testNetworks(t *testing.T) (stateFile, addressPlan, map[string]nodeNetworks) {
	t.Helper()
	db := database{"agent": netStack("agent", agentConfig, "a", "b"), "viewer": netStack("viewer", viewerConfig, "a")}
	st := stateFile{Coordinators: []string{"a", "B"}, Stacks: db}
	cfg := internal.DefaultConfig().Wireguard
	if err := assignAddresses(&st, db, cfg); err != nil {
		t.Fatal(err)
	}
	plan, err := newAddressPlan(st, cfg)
	if err != nil {
		t.Fatal(err)
	}
	subnet := func(name string) []netip.Prefix {
		s, _ := plan.subnet(name)
		return []netip.Prefix{s}
	}
	agent := func(ip string, networks ...string) networkContainer {
		c := networkContainer{Name: "agent-agent-1", State: "running", Project: "agent", Service: "agent"}
		for _, n := range networks {
			c.Endpoints = append(c.Endpoints, containerEndpoint{n, []netip.Addr{netip.MustParseAddr(ip)}})
		}
		return c
	}
	mesh := func(ip, key, peer string) *meshStatus {
		return &meshStatus{Up: true, Address: netip.MustParseAddr(ip), Key: key, Peers: []meshPeerStatus{{Key: peer, Endpoint: "100.64.0.9:51820", Handshake: time.Now()}}}
	}
	mon := networkListing{Name: "mon", Driver: networkDriver, Subnets: subnet("mon")}
	stopped := networkContainer{Name: "viewer-web-1", State: "exited", Project: "viewer", Service: "web", Endpoints: []containerEndpoint{{Network: "mon"}}}
	published := networkContainer{Name: "loose", State: "running", Ports: []containerPort{
		{netip.IPv6Unspecified(), 80, 8080, "tcp"}, {netip.IPv4Unspecified(), 80, 8080, "tcp"}, {netip.IPv4Unspecified(), 53, 53, "udp"}}}
	return st, plan, map[string]nodeNetworks{
		"a": {
			Networks: []networkListing{mon, {Name: "other", Driver: networkDriver, Subnets: subnet("other")}, {Name: "agent_default", Driver: "bridge", Project: "agent"},
				{Name: "gone_default", Driver: "bridge", Project: "gone"}, {Name: "bridge", Driver: "bridge"}, {Name: "manual", Driver: "bridge"}},
			Containers: []networkContainer{agent("10.128.0.2", "mon", "agent_default"), stopped, published},
			Mesh:       mesh("10.64.0.1", "ka", "kb"),
		},
		"B": {
			Networks:   []networkListing{mon, {Name: "agent_default", Driver: "bridge", Project: "agent"}},
			Containers: []networkContainer{agent("10.128.1.2", "mon", "agent_default")},
			Mesh:       mesh("10.64.0.2", "kb", "ka"),
		},
	}
}

func problemText(r networksReport) string {
	var out []string
	for _, p := range r.Problems {
		out = append(out, p.Node+": "+p.Text)
	}
	return strings.Join(out, "\n")
}

func TestNetworkReport(t *testing.T) {
	st, plan, listings := testNetworks(t)
	cfg := internal.DefaultConfig().Wireguard
	r := networkReportOf(st, plan, cfg, listings, nil)
	if len(r.Problems) != 0 {
		t.Errorf("healthy cluster: %s", problemText(r))
	}
	states := map[string]string{}
	for _, n := range r.Networks {
		if n.Node == "a" {
			states[n.Name] = n.State + " " + strings.Join(n.Stacks, ",")
		}
	}
	for name, want := range map[string]string{"mon": "current agent,viewer", "agent_default": "current agent", "gone_default": "orphan ", "bridge": "builtin ", "manual": "unmanaged "} {
		if states[name] != want {
			t.Errorf("%s: %q, want %q", name, states[name], want)
		}
	}
	if len(r.Ports) != 2 || r.Ports[0].Published() != "0.0.0.0:53" || r.Ports[1].Published() != "0.0.0.0:80, [::]:80" || r.Ports[1].Target() != "8080/tcp" {
		t.Errorf("ports %+v", r.Ports)
	}
	// Each node checks the running containers on both.
	if len(r.Mesh) != 2 || r.Mesh[0].Endpoint == "" || len(r.Reach) != 4 {
		t.Errorf("mesh %+v, reach %+v", r.Mesh, r.Reach)
	}

	s := r.selected("viewer", "a", st)
	if len(s.Networks) != 2 || len(s.Ports) != 0 || len(s.Reach) != 0 || len(s.Mesh) != 2 {
		t.Errorf("viewer on a: %+v", s)
	}
}

func TestNetworkRemove(t *testing.T) {
	t.Setenv("DROVER_LOCAL_NODE", "a")
	previous := meshConfig
	meshConfig.Interface = "drovertest"
	t.Cleanup(func() { meshConfig = previous })
	var removed []string
	fakeDocker(t, func(w http.ResponseWriter, r *http.Request, path string) {
		switch {
		case path == "/networks":
			var out []map[string]any
			for name, project := range map[string]string{"agent_default": "agent", "gone_default": "gone", "agent_old": "agent", "manual": "", "used": "", "bridge": ""} {
				labels := map[string]string{}
				if project != "" {
					labels["com.docker.compose.project"] = project
				}
				out = append(out, map[string]any{"Name": name, "Driver": "bridge", "Labels": labels})
			}
			replyJSON(w, out)
		case path == "/containers/json":
			if r.URL.Query().Get("all") != "1" {
				t.Error("stopped containers left out")
			}
			replyJSON(w, []map[string]any{{"Id": "old", "Names": []string{"/old"}, "State": "exited", "NetworkSettings": map[string]any{"Networks": map[string]any{"used": map[string]any{}}}}})
		case strings.HasPrefix(path, "/networks/") && r.Method == http.MethodDelete:
			removed = append(removed, strings.TrimPrefix(path, "/networks/"))
			w.WriteHeader(http.StatusNoContent)
		default:
			unexpected(w, r)
		}
	})
	db := database{"agent": netStack("agent", agentConfig, "a")}
	run := func(args ...string) error {
		return cli(append([]string{"node", "a", "network"}, args...), db, &store{dir: t.TempDir()}, &recorder{})
	}
	for want, args := range map[string][]string{
		"declared by agent":      {"agent_default", "remove"},
		"built into Docker":      {"bridge", "remove"},
		"used by containers old": {"used", "remove"},
		"no network missing":     {"missing", "remove"},
		"unknown network":        {"manual", "wipe"},
		"Usage":                  {"manual"},
	} {
		if err := run(args...); err == nil || !strings.Contains(strings.ToLower(err.Error()), strings.ToLower(want)) {
			t.Errorf("%v: %v, want %q", args, err, want)
		}
	}
	if _, err := opNetworkDelete(localCtx(), nameParams{"used"}); err == nil {
		t.Error("deleted a network a stopped container uses")
	}
	if len(removed) != 0 {
		t.Fatalf("removed %v", removed)
	}
	want := []string{"gone_default", "agent_old", "manual"}
	for _, name := range want {
		if err := run(name, "remove"); err != nil {
			t.Error(err)
		}
	}
	if !slices.Equal(removed, want) {
		t.Errorf("removed %v", removed)
	}

	l, err := opNetworksList(localCtx(), none{})
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range l.Networks {
		r := newNetworkDB(db).row("a", n, l.Containers)
		if offered := len(r.Actions) == 1 && r.Actions[0].Confirm != ""; offered != slices.Contains(want, n.Name) {
			t.Errorf("%s: actions %+v", n.Name, r.Actions)
		}
	}
	if isReadOnly([]string{"node", "a", "network", "manual", "remove"}) {
		t.Error("runs without the lock")
	}
}

func TestNetworkProblems(t *testing.T) {
	st, plan, listings := testNetworks(t)
	a := listings["a"]
	a.Networks = []networkListing{{Name: "mon", Driver: networkDriver, Subnets: []netip.Prefix{netip.MustParsePrefix("10.200.0.0/16")}},
		{Name: "clash", Driver: "bridge", Subnets: []netip.Prefix{netip.MustParsePrefix("10.64.0.0/24")}}}
	a.Containers[0].Endpoints = a.Containers[0].Endpoints[1:]
	a.Mesh.Peers[0].Key = "stale"
	listings["a"] = a
	b := listings["B"]
	b.Mesh = nil
	listings["B"] = b
	got := problemText(networkReportOf(st, plan, internal.DefaultConfig().Wireguard, listings, nil))
	for _, want := range []string{
		"a: network mon has subnet 10.200.0.0/16, not 10.128.0.0/16",
		"a: drover network other does not exist",
		"a: container agent-agent-1 is not connected to network mon",
		"a: network clash has subnet 10.64.0.0/24, which overlaps 10.64.0.0/10",
		"B: the WireGuard mesh interface does not exist",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("lacks %q:\n%s", want, got)
		}
	}
	b.Mesh = &meshStatus{Key: "kb"}
	listings["B"] = b
	got = problemText(networkReportOf(st, plan, internal.DefaultConfig().Wireguard, listings, nil))
	for _, want := range []string{"a: B is not configured as a WireGuard peer", "B: the WireGuard mesh interface is down", "B: the WireGuard mesh interface has no mesh address"} {
		if !strings.Contains(got, want) {
			t.Errorf("lacks %q:\n%s", want, got)
		}
	}
}

func TestNetworkProbes(t *testing.T) {
	st, plan, listings := testNetworks(t)
	r := networkReportOf(st, plan, internal.DefaultConfig().Wireguard, listings, nil)
	r.probe(plan, listings, func(node string, p probeParams) ([]probeResult, error) {
		if node == "B" {
			return nil, errors.New("down")
		}
		// The mesh, then a container on each node from a's gateway.
		want := []string{"10.64.0.1>10.64.0.2", "10.128.0.1>10.128.1.2", "10.128.0.1>10.128.0.2"}
		var got []string
		out := make([]probeResult, len(p.Targets))
		for i, x := range p.Targets {
			got = append(got, x.Source.String()+">"+x.Addr.String())
			out[i].RTT = time.Millisecond
		}
		if !slices.Equal(got, want) {
			t.Errorf("probes %v, want %v", got, want)
		}
		out[1].Error = "no reply"
		return out, nil
	})
	for _, m := range r.Mesh {
		if m.Check == nil || m.Check.OK() != (m.Node == "a") {
			t.Errorf("mesh from %s: %+v", m.Node, m.Check)
		}
	}
	if r.Reached() != 1 || len(r.Unreached()) != 3 {
		t.Errorf("reached %d, unreached %+v", r.Reached(), r.Unreached())
	}
	var b strings.Builder
	renderNetworks(&b, r)
	for _, want := range []string{"WireGuard mesh", "no reply", "not checked: down", "1 of 4 container checks", "Published ports"} {
		if !strings.Contains(b.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, b.String())
		}
	}
}

func TestNetworksCommand(t *testing.T) {
	t.Setenv("DROVER_LOCAL_NODE", "a")
	fakeDocker(t, func(w http.ResponseWriter, r *http.Request, path string) {
		switch path {
		case "/networks":
			replyJSON(w, []map[string]any{{"Name": "git_default", "Driver": "bridge"}})
		case "/containers/json":
			replyJSON(w, []any{})
		default:
			unexpected(w, r)
		}
	})
	dir := t.TempDir()
	raw, _ := json.Marshal(stateFile{Stacks: database{"git": withData()}})
	if err := os.WriteFile(filepath.Join(dir, stateName), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) (string, error) {
		t.Helper()
		var out bytes.Buffer
		ok, err := readOnlyCommand(t.Context(), args, "", dir, internal.DefaultConfig(), nil, &out)
		if !ok {
			t.Fatalf("%v is not read-only", args)
		}
		return out.String(), err
	}
	for _, args := range [][]string{{"networks"}, {"networks", "--brief"}, {"networks", "--node", "A"}} {
		if out, err := run(args...); err != nil || !strings.Contains(out, "git_default") {
			t.Errorf("%v: %s %v", args, out, err)
		}
	}
	if out, err := run("stack", "git", "networks"); err != nil || strings.Contains(out, "git_default") {
		t.Errorf("stack: %s %v", out, err)
	}
	for _, args := range [][]string{{"networks", "--node", "z"}, {"networks", "x"}, {"stack", "nope", "networks"}} {
		if _, err := run(args...); err == nil {
			t.Errorf("%v accepted", args)
		}
	}
	if commandName([]string{"networks", "--brief"}) != "networks" || commandName([]string{"stack", "git", "networks"}) != "stack networks" {
		t.Error("grants")
	}
}
