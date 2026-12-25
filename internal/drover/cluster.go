package drover

import (
	"cmp"
	"context"
	crand "crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"math/rand/v2"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/go-git/go-git/v5/plumbing"

	"g5d.dev/drover/internal"
)

const (
	stateName       = "state.json"
	stacksName      = "stacks"
	clusterLockName = "cluster.lock"
	// coordinatorLockName is held by the daemon or a local command run.
	coordinatorLockName = "lock"
	withoutPeerFlag     = "--without-peer"
	historyLimit        = 1000
)

// stateFile is state.json. ID changes on every write and History lists
// earlier IDs, newest first, so one copy can be shown to descend from another.
type stateFile struct {
	Format  int `json:",omitempty"`
	Version int64
	ID      string
	History []string `json:",omitempty"`
	// Commit is the stacks checkout HEAD at the last registration.
	Commit string `json:",omitempty"`
	// Coordinators are all hosts sharing this state; an unreachable one blocks
	// commands until forgotten.
	Coordinators []string `json:",omitempty"`
	// Recipients holds the backup key. Entries keyed by a compose-sops key
	// file are left from earlier builds.
	Recipients map[string]string   `json:",omitempty"`
	NodeKeys   map[string][]string `json:",omitempty"`
	// Retired lists keys still to be removed from secrets: those of forgotten
	// coordinators and those a node no longer holds.
	Retired []string `json:",omitempty"`
	// Networks numbers each drover network and Nodes each node that may run
	// one, to place their container addresses.
	Networks map[string]int `json:",omitempty"`
	Nodes    map[string]int `json:",omitempty"`
	// Maintenance lists nodes in maintenance as a whole.
	Maintenance []string `json:",omitempty"`
	Stacks      database
}

// descends reports whether s contains every write recorded in a.
func (s stateFile) descends(a stateFile) bool {
	return a.ID == "" || a.ID == s.ID || slices.Contains(s.History, a.ID)
}

// decodeState reads state.json; nil means the file is missing.
func decodeState(raw []byte) (stateFile, error) {
	if raw == nil {
		return stateFile{Stacks: database{}}, nil
	}
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(raw, &keys); err != nil {
		return stateFile{}, err
	}
	if keys == nil {
		return stateFile{}, errors.New("empty state")
	}
	var s stateFile
	if _, ok := keys["Stacks"]; ok {
		if err := json.Unmarshal(raw, &s); err != nil {
			return stateFile{}, err
		}
		if s.Stacks == nil {
			s.Stacks = database{}
		}
		readModes(s.Format, s.Stacks)
		s.migrateNodeKeys()
		return s, nil
	}
	// Single-coordinator state held only the stacks. Compose project names
	// are lowercase, so they cannot collide with the keys above.
	if err := json.Unmarshal(raw, &s.Stacks); err != nil {
		return stateFile{}, err
	}
	sum := sha256.Sum256(raw)
	s.ID = "legacy-" + hex.EncodeToString(sum[:8])
	return s, nil
}

// readStateRaw returns state.json, or nil when it is missing.
func readStateRaw(dir string) ([]byte, error) {
	raw, err := os.ReadFile(filepath.Join(dir, stateName))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	return raw, err
}

func readState(dir string) (stateFile, error) {
	raw, err := readStateRaw(dir)
	if err != nil {
		return stateFile{}, err
	}
	return decodeState(raw)
}

func loadDB(dir string) (database, error) {
	s, err := readState(dir)
	return s.Stacks, err
}

func writeState(dir string, raw []byte) error {
	if e := internal.WriteAtomic(filepath.Join(dir, stateName), raw, 0600); e != nil {
		return e
	}
	d, e := os.Open(dir)
	if e != nil {
		return e
	}
	defer d.Close()
	return d.Sync()
}

func newID() string {
	var id [16]byte
	crand.Read(id[:])
	return hex.EncodeToString(id[:])
}

