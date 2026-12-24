package drover

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/go-git/go-git/v5"
	"gopkg.in/yaml.v3"

	"g5d.dev/drover/internal"
)

var nodeHealth = tailscaleHealth

// tailscaleHealth returns why a node cannot serve its stacks, or "" when its
// daemon answers. Without a running tailscaled every node is reported healthy.
func tailscaleHealth(ctx context.Context, disc internal.DiscoveryConfig) (func(string) string, error) {
	healthy := func(string) string { return "" }
	s, err := internal.TailscaleState(ctx)
	if errors.Is(err, internal.ErrNoTailscale) {
		return healthy, nil
	}
	if err != nil {
		return healthy, err
	}
	answered := map[string]bool{}
	for _, p := range probePeers(ctx, s, disc) {
		answered[strings.ToLower(p.id.Name)] = true
	}
	return func(name string) string {
		if localNode(name) || answered[strings.ToLower(name)] {
			return ""
		}
		var peer *internal.TailscaleNode
		for _, n := range s.Peer {
			if n != nil && (strings.EqualFold(n.HostName, name) || strings.EqualFold(strings.SplitN(n.DNSName, ".", 2)[0], name)) {
				peer = n
				if n.Online {
					break
				}
			}
		}
		switch {
		case peer == nil:
			return "unknown"
		case !peer.Online:
			return "offline"
		case !slices.Contains(peer.Tags, disc.Tag):
			return "untagged"
		}
		return "no daemon"
	}, nil
}

type unregistered struct {
	name, file string
	meta       Metadata
}

// findUnregistered lists managed stacks under stacks missing from db. Names
// are read from the file without running Compose: the top-level name, else
// the directory name.
func findUnregistered(stacks string, db database) ([]unregistered, []error) {
	if _, err := os.Stat(stacks); errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	files, _, err := composeFiles(stacks)
	if err != nil {
		return nil, []error{err}
	}
	var found []unregistered
	var failures []error
	for _, file := range files {
		m, raw, err := readMeta(file)
		if errors.Is(err, errUnmanaged) {
			continue
		}
		rel, _ := filepath.Rel(stacks, file)
		if err != nil {
			failures = append(failures, fmt.Errorf("%s: %w", rel, err))
			continue
		}
		var doc struct{ Name string }
		yaml.Unmarshal(raw, &doc)
		name := strings.ToLower(doc.Name)
		if name == "" || strings.Contains(name, "$") {
			name = strings.ToLower(filepath.Base(filepath.Dir(file)))
		}
		if _, ok := db[name]; !ok {
			found = append(found, unregistered{name, rel, m})
		}
	}
	return found, failures
}

// projectStatuses lists the Compose containers on host. Tests replace it.
var projectStatuses = func(host string) ([]containerStatus, error) {
	return call[[]containerStatus](host, "projects.status", nil)
}

// nodeContainers holds each queried node's containers, or why it has none.
type nodeContainers struct {
	containers map[string][]containerStatus
	errs       map[string]string
}

func gatherContainers(nodes []string, health func(string) string) nodeContainers {
	cs, errs := gatherNodes(nodes, health, projectStatuses)
	return nodeContainers{containers: cs, errs: errs}
}

// gatherNodes runs f for every healthy node in nodes in parallel. It returns
// the result of each node, and why each other node has none.
func gatherNodes[T any](nodes []string, health func(string) string, f func(string) (T, error)) (map[string]T, map[string]string) {
	out, errs := map[string]T{}, map[string]string{}
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, n := range nodes {
		if h := health(n); h != "" {
			errs[n] = h
			continue
		}
		wg.Go(func() {
			r, err := f(n)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				errs[n] = err.Error()
				return
			}
			out[n] = r
		})
	}
	wg.Wait()
	return out, errs
}

// project returns the containers of project on node, and ok=false when node
// could not be asked.
func (nc nodeContainers) project(node, project string) ([]containerStatus, bool) {
	cs, ok := nc.containers[node]
	if !ok {
		return nil, false
	}
	var out []containerStatus
	for _, c := range cs {
		if c.Project == project && !c.Oneoff {
			out = append(out, c)
		}
	}
	return out, true
}

