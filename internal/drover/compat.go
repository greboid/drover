package drover

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"regexp"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"time"

	"g5d.dev/drover/internal"
)

// stateFormat is the newest state.json format this build supports. Raise it
// only for a change that older builds would lose by reading and writing the
// file back. The cluster keeps its format until every member supports a newer
// one, so make such a change only when store.format allows it.
const stateFormat = 6

// eachFormat is the first format to store placement mode each. Earlier
// formats store it as global, and cannot hold a global placement.
const eachFormat = 6

// oldestFormat is the oldest format this build writes, and the one assumed
// for nodes that do not advertise theirs.
const oldestFormat = 5

// formatSettle is how long every daemon must have run before the format is
// raised, so a failed upgrade can still return to a build without it.
const formatSettle = 10 * time.Minute

var supportedFormat = stateFormat

var started = time.Now()

var uptime = func() time.Duration { return time.Since(started) }

func (id identity) format() int { return max(id.Format, oldestFormat) }

// writeFormat returns the format to write: the state's own, or the newest
// that this build and every member support once all have settled.
func (st *store) writeFormat(opt openOptions) int {
	current := max(st.state.Format, oldestFormat)
	if opt.withoutPeer {
		return current
	}
	// State not yet written has no older build to return to.
	settled := st.state.ID == "" || uptime() >= formatSettle
	next := supportedFormat
	for _, p := range st.peers {
		id := p.identity()
		next = min(next, id.format())
		settled = settled && (st.state.ID == "" || time.Duration(id.Uptime)*time.Second >= formatSettle)
	}
	if !settled {
		return current
	}
	return max(current, next)
}

// formatInfo is the cluster's state format and what holds back a newer one.
type formatInfo struct {
	Current int
	// Next is a newer format every member supports, written once Settles
	// has passed.
	Next int `json:",omitempty"`
	// Waiting lists members whose build supports no newer format.
	Waiting []string `json:",omitempty"`
	// Settles is when every daemon will have run for formatSettle.
	Settles time.Time `json:",omitzero"`
}

// formatOf follows writeFormat for the members in nodes; members that did
// not answer are left out.
func formatOf(s stateFile, nodes []nodeInfo, members []string, now time.Time) formatInfo {
	f := formatInfo{Current: max(s.Format, oldestFormat)}
	next := supportedFormat
	var settles time.Time
	for _, n := range nodes {
		if !n.Local && !slices.ContainsFunc(members, func(m string) bool { return strings.EqualFold(m, n.Name) }) {
			continue
		}
		format := max(n.Format, oldestFormat)
		if format <= f.Current && supportedFormat > f.Current {
			f.Waiting = append(f.Waiting, n.Name)
		}
		next = min(next, format)
		if at := now.Add(formatSettle - time.Duration(n.Uptime)*time.Second); at.After(now) && at.After(settles) {
			settles = at
		}
	}
	if next > f.Current {
		f.Next = next
		if s.ID != "" {
			f.Settles = settles
		}
	}
	return f
}

func (f formatInfo) String() string {
	s := strconv.Itoa(f.Current)
	switch {
	case len(f.Waiting) > 0:
		return fmt.Sprintf("%s; a newer format waits for a newer build on %s", s, strings.Join(f.Waiting, ", "))
	case f.Next == 0:
		return s
	case f.Settles.After(time.Now()):
		return fmt.Sprintf("%s; %d once every daemon has run %s, at %s", s, f.Next, formatSettle, f.Settles.Local().Format(time.TimeOnly))
	}
	return fmt.Sprintf("%s; %d on the next change to the state", s, f.Next)
}

// baselineOps are the node operations of the first build with node
// operations, which advertised none. Never remove an entry.
var baselineOps = []string{
	"compose", "compose.version", "container.inspect", "file.hash", "file.publish", "file.read",
	"image.digests", "image.id", "image.pull", "image.tag", "image.volumes", "lock",
	"network.inspect", "node.machine-id", "node.reach", "node.uid", "path.kind", "project.containers",
	"projects", "rsync.version", "secrets.check", "secrets.publish", "secrets.recipient", "secrets.rekey",
	"sync", "volume.create", "volume.free", "volume.inspect", "volume.list", "volume.occupied",
	"volume.receive", "volume.send", "volume.size", "volume.users",
}

func advertisedOps() []string {
	return slices.Sorted(slices.Values(append(slices.Collect(maps.Keys(nodeOps)), "lock", "volume.receive.v2", "volume.export", "volume.import", "volume.file-read", "volume.file-write", "container.copy-out", "container.copy-in", "container.logs", "container.terminal")))
}