// peer is another coordinator's state directory, locked for one operation.
type peer interface {
	read() ([]byte, error)
	write([]byte) error
	backup(name string) error
	// identity is what the peer advertised when it was locked.
	identity() identity
	// alive fails once the lock has been lost.
	alive() error
	release()
}

var errPeerBusy = errors.New("cluster lock held")

var lockPeer = func(host, _ string) (peer, error) { return lockNodePeer(host) }

// store persists state to the local directory and every locked peer.
type store struct {
	dir   string
	cfg   internal.Config
	state stateFile
	// format is the state format saves write; 0 keeps the state's own.
	format int
	// raw is the encoding state was read from; saves keep its fields that
	// this build does not know.
	raw   []byte
	lock  *os.File
	peers map[string]peer
	// commit replaces state.Commit on the next save.
	commit      string
	keysChecked map[string]error
}

func (st *store) save(db database) error {
	next := st.state
	next.Format = st.saveFormat()
	next.Version, next.ID, next.Stacks = st.state.Version+1, newID(), db
	if st.state.ID != "" {
		next.History = append([]string{st.state.ID}, next.History...)
	}
	next.History = next.History[:min(len(next.History), historyLimit)]
	if st.commit != "" {
		next.Commit = st.commit
	}
	if err := assignAddresses(&next, db, st.cfg.Wireguard); err != nil {
		return err
	}
	stored := next
	var err error
	if stored.Stacks, err = writeModes(next.Format, db); err != nil {
		return err
	}
	raw, err := json.Marshal(stored)
	if err != nil {
		return err
	}
	if !strings.HasPrefix(st.state.ID, "legacy-") {
		raw = internal.KeepUnknownJSON(st.raw, raw, reflect.TypeFor[stateFile]())
	}
	for _, h := range st.peerNames() {
		if err := st.peers[h].alive(); err != nil {
			return err
		}
	}
	if err = writeState(st.dir, raw); err != nil {
		return err
	}
	if st.state.ID != "" && next.Format > max(st.state.Format, oldestFormat) {
		slog.Info("state format raised", "from", st.state.Format, "to", next.Format)
	}
	st.state, st.raw = next, raw
	for _, h := range st.peerNames() {
		if err := st.peers[h].write(raw); err != nil {
			return fmt.Errorf("write state to peer %s: %w", h, err)
		}
	}
	return nil
}

func (st *store) placeOnMembers(s *Stack) {
	if s.Meta.allNodes() {
		s.Meta.Placement.Nodes = st.members()
	}
}

// members lists the cluster's members. A lone coordinator records none.
func (st *store) members() []string {
	if len(st.state.Coordinators) == 0 {
		return []string{localName()}
	}
	return slices.Clone(st.state.Coordinators)
}

func (st *store) saveFormat() int { return cmp.Or(st.format, max(st.state.Format, oldestFormat)) }

func (st *store) writer(db database) func(Stack) error {
	return func(s Stack) error {
		p, err := s.project()
		if err != nil {
			return err
		}
		db[p.Name] = s
		return st.save(db)
	}
}

func (st *store) peerNames() []string { return slices.Sorted(maps.Keys(st.peers)) }

func (st *store) close() {
	for _, p := range st.peers {
		p.release()
	}
	st.peers = nil
	if st.lock != nil {
		st.lock.Close()
		st.lock = nil
	}
}

func localName() string {
	if name := os.Getenv("DROVER_LOCAL_NODE"); name != "" {
		return name
	}
	return coordinatorHostname
}

type openOptions struct {
	withoutPeer bool
	// keep resolves diverged copies in favour of that node.
	keep string
	// forget removes that coordinator without contacting it.
	forget string
}

// memberPeers lists the other coordinators in members and discovered. Node
// names compare case-insensitively; a member's spelling wins.
func memberPeers(members, discovered []string, forget string) []string {
	var peers []string
	for _, h := range slices.Concat(members, discovered) {
		if !strings.EqualFold(h, forget) && !localNode(h) {
			peers = append(peers, h)
		}
	}
	slices.SortStableFunc(peers, func(a, b string) int { return strings.Compare(strings.ToLower(a), strings.ToLower(b)) })
	return slices.CompactFunc(peers, strings.EqualFold)
}