func serviceState(svc Service, cs []containerStatus) (state string, ok bool) {
	if len(cs) == 0 {
		return "missing", false
	}
	worst := ""
	rank := map[string]int{"": 0, "done": 1, "starting": 2, "restarting": 3, "unhealthy": 4, "created": 5, "exited": 6}
	for _, c := range cs {
		st := c.State
		switch {
		case c.State == "running" && c.Health == "unhealthy":
			st = "unhealthy"
		case c.State == "running" && c.Health == "starting":
			st = "starting"
		case c.State == "running":
			st = ""
		case c.State == "exited" && c.ExitCode == 0 && (svc.Restart == "" || svc.Restart == "no" || svc.Restart == "on-failure"):
			st = "done"
		case c.State == "exited" || c.State == "dead" || c.State == "removing" || c.State == "paused":
			st = "exited"
		}
		if rank[st] >= rank[worst] {
			worst = st
		}
	}
	switch worst {
	case "":
		return "running", true
	case "done":
		return "completed", true
	}
	return worst, false
}

// stackState sums up the containers of p on one node as a state and the
// number of services in a good state.
func stackState(p Project, cs []containerStatus) string {
	if len(p.Services) == 0 {
		return "jobs"
	}
	if len(cs) == 0 {
		return "down"
	}
	byService := map[string][]containerStatus{}
	for _, c := range cs {
		byService[c.Service] = append(byService[c.Service], c)
	}
	up, running := 0, 0
	states := map[string]bool{}
	for name, svc := range p.Services {
		st, ok := serviceState(svc, byService[name])
		if ok {
			up++
		}
		if st == "running" || st == "starting" || st == "unhealthy" {
			running++
		}
		states[st] = true
	}
	state := "partial"
	switch {
	case up == len(p.Services):
		state = "running"
	case running == 0:
		state = "stopped"
	case states["unhealthy"]:
		state = "unhealthy"
	case states["starting"] || states["created"] || states["restarting"]:
		state = "starting"
	}
	return fmt.Sprintf("%s %d/%d", state, up, len(p.Services))
}

func gitState(s Stack) string {
	if s.File == nil {
		return "no file"
	}
	if _, _, err := readMeta(s.File.Path); errors.Is(err, fs.ErrNotExist) {
		return "removed"
	} else if errors.Is(err, errUnmanaged) {
		return "unmanaged"
	}
	file, err := stackParams{File: s.File.Path, Hash: s.File.Hash, Files: s.checkedFiles()}.stale()
	switch {
	case err != nil && !errors.Is(err, fs.ErrNotExist):
		return "error"
	case file != "":
		return "changed"
	}
	return "current"
}

// checkoutState describes the stacks checkout's HEAD against the registered
// commit and its upstream, or "" when stacks is not a git checkout.
func checkoutState(cfg internal.Config, stacks, registered string) string {
	if notCloned(cfg, stacks) {
		return errNotCloned.Error()
	}
	repo, err := git.PlainOpenWithOptions(stacks, &git.PlainOpenOptions{EnableDotGitCommonDir: true})
	if err != nil {
		return ""
	}
	r := &stacksRepo{Repository: repo}
	head, err := r.Head()
	if err != nil {
		return ""
	}
	h := head.Hash()
	out := fmt.Sprintf("checkout %.12s", h.String())
	switch {
	case registered == "":
	case registered == h.String():
		out += ", registered"
	default:
		out += fmt.Sprintf(", registered %.12s", registered)
	}
	u, err := r.upstream(head)
	if err != nil {
		return out + ", no upstream"
	}
	ref, err := r.Reference(u.tracking, true)
	if err != nil {
		return out + ", upstream unknown"
	}
	tip := ref.Hash()
	if tip == h {
		return out + ", up to date with " + u.tracking.Short()
	}
	behind, _ := r.isAncestor(h, tip)
	ahead, _ := r.isAncestor(tip, h)
	rel := "diverged from"
	switch {
	case behind:
		rel = "behind"
	case ahead:
		rel = "ahead of"
	}
	return fmt.Sprintf("%s, %s %s (%.12s)", out, rel, u.tracking.Short(), tip.String())
}