// ops returns the operations the node serves, assuming the baseline for a
// node that does not say.
func (id identity) ops() []string {
	if id.Ops == nil {
		return baselineOps
	}
	return id.Ops
}

func (id identity) supports(op string) bool { return slices.Contains(id.ops(), op) }

func (id identity) build() string {
	if id.Build == "" {
		return "unknown"
	}
	return id.Build
}

// pseudoVersion matches the timestamp-revision suffix of a Go pseudo-version.
var pseudoVersion = regexp.MustCompile(`[-.]\d{14}-[0-9a-f]{12}$`)

// buildVersion is the tag this binary was built from, or its VCS revision when
// the tree was untagged or modified.
var buildVersion = versionOf(debug.ReadBuildInfo())

func versionOf(info *debug.BuildInfo, ok bool) string {
	if !ok {
		return "unknown"
	}
	// Go stamps a tag only when the tree is clean; modified builds get +dirty.
	if v := info.Main.Version; strings.HasPrefix(v, "v") && !strings.Contains(v, "+") && !pseudoVersion.MatchString(v) {
		return v
	}
	var rev, dirty string
	for _, s := range info.Settings {
		switch s.Key {
		case "vcs.revision":
			rev = s.Value[:min(len(s.Value), 12)]
		case "vcs.modified":
			if s.Value == "true" {
				dirty = "-dirty"
			}
		}
	}
	if rev == "" {
		return info.Main.Version
	}
	return rev + dirty
}

// readModes maps placements stored in format before eachFormat to the
// modes this build uses.
func readModes(format int, db database) {
	if format >= eachFormat {
		return
	}
	for name, s := range db {
		if s.Meta.Placement.Mode == modeGlobal {
			s.Meta.Placement.Mode = modeEach
			db[name] = s
		}
	}
}

// writeModes returns db as format stores it. A global placement cannot be
// stored before eachFormat; registration refuses it.
func writeModes(format int, db database) (database, error) {
	if format >= eachFormat {
		return db, nil
	}
	out := make(database, len(db))
	for name, s := range db {
		switch s.Meta.Placement.Mode {
		case modeGlobal:
			return nil, fmt.Errorf("%s: %w", name, errGlobalFormat)
		case modeEach:
			s.Meta.Placement.Mode = modeGlobal
		}
		out[name] = s
	}
	return out, nil
}

var errGlobalFormat = errors.New("placement mode global without nodes needs every member to run a build that supports it")

// Older builds cannot safely write state in a newer format.
func checkFormat(host string, s stateFile) error {
	if s.Format > supportedFormat {
		return fmt.Errorf("state on %s has format %d, newer than this build supports (%d); upgrade this host", host, s.Format, supportedFormat)
	}
	return nil
}

func listNodes(ctx context.Context, client, dir string, disc internal.DiscoveryConfig, w io.Writer) error {
	nodes, err := discoveredNodes(ctx, client, dir, disc)
	if err != nil {
		return err
	}
	report(w, msgNodes, nodesReport{nodes})
	return nil
}

// discoveredNodes lists this host and every daemon discovery finds, with the
// operations each lacks that this build serves. The client's host is marked.
func discoveredNodes(ctx context.Context, client, dir string, disc internal.DiscoveryConfig) ([]nodeInfo, error) {
	found, err := probeTailscale(ctx, disc)
	if err != nil {
		return nil, err
	}
	st, err := readState(dir)
	if err != nil {
		return nil, err
	}
	ours := advertisedOps()
	mark := "answering"
	if strings.EqualFold(client, localName()) {
		mark = "this host"
	}
	nodes := []nodeInfo{{Name: localName(), Build: buildVersion, Ops: len(ours), Local: true, Marker: mark, Format: supportedFormat, Uptime: int64(uptime().Seconds()), Maintenance: hasNode(st.Maintenance, localName())}}
	for _, p := range found {
		if localNode(p.id.Name) {
			continue
		}
		n := nodeInfo{Name: p.id.Name, Build: p.id.build(), Ops: len(p.id.ops()), Baseline: p.id.Ops == nil, Format: p.id.format(), Uptime: p.id.Uptime, Maintenance: hasNode(st.Maintenance, p.id.Name)}
		n.Outdated = n.Build != buildVersion
		for _, op := range ours {
			if !p.id.supports(op) {
				n.Missing = append(n.Missing, op)
			}
		}
		if p.id.Dir != dir {
			n.Dir = p.id.Dir
		}
		if strings.EqualFold(p.id.Name, client) {
			n.Marker = "this host"
		}
		nodes = append(nodes, n)
	}
	for i, n := range nodes {
		nodes[i].Actions = nodeActions(n.Name, n.Maintenance)
	}
	return nodes, nil
}
