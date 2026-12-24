package drover

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"g5d.dev/drover/internal"
)

type dirPeer struct {
	dir  string
	lock *os.File
	id   identity
}

func (p *dirPeer) identity() identity { return p.id }

func (p *dirPeer) read() ([]byte, error) {
	raw, err := os.ReadFile(filepath.Join(p.dir, stateName))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	return raw, err
}
func (p *dirPeer) write(raw []byte) error { return writeState(p.dir, raw) }
func (p *dirPeer) backup(name string) error {
	return backupState(p.dir, name)
}
func (p *dirPeer) alive() error {
	if p.lock == nil {
		return errors.New("lost")
	}
	return nil
}
func (p *dirPeer) release() { p.lock.Close(); p.lock = nil }

// cluster maps peer names to state directories; names in down are unreachable.
type cluster struct {
	dirs map[string]string
	down map[string]bool
	ids  map[string]identity
}

func newCluster(t *testing.T, names ...string) *cluster {
	c := &cluster{dirs: map[string]string{}, down: map[string]bool{}, ids: map[string]identity{}}
	for _, n := range names {
		c.dirs[n] = t.TempDir()
	}
	previous := lockPeer
	lockPeer = func(host, _ string) (peer, error) {
		if c.down[host] {
			return nil, errors.New("connection refused")
		}
		f, err := os.OpenFile(filepath.Join(c.dirs[host], clusterLockName), os.O_CREATE|os.O_RDWR, 0600)
		if err != nil {
			return nil, err
		}
		if err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
			f.Close()
			return nil, errPeerBusy
		}
		return &dirPeer{dir: c.dirs[host], lock: f, id: c.ids[host]}, nil
	}
	t.Cleanup(func() { lockPeer = previous })
	return c
}

// on opens the store of host a with b as its peer.
func (c *cluster) on(t *testing.T, a, b string, withoutPeer bool) (*store, error) {
	t.Helper()
	t.Setenv("DROVER_LOCAL_NODE", a)
	return openStore(t.Context(), c.dirs[a], internal.Config{}, []string{b}, openOptions{withoutPeer: withoutPeer})
}

func mustState(t *testing.T, dir string) stateFile {
	t.Helper()
	s, err := readState(dir)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestDecodeState(t *testing.T) {
	s, err := decodeState(nil)
	if err != nil || s.ID != "" || s.Stacks == nil {
		t.Fatalf("missing: %+v %v", s, err)
	}
	legacy := []byte(`{"git":{"Owner":"a"}}`)
	s, err = decodeState(legacy)
	if err != nil || s.Stacks["git"].Owner != "a" || !strings.HasPrefix(s.ID, "legacy-") {
		t.Fatalf("legacy: %+v %v", s, err)
	}
	if again, _ := decodeState(legacy); again.ID != s.ID {
		t.Fatal("legacy ID not stable")
	}
	s, err = decodeState([]byte(`{"Version":3,"ID":"x","History":["w"],"Stacks":{"git":{"Owner":"b"}}}`))
	if err != nil || s.Version != 3 || s.Stacks["git"].Owner != "b" || !s.descends(stateFile{ID: "w"}) {
		t.Fatalf("current: %+v %v", s, err)
	}
	if _, err = decodeState([]byte("null")); err == nil {
		t.Fatal("accepted null state")
	}
}

func TestStoreReplicatesWrites(t *testing.T) {
	c := newCluster(t, "a", "b")
	st, err := c.on(t, "a", "b", false)
	if err != nil {
		t.Fatal(err)
	}
	if err = st.save(database{"git": registered()}); err != nil {
		t.Fatal(err)
	}
	// The peer is locked for the whole operation.
	t.Setenv("DROVER_LOCAL_NODE", "b")
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
		defer cancel()
		if _, err := openStore(ctx, c.dirs["b"], internal.Config{}, []string{"a"}, openOptions{}); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("peer lock not held: %v", err)
		}
	})
	st.close()
	a, b := mustState(t, c.dirs["a"]), mustState(t, c.dirs["b"])
	if a.ID != b.ID || a.Version != 2 || b.Stacks["git"].Owner != "a" {
		t.Fatalf("not replicated: %+v %+v", a, b)
	}
	st, err = c.on(t, "b", "a", false)
	if err != nil {
		t.Fatal(err)
	}
	defer st.close()
	if err = st.save(database{}); err != nil {
		t.Fatal(err)
	}
	if a = mustState(t, c.dirs["a"]); a.Version != 3 || len(a.Stacks) != 0 || a.History[0] != b.ID {
		t.Fatalf("second write: %+v", a)
	}
}

