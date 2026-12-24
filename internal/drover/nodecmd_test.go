package drover

import (
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"testing"
)

func TestNodeCommands(t *testing.T) {
	other := registered()
	other.Owner = "b"
	outside := registered()
	outside.Owner = "c"
	moving := registered()
	moving.Move = &Migration{From: "a", To: "b", ID: "x", Phase: "stop"}
	db := database{"git": registered(), "other": other, "proxy": each("a", "b"), "outside": outside}
	inPlacement := database{"git": registered(), "other": other, "proxy": each("a", "b")}
	for _, tc := range []struct {
		name  string
		db    database
		args  []string
		calls []string
		err   string
	}{
		{name: "node", db: db, args: []string{"node", "b", "update"}, calls: []string{"pull:b", "pull:b", "start:b", "start:b"}},
		{name: "node folds case", db: db, args: []string{"node", "B", "update"}, calls: []string{"pull:b", "pull:b", "start:b", "start:b"}},
		{name: "stack", db: db, args: []string{"stack", "proxy", "update"}, calls: []string{"pull:a", "pull:b", "start:a", "start:b"}},
		{name: "wait", db: db, args: []string{"stack", "git", "update", "--wait-timeout", "10m"}, calls: []string{"pull:a", "start:a:10m0s"}},
		{name: "unknown stack", db: db, args: []string{"stack", "nope", "update"}, err: "unregistered stack"},
		{name: "empty node", db: db, args: []string{"node", "d", "update"}, err: "no stacks run on d"},
		{name: "outside placement", db: db, args: []string{"node", "c", "update"}, err: "outside the placement"},
		{name: "pending move", db: database{"git": moving}, args: []string{"node", "a", "update"}, err: "migration pending"},
		{name: "extra argument", db: db, args: []string{"node", "a", "update", "git"}, err: "Usage: drover"},
		{name: "all", db: inPlacement, args: []string{"update", "--wait-timeout", "10m"}, calls: []string{"pull:a", "pull:b", "pull:a", "pull:b", "start:a:10m0s", "start:b:10m0s", "start:a:10m0s", "start:b:10m0s"}},
		{name: "all outside placement", db: db, args: []string{"update"}, calls: []string{"pull:a", "pull:b", "pull:a", "pull:b", "start:a", "start:b", "start:a", "start:b"}, err: "outside the placement"},
		{name: "all has no node", db: db, args: []string{"update", "--node", "b"}, err: "flag provided but not defined"},
		{name: "all empty", db: database{}, args: []string{"update"}, err: "no stacks registered"},
		{name: "start", db: db, args: []string{"stack", "git", "start", "--wait-timeout", "10m"}, calls: []string{"start:a:10m0s"}},
		{name: "start outside placement", db: db, args: []string{"stack", "outside", "start"}, err: "outside the placement"},
		{name: "stop", db: db, args: []string{"node", "b", "stop"}, calls: []string{"halt:b", "halt:b"}},
		{name: "stop outside placement", db: db, args: []string{"stack", "outside", "stop"}, calls: []string{"halt:c"}},
		{name: "stop has no wait", db: db, args: []string{"node", "a", "stop", "--wait-timeout", "1m"}, err: "flag provided but not defined"},
		{name: "stop pending move", db: database{"git": moving}, args: []string{"stack", "git", "stop"}, err: "migration pending"},
		{name: "apply all", db: inPlacement, args: []string{"apply"}, calls: []string{"start:a", "start:b", "start:a", "start:b"}},
		{name: "apply node", db: inPlacement, args: []string{"node", "b", "apply"}, calls: []string{"start:b", "start:b"}},
		{name: "apply stack node", db: db, args: []string{"stack", "proxy", "apply", "--node", "b"}, calls: []string{"start:b"}},
		{name: "apply stack elsewhere", db: db, args: []string{"stack", "git", "apply", "--node", "b"}, err: "git does not run on b"},
		{name: "apply node has no node", db: db, args: []string{"node", "a", "apply", "--node", "b"}, err: "flag provided but not defined"},
		{name: "dns node skips global", db: db, args: []string{"node", "a", "dns", "--dry-run"}},
		{name: "dns stack", db: db, args: []string{"stack", "git", "dns", "--dry-run"}, calls: []string{"dnscheck:a"}},
		{name: "dns global stack", db: db, args: []string{"stack", "proxy", "dns"}, err: "global stacks"},
		{name: "cluster dns", db: db, args: []string{"cluster", "dns"}},
		{name: "unknown verb", db: db, args: []string{"node", "a", "frob"}, err: "Usage: drover"},
		{name: "restart", db: db, args: []string{"stack", "proxy", "restart"}, calls: []string{"restart:a", "restart:b"}},
		{name: "restart node", db: db, args: []string{"stack", "proxy", "restart", "--node", "b"}, calls: []string{"restart:b"}},
		{name: "restart outside placement", db: db, args: []string{"stack", "outside", "restart"}, err: "outside the placement"},
		{name: "service restart", db: db, args: []string{"stack", "git", "service", "db", "restart"}, calls: []string{"restart:a:db"}},
		{name: "service start node", db: db, args: []string{"stack", "proxy", "service", "db", "start", "--node", "a"}, calls: []string{"start:a:db"}},
		{name: "service stop outside placement", db: db, args: []string{"stack", "outside", "service", "db", "stop"}, calls: []string{"stop:c:db"}},
		{name: "service unknown", db: db, args: []string{"stack", "git", "service", "web", "restart"}, err: `no service "web"`},
		{name: "service unknown action", db: db, args: []string{"stack", "git", "service", "db", "frob"}, err: "unknown service action"},
		{name: "service missing action", db: db, args: []string{"stack", "git", "service", "db"}, err: "Usage: drover"},
		{name: "service pending move", db: database{"git": moving}, args: []string{"stack", "git", "service", "db", "restart"}, err: "migration pending"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := &recorder{}
			err := cli(tc.args, maps.Clone(tc.db), &store{dir: t.TempDir()}, r)
			if tc.err == "" && err != nil || tc.err != "" && (err == nil || !strings.Contains(err.Error(), tc.err)) {
				t.Fatalf("error %v, want %q", err, tc.err)
			}
			if !slices.Equal(r.calls, tc.calls) {
				t.Fatalf("calls %v, want %v", r.calls, tc.calls)
			}
		})
	}
}

