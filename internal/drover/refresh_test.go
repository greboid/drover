package drover

import (
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"
)

func each(nodes ...string) Stack {
	s := registered()
	s.Owner = ""
	s.Meta.Placement.Mode = "each"
	s.Meta.Placement.Nodes = nodes
	return s
}

func TestReconcileRefresh(t *testing.T) {
	inventory := func(running map[string][]string) func(string) ([]string, error) {
		return func(h string) ([]string, error) {
			if h == "offline" {
				return nil, errors.New("unreachable")
			}
			return running[h], nil
		}
	}
	moved := registered()
	moved.Meta.Placement.Nodes = []string{"b"}
	ambiguous := registered()
	ambiguous.Meta.Placement.Nodes = []string{"b", "c"}
	changed := registered()
	changed.Config = []byte(`{"name":"git","services":{"db":{"image":"new"}}}`)
	changed.Pending = []string{"a"}
	pending := changed
	pending.Move = &Migration{From: "a", To: "b", ID: "x", Phase: "stop"}
	starting := func(s Stack) Stack { s.Pending = s.targets(); return s }
	formerOwner := registered()
	formerOwner.Owner = "b"
	formerOwner.Pending = []string{"a"}
	for _, tc := range []struct {
		name         string
		before, now  Stack
		coordinators []string
		running      map[string][]string
		calls        []string
		err          string
		sel          selection
		pending      []string
	}{
		{name: "unchanged", before: registered(), now: registered()},
		{name: "changed singleton", before: registered(), now: changed, calls: []string{"start:a"}},
		{name: "new singleton", now: starting(registered()), calls: []string{"start:a"}},
		{name: "pending on former owner", before: formerOwner, now: formerOwner},
		{name: "pending move", before: registered(), now: pending, pending: []string{"a"}},
		{name: "owner left", before: registered(), now: moved, calls: []string{"preflight", "file:b", "presync:a", "stop:a", "copy:a", "start:b"}},
		{name: "owner left, several nodes", before: registered(), now: ambiguous, err: "drover move git NODE"},
		{name: "global changed", before: each("a"), now: starting(each("a", "b")), calls: []string{"start:a", "start:b"}},
		{name: "global node removed", before: each("a", "b"), now: starting(each("a")), running: map[string][]string{"a": {"git"}, "b": {"git"}}, calls: []string{"down:b", "start:a"}},
		// A down that failed on an earlier refresh is retried while unchanged.
		{name: "global retry", before: each("a"), now: each("a"), coordinators: []string{"c"}, running: map[string][]string{"c": {"git"}}, calls: []string{"down:c"}},
		{name: "singleton stray", before: registered(), now: registered(), coordinators: []string{"b"}, running: map[string][]string{"a": {"git"}, "b": {"git"}}, err: "running on b, which does not own it (owner a)"},
		{name: "singleton on owner", before: registered(), now: registered(), coordinators: []string{"b"}, running: map[string][]string{"a": {"git"}}},
		{name: "singleton node offline", before: registered(), now: registered(), coordinators: []string{"offline"}},
		{name: "other stack", before: registered(), now: changed, sel: selection{stack: "other"}, pending: []string{"a"}},
		{name: "other node", before: registered(), now: changed, sel: selection{node: "b"}, pending: []string{"a"}},
		{name: "global one node", before: each("a"), now: starting(each("a", "b")), sel: selection{node: "B"}, calls: []string{"start:b"}, pending: []string{"a"}},
		{name: "global removed node out of scope", before: each("a", "b"), now: starting(each("a")), running: map[string][]string{"a": {"git"}, "b": {"git"}}, sel: selection{node: "a"}, calls: []string{"start:a"}},
		{name: "owner left, destination node", before: registered(), now: moved, sel: selection{node: "b"}, calls: []string{"preflight", "file:b", "presync:a", "stop:a", "copy:a", "start:b"}},
		{name: "owner left, other node", before: registered(), now: moved, sel: selection{node: "c"}},
		{name: "singleton stray out of scope", before: registered(), now: registered(), coordinators: []string{"b"}, running: map[string][]string{"a": {"git"}, "b": {"git"}}, sel: selection{node: "a"}},
		{name: "global node offline", before: each("a"), now: each("a"), coordinators: []string{"offline"}, err: "inspect projects on offline"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := database{}
			if tc.before.Config != nil {
				before["git"] = tc.before
			}
			db := database{"git": tc.now}
			r := &recorder{}
			write := func(s Stack) error { db["git"] = s; return nil }
			err := reconcileRefresh(before, db, tc.coordinators, r, inventory(tc.running), write, tc.sel)
			if tc.err == "" && err != nil || tc.err != "" && (err == nil || !strings.Contains(err.Error(), tc.err)) {
				t.Fatalf("error %v, want %q", err, tc.err)
			}
			if !slices.Equal(r.calls, tc.calls) {
				t.Fatalf("calls %v, want %v", r.calls, tc.calls)
			}
			if p := db["git"].Pending; !slices.Equal(p, tc.pending) {
				t.Fatalf("pending %v, want %v", p, tc.pending)
			}
		})
	}
}