func TestStoreWithoutPeer(t *testing.T) {
	c := newCluster(t, "a", "b")
	c.down["b"] = true
	if _, err := c.on(t, "a", "b", false); err == nil || !strings.Contains(err.Error(), withoutPeerFlag) {
		t.Fatalf("unreachable peer accepted: %v", err)
	}
	st, err := c.on(t, "a", "b", true)
	if err != nil {
		t.Fatal(err)
	}
	if err = st.save(database{"git": registered()}); err != nil {
		t.Fatal(err)
	}
	st.close()
	if mustState(t, c.dirs["b"]).ID != "" {
		t.Fatal("wrote to unreachable peer")
	}
	// Once reachable, the peer fast-forwards from either side.
	delete(c.down, "b")
	st, err = c.on(t, "b", "a", false)
	if err != nil {
		t.Fatal(err)
	}
	st.close()
	if b := mustState(t, c.dirs["b"]); b.Stacks["git"].Owner != "a" || b.ID != mustState(t, c.dirs["a"]).ID {
		t.Fatalf("not fast-forwarded: %+v", b)
	}
}

func TestStoreDivergence(t *testing.T) {
	c := newCluster(t, "a", "b")
	write := func(host, peer string, db database) {
		t.Helper()
		c.down[peer] = true
		st, err := c.on(t, host, peer, true)
		if err != nil {
			t.Fatal(err)
		}
		defer st.close()
		if err = st.save(db); err != nil {
			t.Fatal(err)
		}
		delete(c.down, peer)
	}
	write("a", "b", database{"git": registered()})
	write("b", "a", database{})
	write("b", "a", database{})
	_, err := c.on(t, "a", "b", false)
	var de *divergedError
	if !errors.As(err, &de) || !strings.Contains(err.Error(), "b version 2") || len(de.Copies) != 2 {
		t.Fatalf("divergence not detected: %v", err)
	}
	t.Setenv("DROVER_LOCAL_NODE", "a")
	if _, err := openStore(t.Context(), c.dirs["a"], internal.Config{}, []string{"b"}, openOptions{keep: "c"}); err == nil {
		t.Fatal("kept an unknown node")
	}
	st, err := openStore(t.Context(), c.dirs["a"], internal.Config{}, []string{"b"}, openOptions{keep: "a"})
	if err != nil {
		t.Fatal(err)
	}
	st.close()
	a, b := mustState(t, c.dirs["a"]), mustState(t, c.dirs["b"])
	if a.ID != b.ID || a.Version != 4 || b.Stacks["git"].Owner != "a" {
		t.Fatalf("not resolved: %+v %+v", a, b)
	}
	backups, _ := filepath.Glob(filepath.Join(c.dirs["b"], stateName+".*.bak"))
	if len(backups) != 1 {
		t.Fatalf("backups %v", backups)
	}
	if _, err = openStore(t.Context(), c.dirs["a"], internal.Config{}, []string{"b"}, openOptions{keep: "a"}); err == nil {
		t.Fatal("resolved consistent state")
	}
}

func TestStoreUpgradesLegacyState(t *testing.T) {
	c := newCluster(t, "a", "b")
	legacy, _ := json.Marshal(database{"git": registered()})
	if err := os.WriteFile(filepath.Join(c.dirs["a"], stateName), legacy, 0600); err != nil {
		t.Fatal(err)
	}
	st, err := c.on(t, "b", "a", false)
	if err != nil {
		t.Fatal(err)
	}
	defer st.close()
	if b := mustState(t, c.dirs["b"]); b.Stacks["git"].Owner != "a" {
		t.Fatalf("legacy state not copied: %+v", b)
	}
}

