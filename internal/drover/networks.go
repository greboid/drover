package drover

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/netip"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/docker/cli/cli/command"
	"github.com/docker/compose/v5/pkg/api"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
	"github.com/vishvananda/netlink"
	"golang.zx2c4.com/wireguard/wgctrl"

	"g5d.dev/drover/internal"
)

const (
	networkCurrent   = "current"
	networkLeftover  = "leftover"
	networkOrphan    = "orphan"
	networkUnmanaged = "unmanaged"
	networkBuiltin   = "builtin"
)

type networkListing struct {
	Name, Driver string
	Project      string         `json:",omitempty"`
	Subnets      []netip.Prefix `json:",omitempty"`
	Internal     bool           `json:",omitempty"`
}

type containerEndpoint struct {
	Network string
	Addrs   []netip.Addr `json:",omitempty"`
}

type containerPort struct {
	IP              netip.Addr
	Public, Private uint16
	Proto           string
}

func publishedPorts(ports []container.PortSummary) []containerPort {
	var out []containerPort
	for _, p := range ports {
		if p.PublicPort != 0 {
			out = append(out, containerPort{p.IP, p.PublicPort, p.PrivatePort, p.Type})
		}
	}
	return out
}

type networkContainer struct {
	Name, State      string
	Project, Service string `json:",omitempty"`
	// Shares names the container whose network namespace this one uses.
	Shares    string              `json:",omitempty"`
	Endpoints []containerEndpoint `json:",omitempty"`
	Ports     []containerPort     `json:",omitempty"`
}

func (c networkContainer) running() bool { return c.State == "running" }

func (c networkContainer) on(network string) bool {
	return slices.ContainsFunc(c.Endpoints, func(e containerEndpoint) bool { return e.Network == network })
}

// meshStatus is a node's WireGuard interface as the kernel reports it.
type meshStatus struct {
	Up      bool
	Address netip.Addr
	Key     string
	Peers   []meshPeerStatus
}

type meshPeerStatus struct {
	Key, Endpoint string
	Handshake     time.Time `json:",omitzero"`
	Rx, Tx        int64
}

type nodeNetworks struct {
	Networks   []networkListing
	Containers []networkContainer
	// Mesh is nil without a WireGuard interface.
	Mesh      *meshStatus `json:",omitempty"`
	MeshError string      `json:",omitempty"`
}

func opNetworksList(n nodeCtx, _ none) (nodeNetworks, error) {
	out, err := withDocker(n, "network ls", func(ctx context.Context, d *command.DockerCli) (nodeNetworks, error) {
		ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		var out nodeNetworks
		nets, err := d.Client().NetworkList(ctx, client.NetworkListOptions{})
		if err != nil {
			return out, err
		}
		for _, nw := range nets.Items {
			l := networkListing{Name: nw.Name, Driver: nw.Driver, Project: nw.Labels[api.ProjectLabel], Internal: nw.Internal}
			for _, c := range nw.IPAM.Config {
				if c.Subnet.IsValid() {
					l.Subnets = append(l.Subnets, c.Subnet)
				}
			}
			out.Networks = append(out.Networks, l)
		}
		slices.SortFunc(out.Networks, func(a, b networkListing) int { return strings.Compare(a.Name, b.Name) })
		cs, err := d.Client().ContainerList(ctx, client.ContainerListOptions{All: true})
		if err != nil {
			return out, err
		}
		shares, byID := map[string]string{}, map[string]networkContainer{}
		for _, c := range cs.Items {
			nc := networkContainer{Name: strings.TrimPrefix(firstName(c.Names), "/"), State: string(c.State), Project: c.Labels[api.ProjectLabel], Service: c.Labels[api.ServiceLabel]}
			if c.NetworkSettings != nil {
				for _, name := range slices.Sorted(maps.Keys(c.NetworkSettings.Networks)) {
					e := containerEndpoint{Network: name}
					if s := c.NetworkSettings.Networks[name]; s != nil {
						for _, a := range []netip.Addr{s.IPAddress, s.GlobalIPv6Address} {
							if a.IsValid() {
								e.Addrs = append(e.Addrs, a)
							}
						}
					}
					nc.Endpoints = append(nc.Endpoints, e)
				}
			}
			nc.Ports = publishedPorts(c.Ports)
			byID[c.ID] = nc
			if id, ok := strings.CutPrefix(c.HostConfig.NetworkMode, "container:"); ok {
				shares[c.ID] = id
			}
		}
		for id, c := range byID {
			if of, ok := shares[id]; ok {
				c.Shares = cmp.Or(byID[of].Name, shortID(of))
				c.Endpoints = byID[of].Endpoints
			}
			out.Containers = append(out.Containers, c)
		}
		slices.SortFunc(out.Containers, func(a, b networkContainer) int { return strings.Compare(a.Name, b.Name) })
		return out, nil
	})
	if err != nil {
		return out, err
	}
	if out.Mesh, err = readMesh(meshConfig); err != nil {
		out.MeshError = err.Error()
	}
	return out, nil
}