// openStore takes the cluster lock on this host and every known or
// discovered coordinator, then brings all copies of the state up to the
// newest one and records newly locked coordinators. Unreachable peers are
// skipped only when withoutPeer is set.
func openStore(ctx context.Context, dir string, cfg internal.Config, discovered []string, opt openOptions) (*store, error) {
	local, err := readState(dir)
	if err != nil {
		return nil, err
	}
	if opt.forget != "" {
		if localNode(opt.forget) {
			return nil, fmt.Errorf("%s is this host", opt.forget)
		}
		if slices.ContainsFunc(discovered, func(h string) bool { return strings.EqualFold(h, opt.forget) }) {
			return nil, fmt.Errorf("%s is still running drover; stop its daemon first", opt.forget)
		}
	}
	peers := memberPeers(local.Coordinators, discovered, opt.forget)
	if len(peers) == 0 && opt.forget == "" && opt.keep != "" {
		return nil, errors.New("no peers known")
	}
	// A lone coordinator still takes its own lock, so a joining peer waits.
	for {
		st := &store{dir: dir, cfg: cfg}
		if err := st.acquire(ctx, peers, opt.withoutPeer); err != nil {
			return nil, err
		}
		if err := st.reconcile(opt.keep); err != nil {
			st.close()
			return nil, err
		}
		// A peer's newer copy can name coordinators this host did not know.
		if more := memberPeers(st.state.Coordinators, peers, opt.forget); len(more) > len(peers) && opt.keep == "" {
			st.close()
			peers = more
			continue
		}
		st.format = st.writeFormat(opt)
		if err := st.updateMembers(opt.forget); err != nil {
			st.close()
			return nil, err
		}
		return st, nil
	}
}

// updateMembers records this host and every locked peer as members and
// removes forget.
func (st *store) updateMembers(forget string) error {
	members := slices.DeleteFunc(slices.Clone(st.state.Coordinators), func(h string) bool { return forget != "" && strings.EqualFold(h, forget) })
	// A node already forgotten may still be left in stacks' work.
	if forget != "" && !st.dropWork(forget) && len(members) == len(st.state.Coordinators) {
		return fmt.Errorf("%s is not a member", forget)
	}
	changed := forget != ""
	add := st.peerNames()
	if len(add) > 0 && !slices.ContainsFunc(members, localNode) {
		add = append(add, localName())
	}
	for _, h := range add {
		if !slices.ContainsFunc(members, func(m string) bool { return strings.EqualFold(m, h) }) {
			members = append(members, h)
			changed = true
			fmt.Fprintf(output, "added member %s\n", h)
		}
	}
	if !changed {
		return nil
	}
	if forget != "" {
		st.retire(forget)
	}
	slices.Sort(members)
	st.state.Coordinators = members
	return st.save(st.state.Stacks)
}

// dropWork removes node from every stack's drain and pending starts, and as
// the node to return to, as a forgotten node can never confirm them. It also
// leaves global placements, so the next registration does not drain it.
func (st *store) dropWork(node string) bool {
	changed := hasNode(st.state.Maintenance, node)
	st.state.Maintenance = without(st.state.Maintenance, node)
	is := func(h string) bool { return strings.EqualFold(h, node) }
	for name, s := range st.state.Stacks {
		placed := s.Meta.allNodes() && slices.ContainsFunc(s.Meta.Placement.Nodes, is)
		if !slices.ContainsFunc(s.Drain, is) && !slices.ContainsFunc(s.Pending, is) && !is(s.DrainedFrom) && !slices.ContainsFunc(s.Maintenance, is) && !placed {
			continue
		}
		if placed {
			s.Meta.Placement.Nodes = slices.DeleteFunc(slices.Clone(s.Meta.Placement.Nodes), is)
		}
		if is(s.DrainedFrom) {
			s.DrainedFrom = ""
		}
		s.Drain = slices.DeleteFunc(slices.Clone(s.Drain), is)
		s.Pending = slices.DeleteFunc(slices.Clone(s.Pending), is)
		s.Maintenance = without(s.Maintenance, node)
		st.state.Stacks[name] = s
		changed = true
	}
	return changed
}

