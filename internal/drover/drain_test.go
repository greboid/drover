package drover

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func placed(name, owner string, nodes ...string) Stack {
	s := registered()
	s.Config = json.RawMessage(`{"name":"` + name + `","services":{"db":{"image":"test"}}}`)
	s.Owner = owner
	s.Meta.Placement.Nodes = nodes
	return s
}

// moved is what the recorder sees of a move without vhosts, after its checks.
func moved(from, to string) []string {
	return []string{"preflight", "file:" + to, "presync:" + from, "stop:" + from, "copy:" + from, "start:" + to}
}

func TestDrain(t *testing.T) {
	check := []string{"preflight", "file:b"}
	moving := placed("git", "a", "a", "b")
	moving.Move = &Migration{From: "a", To: "b", ID: "x", Phase: "copy"}
	arriving := placed("git", "b", "a", "b")
	arriving.Move = &Migration{From: "b", To: "a", ID: "x", Phase: "copy"}
	two := func() database {
		return database{"git": placed("git", "a", "a", "b"), "web": placed("web", "a", "a", "b"), "other": placed("other", "b", "a", "b"), "proxy": each("a", "b")}
	}
	for _, tc := range []struct {
		name  string
		db    database
		args  []string
		fail  string
		err   []string
		calls []string
		out   string
		// owners are the stacks on b afterwards.
		owners string
	}{
		{name: "all", db: two(), calls: slices.Concat(check, check, moved("a", "b"), moved("a", "b")), out: "still placed here: proxy", owners: "git other web"},
		{name: "folds case", db: two(), args: []string{"--to", "B"}, calls: slices.Concat(check, check, moved("a", "b"), moved("a", "b")), owners: "git other web"},
		{name: "dry run", db: two(), args: []string{"--dry-run"}, calls: slices.Concat(check, check), out: "dry run complete: 2 to move", owners: "other"},
		{name: "check fails", db: two(), fail: "file:b", err: []string{"nothing was moved", "git: to b", "web: to b"}, calls: slices.Concat(check, check), owners: "other"},
		{name: "move fails", db: two(), fail: "copy:a", err: []string{"moved 0 of 2", "drover resume git"}, calls: slices.Concat(check, check, moved("a", "b")[:5]), owners: "other"},
		{name: "pinned", db: database{"git": placed("git", "a", "a", "b"), "pin": placed("pin", "a", "a")}, err: []string{"nothing was moved", "pin: placement allows no other node", "--skip-pinned"}, calls: check},
		{name: "skip pinned", db: database{"git": placed("git", "a", "a", "b"), "pin": placed("pin", "a", "a")}, args: []string{"--skip-pinned"}, calls: slices.Concat(check, moved("a", "b")), out: "still placed here: pin", owners: "git"},
		{name: "to another", db: database{"git": placed("git", "a", "a", "b", "c")}, args: []string{"--to", "c"}, calls: slices.Concat([]string{"preflight", "file:c"}, moved("a", "c"))},
		{name: "next candidate", db: database{"git": placed("git", "a", "a", "c", "b")}, fail: "file:c", calls: slices.Concat([]string{"preflight", "file:c"}, check, moved("a", "b")), owners: "git"},
		{name: "unfinished move", db: database{"git": moving, "web": placed("web", "a", "a", "b")}, err: []string{"git: a move a -> b is unfinished"}, calls: check},
		{name: "unfinished arrival", db: database{"git": arriving}, err: []string{"git: a move b -> a is unfinished"}, owners: "git"},
		{name: "replace", db: database{"git": placed("git", "a", "a", "b")}, args: []string{"--replace-volumes"}, calls: slices.Concat(check, slices.Insert(moved("a", "b"), 2, "removeold:b")), owners: "git"},
		{name: "to itself", db: two(), args: []string{"--to", "a"}, err: []string{"to itself"}, owners: "other"},
		{name: "unknown destination", db: two(), args: []string{"--to", "z"}, err: []string{"no stack is placed on z"}, owners: "other"},
		{name: "nothing to move", db: database{"proxy": each("a", "b")}, out: "0 moved"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := captureOutput(t)
			r := &recorder{fail: tc.fail}
			err := cli(append([]string{"node", "a", "drain"}, tc.args...), tc.db, &store{dir: t.TempDir()}, r)
			if (err == nil) != (tc.err == nil) {
				t.Fatal(err)
			}
			for _, want := range tc.err {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %v lacks %q", err, want)
				}
			}
			if !slices.Equal(r.calls, tc.calls) {
				t.Errorf("calls %v, want %v", r.calls, tc.calls)
			}
			if !strings.Contains(out.String(), tc.out) {
				t.Errorf("output %s", out)
			}
			var owners []string
			for name, s := range tc.db {
				if s.Owner == "b" {
					owners = append(owners, name)
				}
			}
			slices.Sort(owners)
			if got := strings.Join(owners, " "); got != tc.owners {
				t.Errorf("b owns %q", got)
			}
		})
	}
	if err := cli([]string{"node", "z", "drain"}, two(), &store{dir: t.TempDir()}, &recorder{}); err == nil {
		t.Error("drained an unknown node")
	}
}

