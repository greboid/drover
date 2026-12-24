package drover

import (
	"bytes"
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"g5d.dev/drover/internal"
)

func inMaintenance(s Stack, nodes ...string) Stack {
	s.Maintenance = nodes
	return s
}

// otherTool tries to flock dir as another process would.
func otherTool(t *testing.T, dir string) bool {
	t.Helper()
	f, err := os.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	err = internal.TryLock(f)
	if err != nil && !errors.Is(err, syscall.EWOULDBLOCK) {
		t.Fatal(err)
	}
	return err == nil
}

func TestMaintenanceHoldsStackLock(t *testing.T) {
	t.Setenv("DROVER_LOCAL_NODE", "a")
	s := checkedOut(t, registered())
	state, dir := stateDir(), filepath.Dir(s.File.Path)
	t.Cleanup(func() { keepStackDirs(filepath.Join(state, stacksName), nil) })
	sync := func(s Stack, nodes ...string) {
		t.Helper()
		st := &store{dir: state, state: stateFile{Maintenance: nodes}}
		if err := st.save(database{"git": s}); err != nil {
			t.Fatal(err)
		}
		if _, err := opMaintenanceSync(localCtx(), maintenanceParams{}); err != nil {
			t.Fatal(err)
		}
	}
	sync(inMaintenance(s, "b"))
	if !otherTool(t, dir) {
		t.Fatal("held for another node")
	}
	sync(s, "a")
	if otherTool(t, dir) {
		t.Fatal("not held for a node in maintenance")
	}
	sync(inMaintenance(s, "a"))

	// Drover's own operations still run, one at a time.
	lock, err := lockStack(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tryLockStack(dir); !errors.Is(err, syscall.EWOULDBLOCK) {
		t.Fatalf("second operation: %v", err)
	}
	// Ending maintenance leaves the running operation its lock.
	sync(s)
	if otherTool(t, dir) {
		t.Fatal("released during an operation")
	}
	lock.Close()
	if !otherTool(t, dir) {
		t.Fatal("still held after maintenance")
	}

	// A pull can replace the directory.
	sync(inMaintenance(s, "a"))
	if err := os.Rename(dir, dir+".old"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	sync(inMaintenance(s, "a"))
	if otherTool(t, dir) || !otherTool(t, dir+".old") {
		t.Fatal("new directory not held")
	}
}

func TestMaintenanceWaitsForDeployment(t *testing.T) {
	dir := t.TempDir()
	lock, err := tryLockStack(dir)
	if err != nil {
		t.Fatal(err)
	}
	expired, cancel := context.WithCancel(t.Context())
	cancel()
	if err := holdStackDir(expired, dir); err == nil {
		t.Fatal("held a directory in use")
	}
	time.AfterFunc(50*time.Millisecond, func() { lock.Close() })
	if err := holdStackDir(t.Context(), dir); err != nil {
		t.Fatal(err)
	}
	keepStackDirs(filepath.Dir(dir), nil)
	if !otherTool(t, dir) {
		t.Fatal("not released")
	}
}

func TestPlanPausedJobs(t *testing.T) {
	paused := map[string]bool{"git.again": true, "old.mine": true, "old.gone": true}
	pause, resume := planPausedJobs(map[string]bool{"git": true}, paused, []engineJob{
		{Name: "git.backup", NextFireAtNano: 1},
		{Name: "git.again", NextFireAtNano: 1},
		{Name: "git.byhand", Paused: true},
		{Name: "git.manual"},
		{Name: "github.other", NextFireAtNano: 1},
		{Name: "old.mine", Paused: true},
		{Name: "old.byhand", Paused: true},
	})
	if !slices.Equal(pause, []string{"git.again", "git.backup"}) || !slices.Equal(resume, []string{"old.mine"}) {
		t.Fatalf("pause %v, resume %v", pause, resume)
	}
	if want := map[string]bool{"git.again": true, "git.backup": true, "old.mine": true}; !maps.Equal(paused, want) {
		t.Fatalf("recorded %v", paused)
	}
}

func TestControlPausedJob(t *testing.T) {
	n := localCtx()
	n.dir = t.TempDir()
	if err := writePausedJobs(n.dir, map[string]bool{"git.backup": true}); err != nil {
		t.Fatal(err)
	}
	ran := 0
	control := func(verb string) error {
		_, err := controlPausedJob(n, jobControlParams{Name: "git.backup", Verb: verb}, func() (jobControlResult, error) {
			ran++
			return jobControlResult{}, nil
		})
		return err
	}
	if err := control("resume"); err == nil || ran != 0 {
		t.Fatal("resumed a job in maintenance", err)
	}
	if err := control("pause"); err != nil {
		t.Fatal(err)
	}
	if paused, err := readPausedJobs(n.dir); err != nil || len(paused) != 0 {
		t.Fatalf("still resumed after maintenance: %v, %v", paused, err)
	}
	if err := control("resume"); err != nil || ran != 2 {
		t.Fatal(ran, err)
	}
}

func TestMaintenanceCommand(t *testing.T) {
	t.Setenv("DROVER_LOCAL_NODE", "a")
	var synced []string
	previous := syncMaintenanceOn
	syncMaintenanceOn = func(host string, _ maintenanceParams) error {
		synced = append(synced, host)
		return nil
	}
	t.Cleanup(func() { syncMaintenanceOn = previous })
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, stacksName), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := (&store{dir: dir}).save(database{"git": each("a", "b")}); err != nil {
		t.Fatal(err)
	}
	d := newDaemon(dir, &recorder{}, nil)
	for _, tc := range []struct {
		args         string
		synced       []string
		stack, nodes []string
		fails        bool
	}{
		{args: "stack git maintenance on --node b", synced: []string{"b"}, stack: []string{"b"}},
		{args: "stack git maintenance on", synced: []string{"a", "b"}, stack: []string{"a", "b"}},
		{args: "node A maintenance on", synced: []string{"a"}, stack: []string{"a", "b"}, nodes: []string{"a"}},
		{args: "node c maintenance on", stack: []string{"a", "b"}, nodes: []string{"a"}, fails: true},
		{args: "stack git maintenance", stack: []string{"a", "b"}, nodes: []string{"a"}, fails: true},
		{args: "stack git rename web", stack: []string{"a", "b"}, nodes: []string{"a"}, fails: true},
	} {
		synced = nil
		err := d.run(strings.Fields(tc.args), "a", &bytes.Buffer{})
		if (err != nil) != tc.fails {
			t.Fatalf("%s: %v", tc.args, err)
		}
		st, err := readState(dir)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(synced, tc.synced) || !slices.Equal(st.Stacks["git"].Maintenance, tc.stack) || !slices.Equal(st.Maintenance, tc.nodes) {
			t.Fatalf("%s: synced %v, stack %v, nodes %v", tc.args, synced, st.Stacks["git"].Maintenance, st.Maintenance)
		}
	}
	// Ending it refreshes, which fails here as the checkout holds no stacks.
	for _, args := range []string{"stack git maintenance off", "node a maintenance off"} {
		d.run(strings.Fields(args), "a", &bytes.Buffer{})
	}
	st, err := readState(dir)
	if err != nil || len(st.Maintenance) != 0 || len(st.Stacks["git"].Maintenance) != 0 {
		t.Fatalf("not ended: %+v, %v", st, err)
	}
}

func TestMaintenanceDefersCommands(t *testing.T) {
	for _, tc := range []struct {
		args  string
		s     Stack
		nodes []string
		calls []string
	}{
		{args: "apply", s: inMaintenance(each("a", "b"), "a"), calls: []string{"start:b"}},
		{args: "update", s: each("a", "b"), nodes: []string{"b"}, calls: []string{"pull:a", "start:a"}},
		{args: "node a apply", s: inMaintenance(each("a", "b"), "a")},
		{args: "node a apply", s: each("a", "b"), nodes: []string{"a"}, calls: []string{"start:a"}},
		{args: "node a stop", s: inMaintenance(each("a", "b"), "a"), calls: []string{"halt:a"}},
		{args: "stack git apply", s: inMaintenance(each("a", "b"), "a"), nodes: []string{"b"}, calls: []string{"start:a", "start:b"}},
	} {
		t.Run(tc.args, func(t *testing.T) {
			db := database{"git": tc.s}
			st := &store{dir: t.TempDir(), state: stateFile{Maintenance: tc.nodes, Stacks: db}}
			r := &recorder{}
			if err := cli(strings.Fields(tc.args), db, st, r); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(r.calls, tc.calls) {
				t.Fatalf("calls %v, want %v", r.calls, tc.calls)
			}
		})
	}
}

func TestMaintenanceDefersRefresh(t *testing.T) {
	left := registered()
	left.Meta.Placement.Nodes = []string{"b"}
	waiting := registered()
	waiting.Pending = []string{"a"}
	everywhere := each("a", "b")
	everywhere.Pending = []string{"a", "b"}
	for name, tc := range map[string]struct {
		s       Stack
		nodes   []string
		calls   []string
		pending []string
		retry   bool
	}{
		"singleton":            {s: inMaintenance(waiting, "a"), pending: []string{"a"}},
		"node":                 {s: waiting, nodes: []string{"a"}, pending: []string{"a"}},
		"one of several":       {s: inMaintenance(everywhere, "a"), calls: []string{"start:b"}, pending: []string{"a"}},
		"owner left placement": {s: inMaintenance(left, "a")},
		"destination":          {s: left, nodes: []string{"b"}},
		"elsewhere":            {s: waiting, nodes: []string{"b"}, calls: []string{"start:a"}},
	} {
		t.Run(name, func(t *testing.T) {
			db := database{"git": tc.s}
			st := &store{dir: t.TempDir(), state: stateFile{Maintenance: tc.nodes, Stacks: db}}
			r := &recorder{}
			none := func(string) ([]string, error) { return nil, nil }
			if err := reconcileRefresh(maps.Clone(db), db, nil, r, none, st.writer(db), selection{skip: st.maintained}); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(r.calls, tc.calls) || !slices.Equal(db["git"].Pending, tc.pending) {
				t.Fatalf("calls %v, pending %v", r.calls, db["git"].Pending)
			}
			if pending(st.state) {
				t.Fatal("deferred work is retried")
			}
		})
	}

	db := database{"git": inMaintenance(registered(), "a")}
	st := stateFile{Stacks: db}
	r := &recorder{}
	if err := deregister([]string{"git"}, db, nil, r, func(database) error { return nil }, selection{skip: st.maintained}); err != nil {
		t.Fatal(err)
	}
	if len(r.calls) != 0 || len(db) != 1 {
		t.Fatalf("taken down in maintenance: %v", r.calls)
	}
}

func TestMaintenanceMovesWithStack(t *testing.T) {
	db := database{"git": inMaintenance(registered(), "a")}
	r := &recorder{}
	if err := cli([]string{"move", "git", "b"}, db, &store{dir: t.TempDir()}, r); err != nil {
		t.Fatal(err)
	}
	if s := db["git"]; s.Owner != "b" || !slices.Equal(s.Maintenance, []string{"b"}) {
		t.Fatalf("owner %s, maintenance %v", s.Owner, s.Maintenance)
	}
}

func TestMaintenanceMutesNotifications(t *testing.T) {
	n := &notifier{node: "a", queue: make(chan string, 32), last: map[string]string{}}
	sent := func(want ...string) {
		t.Helper()
		var got []string
		for len(n.queue) > 0 {
			got = append(got, <-n.queue)
		}
		if !slices.Equal(got, want) {
			t.Fatalf("sent %v, want %v", got, want)
		}
	}
	muted := false
	db, now := oneService(), time.Now()
	w := containerWatch{muted: func(stack string) bool { return muted && stack == "git" }}
	check := func(c containerStatus) {
		now = now.Add(time.Minute)
		c.Project, c.Service, c.ID = "git", "db", "1"
		services, survived, failed := w.check(db, "a", []containerStatus{c}, nil, now)
		w.notify(n, services, survived, failed)
	}
	up := containerStatus{State: "running"}
	crashed := containerStatus{State: "exited", ExitCode: 1}
	check(up)
	check(crashed)
	sent("drover a: git/db failed: exited with code 1")
	muted = true
	check(up)
	check(crashed)
	restarted := up
	restarted.Restarts = restartLimit
	check(restarted)
	sent()
	muted = false
	check(restarted)
	sent("drover a: git/db recovered")

	muted = true
	check(crashed)
	sent()
	muted = false
	check(crashed)
	sent("drover a: git/db failed: exited with code 1")

	var jobs problemSet
	all := mutedStacks(func(string) bool { return true })
	jobs.notify(n, map[string]string{"job git/backup": "not scheduled"}, all)
	log := failureLog{seeded: true}
	run := []failedJob{{stack: "git", job: "backup", id: "1", exitCode: 2}}
	log.notify(n, run, all)
	log.notify(n, run, nil)
	sent()
}

func TestMaintenanceInStatus(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("DROVER_LOCAL_NODE", "a")
	previous, health := projectStatuses, nodeHealth
	projectStatuses = func(string) ([]containerStatus, error) { return nil, nil }
	nodeHealth = func(context.Context, internal.DiscoveryConfig) (func(string) string, error) {
		return func(string) string { return "" }, nil
	}
	t.Cleanup(func() { projectStatuses, nodeHealth = previous, health })
	st := &store{dir: dir, state: stateFile{Maintenance: []string{"a"}}}
	if err := st.save(database{"git": inMaintenance(registered(), "a")}); err != nil {
		t.Fatal(err)
	}
	for _, sel := range []selection{{}, {node: "A"}, {node: "b"}} {
		var out bytes.Buffer
		if err := statusCommand(t.Context(), sel, dir, internal.Config{}, true, &out); err != nil {
			t.Fatal(err)
		}
		if got := strings.Contains(out.String(), "a is in maintenance"); got != (sel.node != "b") {
			t.Errorf("node %q: %s", sel.node, out.String())
		}
	}
}