// statusCommand reports the detail of sel's stack, or an overview of the
// stacks that involve sel's node, or of every stack. brief leaves out resource
// usage and scheduled jobs.
func statusCommand(ctx context.Context, sel selection, dir string, cfg internal.Config, brief bool, w io.Writer) error {
	state, err := readState(dir)
	if err != nil {
		return err
	}
	db := state.Stacks
	health, err := nodeHealth(ctx, cfg.Discovery)
	if err != nil {
		warnf(w, "node health: %v", err)
	}
	for _, n := range state.Maintenance {
		if sel.node == "" && (sel.stack == "" || hasNode(db[sel.stack].targets(), n)) || strings.EqualFold(sel.node, n) {
			warnf(w, "%s is in maintenance", n)
		}
	}
	stacks := filepath.Join(dir, stacksName)
	pending, failures := findUnregistered(stacks, db)
	if sel.stack != "" {
		return stackStatus(w, sel.stack, db, pending, health, cfg, brief)
	}
	if sel.node != "" {
		db = maps.Clone(db)
		maps.DeleteFunc(db, func(_ string, s Stack) bool { return !involves(s, sel.node) })
		pending = slices.DeleteFunc(pending, func(u unregistered) bool {
			return !slices.ContainsFunc(u.meta.Placement.Nodes, func(n string) bool { return strings.EqualFold(n, sel.node) })
		})
	}
	var nodes []string
	for _, s := range db {
		nodes = append(nodes, s.nodes()...)
	}
	for _, u := range pending {
		nodes = append(nodes, u.meta.Placement.Nodes...)
	}
	slices.Sort(nodes)
	nc := gatherContainers(slices.Compact(nodes), health)
	actions := clusterActions()
	if sel.node != "" {
		actions = nodeActions(sel.node, hasNode(state.Maintenance, sel.node))
	}
	r := statusReport{Checkout: checkoutState(cfg, stacks, state.Commit), Stacks: statusRows(db, pending, health, nc), Actions: actions}
	noteDifferences(r.Stacks, db, health)
	if sel.node != "" && !brief {
		r.Usage = gatherResourceUsage([]string{sel.node}, "", health)
	}
	report(w, msgStatus, r)
	for _, n := range slices.Sorted(maps.Keys(nc.errs)) {
		if health(n) == "" {
			warnf(w, "%s: %s", n, nc.errs[n])
		}
	}
	for _, f := range failures {
		warnf(w, "%v", f)
	}
	return nil
}

func involves(s Stack, node string) bool {
	nodes := slices.Concat(s.targets(), s.Drain)
	if s.Move != nil {
		nodes = append(nodes, s.Move.From, s.Move.To)
	}
	return slices.ContainsFunc(nodes, func(n string) bool { return strings.EqualFold(n, node) })
}

func clusterStatus(ctx context.Context, client, dir string, cfg internal.Config, diverged []stateCopy, w io.Writer) error {
	state, err := readState(dir)
	if err != nil {
		return err
	}
	health, err := nodeHealth(ctx, cfg.Discovery)
	if err != nil {
		warnf(w, "node health: %v", err)
	}
	nodes, err := discoveredNodes(ctx, client, dir, cfg.Discovery)
	members := state.Coordinators
	if len(members) == 0 {
		// A lone host records no members, so a rename cannot leave a stale one.
		members = []string{localName()}
	}
	actions := clusterActions()
	if err == nil {
		actions = append(actions, forgetActions(members, nodes)...)
	}
	actions = append(actions, pickStateActions(diverged)...)
	var format *formatInfo
	if err == nil {
		f := formatOf(state, nodes, members, time.Now())
		format = &f
	}
	report(w, msgCluster, clusterReport{
		Checkout:     checkoutState(cfg, filepath.Join(dir, stacksName), state.Commit),
		Coordinators: nodeRefs(members, health),
		Nodes:        nodes,
		Diverged:     diverged,
		Format:       format,
		Actions:      actions,
	})
	return err
}