// opNetworkDelete removes a network no container is attached to. Docker itself
// allows removing one that only stopped containers use, which then cannot start.
func opNetworkDelete(n nodeCtx, p nameParams) (none, error) {
	users, err := listContainers(n, nil, func(c container.Summary) string {
		if c.NetworkSettings == nil {
			return ""
		}
		if _, ok := c.NetworkSettings.Networks[p.Name]; !ok {
			return ""
		}
		return cmp.Or(strings.TrimPrefix(firstName(c.Names), "/"), containerID(c))
	})
	if err != nil {
		return none{}, err
	}
	if len(users) > 0 {
		return none{}, fmt.Errorf("network %s is used by containers %s", p.Name, strings.Join(users, ", "))
	}
	return withDocker(n, "network rm", func(ctx context.Context, d *command.DockerCli) (none, error) {
		_, err := d.Client().NetworkRemove(ctx, p.Name, client.NetworkRemoveOptions{})
		return none{}, err
	})
}

// readMesh returns the state of the WireGuard interface, or nil without one.
func readMesh(cfg internal.WireguardConfig) (*meshStatus, error) {
	link, err := netlink.LinkByName(cfg.Interface)
	if _, missing := err.(netlink.LinkNotFoundError); missing {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("%s: %w", cfg.Interface, err)
	}
	prefix, err := cfg.Prefix()
	if err != nil {
		return nil, err
	}
	out := &meshStatus{Up: link.Attrs().Flags&net.FlagUp != 0}
	addrs, err := netlink.AddrList(link, netlink.FAMILY_V4)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", cfg.Interface, err)
	}
	for _, a := range addrs {
		if ip, ok := netip.AddrFromSlice(a.IP.To4()); ok && prefix.Contains(ip) {
			out.Address = ip
		}
	}
	c, err := wgctrl.New()
	if err != nil {
		return nil, err
	}
	defer c.Close()
	dev, err := c.Device(cfg.Interface)
	if errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("%s is not a WireGuard interface", cfg.Interface)
	}
	if err != nil {
		return nil, fmt.Errorf("%s: %w", cfg.Interface, err)
	}
	// The device also holds the private key, which must not leave the node.
	out.Key = dev.PublicKey.String()
	for _, p := range dev.Peers {
		s := meshPeerStatus{Key: p.PublicKey.String(), Handshake: p.LastHandshakeTime, Rx: p.ReceiveBytes, Tx: p.TransmitBytes}
		if p.Endpoint != nil {
			s.Endpoint = p.Endpoint.String()
		}
		out.Peers = append(out.Peers, s)
	}
	return out, nil
}

type networkMember struct {
	Name, State    string
	Stack, Service string       `json:",omitempty"`
	Shares         string       `json:",omitempty"`
	Addrs          []netip.Addr `json:",omitempty"`
}

