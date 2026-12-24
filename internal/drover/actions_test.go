package drover

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func labels(as []action) []string {
	var out []string
	for _, a := range as {
		out = append(out, a.Label)
	}
	return out
}

func TestStackActions(t *testing.T) {
	s := vhostStack("example.com")
	if got := labels(stackActions("git", s, true)); !slices.Equal(got, []string{"refresh", "start maintenance", "apply", "update", "start", "restart", "roll back images", "stop", "point DNS at a", "move to b", "rename"}) {
		t.Fatalf("singleton %v", got)
	}
	moving := registered()
	moving.Move = &Migration{From: "a", To: "b", Phase: "copy"}
	if got := labels(stackActions("git", moving, true)); !slices.Equal(got, []string{"refresh", "resume move to b", "abort move to b"}) {
		t.Fatalf("moving %v", got)
	}
	moving.Move.Phase = "dns"
	if got := labels(stackActions("git", moving, true)); !slices.Equal(got, []string{"refresh", "resume move to b"}) {
		t.Fatalf("moving, dns left %v", got)
	}
	moving.Move.Phase = "abort"
	if got := labels(stackActions("git", moving, true)); !slices.Equal(got, []string{"refresh", "abort move to b"}) {
		t.Fatalf("aborting %v", got)
	}
	withJob := registered()
	withJob.Config = json.RawMessage(`{"name":"git","services":{"db":{"image":"test"}},"jobs":{"backup":{"image":"tool"}}}`)
	if got := labels(stackActions("git", withJob, true)); !slices.Equal(got, []string{"refresh", "start maintenance", "apply", "update", "start", "restart", "roll back images", "stop", "run job backup", "move to b", "rename"}) {
		t.Fatalf("with job %v", got)
	}
	outside := registered()
	outside.Owner = "c"
	if got := labels(stackActions("git", outside, true)); !slices.Equal(got, []string{"refresh", "start maintenance", "stop", "move to a", "move to b"}) {
		t.Fatalf("outside placement %v", got)
	}
	global := registered()
	global.Meta.Placement.Mode = "each"
	if got := labels(stackActions("git", global, true)); !slices.Equal(got, []string{"refresh", "start maintenance", "apply", "update", "start", "restart", "roll back images", "stop", "apply on a", "apply on b", "restart on a", "restart on b", "roll back images on a", "roll back images on b", "rename"}) {
		t.Fatalf("global %v", got)
	}
	globalJob := registered()
	globalJob.Meta.Placement.Mode = "each"
	globalJob.Config = withJob.Config
	got := stackActions("git", globalJob, true)
	if l := labels(got); !slices.Equal(l[len(l)-4:], []string{"roll back images on b", "run job backup on a", "run job backup on b", "rename"}) || !slices.Contains(l, "run job backup") {
		t.Fatalf("global with job %v", l)
	}
	if a := got[len(got)-2]; !slices.Equal(a.Args, []string{"stack", "git", "job", "backup", "run", "--node", "b"}) {
		t.Fatalf("job on b runs %v", a.Args)
	}
	if got := labels(stackActions("git", registered(), false)); !slices.Equal(got, []string{"refresh"}) {
		t.Fatalf("invalid %v", got)
	}
	partly := global
	partly.Maintenance = []string{"b"}
	if got := labels(stackActions("git", partly, true)); !slices.Equal(got[:4], []string{"refresh", "end maintenance", "start maintenance", "apply"}) {
		t.Fatalf("partly in maintenance %v", got)
	}
	if got := labels(serviceActions("git", s, "db")); !slices.Equal(got, []string{"restart", "start", "stop"}) {
		t.Fatalf("service %v", got)
	}
	if got := labels(serviceActions("git", global, "db")); !slices.Equal(got, []string{"restart", "start", "stop", "restart on a", "restart on b", "start on a", "start on b", "stop on a", "stop on b"}) {
		t.Fatalf("global service %v", got)
	}
	if got := serviceActions("git", moving, "db"); got != nil {
		t.Fatalf("moving service %v", labels(got))
	}
	if got := serviceActions("git", outside, "db"); got != nil {
		t.Fatalf("outside placement service %v", labels(got))
	}
	for _, a := range slices.Concat(stackActions("git", s, true), stackActions("git", withJob, true), serviceActions("git", s, "db")) {
		if disruptive := slices.Contains([]string{"stop", "update", "move", "restart", "rollback", "abort", "job", "rename"}, a.Key); disruptive != (a.Confirm != "") {
			t.Errorf("%s: confirm %q", a.Label, a.Confirm)
		}
	}
}