func (st *store) retire(node string) {
	recipients := maps.Clone(st.state.Recipients)
	nodeKeys := maps.Clone(st.state.NodeKeys)
	retired := slices.Clone(st.state.Retired)
	add := func(r string) {
		if !slices.Contains(retired, r) {
			retired = append(retired, r)
		}
	}
	for k, r := range recipients {
		if strings.HasPrefix(strings.ToLower(k), strings.ToLower(node)+":") {
			delete(recipients, k)
			add(r)
		}
	}
	for n, keys := range nodeKeys {
		if strings.EqualFold(n, node) {
			delete(nodeKeys, n)
			for _, r := range keys {
				add(r)
			}
		}
	}
	st.state.Recipients, st.state.NodeKeys, st.state.Retired = recipients, nodeKeys, retired
}

func (st *store) acquire(ctx context.Context, peers []string, withoutPeer bool) error {
	f, err := internal.OpenLock(st.dir, clusterLockName)
	if err != nil {
		return err
	}
	st.lock = f
	waiting := false
	for {
		busy, err := st.tryAcquire(peers, withoutPeer)
		if err != nil {
			st.close()
			return err
		}
		if !busy {
			return nil
		}
		if !waiting {
			say(output, dimSpan("waiting for the cluster lock"))
			waiting = true
		}
		// Random backoff stops two coordinators that each hold their own lock
		// from retrying in step.
		select {
		case <-ctx.Done():
			st.close()
			return ctx.Err()
		case <-time.After(time.Duration(200+rand.IntN(800)) * time.Millisecond):
		}
	}
}

func (st *store) tryAcquire(peers []string, withoutPeer bool) (bool, error) {
	if err := internal.TryLock(st.lock); err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return true, nil
		}
		return false, fmt.Errorf("cluster lock: %w", err)
	}
	st.peers = map[string]peer{}
	giveUp := func() {
		for _, p := range st.peers {
			p.release()
		}
		st.peers = nil
		syscall.Flock(int(st.lock.Fd()), syscall.LOCK_UN)
	}
	for _, h := range peers {
		p, err := lockPeer(h, st.dir)
		switch {
		case err == nil:
			st.peers[h] = p
		case errors.Is(err, errPeerBusy):
			giveUp()
			return true, nil
		case withoutPeer:
			warnf(output, "continuing without peer %s: %v", h, err)
		default:
			giveUp()
			return false, fmt.Errorf("peer %s unavailable: %w; add %s to proceed without it", h, err, withoutPeerFlag)
		}
	}
	return false, nil
}

type stateCopy struct {
	Node    string
	Version int64
}

func (c stateCopy) String() string { return fmt.Sprintf("%s version %d", c.Node, c.Version) }

type divergedError struct{ Copies []stateCopy }

func (e *divergedError) Error() string {
	return fmt.Sprintf("state has diverged (%s); run drover cluster pick-state NODE to choose the copy to keep", joinCopies(e.Copies))
}

func joinCopies(cs []stateCopy) string {
	parts := make([]string, len(cs))
	for i, c := range cs {
		parts[i] = c.String()
	}
	return strings.Join(parts, ", ")
}