func (m networkMember) Addresses() string { return joinAddrs(m.Addrs) }

func (m networkMember) Label() string {
	if m.Shares != "" {
		return m.Name + " (through " + m.Shares + ")"
	}
	return m.Name
}

type networkRow struct {
	Node, Name, Driver, State string
	Stacks                    []string        `json:",omitempty"`
	Subnets                   []netip.Prefix  `json:",omitempty"`
	Internal                  bool            `json:",omitempty"`
	Containers                []networkMember `json:",omitempty"`
	Actions                   []action        `json:",omitempty"`
}

func (r networkRow) canRemove() bool {
	return r.State != networkCurrent && r.State != networkBuiltin && len(r.Containers) == 0
}

func networkActions(r networkRow) []action {
	if !r.canRemove() {
		return nil
	}
	return []action{act("remove", "remove", "node", r.Node, "network", r.Name, "remove").confirm("Remove network " + r.Name + " on " + r.Node + "?")}
}

func (r networkRow) Menu() *webActions {
	return newActions("network:"+r.Node+"/"+r.Name, r.Name+" on "+r.Node, r.Actions)
}

func (r networkRow) Subnet() string {
	out := make([]string, len(r.Subnets))
	for i, s := range r.Subnets {
		out[i] = s.String()
	}
	return strings.Join(out, ", ")
}

type portRow struct {
	Node, Container string
	Stack, Service  string `json:",omitempty"`
	Addrs           []netip.Addr
	Public, Private uint16
	Proto           string
}

func (p portRow) Published() string {
	out := make([]string, len(p.Addrs))
	for i, a := range p.Addrs {
		out[i] = netip.AddrPortFrom(a, p.Public).String()
		if !a.IsValid() {
			out[i] = fmt.Sprintf("*:%d", p.Public)
		}
	}
	return strings.Join(out, ", ")
}

func (p portRow) Target() string { return fmt.Sprintf("%d/%s", p.Private, p.Proto) }

type meshRow struct {
	Node, Peer string
	Endpoint   string    `json:",omitempty"`
	Handshake  time.Time `json:",omitzero"`
	Rx, Tx     int64
	Check      *probeResult `json:",omitempty"`
}

func (m meshRow) LastHandshake() string {
	if m.Handshake.IsZero() {
		return "never"
	}
	return max(time.Since(m.Handshake), 0).Round(time.Second).String() + " ago"
}

func (m meshRow) Received() string { return diskSizeText(m.Rx) }
func (m meshRow) Sent() string     { return diskSizeText(m.Tx) }

// reachRow is whether a node reaches a container on a drover network.
type reachRow struct {
	From, To, Network, Container string
	Stack                        string `json:",omitempty"`
	Addr                         netip.Addr
	Check                        *probeResult `json:",omitempty"`
}

func (r *probeResult) OK() bool { return r != nil && r.Error == "" }

func (r *probeResult) Text() string {
	switch {
	case r == nil:
		return "—"
	case r.Error != "":
		return diagnosticText(r.Error)
	}
	return r.RTT.Round(10 * time.Microsecond).String()
}

type networkProblem struct {
	Node  string
	Stack string `json:",omitempty"`
	Text  string
}

type networksReport struct {
	Stack    string `json:",omitempty"`
	Networks []networkRow
	Ports    []portRow         `json:",omitempty"`
	Mesh     []meshRow         `json:",omitempty"`
	Reach    []reachRow        `json:",omitempty"`
	Problems []networkProblem  `json:",omitempty"`
	Errors   map[string]string `json:",omitempty"`
}

func (r networksReport) Unreached() []reachRow {
	return slices.DeleteFunc(slices.Clone(r.Reach), func(c reachRow) bool { return c.Check == nil || c.Check.OK() })
}