func TestApplyRefusesOwnerOutsidePlacement(t *testing.T) {
	s := registered()
	s.Meta.Placement.Nodes = []string{"b", "c"}
	r := &recorder{}
	if err := cli([]string{"stack", "git", "apply"}, database{"git": s}, &store{dir: t.TempDir()}, r); err == nil || len(r.calls) != 0 {
		t.Fatalf("applied outside placement: %v %v", err, r.calls)
	}
}

func TestDeregister(t *testing.T) {
	pending := registered()
	pending.Move = &Migration{From: "a", To: "b", Phase: "stop"}
	db := database{"git": registered(), "proxy": each("a", "b"), "busy": pending, "flaky": registered()}
	flaky := db["flaky"]
	flaky.Owner = "c"
	db["flaky"] = flaky
	r := &recorder{fail: "down:c"}
	saves := 0
	err := deregister([]string{"busy", "flaky", "git", "proxy"}, db, nil, r, func(database) error { saves++; return nil }, selection{})
	if err == nil || !strings.Contains(err.Error(), "busy") || !strings.Contains(err.Error(), "flaky") {
		t.Fatal(err)
	}
	if want := []string{"down:c", "down:a", "down:a", "down:b"}; !slices.Equal(r.calls, want) {
		t.Fatalf("calls %v, want %v", r.calls, want)
	}
	if _, ok := db["git"]; ok || saves != 2 {
		t.Fatalf("git still registered or %d saves", saves)
	}
	if _, ok := db["proxy"]; ok {
		t.Fatal("proxy still registered")
	}
	if _, ok := db["busy"]; !ok {
		t.Fatal("stack with pending move deregistered")
	}
	if _, ok := db["flaky"]; !ok {
		t.Fatal("stack whose down failed deregistered")
	}
}

func TestDeregisterForgottenNode(t *testing.T) {
	gone := registered()
	gone.Owner = "gone"
	db := database{"git": gone, "proxy": each("a", "gone")}
	r := &recorder{fail: "down:gone"}
	if err := deregister([]string{"git", "proxy"}, db, []string{"a", "b"}, r, func(database) error { return nil }, selection{}); err != nil {
		t.Fatal(err)
	}
	if want := []string{"down:a"}; !slices.Equal(r.calls, want) {
		t.Fatalf("calls %v, want %v", r.calls, want)
	}
	if len(db) != 0 {
		t.Fatal("still registered", db)
	}
}