func (st *store) reconcile(keep string) error {
	localRaw, err := readStateRaw(st.dir)
	if err != nil {
		return err
	}
	local, err := decodeState(localRaw)
	if err != nil {
		return err
	}
	names := append([]string{localName()}, st.peerNames()...)
	states := map[string]stateFile{names[0]: local}
	raws := map[string][]byte{names[0]: localRaw}
	for _, h := range names[1:] {
		raw, err := st.peers[h].read()
		if err != nil {
			return fmt.Errorf("read state from peer %s: %w", h, err)
		}
		raws[h] = raw
		if states[h], err = decodeState(raw); err != nil {
			return fmt.Errorf("state on peer %s: %w", h, err)
		}
	}
	// Reconciling rewrites copies, so a newer format anywhere stops it.
	for _, h := range names {
		if err := checkFormat(h, states[h]); err != nil {
			return err
		}
	}
	newest := names[0]
	for _, h := range names[1:] {
		if states[h].descends(states[newest]) {
			newest = h
		}
	}
	diverged := slices.ContainsFunc(names, func(h string) bool { return !states[newest].descends(states[h]) })
	if keep != "" {
		if !diverged {
			return errors.New("state has not diverged; nothing to resolve")
		}
		return st.resolve(keep, names, states, raws)
	}
	if diverged {
		e := &divergedError{}
		for _, h := range names {
			e.Copies = append(e.Copies, stateCopy{h, states[h].Version})
		}
		return e
	}
	// Copy the newest encoding as read, with any fields this build does not know.
	st.state, st.raw = states[newest], raws[newest]
	raw := raws[newest]
	for _, h := range names {
		if states[h].ID == st.state.ID {
			continue
		}
		if h == names[0] {
			err = writeState(st.dir, raw)
		} else {
			err = st.peers[h].write(raw)
		}
		if err != nil {
			return fmt.Errorf("update state on %s: %w", h, err)
		}
	}
	return nil
}

// resolve backs up every other copy and replaces all of them with keep's.
func (st *store) resolve(keep string, names []string, states map[string]stateFile, raws map[string][]byte) error {
	if !slices.Contains(names, keep) {
		if !localNode(keep) {
			return fmt.Errorf("%s is not this host or a locked peer (%s)", keep, strings.Join(names, ", "))
		}
		keep = names[0]
	}
	backup := fmt.Sprintf("%s.%d.bak", stateName, time.Now().Unix())
	for _, h := range names {
		if h == keep || states[h].ID == "" {
			continue
		}
		var err error
		if h == names[0] {
			err = backupState(st.dir, backup)
		} else {
			err = st.peers[h].backup(backup)
		}
		if err != nil {
			return fmt.Errorf("back up state on %s: %w", h, err)
		}
		stepf(output, h, "previous state saved as %s", backup)
	}
	st.state, st.raw = states[keep], raws[keep]
	for _, s := range states {
		st.state.Version = max(st.state.Version, s.Version)
	}
	if err := st.save(st.state.Stacks); err != nil {
		return err
	}
	fmt.Fprintf(output, "kept state from %s as version %d\n", keep, st.state.Version)
	return nil
}

func backupState(dir, name string) error {
	raw, err := os.ReadFile(filepath.Join(dir, stateName))
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, name), raw, 0600)
}

// checkStacks refuses a stacks checkout that does not contain the commit the
// state was last registered from, so a lagging coordinator cannot roll
// registrations back. Directories that are not git checkouts are not checked.
func (st *store) checkStacks(stacks string) error {
	r, err := openStacks(stacks)
	if errors.Is(err, errNoCheckout) {
		if st.cfg.Git.URL != "" {
			// Refreshing without the checkout would remove every stack.
			return errNotCloned
		}
		return nil
	}
	if err != nil {
		return err
	}
	defer r.close()
	head, err := r.Head()
	if errors.Is(err, plumbing.ErrReferenceNotFound) {
		if c := st.state.Commit; c != "" {
			return fmt.Errorf("%s has no HEAD; restore a checkout containing registered commit %.12s", stacks, c)
		}
		return nil
	}
	if err != nil {
		return err
	}
	if c := st.state.Commit; c != "" && c != head.Hash().String() {
		ok, err := r.isAncestor(plumbing.NewHash(c), head.Hash())
		if err != nil || !ok {
			msg := fmt.Sprintf("%s at %.12s does not contain registered commit %.12s", stacks, head.Hash().String(), c)
			if blocked := r.pullBlocker(head.Hash(), plumbing.NewHash(c)); blocked != nil {
				return fmt.Errorf("%s; pull is blocked: %w", msg, blocked)
			}
			return errors.New(msg + "; pull it first")
		}
	}
	st.commit = head.Hash().String()
	return nil
}