func nodeRefs(nodes []string, health func(string) string) []nodeRef {
	out := make([]nodeRef, len(nodes))
	for i, n := range nodes {
		out[i] = nodeRef{n, health(n)}
	}
	return out
}

// liveState describes p on node, "?" when node could not be asked.
func liveState(nc nodeContainers, node string, p Project) string {
	cs, ok := nc.project(node, p.Name)
	if !ok {
		return "?"
	}
	return stackState(p, cs)
}

func strays(nc nodeContainers, project string, expected []string) []string {
	var out []string
	for _, n := range slices.Sorted(maps.Keys(nc.containers)) {
		if cs, _ := nc.project(n, project); len(cs) > 0 && !slices.Contains(expected, n) {
			out = append(out, n)
		}
	}
	return out
}

func stackNotes(s Stack, p Project, nc nodeContainers, health func(string) string) [][]span {
	var notes [][]span
	ref := func(n string) span { return nodeRef{n, health(n)}.span() }
	if m := s.Move; m != nil {
		notes = append(notes, spans("move ", ref(m.From), "->", ref(m.To), " next="+m.Phase))
	}
	if s.Rename != nil {
		notes = append(notes, spans("rename from "+s.Rename.From+" unfinished on ", nodeRefSpans(nodeRefs(s.Rename.Nodes, health))))
	}
	if len(s.Pending) > 0 {
		notes = append(notes, spans("pending start on ", nodeRefSpans(nodeRefs(s.Pending, health))))
	}
	if len(s.Held) > 0 {
		notes = append(notes, spans("held stopped on ", nodeRefSpans(nodeRefs(s.Held, health))))
	}
	if len(s.Maintenance) > 0 {
		notes = append(notes, spans(warnSpan("in maintenance"), " on ", nodeRefSpans(nodeRefs(s.Maintenance, health))))
	}
	if len(s.Drain) > 0 {
		notes = append(notes, spans("draining ", nodeRefSpans(nodeRefs(s.Drain, health))))
	}
	if s.DrainedFrom != "" && !strings.EqualFold(s.DrainedFrom, s.Owner) {
		notes = append(notes, spans("drained from ", ref(s.DrainedFrom)))
	}
	expected := s.targets()
	if s.Move != nil {
		expected = append(expected, s.Move.From, s.Move.To)
	}
	if o := strays(nc, p.Name, append(expected, s.Drain...)); len(o) > 0 {
		notes = append(notes, spans("also on "+strings.Join(o, ",")))
	}
	return notes
}

func modeOf(m Metadata) string {
	if m.multi() {
		return m.Placement.Mode
	}
	return modeSingleton
}

func statusRows(db database, pending []unregistered, health func(string) string, nc nodeContainers) []stackRow {
	var rows []stackRow
	for _, n := range slices.Sorted(maps.Keys(db)) {
		s := db[n]
		p, err := s.project()
		r := stackRow{Name: n, Mode: modeOf(s.Meta), Git: gitState(s), Notes: stackNotes(s, p, nc, health), work: workOf(s), Actions: append(stackActions(n, s, err == nil), recoverActions(n, s, health)...)}
		if s.multi() {
			r.Nodes = nodeRefs(s.Meta.Placement.Nodes, health)
			for _, h := range s.Meta.Placement.Nodes {
				r.States = append(r.States, nodeState{h, liveState(nc, h, p)})
			}
		} else if s.Owner != "" {
			r.Nodes = nodeRefs([]string{s.Owner}, health)
			r.States = []nodeState{{State: liveState(nc, s.Owner, p)}}
		}
		if err != nil {
			r.States = []nodeState{{State: "invalid"}}
			r.Notes = append(r.Notes, spans(err.Error()))
		}
		rows = append(rows, r)
	}
	for _, u := range pending {
		r := stackRow{Name: u.name, Mode: modeOf(u.meta), Git: "new", Unregistered: true, Actions: unregisteredActions(u), Nodes: nodeRefs(u.meta.Placement.Nodes, health), States: []nodeState{{State: "-"}}}
		r.Notes = [][]span{spans("unregistered " + u.file)}
		if o := strays(nc, u.name, nil); len(o) > 0 {
			r.Notes = append(r.Notes, spans("on "+strings.Join(o, ",")))
		}
		rows = append(rows, r)
	}
	return rows
}