func (r networksReport) Reached() int {
	n := 0
	for _, c := range r.Reach {
		if c.Check.OK() {
			n++
		}
	}
	return n
}

func joinAddrs(addrs []netip.Addr) string {
	out := make([]string, len(addrs))
	for i, a := range addrs {
		out[i] = a.String()
	}
	return strings.Join(out, ", ")
}

type networkDB struct {
	stacks   database
	projects map[string]Project
}

func newNetworkDB(db database) networkDB {
	out := networkDB{db, map[string]Project{}}
	for name, s := range db {
		if p, err := s.project(); err == nil {
			out.projects[name] = p
		}
	}
	return out
}

// stackOf returns the stack whose Compose project is project, or "".
func (d networkDB) stackOf(project string) string {
	if project == "" {
		return ""
	}
	for name, p := range d.projects {
		if p.Name == project {
			return name
		}
	}
	return ""
}

// owner returns the stacks that use a network on node, and its state.
func (d networkDB) owner(node string, n networkListing) (stacks []string, state string) {
	elsewhere := d.stackOf(n.Project) != ""
	for _, name := range slices.Sorted(maps.Keys(d.projects)) {
		declares := slices.ContainsFunc(slices.Collect(maps.Values(d.projects[name].Networks)), func(p ProjectNetwork) bool { return p.Name == n.Name })
		switch {
		case declares && hasNode(d.stacks[name].targets(), node):
			stacks = append(stacks, name)
		case declares:
			elsewhere = true
		}
	}
	switch {
	case n.Driver == "host" || n.Driver == "null" || n.Name == "bridge":
		return stacks, networkBuiltin
	case len(stacks) > 0:
		return stacks, networkCurrent
	case elsewhere:
		return nil, networkLeftover
	case n.Project != "":
		return nil, networkOrphan
	}
	return nil, networkUnmanaged
}

func (d networkDB) row(node string, n networkListing, containers []networkContainer) networkRow {
	r := networkRow{Node: node, Name: n.Name, Driver: n.Driver, Subnets: n.Subnets, Internal: n.Internal}
	r.Stacks, r.State = d.owner(node, n)
	for _, c := range containers {
		for _, e := range c.Endpoints {
			if e.Network == n.Name {
				r.Containers = append(r.Containers, networkMember{Name: c.Name, State: c.State, Stack: d.stackOf(c.Project), Service: c.Service, Shares: c.Shares, Addrs: e.Addrs})
			}
		}
	}
	r.Actions = networkActions(r)
	return r
}

func portRows(node, stack string, c networkContainer) []portRow {
	var out []portRow
	for _, p := range c.Ports {
		i := slices.IndexFunc(out, func(r portRow) bool {
			return r.Public == p.Public && r.Private == p.Private && r.Proto == p.Proto
		})
		if i >= 0 {
			out[i].Addrs = append(out[i].Addrs, p.IP)
			continue
		}
		out = append(out, portRow{Node: node, Container: c.Name, Stack: stack, Service: c.Service, Addrs: []netip.Addr{p.IP}, Public: p.Public, Private: p.Private, Proto: p.Proto})
	}
	for i := range out {
		slices.SortFunc(out[i].Addrs, netip.Addr.Compare)
	}
	slices.SortFunc(out, func(a, b portRow) int {
		return cmp.Or(cmp.Compare(a.Public, b.Public), strings.Compare(a.Proto, b.Proto))
	})
	return out
}