func TestRunCommandStripsWithoutPeer(t *testing.T) {
	c := newCluster(t, "a", "b")
	c.down["b"] = true
	db := database{"git": registered()}
	if err := (&store{dir: c.dirs["a"]}).save(db); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DROVER_LOCAL_NODE", "a")
	discover(t, "b")
	r := &recorder{}
	if err := runCommand(t.Context(), []string{"stack", "git", "apply"}, "", c.dirs["a"], internal.Config{}, r); err == nil || len(r.calls) != 0 {
		t.Fatalf("ran without peer: %v %v", r.calls, err)
	}
	if err := runCommand(t.Context(), []string{"stack", "git", "apply", withoutPeerFlag}, "", c.dirs["a"], internal.Config{}, r); err != nil || len(r.calls) != 1 {
		t.Fatalf("override: %v %v", r.calls, err)
	}
	// status reads the local copy without the peer.
	if err := runCommand(t.Context(), []string{"status"}, "", c.dirs["a"], internal.Config{}, r); err != nil {
		t.Fatal(err)
	}
}

func TestDaemonRefreshRetriesWithoutPeer(t *testing.T) {
	c := newCluster(t, "a", "b")
	c.down["b"] = true
	t.Setenv("DROVER_LOCAL_NODE", "a")
	d := newDaemon(c.dirs["a"], &recorder{}, nil)
	discover(t, "b")
	d.retry = 10 * time.Millisecond
	d.refresh()
	waitKick(t, d)
	if mustState(t, c.dirs["a"]).ID != "" {
		t.Fatal("refresh wrote state without peer")
	}
}

func TestCheckStacks(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git unavailable")
	}
	stacks := t.TempDir()
	st := &store{dir: t.TempDir()}
	if err := st.checkStacks(stacks); err != nil || st.commit != "" {
		t.Fatalf("plain directory: %q %v", st.commit, err)
	}
	gitOK(t, "init", "-q", stacks)
	gitOK(t, "-C", stacks, "commit", "-q", "--allow-empty", "-m", "one")
	if err := st.checkStacks(stacks); err != nil || st.commit == "" {
		t.Fatalf("first commit: %q %v", st.commit, err)
	}
	first := st.commit
	gitOK(t, "-C", stacks, "commit", "-q", "--allow-empty", "-m", "two")
	st.state.Commit = first
	if err := st.checkStacks(stacks); err != nil || st.commit == first {
		t.Fatalf("newer checkout: %v", err)
	}
	st.state.Commit = st.commit
	gitOK(t, "-C", stacks, "reset", "-q", "--hard", first)
	if err := st.checkStacks(stacks); err == nil || !strings.Contains(err.Error(), "pull it first") {
		t.Fatalf("older checkout accepted: %v", err)
	}
	fixtureFile(t, stacks, "compose.yml", "one")
	gitOK(t, "-C", stacks, "add", "compose.yml")
	gitOK(t, "-C", stacks, "commit", "-q", "-m", "three")
	st.state.Commit = ""
	if err := st.checkStacks(stacks); err != nil {
		t.Fatal(err)
	}
	st.state.Commit = st.commit
	gitOK(t, "-C", stacks, "reset", "-q", "--hard", first)
	fixtureFile(t, stacks, "compose.yml", "local")
	if err := st.checkStacks(stacks); err == nil || !strings.Contains(err.Error(), "pull is blocked: working tree change at compose.yml") {
		t.Fatalf("blocked pull not reported: %v", err)
	}
}