func stackStatus(w io.Writer, name string, db database, pending []unregistered, health func(string) string, cfg internal.Config, brief bool) error {
	s, ok := db[name]
	if !ok {
		i := slices.IndexFunc(pending, func(u unregistered) bool { return u.name == name })
		if i < 0 {
			return fmt.Errorf("unknown stack %q", name)
		}
		u := pending[i]
		nc := gatherContainers(u.meta.Placement.Nodes, health)
		report(w, msgStack, stackReport{
			Name:         name,
			Unregistered: true,
			Mode:         u.meta.Placement.Mode,
			Placement:    nodeRefs(u.meta.Placement.Nodes, health),
			File:         u.file,
			Containers:   containerRows(Project{Name: name}, u.meta.Placement.Nodes, nc),
			Actions:      unregisteredActions(u),
		})
		return nil
	}
	p, perr := s.project()
	nodes := slices.Concat(s.targets(), s.Drain)
	if s.Move != nil {
		nodes = append(nodes, s.Move.From, s.Move.To)
	}
	slices.Sort(nodes)
	nodes = slices.Compact(nodes)
	nc := gatherContainers(nodes, health)

	r := stackReport{
		Name:        name,
		Mode:        s.Meta.Placement.Mode,
		Placement:   nodeRefs(s.Meta.Placement.Nodes, health),
		Git:         gitState(s),
		Notes:       stackNotes(s, p, nc, health),
		Jobs:        slices.Sorted(maps.Keys(p.Jobs)),
		Secrets:     len(s.Secrets),
		SecretNames: secretNames(s.Secrets),
		SecretKeys:  secretKeysOf(s.Secrets),
		Containers:  containerRows(p, nodes, nc),
		DNS:         dnsStatus(s, cfg),
		work:        workOf(s),
		Actions:     append(stackActions(name, s, perr == nil), recoverActions(name, s, health)...),
	}
	if !s.multi() {
		r.Owner = &nodeRef{s.Owner, health(s.Owner)}
	}
	if s.File != nil {
		r.File = s.File.Path
		if rel, err := filepath.Rel(filepath.Join(stateDir(), stacksName), r.File); err == nil && filepath.IsLocal(rel) {
			r.File = rel
		}
	}
	if perr != nil {
		r.ConfigError = perr.Error()
	}
	for _, h := range s.targets() {
		r.States = append(r.States, nodeState{h, liveState(nc, h, p)})
	}
	if perr == nil {
		r.Services = serviceInfos(name, s, p)
	}
	if perr == nil && !brief {
		r.Usage = gatherResourceUsage(nodes, p.Name, health)
		r.ScheduledJobs = gatherJobStatus(name, s, p, health)
		r.Differences = stackDifferences(s, health)
	}
	if perr == nil {
		r.Actions = append(r.Actions, act("networks", "inspect networks", networksArgs(name)...))
	}
	if perr == nil && len(p.ownVolumes()) > 0 && resticConfigured(cfg, stateDir()) {
		r.Actions = append(r.Actions, act("backups", "list backups", backupsArgs(name)...))
	}
	for _, k := range slices.Sorted(maps.Keys(p.Volumes)) {
		if v := p.Volumes[k]; v.External {
			k += " (external " + v.Name + ")"
		}
		r.Volumes = append(r.Volumes, k)
	}
	report(w, msgStack, r)
	for _, n := range nodes {
		if e, ok := nc.errs[n]; ok && health(n) == "" {
			warnf(w, "%s: %s", n, e)
		}
	}
	return nil
}