func TestUndrain(t *testing.T) {
	captureOutput(t)
	st := &store{dir: t.TempDir()}
	db := database{"git": placed("git", "a", "a", "b"), "other": placed("other", "b", "a", "b"), "web": placed("web", "a", "a", "b")}
	run := func(fail string, args ...string) error {
		t.Helper()
		return cli(args, db, st, &recorder{fail: fail})
	}
	must := func(args ...string) {
		t.Helper()
		if err := run("", args...); err != nil {
			t.Fatal(err)
		}
	}
	expect := func(name, owner, from string) {
		t.Helper()
		if s := db[name]; s.Owner != owner || s.DrainedFrom != from || s.Move != nil {
			t.Fatalf("%s: owner %s, drained from %q, move %v", name, s.Owner, s.DrainedFrom, s.Move)
		}
	}
	must("node", "a", "drain")
	expect("git", "b", "a")
	expect("other", "b", "")
	// A move by hand settles where the stack runs.
	must("move", "web", "a")
	must("move", "web", "b")
	expect("web", "b", "")

	// An undrain that fails and is aborted can be run again.
	if err := run("copy:b", "node", "a", "undrain"); err == nil {
		t.Fatal("no failure")
	}
	must("abort", "git")
	expect("git", "b", "a")
	must("node", "A", "undrain")
	expect("git", "a", "")
	expect("other", "b", "")
	expect("web", "b", "")

	// A drain that is aborted leaves nothing to return.
	if err := run("copy:a", "node", "a", "drain"); err == nil {
		t.Fatal("no failure")
	}
	must("abort", "git")
	expect("git", "a", "")

	// One finished by resume returns as usual, even when drained twice.
	if err := run("start:b", "node", "a", "drain"); err == nil {
		t.Fatal("no failure")
	}
	must("resume", "git")
	expect("git", "b", "a")
	s := db["git"]
	s.Meta.Placement.Nodes = []string{"a", "b", "c"}
	db["git"] = s
	must("node", "b", "drain", "--to", "c", "--skip-pinned")
	expect("git", "c", "a")
	must("node", "b", "undrain")
	expect("git", "c", "a")

	s = db["git"]
	s.Meta.Placement.Nodes = []string{"b", "c"}
	db["git"] = s
	if err := run("", "node", "a", "undrain"); !errors.Is(err, errPinned) {
		// a is in no placement but other's, so it is known.
		t.Fatal(err)
	}
}

func TestRemoveOldVolumes(t *testing.T) {
	t.Setenv("DROVER_LOCAL_NODE", "a")
	project, deleted := "git", 0
	users := []map[string]any{}
	mount := t.TempDir()
	fakeDocker(t, func(w http.ResponseWriter, r *http.Request, path string) {
		volume := map[string]any{"Name": "git_data", "Driver": "local", "Mountpoint": mount, "Labels": map[string]string{"com.docker.compose.project": project, "com.docker.compose.volume": "data"}}
		switch {
		case path == "/volumes":
			replyJSON(w, map[string]any{"Volumes": []any{volume}})
		case path == "/volumes/git_data" && r.Method == http.MethodDelete:
			deleted++
			w.WriteHeader(http.StatusNoContent)
		case path == "/volumes/git_data":
			replyJSON(w, volume)
		case path == "/containers/json":
			replyJSON(w, users)
		default:
			unexpected(w, r)
		}
	})
	captureOutput(t)
	users = []map[string]any{{"Id": "c1"}}
	if err := (remote{}).removeOldVolumes(withData(), "a"); err == nil || deleted != 0 {
		t.Fatal("deleted a volume in use", err)
	}
	users, project = nil, "someone-else"
	if err := (remote{}).removeOldVolumes(withData(), "a"); err == nil || deleted != 0 {
		t.Fatal("deleted another project's volume", err)
	}
	project = "git"
	if err := (remote{}).removeOldVolumes(withData(), "a"); err != nil || deleted != 1 {
		t.Fatal(deleted, err)
	}
}

func TestDrainedFromKept(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "git")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "compose.yml"), []byte(example), 0o600); err != nil {
		t.Fatal(err)
	}
	state := t.TempDir()
	db := database{"git": {Owner: "srv-b", DrainedFrom: "srv-a"}}
	if err := registerPath(dir, "", db, &store{dir: state}, func(string) ([]string, error) { return nil, nil }); err != nil {
		t.Fatal(err)
	}
	saved, err := readState(state)
	if err != nil || saved.Stacks["git"].DrainedFrom != "srv-a" || saved.Stacks["git"].File == nil {
		t.Fatalf("%+v %v", saved.Stacks["git"], err)
	}
	st := &store{dir: state, state: saved}
	if !st.dropWork("srv-a") || st.state.Stacks["git"].DrainedFrom != "" {
		t.Fatal("kept a forgotten node to return to")
	}
}