// networkReportOf describes what the nodes listed, and errs why others did not.
func networkReportOf(st stateFile, plan addressPlan, cfg internal.WireguardConfig, listings map[string]nodeNetworks, errs map[string]string) networksReport {
	db := newNetworkDB(st.Stacks)
	r := networksReport{Errors: errs}
	nodes := slices.Sorted(maps.Keys(listings))
	for _, node := range nodes {
		l := listings[node]
		for _, n := range l.Networks {
			r.Networks = append(r.Networks, db.row(node, n, l.Containers))
		}
		for _, c := range l.Containers {
			r.Ports = append(r.Ports, portRows(node, db.stackOf(c.Project), c)...)
		}
		r.Problems = append(r.Problems, networkProblems(node, l, db, plan, cfg)...)
	}
	if len(plan.networks) == 0 {
		return r
	}
	for _, node := range nodes {
		if !hasNode(st.Coordinators, node) {
			continue
		}
		rows, problems := meshRows(node, st.Coordinators, listings)
		r.Mesh, r.Problems = append(r.Mesh, rows...), append(r.Problems, problems...)
	}
	for _, from := range nodes {
		for _, n := range listings[from].Networks {
			if _, ok := plan.networks[n.Name]; !ok || n.Driver != networkDriver || listings[from].Mesh == nil {
				continue
			}
			for _, to := range nodes {
				for _, c := range listings[to].Containers {
					for _, e := range c.Endpoints {
						if e.Network == n.Name && c.running() && c.Shares == "" && len(e.Addrs) > 0 && e.Addrs[0].Is4() {
							r.Reach = append(r.Reach, reachRow{From: from, To: to, Network: n.Name, Container: c.Name, Stack: db.stackOf(c.Project), Addr: e.Addrs[0]})
						}
					}
				}
			}
		}
	}
	return r
}

func networkProblems(node string, l nodeNetworks, db networkDB, plan addressPlan, cfg internal.WireguardConfig) []networkProblem {
	var out []networkProblem
	byName := map[string]networkListing{}
	for _, n := range l.Networks {
		byName[n.Name] = n
	}
	for _, stack := range slices.Sorted(maps.Keys(db.projects)) {
		p := db.projects[stack]
		add := func(format string, args ...any) {
			out = append(out, networkProblem{node, stack, fmt.Sprintf(format, args...)})
		}
		if hasNode(db.stacks[stack].targets(), node) {
			for _, name := range slices.Sorted(maps.Values(p.droverNetworks())) {
				n, ok := byName[name]
				want, planned := plan.subnet(name)
				switch {
				case !ok:
					add("drover network %s does not exist", name)
				case n.Driver != networkDriver:
					add("network %s has driver %s, not %s", name, n.Driver, networkDriver)
				case planned && !slices.Equal(n.Subnets, []netip.Prefix{want}):
					add("network %s has subnet %s, not %s", name, networkRow{Subnets: n.Subnets}.Subnet(), want)
				}
			}
		}
		for _, c := range l.Containers {
			if c.Project != p.Name || !c.running() || c.Shares != "" {
				continue
			}
			svc, ok := p.Services[c.Service]
			if !ok {
				svc = p.Jobs[c.Service]
			}
			for _, k := range slices.Sorted(maps.Keys(svc.Networks)) {
				if name := p.Networks[k].Name; name != "" && !c.on(name) {
					add("container %s is not connected to network %s, which its service declares", c.Name, name)
				}
			}
		}
	}
	if len(plan.networks) == 0 {
		return out
	}
	ranges := []netip.Prefix{plan.containers}
	if mesh, err := cfg.Prefix(); err == nil {
		ranges = append(ranges, mesh)
	}
	for _, n := range l.Networks {
		for _, s := range n.Subnets {
			for _, r := range ranges {
				if n.Driver != networkDriver && s.Overlaps(r) {
					out = append(out, networkProblem{Node: node, Text: fmt.Sprintf("network %s has subnet %s, which overlaps %s, used by drover networks", n.Name, s, r)})
				}
			}
		}
	}
	return out
}