func TestApplyClearsPending(t *testing.T) {
	s := each("a", "b")
	s.Pending = []string{"a", "b"}
	db := database{"git": s}
	if err := cli([]string{"apply"}, db, &store{dir: t.TempDir()}, &recorder{}); err != nil {
		t.Fatal(err)
	}
	if p := db["git"].Pending; len(p) != 0 {
		t.Fatalf("pending %v", p)
	}
}

func TestParseCommand(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want cliCommand
	}{
		{[]string{"stack"}, cliCommand{group: "stack", verb: "list"}},
		{[]string{"stack", "git"}, cliCommand{group: "stack", target: "git", verb: "status"}},
		{[]string{"node", "a", "--without-peer"}, cliCommand{group: "node", target: "a", verb: "status", args: []string{"--without-peer"}}},
		{[]string{"node", "a", "stop", "-x"}, cliCommand{group: "node", target: "a", verb: "stop", args: []string{"-x"}}},
		{[]string{"cluster", "forget", "b"}, cliCommand{group: "cluster", verb: "forget", args: []string{"b"}}},
		{[]string{"move", "git", "b"}, cliCommand{verb: "move", args: []string{"git", "b"}}},
	} {
		got, err := parseCommand(tc.args)
		if err != nil || got.group != tc.want.group || got.target != tc.want.target || got.verb != tc.want.verb || !slices.Equal(got.args, tc.want.args) {
			t.Fatalf("%v: %+v %v", tc.args, got, err)
		}
	}
	for _, args := range [][]string{nil, {"cluster"}, {"stack", "-x"}} {
		if _, err := parseCommand(args); err == nil {
			t.Fatalf("%v parsed", args)
		}
	}
}

func TestUpdatePullFailureSkipsStart(t *testing.T) {
	other := registered()
	other.Owner = "b"
	db := database{"git": registered(), "other": other}
	r := &recorder{fail: "pull:b"}
	err := cli([]string{"update"}, db, &store{dir: t.TempDir()}, r)
	if err == nil || !strings.Contains(err.Error(), "other on b: disconnected") {
		t.Fatalf("error %v", err)
	}
	if want := []string{"pull:a", "pull:b", "start:a"}; !slices.Equal(r.calls, want) {
		t.Fatalf("calls %v, want %v", r.calls, want)
	}
}

func TestRemotePullThenStart(t *testing.T) {
	t.Setenv("DROVER_LOCAL_NODE", "a")
	images := fakeImages(t, map[string]string{"test": "sha256:old"}, map[string]string{"test": "sha256:new", "tool": "sha256:tool"})
	var calls []composeParams
	recordCompose(t, func(_ nodeCtx, p composeParams) error {
		calls = append(calls, p)
		return nil
	})
	s := registered()
	s.Config = json.RawMessage(`{"name":"git","services":{"db":{"image":"test"},"web":{"image":"test"}},"jobs":{"backup":{"image":"tool"}}}`)
	s = checkedOut(t, s)
	if err := update(s); err != nil {
		t.Fatal(err)
	}
	if want := []string{"docker.io/library/test:latest", "docker.io/library/tool:latest"}; !slices.Equal(images.pulls, want) {
		t.Fatalf("pulls %v", images.pulls)
	}
	if err := (remote{}).start(s, 0); err != nil {
		t.Fatal(err)
	}
	if len(calls) != 1 || calls[0].Action != "up" || calls[0].Pull != "missing" {
		t.Fatalf("compose calls %+v", calls)
	}
}

func TestComposeUpdatePullsAlways(t *testing.T) {
	t.Setenv("DROVER_LOCAL_NODE", "a")
	var calls []composeParams
	recordCompose(t, func(_ nodeCtx, p composeParams) error {
		calls = append(calls, p)
		return nil
	})
	if _, err := opCompose(localCtx(), composeParams{Project: "git", Action: "up", Wait: 1, Pull: "always"}); err == nil {
		t.Fatal("compose accepted pull always")
	}
	s := checkedOut(t, registered())
	if _, err := call[none]("a", "compose.update.v2", composeParams{Project: "git", File: s.File.Path, Hash: s.File.Hash, Wait: 1}); err != nil {
		t.Fatal(err)
	}
	if len(calls) != 1 || calls[0].Action != "up" || calls[0].Pull != "always" {
		t.Fatalf("compose calls %+v", calls)
	}
}
