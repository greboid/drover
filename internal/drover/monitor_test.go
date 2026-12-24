package drover

import (
	"encoding/json"
	"maps"
	"slices"
	"testing"
	"time"
)

func TestContainerProblems(t *testing.T) {
	git := registered()
	git.Config = json.RawMessage(`{"name":"git","services":{"db":{"image":"test"},"web":{"image":"test"},"cache":{"image":"test"}},"jobs":{"backup":{"image":"tool"}}}`)
	elsewhere := registered()
	elsewhere.Owner = "b"
	elsewhere.Config = json.RawMessage(`{"name":"other","services":{"db":{"image":"test"}}}`)
	db := database{"git": git, "other": elsewhere}
	cs := []containerStatus{
		{Project: "git", Service: "db", ID: "1", State: "running", Health: "unhealthy"},
		{Project: "git", Service: "web", ID: "2", State: "exited", ExitCode: 1},
		{Project: "git", Service: "web", ID: "3", State: "restarting"},
		{Project: "git", Service: "cache", ID: "4", State: "exited", ExitCode: 143},
		{Project: "git", Service: "backup", ID: "5", State: "exited", ExitCode: 2},
		{Project: "git", Service: "backup", ID: "6", State: "exited"},
		{Project: "git", Service: "db", ID: "7", State: "exited", ExitCode: 1, Oneoff: true},
		{Project: "other", Service: "db", ID: "8", State: "dead"},
	}
	now := time.Now()
	services, _, jobs := new(containerWatch).check(db, "A", cs, nil, now)
	want := map[string]string{"git/db": "unhealthy", "git/web": "exited with code 1; restarting", "git/cache": ""}
	if !maps.Equal(services, want) {
		t.Fatalf("services %v", services)
	}
	if len(jobs) != 1 || jobs[0] != (failedJob{stack: "git", job: "backup", id: "5", exitCode: 2}) {
		t.Fatalf("jobs %+v", jobs)
	}
	moving := git
	moving.Move = &Migration{From: "a", To: "b", Phase: "copy"}
	if services, _, _ := new(containerWatch).check(database{"git": moving}, "a", cs, nil, now); len(services) != 0 {
		t.Fatalf("checked a moving stack: %v", services)
	}
}

func TestUnreachableNodes(t *testing.T) {
	global := registered()
	global.Meta.Placement.Mode = "each"
	global.Meta.Placement.Nodes = []string{"a", "c"}
	owned := registered()
	owned.Owner = "c"
	st := stateFile{Coordinators: []string{"a", "b", "c", "d"}, Stacks: database{"mon": global, "git": owned}}
	got := unreachableNodes(st, "a", []string{"B"})
	want := map[string]string{"c": "unreachable; runs git, each mon", "d": "unreachable"}
	if !maps.Equal(got, want) {
		t.Fatalf("got %v", got)
	}
	if !reports("a", []string{"b", "c"}) || reports("b", []string{"a", "c"}) {
		t.Fatal("wrong reporter")
	}
}

func TestContainerWatchNotifies(t *testing.T) {
	n := &notifier{node: "a", queue: make(chan string, 32), last: map[string]string{}}
	drain := func() []string {
		var out []string
		for {
			select {
			case m := <-n.queue:
				out = append(out, m)
			default:
				return out
			}
		}
	}
	var w containerWatch
	w.notify(n, map[string]string{"git/db": "unhealthy", "git/web": ""}, nil, []failedJob{{stack: "git", job: "backup", id: "1", exitCode: 2}})
	if got := drain(); !slices.Equal(got, []string{"drover a: git/db failed: unhealthy"}) {
		t.Fatalf("first check %v", got)
	}
	w.notify(n, map[string]string{"git/db": "unhealthy", "git/web": ""}, nil, []failedJob{{stack: "git", job: "backup", id: "1", exitCode: 2}, {stack: "git", job: "backup", id: "2", exitCode: 3}})
	if got := drain(); !slices.Equal(got, []string{"drover a: job git/backup failed with code 3 (container 2)"}) {
		t.Fatalf("second check %v", got)
	}
	// The stack left this node.
	w.notify(n, map[string]string{}, nil, nil)
	if got := drain(); !slices.Equal(got, []string{"drover a: git/db recovered"}) {
		t.Fatalf("third check %v", got)
	}
}