func meshRows(node string, members []string, listings map[string]nodeNetworks) (rows []meshRow, problems []networkProblem) {
	l := listings[node]
	add := func(text string) { problems = append(problems, networkProblem{Node: node, Text: text}) }
	switch {
	case l.MeshError != "":
		add("cannot read the WireGuard mesh: " + l.MeshError)
		return nil, problems
	case l.Mesh == nil:
		add("the WireGuard mesh interface does not exist")
		return nil, problems
	case !l.Mesh.Up:
		add("the WireGuard mesh interface is down")
	}
	if !l.Mesh.Address.IsValid() {
		add("the WireGuard mesh interface has no mesh address")
	}
	for _, peer := range slices.Sorted(maps.Keys(listings)) {
		other := listings[peer].Mesh
		if peer == node || !hasNode(members, peer) || other == nil {
			continue
		}
		row := meshRow{Node: node, Peer: peer}
		i := slices.IndexFunc(l.Mesh.Peers, func(p meshPeerStatus) bool { return p.Key == other.Key })
		if i < 0 {
			add(peer + " is not configured as a WireGuard peer, or its key changed")
		} else {
			p := l.Mesh.Peers[i]
			row.Endpoint, row.Handshake, row.Rx, row.Tx = p.Endpoint, p.Handshake, p.Rx, p.Tx
		}
		rows = append(rows, row)
	}
	return rows, problems
}

func (r networksReport) selected(stack, node string, st stateFile) networksReport {
	keep := func(n, s string) bool {
		return (node == "" || strings.EqualFold(n, node)) && (stack == "" || s == stack)
	}
	r.Stack = stack
	r.Networks = slices.DeleteFunc(r.Networks, func(n networkRow) bool {
		uses := slices.Contains(n.Stacks, stack) || slices.ContainsFunc(n.Containers, func(c networkMember) bool { return c.Stack == stack })
		return !keep(n.Node, stack) || stack != "" && !uses
	})
	r.Ports = slices.DeleteFunc(r.Ports, func(p portRow) bool { return !keep(p.Node, p.Stack) })
	r.Reach = slices.DeleteFunc(r.Reach, func(c reachRow) bool { return !keep(c.From, c.Stack) && !keep(c.To, c.Stack) })
	mesh := stack == "" || len(newNetworkDB(database{stack: st.Stacks[stack]}).projects[stack].droverNetworks()) > 0
	r.Mesh = slices.DeleteFunc(r.Mesh, func(m meshRow) bool { return !mesh || !keep(m.Node, stack) && !keep(m.Peer, stack) })
	r.Problems = slices.DeleteFunc(r.Problems, func(p networkProblem) bool {
		return !keep(p.Node, cmp.Or(p.Stack, stack)) || p.Stack == "" && !mesh
	})
	return r
}

// probe pings the peers and containers in r from each node, in place.
func (r networksReport) probe(plan addressPlan, listings map[string]nodeNetworks, send func(string, probeParams) ([]probeResult, error)) {
	type check struct {
		probeTarget
		result **probeResult
	}
	checks := map[string][]check{}
	fail := func(result **probeResult, text string) { *result = &probeResult{Error: text} }
	for i := range r.Mesh {
		m := &r.Mesh[i]
		from, to := listings[m.Node].Mesh.Address, listings[m.Peer].Mesh.Address
		if !from.IsValid() || !to.IsValid() {
			fail(&m.Check, "no mesh address")
			continue
		}
		checks[m.Node] = append(checks[m.Node], check{probeTarget{from, to}, &m.Check})
	}
	for i := range r.Reach {
		c := &r.Reach[i]
		// Containers accept only traffic from their own network's subnet.
		b, err := plan.block(c.Network, c.From)
		if err != nil {
			fail(&c.Check, err.Error())
			continue
		}
		checks[c.From] = append(checks[c.From], check{probeTarget{blockGateway(b), c.Addr}, &c.Check})
	}
	results, errs := gatherNodes(slices.Sorted(maps.Keys(checks)), func(string) string { return "" }, func(n string) ([]probeResult, error) {
		var p probeParams
		for _, c := range checks[n] {
			p.Targets = append(p.Targets, c.probeTarget)
		}
		out, err := send(n, p)
		if err == nil && len(out) != len(p.Targets) {
			err = errors.New("incomplete answer")
		}
		return out, err
	})
	for n, cs := range checks {
		for i, c := range cs {
			if e, ok := errs[n]; ok {
				fail(c.result, "not checked: "+e)
				continue
			}
			*c.result = &results[n][i]
		}
	}
}