// Every offered command line must parse; running them against a recorder
// shows no usage error.
func TestActionsParse(t *testing.T) {
	newFakeDNS(t)
	t.Setenv("DROVER_LOCAL_NODE", "a")
	s := vhostStack("example.com")
	global := registered()
	global.Meta.Placement.Mode = "each"
	var all []action
	all = append(all, stackActions("git", s, true)...)
	all = append(all, stackActions("git", global, true)...)
	all = append(all, serviceActions("git", s, "db")...)
	all = append(all, serviceActions("git", global, "db")...)
	all = append(all, nodeActions("a", false)...)
	all = append(all, nodeActions("a", true)...)
	all = append(all, recoverActions("git", s, func(n string) string { return map[string]string{"a": "down"}[n] })...)
	all = append(all, clusterActions()...)
	all = append(all, unregisteredActions(unregistered{name: "web", meta: s.Meta})...)
	all = append(all, volumeFileActions("a", "git_data", "/x", "dir")...)
	all = append(all, volumeFileActions("a", "git_data", "/x", "file")...)
	for _, a := range all {
		for _, args := range [][]string{a.Args, a.Preview} {
			if args == nil {
				continue
			}
			if a.Input != "" {
				args = append(slices.Clone(args), "new")
			}
			dir := t.TempDir()
			if err := os.Mkdir(filepath.Join(dir, stacksName), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := (&store{dir: dir}).save(database{"git": s}); err != nil {
				t.Fatal(err)
			}
			d := newDaemon(dir, &recorder{}, nil)
			err := d.run(args, "a", &bytes.Buffer{})
			if err != nil && strings.Contains(err.Error(), "Usage:") {
				t.Errorf("%s: %v: usage error", a.Label, args)
			}
		}
	}
}

func TestBusyReported(t *testing.T) {
	dir := t.TempDir()
	if err := (&store{dir: dir}).save(database{"git": registered()}); err != nil {
		t.Fatal(err)
	}
	d := newDaemon(dir, &recorder{}, nil)
	d.lock([]string{"stack", "git", "apply"}, "b", nil)

	var c collector
	if err := d.run([]string{"status"}, "", &c); err != nil {
		t.Fatal(err)
	}
	if len(c) != 2 || c[0].Kind != msgBusy || c[1].Kind != msgStatus {
		t.Fatalf("status messages %+v", c)
	}
	var op operation
	if err := json.Unmarshal(c[0].Data, &op); err != nil || op.Client != "b" || !slices.Equal(op.Args, []string{"stack", "git", "apply"}) {
		t.Fatalf("busy %+v: %v", op, err)
	}
	if !strings.HasPrefix(c[0].Text, "busy: stack git apply for b since ") {
		t.Fatalf("fallback text %q", c[0].Text)
	}

	// A state change waits, reporting what it waits for.
	var waited collector
	done := make(chan error)
	go func() { done <- d.run([]string{"stack", "git", "start"}, "", &waited) }()
	time.Sleep(50 * time.Millisecond)
	select {
	case err := <-done:
		t.Fatalf("ran while locked: %v", err)
	default:
	}
	d.unlock()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if len(waited) == 0 || waited[0].Kind != msgBusy {
		t.Fatalf("waiting messages %+v", waited)
	}
	if d.current() != nil {
		t.Fatal("operation not cleared")
	}
}

func TestForgetActions(t *testing.T) {
	got := forgetActions([]string{"a", "B", "c"}, []nodeInfo{{Name: "a"}, {Name: "b"}})
	if len(got) != 1 || !slices.Equal(got[0].Args, []string{"cluster", "forget", "c"}) || got[0].Confirm == "" {
		t.Fatalf("%+v", got)
	}
}

func TestPickStateActions(t *testing.T) {
	got := pickStateActions([]stateCopy{{"a", 2}, {"b", 3}})
	if len(got) != 2 || !slices.Equal(got[1].Args, []string{"cluster", "pick-state", "b"}) || got[1].Label != "keep b's state (version 3)" || got[1].Confirm == "" {
		t.Fatalf("%+v", got)
	}
}

func TestDivergenceRecorded(t *testing.T) {
	d := &daemon{}
	d.noteDivergence(&divergedError{Copies: []stateCopy{{"a", 2}, {"b", 3}}})
	d.noteDivergence(errors.New("peer b unavailable"))
	if got := d.lastDivergence(); len(got) != 2 {
		t.Fatalf("lost on unrelated error: %v", got)
	}
	d.noteDivergence(nil)
	if got := d.lastDivergence(); got != nil {
		t.Fatalf("not cleared: %v", got)
	}
}