func oneService() database {
	s := registered()
	s.Config = json.RawMessage(`{"name":"git","services":{"db":{"image":"test"}}}`)
	return database{"git": s}
}

func TestContainerWatchMissing(t *testing.T) {
	db := oneService()
	now := time.Now()
	dir := t.TempDir()
	w := containerWatch{stopped: loadStopped(dir)}
	check := func(want string, cs ...containerStatus) {
		t.Helper()
		services, _, _ := w.check(db, "a", cs, nil, now)
		if got := services["git/db"]; got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	}
	running := containerStatus{Project: "git", Service: "db", ID: "1", State: "running"}
	// Nothing is known about services missing at the very first check.
	check("")
	check("")
	check("", running)
	check("")
	check("no container")
	check("", running)

	stopped := running
	stopped.State, stopped.ExitCode = "exited", 143
	check("", stopped)
	if err := saveStopped(dir, w.stopped); err != nil {
		t.Fatal(err)
	}
	w = containerWatch{stopped: loadStopped(dir)}
	check("")
	check("")

	// A crashed container was not stopped, so removing it is reported.
	check("exited with code 1", containerStatus{Project: "git", Service: "db", ID: "1", State: "exited", ExitCode: 1})
	s := db["git"]
	s.Pending = []string{"a"}
	db["git"] = s
	check("")
	check("")
	s.Pending = nil
	db["git"] = s
	check("")
	check("no container")
}

func TestContainerWatchRestarts(t *testing.T) {
	db := oneService()
	now := time.Now()
	var w containerWatch
	check := func(restarts int, want string) {
		t.Helper()
		now = now.Add(time.Minute)
		services, _, _ := w.check(db, "a", []containerStatus{{Project: "git", Service: "db", ID: "1", State: "running", Restarts: restarts}}, nil, now)
		if got := services["git/db"]; got != want {
			t.Fatalf("%d restarts: got %q, want %q", restarts, got, want)
		}
	}
	check(50, "")
	check(52, "")
	check(53, "restarting repeatedly")
	check(53, "restarting repeatedly")
	now = now.Add(troubleWindow)
	check(53, "")
	check(1, "")
	check(3, "restarting repeatedly")
	check(0, "")
	// A container created between checks counts from zero.
	services, _, _ := w.check(db, "a", []containerStatus{{Project: "git", Service: "db", ID: "2", State: "restarting", Restarts: 4}}, nil, now)
	if services["git/db"] != "restarting repeatedly" {
		t.Fatal(services)
	}
}

func TestContainerWatchOOM(t *testing.T) {
	db := oneService()
	now := time.Now()
	var w containerWatch
	running := containerStatus{Project: "git", Service: "db", ID: "1", State: "running"}
	killed := running
	killed.State, killed.ExitCode, killed.OOMKilled = "exited", 137, true
	event := []oomEvent{{"git", "db", now}}

	services, survived, _ := w.check(db, "a", []containerStatus{running}, event, now)
	if services["git/db"] != "" || !slices.Equal(survived, []string{"git/db"}) {
		t.Fatalf("restarted: %v %v", services, survived)
	}
	if _, survived, _ = w.check(db, "a", []containerStatus{running}, event, now); len(survived) != 0 {
		t.Fatalf("reported twice: %v", survived)
	}
	services, survived, _ = new(containerWatch).check(db, "a", []containerStatus{killed}, event, now)
	if services["git/db"] != "exited with code 137, out of memory" || len(survived) != 0 {
		t.Fatalf("stayed down: %v %v", services, survived)
	}
	running.Restarts = 3
	services, _, _ = w.check(db, "a", []containerStatus{running}, nil, now)
	if services["git/db"] != "restarting repeatedly, out of memory" {
		t.Fatalf("looping: %v", services)
	}
}
