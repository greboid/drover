package drover

import (
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"testing"
	"time"
)

func held(s Stack, nodes ...string) Stack {
	s.Held = nodes
	return s
}

func TestHeldCommands(t *testing.T) {
	pending := held(registered(), "a")
	pending.Pending = []string{"a"}
	jobs := registered()
	jobs.Config = json.RawMessage(`{"name":"git","services":{},"jobs":{"backup":{"image":"test","triggers":{"schedule":[{"cron":"@daily"}]}}}}`)
	for _, tc := range []struct {
		name  string
		s     Stack
		args  []string
		calls []string
		held  []string
	}{
		{name: "stop", s: registered(), args: []string{"stack", "git", "stop"}, calls: []string{"halt:a"}, held: []string{"a"}},
		{name: "node stop", s: each("a", "b"), args: []string{"node", "b", "stop"}, calls: []string{"halt:b"}, held: []string{"b"}},
		{name: "stop only jobs", s: jobs, args: []string{"stack", "git", "stop"}, calls: []string{"halt:a"}},
		{name: "service stop", s: registered(), args: []string{"stack", "git", "service", "db", "stop"}, calls: []string{"stop:a:db"}},
		{name: "apply all", s: held(each("a", "b"), "b"), args: []string{"apply"}, calls: []string{"start:a"}, held: []string{"b"}},
		{name: "update all", s: held(each("a", "b"), "b"), args: []string{"update"}, calls: []string{"pull:a", "start:a"}, held: []string{"b"}},
		{name: "update node", s: held(registered(), "a"), args: []string{"node", "a", "update"}, held: []string{"a"}},
		{name: "start node", s: held(each("a", "b"), "a", "b"), args: []string{"node", "B", "start"}, calls: []string{"start:b"}, held: []string{"a"}},
		{name: "start", s: held(each("a", "b"), "a", "b"), args: []string{"stack", "git", "start"}, calls: []string{"start:a", "start:b"}},
		{name: "apply", s: pending, args: []string{"stack", "git", "apply"}, calls: []string{"start:a"}},
		{name: "restart", s: held(registered(), "a"), args: []string{"stack", "git", "restart"}, calls: []string{"restart:a"}},
		{name: "service start", s: held(registered(), "a"), args: []string{"stack", "git", "service", "db", "start"}, calls: []string{"start:a:db"}},
		{name: "move", s: held(registered(), "a"), args: []string{"move", "git", "b"}, calls: []string{"preflight", "file:b", "stop:a", "copy:a"}, held: []string{"b"}},
		{name: "drain", s: held(registered(), "a"), args: []string{"node", "a", "drain"}, calls: []string{"preflight", "file:b", "preflight", "file:b", "stop:a", "copy:a"}, held: []string{"b"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			r := &recorder{}
			if err := cli(tc.args, database{"git": tc.s}, &store{dir: dir}, r); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(r.calls, tc.calls) {
				t.Fatalf("calls %v, want %v", r.calls, tc.calls)
			}
			want := tc.held
			if slices.Equal(want, tc.s.Held) {
				return
			}
			saved, err := loadDB(dir)
			if err != nil || !slices.Equal(saved["git"].Held, want) {
				t.Fatalf("held %v, want %v: %v", saved["git"].Held, want, err)
			}
		})
	}
}