func networksArgs(stack string) []string {
	if stack == "" {
		return []string{"networks"}
	}
	return []string{"stack", stack, "networks"}
}

// networksCommand reports networks, ports and connectivity; --brief leaves
// out the connectivity checks.
func networksCommand(ctx context.Context, c cliCommand, dir string, cfg internal.Config, w io.Writer) error {
	flags := newFlags("networks")
	node := flags.String("node", "", "only this node")
	brief := flags.Bool("brief", false, "leave out the connectivity checks")
	if err := parseFlags(flags, c.args); err != nil {
		return err
	}
	st, err := readState(dir)
	if err != nil {
		return err
	}
	if _, ok := st.Stacks[c.target]; c.target != "" && !ok {
		return fmt.Errorf("unregistered stack %q", c.target)
	}
	nodes := volumeNodes(st)
	if *node != "" && !hasNode(nodes, *node) {
		return fmt.Errorf("unknown node %q", *node)
	}
	plan, err := newAddressPlan(st, cfg.Wireguard)
	if err != nil {
		return err
	}
	health, err := nodeHealth(ctx, cfg.Discovery)
	if err != nil {
		warnf(w, "node health: %v", err)
	}
	listings, errs := gatherNodes(nodes, health, func(n string) (nodeNetworks, error) {
		return call[nodeNetworks](n, "networks.list", nil)
	})
	r := networkReportOf(st, plan, cfg.Wireguard, listings, errs).selected(c.target, *node, st)
	if !*brief {
		r.probe(plan, listings, func(n string, p probeParams) ([]probeResult, error) {
			return call[[]probeResult](n, "network.probe", p)
		})
	}
	report(w, msgNetworks, r)
	return nil
}

func networkCommandOnNode(node string, args []string, db database) error {
	if len(args) != 2 || strings.HasPrefix(args[0], "-") {
		return errors.New(usage)
	}
	name, verb := args[0], args[1]
	if verb != "remove" {
		return fmt.Errorf("unknown network action %q; use remove", verb)
	}
	l, err := call[nodeNetworks](node, "networks.list", nil)
	if err != nil {
		return err
	}
	i := slices.IndexFunc(l.Networks, func(n networkListing) bool { return n.Name == name })
	if i < 0 {
		return fmt.Errorf("no network %s on %s", name, node)
	}
	r := newNetworkDB(db).row(node, l.Networks[i], l.Containers)
	switch {
	case r.State == networkBuiltin:
		return fmt.Errorf("%s is built into Docker", name)
	case r.State == networkCurrent:
		return fmt.Errorf("%s is declared by %s, which runs on %s", name, strings.Join(r.Stacks, ", "), node)
	case !r.canRemove():
		users := make([]string, len(r.Containers))
		for i, c := range r.Containers {
			users[i] = c.Name
		}
		return fmt.Errorf("%s is used by containers %s", name, strings.Join(users, ", "))
	}
	if _, err := call[none](node, "network.delete", nameParams{name}); err != nil {
		return err
	}
	step(output, name, verb+" on ", nodeSpan(node))
	return nil
}

func stackService(stack, service string) string {
	if stack == "" {
		return "-"
	}
	return stack + "/" + service
}

func checkText(p *probeResult) string {
	switch {
	case p == nil:
		return p.Text()
	case p.OK():
		return renderSpans([]span{goodSpan(p.Text())})
	}
	return renderSpans([]span{badSpan(p.Text())})
}