// runCommand runs a CLI command sent from host client. Commands other than
// read-only ones hold the cluster lock.
func runCommand(ctx context.Context, args []string, client, dir string, cfg internal.Config, b backend) error {
	var opt openOptions
	if ok, err := readOnlyCommand(ctx, args, client, dir, cfg, nil, output); ok {
		return err
	}
	if ok, err := unlockedCommand(args, dir, output); ok {
		return err
	}
	args, opt.withoutPeer = stripWithoutPeer(args)
	if c, err := parseCommand(args); err == nil && c.group == "cluster" && (c.verb == "forget" || c.verb == "pick-state") {
		if len(c.args) != 1 || c.args[0] == "" {
			return errors.New(usage)
		}
		if c.verb == "forget" {
			opt.forget = c.args[0]
		} else {
			opt.keep = c.args[0]
		}
	}
	st, err := openStore(ctx, dir, cfg, findPeers(ctx, dir, cfg.Discovery), opt)
	if err != nil {
		return err
	}
	defer st.close()
	if opt.forget != "" {
		fmt.Fprintf(output, "forgot member %s\n", opt.forget)
	}
	if opt.keep != "" || opt.forget != "" {
		return nil
	}
	return cli(args, st.state.Stacks, st, b)
}

func isReadOnly(args []string) bool {
	args, _ = stripWithoutPeer(args)
	c, err := parseCommand(args)
	return err == nil && c.readOnly()
}

// readOnlyCommand runs a command that takes no lock, writing to w.
// It reports whether args named one.
func readOnlyCommand(ctx context.Context, args []string, client, dir string, cfg internal.Config, diverged []stateCopy, w io.Writer) (bool, error) {
	args, _ = stripWithoutPeer(args)
	c, err := parseCommand(args)
	if err != nil || !c.readOnly() {
		return false, nil
	}
	if c.group == "stack" && c.verb == "diagnostics" {
		return true, diagnosticsCommand(ctx, c, dir, cfg, w)
	}
	if c.group == "" && c.verb == "unmanaged" {
		return true, unmanagedCommand(ctx, c, dir, cfg, w)
	}
	if c.verb == "networks" {
		return true, networksCommand(ctx, c, dir, cfg, w)
	}
	if c.verb == "backups" {
		return true, backupsCommand(ctx, c, dir, cfg, w)
	}
	if c.group == "stack" && c.verb == "history" {
		return true, historyCommand(ctx, c, dir, cfg, w)
	}
	if c.group == "stack" && c.verb == "job" {
		db, err := loadDB(dir)
		if err != nil {
			return true, err
		}
		return true, jobCommand(c, db, w)
	}
	brief := c.acceptsBrief() && slices.Equal(c.args, []string{briefFlag})
	if len(c.args) != 0 && !brief {
		return true, errors.New(usage)
	}
	switch {
	case c.group == "node" && c.verb == "list":
		return true, listNodes(ctx, client, dir, cfg.Discovery, w)
	case c.group == "" && c.verb == "volumes":
		return true, volumesCommand(ctx, dir, cfg, brief, w)
	case c.group == "cluster":
		return true, clusterStatus(ctx, client, dir, cfg, diverged, w)
	case c.group == "node":
		return true, statusCommand(ctx, selection{node: c.target}, dir, cfg, brief, w)
	}
	return true, statusCommand(ctx, selection{stack: c.target}, dir, cfg, brief, w)
}

func stripWithoutPeer(args []string) ([]string, bool) {
	rest := slices.DeleteFunc(slices.Clone(args), func(a string) bool { return a == withoutPeerFlag })
	return rest, len(rest) != len(args)
}

// findPeers runs discovery, warning on failure since known coordinators
// are still locked.
func findPeers(ctx context.Context, dir string, disc internal.DiscoveryConfig) []string {
	peers, err := discoverPeers(ctx, dir, disc)
	if err != nil {
		warnf(output, "peer discovery: %v", err)
	}
	return peers
}