func TestReconcileRefreshHeld(t *testing.T) {
	changed := func(s Stack) Stack { s.Pending = s.targets(); return s }
	left := held(registered(), "a")
	left.Meta.Placement.Nodes = []string{"b"}
	for _, tc := range []struct {
		name    string
		s       Stack
		up      []string
		sel     selection
		calls   []string
		pending []string
		held    []string
	}{
		{name: "changed", s: changed(held(registered(), "a"))},
		{name: "started by Docker", s: held(registered(), "a"), up: []string{"db"}, calls: []string{"stop:a:db"}},
		{name: "other node", s: changed(held(registered(), "a")), up: []string{"db"}, sel: selection{node: "b"}, pending: []string{"a"}},
		{name: "global", s: changed(held(each("a", "b"), "a")), calls: []string{"start:b"}},
		{name: "owner left placement", s: left, calls: []string{"preflight", "file:b", "stop:a", "copy:a"}, held: []string{"b"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := database{"git": tc.s}
			r := &recorder{up: tc.up}
			write := func(s Stack) error { db["git"] = s; return nil }
			none := func(string) ([]string, error) { return nil, nil }
			if err := reconcileRefresh(maps.Clone(db), db, nil, r, none, write, tc.sel); err != nil {
				t.Fatal(err)
			}
			want := tc.held
			if want == nil {
				want = tc.s.Held
			}
			if !slices.Equal(r.calls, tc.calls) || !slices.Equal(db["git"].Pending, tc.pending) || !slices.Equal(db["git"].Held, want) {
				t.Fatalf("calls %v, pending %v, held %v", r.calls, db["git"].Pending, db["git"].Held)
			}
		})
	}
}

func TestRegistrationKeepsHeld(t *testing.T) {
	s := checkedOut(t, registered())
	db := database{"git": held(each("srv-a", "srv-b", "gone"), "gone", "srv-a")}
	old := db["git"]
	old.Meta.Placement.Mode, old.Owner = "singleton", "srv-a"
	db["git"] = old
	if err := registerPath(s.File.Path, "", db, &store{dir: t.TempDir()}, nil); err != nil {
		t.Fatal(err)
	}
	if got := db["git"]; !slices.Equal(got.Held, []string{"srv-a"}) || !slices.Equal(got.Pending, []string{"srv-a"}) {
		t.Fatalf("held %v, pending %v", got.Held, got.Pending)
	}
}

// A held service may exit with any code, but one running is still checked.
func TestContainerWatchHeld(t *testing.T) {
	db := oneService()
	db["git"] = held(db["git"], "a")
	var w containerWatch
	c := containerStatus{Project: "git", Service: "db", ID: "1", State: "running"}
	for _, tc := range []struct {
		state, health, want string
		none                bool
	}{
		{state: "running"},
		{state: "exited"},
		{none: true},
		{none: true},
		{state: "running", health: "unhealthy", want: "unhealthy"},
	} {
		c.State, c.Health, c.ExitCode = tc.state, tc.health, 1
		cs := []containerStatus{c}
		if tc.none {
			cs = nil
		}
		services, _, _ := w.check(db, "a", cs, nil, time.Now())
		if got := services["git/db"]; got != tc.want {
			t.Fatalf("%+v: got %q", tc, got)
		}
	}
}

func TestRegisterSingleNode(t *testing.T) {
	previous := hostVolumes
	t.Cleanup(func() { hostVolumes = previous })
	for _, tc := range []struct {
		name    string
		offline bool
		volumes []string
		err     string
		volErr  error
	}{
		{name: "new", volumes: []string{"other_data"}},
		{name: "has volumes", volumes: []string{"git_data"}, err: "already has its volumes (git_data)"},
		{name: "volumes unknown", volErr: errors.New("broken"), err: "cannot tell whether srv-a has volumes"},
		{name: "offline", offline: true, err: "cannot choose an owner"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := checkedOut(t, registered())
			rewrite(t, s.File.Path, "[srv-a, srv-b]", "[srv-a]")
			hostVolumes = func(h string) ([]string, error) { return tc.volumes, tc.volErr }
			db := database{}
			err := registerPath(s.File.Path, "", db, &store{dir: t.TempDir()}, func(string) ([]string, error) {
				if tc.offline {
					return nil, errors.New("offline")
				}
				return nil, nil
			})
			got, ok := db["git"]
			if tc.err != "" {
				if ok || err == nil || !contains(err, tc.err) {
					t.Fatalf("registered %v: %v", ok, err)
				}
				return
			}
			if err != nil || got.Owner != "srv-a" || !slices.Equal(got.Pending, []string{"srv-a"}) {
				t.Fatalf("owner %q, pending %v: %v", got.Owner, got.Pending, err)
			}
		})
	}
}