func renderNetworks(b *strings.Builder, r networksReport) {
	warn := func(text string) {
		b.WriteString(warnStyle.bold().render("warning:") + " " + diagnosticText(text) + "\n")
	}
	for _, n := range slices.Sorted(maps.Keys(r.Errors)) {
		warn(n + ": " + r.Errors[n])
	}
	for _, p := range r.Problems {
		warn(p.Node + ": " + p.Text)
	}
	section := func(title string, t *table) {
		if b.Len() > 0 {
			b.WriteString("\n")
		}
		b.WriteString(boldStyle.render(title) + "\n")
		t.write(b)
	}
	if len(r.Networks) == 0 {
		b.WriteString("no networks\n")
	} else {
		var t, cs table
		t.header("NODE", "NETWORK", "DRIVER", "SUBNET", "STATE", "STACKS", "CONTAINERS")
		cs.header("NODE", "NETWORK", "CONTAINER", "SERVICE", "ADDRESS", "STATE")
		members := 0
		for _, n := range r.Networks {
			driver := n.Driver
			if n.Internal {
				driver += " (internal)"
			}
			t.row(nodeStyle.render(n.Node), boldStyle.render(n.Name), driver, cmp.Or(n.Subnet(), "-"), renderSpans([]span{networkStateSpan(n.State)}), cmp.Or(strings.Join(n.Stacks, ", "), "-"), fmt.Sprint(len(n.Containers)))
			for _, c := range n.Containers {
				members++
				cs.row(nodeStyle.render(n.Node), n.Name, boldStyle.render(c.Label()), stackService(c.Stack, c.Service), cmp.Or(c.Addresses(), "-"), renderSpans([]span{stateSpan(c.State)}))
			}
		}
		section("Networks", &t)
		if members > 0 {
			section("Connected containers", &cs)
		}
	}
	if len(r.Ports) > 0 {
		var t table
		t.header("NODE", "PUBLISHED", "PORT", "CONTAINER", "SERVICE")
		for _, p := range r.Ports {
			t.row(nodeStyle.render(p.Node), boldStyle.render(p.Published()), p.Target(), p.Container, stackService(p.Stack, p.Service))
		}
		section("Published ports", &t)
	}
	if len(r.Mesh) > 0 {
		var t table
		t.header("NODE", "PEER", "ENDPOINT", "HANDSHAKE", "RECEIVED", "SENT", "PING")
		for _, m := range r.Mesh {
			t.row(nodeStyle.render(m.Node), nodeStyle.render(m.Peer), cmp.Or(m.Endpoint, "-"), m.LastHandshake(), m.Received(), m.Sent(), checkText(m.Check))
		}
		section("WireGuard mesh", &t)
	}
	rows := r.Unreached()
	if r.Stack != "" {
		rows = r.Reach
	}
	if len(rows) > 0 {
		var t table
		t.header("FROM", "TO", "NETWORK", "CONTAINER", "ADDRESS", "PING")
		for _, c := range rows {
			t.row(nodeStyle.render(c.From), nodeStyle.render(c.To), c.Network, boldStyle.render(c.Container), c.Addr.String(), checkText(c.Check))
		}
		section("Containers on drover networks", &t)
	}
	if n := r.Reached(); n > 0 && r.Stack == "" {
		fmt.Fprintf(b, "\n%d of %d container checks on drover networks got a reply\n", n, len(r.Reach))
	}
}

func networkStateSpan(state string) span {
	switch state {
	case networkCurrent:
		return goodSpan(state)
	case networkLeftover, networkOrphan:
		return warnSpan(state)
	}
	return dimSpan(state)
}

func (r *probeResult) Tone() string {
	switch {
	case r == nil:
		return toneIdle
	case r.OK():
		return toneOK
	}
	return toneBad
}

func (r networkRow) Tone() string {
	switch r.State {
	case networkCurrent:
		return toneOK
	case networkLeftover, networkOrphan:
		return toneWarn
	}
	return toneIdle
}