func serviceInfos(name string, s Stack, p Project) []serviceInfo {
	var out []serviceInfo
	for _, k := range slices.Sorted(maps.Keys(p.Services)) {
		svc := p.Services[k]
		info := serviceInfo{
			Name:      k,
			Image:     svc.Image,
			Restart:   svc.Restart,
			DependsOn: slices.Sorted(maps.Keys(svc.DependsOn)),
			Networks:  slices.Sorted(maps.Keys(svc.Networks)),
			Hosts:     strings.Fields(svc.Labels[vhostLabel()]),
			Actions:   serviceActions(name, s, k),
		}
		for _, m := range svc.Volumes {
			info.Mounts = append(info.Mounts, cmp.Or(m.Source, "("+m.Type+")")+":"+m.Target)
		}
		for _, sec := range svc.Secrets {
			info.Secrets = append(info.Secrets, sec.Source)
		}
		out = append(out, info)
	}
	return out
}

// containerRows lists p's containers on nodes, then its services with none.
func containerRows(p Project, nodes []string, nc nodeContainers) []containerRow {
	var rows []containerRow
	shown := map[string]bool{}
	for _, n := range nodes {
		cs, ok := nc.project(n, p.Name)
		if !ok {
			continue
		}
		for _, c := range cs {
			shown[c.Service] = true
			rows = append(rows, containerRow{c.Service, n, c.State, c.Health, c.Image, c.Status, c.ID})
		}
	}
	for _, name := range slices.Sorted(maps.Keys(p.Services)) {
		if !shown[name] {
			rows = append(rows, containerRow{Service: name, State: "missing", Image: p.Services[name].Image})
		}
	}
	return rows
}

// dnsStatus compares s's vhost records with the owner's target, or returns nil without vhosts.
func dnsStatus(s Stack, cfg internal.Config) *dnsReport {
	hosts := s.vhosts()
	if len(hosts) == 0 {
		return nil
	}
	d := &dnsReport{Hosts: hosts}
	if s.multi() || s.Owner == "" {
		d.Unmanaged = true
		return d
	}
	want, err := internal.DNSTarget(s.Owner)
	if err != nil {
		d.Error = err.Error()
		return d
	}
	c, err := newDNSClient(cfg)
	var changes []internal.DNSChange
	if err == nil {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		changes, err = internal.PlanDNS(ctx, c, hosts, want)
	}
	if err != nil {
		d.Error = err.Error()
		return d
	}
	for _, h := range hosts {
		r := dnsRecord{Host: h, Record: want}
		for _, ch := range changes {
			if ch.Host != h {
				continue
			}
			switch {
			case ch.Delete:
				r.Problems = append(r.Problems, "duplicate "+ch.From)
			case ch.From == "":
				r.Record = "-"
				r.Problems = append(r.Problems, "missing")
			case ch.From == want:
				r.Problems = append(r.Problems, "disabled")
			default:
				r.Record = ch.From
				r.Problems = append(r.Problems, "want "+want)
			}
		}
		d.Records = append(d.Records, r)
	}
	return d
}

// encryptSecretNames returns the file secrets of r, falling back to those its
// services mount for daemons before v0.0.47, which did not report them.
func encryptSecretNames(r stackReport) []string {
	if len(r.SecretNames) > 0 {
		return r.SecretNames
	}
	var out []string
	for _, s := range r.Services {
		out = append(out, s.Secrets...)
	}
	slices.Sort(out)
	return slices.Compact(out)
}

type secretKeys struct {
	Name string
	Keys []string `json:",omitempty"`
}

// secretKeysOf lists the keys of each secret document, which sops leaves in
// plaintext.
func secretKeysOf(secrets []SecretFile) []secretKeys {
	var out []secretKeys
	for _, f := range secrets {
		keys, _ := documentKeys(f.Content)
		out = append(out, secretKeys{Name: f.Name, Keys: keys})
	}
	return out
}

func secretNames(secrets []SecretFile) []string {
	var out []string
	for _, f := range secrets {
		out = append(out, f.Name)
	}
	return out
}