// A pending start stays recorded until it succeeds, so any later refresh retries it.
func TestReconcileRefreshRetriesPendingStart(t *testing.T) {
	s := each("a", "b")
	s.Pending = []string{"a", "b"}
	db := database{"git": s}
	write := func(s Stack) error { db["git"] = s; return nil }
	for _, step := range []struct {
		fail    string
		calls   []string
		pending []string
	}{
		{fail: "start:b", calls: []string{"start:a", "start:b"}, pending: []string{"b"}},
		{calls: []string{"start:b"}},
		{},
	} {
		r := &recorder{fail: step.fail}
		err := reconcileRefresh(maps.Clone(db), db, nil, r, nil, write, selection{})
		if (err != nil) != (step.fail != "") || !slices.Equal(r.calls, step.calls) || !slices.Equal(db["git"].Pending, step.pending) {
			t.Fatalf("step %+v: calls %v, pending %v, err %v", step, r.calls, db["git"].Pending, err)
		}
	}
}

func TestRegistrationPending(t *testing.T) {
	old := each("a")
	old.Pending = []string{"a"}
	s := each("a")
	same := s
	if !sameRegistration(old, same) {
		t.Fatal("pending starts changed the registration")
	}
	s.Meta.Placement.Nodes = []string{"a", "b"}
	if sameRegistration(old, s) || !slices.Equal(s.targets(), []string{"a", "b"}) {
		t.Fatal(s.targets())
	}
	single := registered()
	if !slices.Equal(single.targets(), []string{"a"}) {
		t.Fatal(single.targets())
	}
	var written []Stack
	write := func(s Stack) error { written = append(written, s); return nil }
	if err := markStarted(&old, "b", write); err != nil || len(written) != 0 {
		t.Fatal("recorded a start that was not pending", err)
	}
	if err := markStarted(&old, "a", write); err != nil || len(written) != 1 || len(old.Pending) != 0 {
		t.Fatal(written, err)
	}
}

func TestDrainNodes(t *testing.T) {
	single := registered()
	single.Owner = "c"
	draining := each("a", "b")
	draining.Drain = []string{"d"}
	for _, tc := range []struct {
		name   string
		old, s Stack
		want   []string
	}{
		{name: "node removed", old: each("a", "b"), s: each("a"), want: []string{"b"}},
		{name: "unchanged", old: each("a"), s: each("a")},
		{name: "still draining", old: draining, s: each("a", "b"), want: []string{"d"}},
		{name: "drained node rejoins", old: draining, s: each("d"), want: []string{"a", "b"}},
		{name: "singleton to global", old: single, s: each("a", "b"), want: []string{"c"}},
		{name: "singleton", old: each("a", "b"), s: registered()},
	} {
		if got := drainNodes(tc.old, tc.s); !slices.Equal(got, tc.want) {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}
}

// A node leaving a global placement is retried until it is seen without the
// project, though only the refresh that removed it still lists it in placement.
func TestReconcileRefreshDrains(t *testing.T) {
	s := each("a")
	s.Drain = []string{"b"}
	db := database{"git": s}
	var written []Stack
	write := func(s Stack) error { written = append(written, s); db["git"] = s; return nil }
	running := map[string][]string{"b": {"git"}}
	offline := false
	inventory := func(h string) ([]string, error) {
		if offline && h == "b" {
			return nil, errors.New("unreachable")
		}
		return running[h], nil
	}
	for _, step := range []struct {
		offline bool
		fail    string
		calls   []string
		drain   []string
	}{
		{offline: true, drain: []string{"b"}},
		{fail: "down:b", calls: []string{"down:b"}, drain: []string{"b"}},
		{calls: []string{"down:b"}},
		{},
	} {
		offline = step.offline
		r := &recorder{fail: step.fail}
		written = nil
		err := reconcileRefresh(maps.Clone(db), db, nil, r, inventory, write, selection{})
		if (err != nil) != (step.offline || step.fail != "") || !slices.Equal(r.calls, step.calls) || !slices.Equal(db["git"].Drain, step.drain) {
			t.Fatalf("step %+v: calls %v, drain %v, err %v", step, r.calls, db["git"].Drain, err)
		}
		if len(written) > 0 && step.fail == "" && len(step.calls) == 0 {
			t.Fatal("wrote an unchanged stack")
		}
		if len(r.calls) > 0 && step.fail == "" {
			running["b"] = nil
		}
	}
}