func TestMain(m *testing.M) {
	stacksGroup = func() (int, bool) { return 0, false }
	discoverPeers = func(context.Context, string, internal.DiscoveryConfig) ([]string, error) { return nil, nil }
	nodeHealth = func(context.Context, internal.DiscoveryConfig) (func(string) string, error) {
		return func(string) string { return "" }, nil
	}
	projectStatuses = func(string) ([]containerStatus, error) { return nil, nil }
	dir, err := os.MkdirTemp("", "drover-test")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	// No test reaches the real daemon or state directory unless it says so.
	dockerSocket = filepath.Join(dir, "no-docker.sock")
	os.Setenv("DROVER_STATE_DIR", dir)
	os.Unsetenv("DOCKER_HOST")
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

func discover(t *testing.T, names ...string) {
	previous := discoverPeers
	discoverPeers = func(context.Context, string, internal.DiscoveryConfig) ([]string, error) { return names, nil }
	t.Cleanup(func() { discoverPeers = previous })
}

func TestDiscoveredPeerIsRemembered(t *testing.T) {
	c := newCluster(t, "a", "b")
	t.Setenv("DROVER_LOCAL_NODE", "a")
	st, err := openStore(t.Context(), c.dirs["a"], internal.Config{}, []string{"b"}, openOptions{})
	if err != nil {
		t.Fatal(err)
	}
	st.close()
	if a, b := mustState(t, c.dirs["a"]), mustState(t, c.dirs["b"]); !slices.Equal(a.Coordinators, []string{"a", "b"}) || a.ID != b.ID {
		t.Fatalf("membership not recorded: %+v %+v", a, b)
	}
	// No longer discovered and unreachable: the remembered peer still blocks.
	c.down["b"] = true
	if _, err = openStore(t.Context(), c.dirs["a"], internal.Config{}, nil, openOptions{}); err == nil || !strings.Contains(err.Error(), "peer b unavailable") {
		t.Fatalf("remembered peer skipped: %v", err)
	}
	if _, err = openStore(t.Context(), c.dirs["a"], internal.Config{}, []string{"b"}, openOptions{forget: "b"}); err == nil {
		t.Fatal("forgot a peer that is still discovered")
	}
	st, err = openStore(t.Context(), c.dirs["a"], internal.Config{}, nil, openOptions{forget: "b"})
	if err != nil {
		t.Fatal(err)
	}
	st.close()
	if a := mustState(t, c.dirs["a"]); !slices.Equal(a.Coordinators, []string{"a"}) {
		t.Fatalf("not forgotten: %+v", a.Coordinators)
	}
	st, err = openStore(t.Context(), c.dirs["a"], internal.Config{}, nil, openOptions{})
	if err != nil {
		t.Fatal(err)
	}
	st.close()
	if _, err = openStore(t.Context(), c.dirs["a"], internal.Config{}, nil, openOptions{forget: "x"}); err == nil {
		t.Fatal("forgot an unknown coordinator")
	}
}

func TestPeerStateNamesMoreCoordinators(t *testing.T) {
	c := newCluster(t, "a", "b", "c")
	t.Setenv("DROVER_LOCAL_NODE", "b")
	st, err := openStore(t.Context(), c.dirs["b"], internal.Config{}, []string{"c"}, openOptions{})
	if err != nil {
		t.Fatal(err)
	}
	st.close()
	// a only discovers b, and learns c from b's copy.
	t.Setenv("DROVER_LOCAL_NODE", "a")
	st, err = openStore(t.Context(), c.dirs["a"], internal.Config{}, []string{"b"}, openOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer st.close()
	if got := st.peerNames(); !slices.Equal(got, []string{"b", "c"}) {
		t.Fatalf("locked %v", got)
	}
	if s := mustState(t, c.dirs["c"]); !slices.Equal(s.Coordinators, []string{"a", "b", "c"}) {
		t.Fatalf("c: %+v", s.Coordinators)
	}
}

func TestIdentify(t *testing.T) {
	t.Setenv("DROVER_LOCAL_NODE", "srv-a")
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	go serveIdentity(l, "/var/drover", nil)
	id, err := identify(t.Context(), l.Addr().String())
	if err != nil || id.Name != "srv-a" || id.Dir != "/var/drover" || id.Build != buildVersion || !slices.Equal(id.Ops, advertisedOps()) {
		t.Fatalf("%+v %v", id, err)
	}
}

func TestMemberPeersIgnoresCase(t *testing.T) {
	got := memberPeers([]string{"srv-a", "srv-b"}, []string{"SRV-A", "Srv-C"}, "SRV-B")
	if want := []string{"srv-a", "Srv-C"}; !slices.Equal(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestLoneCoordinatorHoldsClusterLock(t *testing.T) {
	dir := t.TempDir()
	st, err := openStore(t.Context(), dir, internal.Config{}, nil, openOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := internal.LockFile(dir, clusterLockName); !errors.Is(err, syscall.EWOULDBLOCK) {
		t.Fatalf("cluster lock not held: %v", err)
	}
	st.close()
	f, err := internal.LockFile(dir, clusterLockName)
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
}

func TestDropWork(t *testing.T) {
	st := &store{state: stateFile{Stacks: database{
		"a": {Drain: []string{"gone", "n1"}},
		"b": {Pending: []string{"Gone"}},
		"c": {Drain: []string{"n1"}},
	}}}
	if !st.dropWork("gone") {
		t.Fatal("no change reported")
	}
	if s := st.state.Stacks; !slices.Equal(s["a"].Drain, []string{"n1"}) || len(s["b"].Pending) != 0 || !slices.Equal(s["c"].Drain, []string{"n1"}) {
		t.Fatal(s)
	}
	if st.dropWork("gone") {
		t.Fatal("change reported twice")
	}
}
