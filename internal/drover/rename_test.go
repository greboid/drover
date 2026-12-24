package drover

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/docker/compose/v5/pkg/api"
	"github.com/moby/moby/client"
)

func stubRenameCheck(t *testing.T, err error) *[]string {
	t.Helper()
	previous := checkRenameOn
	t.Cleanup(func() { checkRenameOn = previous })
	calls := &[]string{}
	checkRenameOn = func(h string, p renameParams) error {
		*calls = append(*calls, fmt.Sprint(h, ":", p.From, ":", p.To, ":", p.Volumes))
		return err
	}
	return calls
}

func TestSetProjectName(t *testing.T) {
	for _, tc := range []struct{ name, in, want string }{
		{"added", "# top\nservices:\n  web: {image: x}\n", "# top\nname: new\nservices:\n  web: {image: x}\n"},
		{"after marker", "---\nservices: {}\n", "---\nname: new\nservices: {}\n"},
		{"replaced", "services:\n  web: {name: keep}\nname: \"old\"\nvolumes: {}\n", "services:\n  web: {name: keep}\nname: new\nvolumes: {}\n"},
		{"last line", "services: {}\nname: old", "services: {}\nname: new\n"},
		{"flow", "{services: {}}\n", ""},
		{"block name", "name: >-\n  old\nservices: {}\n", "name: new\n"},
		{"empty", "", ""},
	} {
		got, err := setProjectName([]byte(tc.in), "new")
		if tc.name == "block name" {
			// Its second line would be left behind.
			if err == nil {
				t.Errorf("%s: accepted: %s", tc.name, got)
			}
			continue
		}
		if string(got) != tc.want || (err == nil) != (tc.want != "") {
			t.Errorf("%s: got %q, %v", tc.name, got, err)
		}
	}
}

func TestRenameRefusals(t *testing.T) {
	config := func(name, rest string) json.RawMessage {
		return json.RawMessage(`{"name":"` + name + `","services":{"db":{"image":"test"}}` + rest + `}`)
	}
	named := func(s Stack, name string) Stack { s.Config = config(name, ""); return s }
	moving := registered()
	moving.Move = &Migration{From: "a", To: "b", Phase: "stop"}
	busy := registered()
	busy.Rename = &Renaming{From: "x", Nodes: []string{"a"}}
	draining := registered()
	draining.Drain = []string{"b"}
	elsewhere := registered()
	elsewhere.Owner = "c"
	wider := named(registered(), "new")
	wider.Meta.Placement.Nodes = []string{"a", "b", "c"}
	proxy := registered()
	proxy.Config = config("git", `,"networks":{"web":{"name":"git_web"}}`)
	user := registered()
	user.Config = config("user", `,"networks":{"p":{"name":"git_web","external":true}}`)
	fixed := registered()
	fixed.Config = config("new", `,"networks":{"web":{"name":"git_web"}}`)
	for _, tc := range []struct {
		name  string
		old   Stack
		next  Stack
		other Stack
		check error
		err   string
	}{
		{name: "good", old: registered(), next: named(registered(), "new")},
		{name: "moving", old: moving, next: named(registered(), "new"), err: "migration pending"},
		{name: "renaming", old: busy, next: named(registered(), "new"), err: "rename unfinished"},
		{name: "draining", old: draining, next: named(registered(), "new"), err: "taken down on b"},
		{name: "owner outside", old: elsewhere, next: named(registered(), "new"), err: "owner c is outside"},
		{name: "placement", old: registered(), next: wider, err: "separate commits"},
		{name: "mode", old: registered(), next: named(each("a", "b"), "new"), err: "separate commits"},
		{name: "network in use", old: proxy, next: named(registered(), "new"), other: user, err: "user uses its network git_web"},
		{name: "network kept", old: proxy, next: fixed, other: user},
		{name: "node", old: registered(), next: named(registered(), "new"), check: errors.New("volume new_data already exists"), err: "a: volume new_data already exists"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stubRenameCheck(t, tc.check)
			db := database{"git": tc.old}
			if tc.other.Config != nil {
				db["user"] = tc.other
			}
			s, err := tc.next.rename("git", "new", db)
			if tc.err != "" {
				if err == nil || !strings.Contains(err.Error(), tc.err) {
					t.Fatalf("got %v, want %q", err, tc.err)
				}
				return
			}
			if err != nil || s.Owner != "a" || !s.renaming("a") || !slices.Equal(s.Pending, []string{"a"}) {
				t.Fatalf("%+v: %v", s, err)
			}
		})
	}
}

func renameFixture(t *testing.T, owner string) (dir, stacks string, db database) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git unavailable")
	}
	s := checkedOut(t, registered())
	stacks = filepath.Dir(filepath.Dir(s.File.Path))
	gitRun(t, stacks, "init", "-q")
	gitRun(t, stacks, "add", ".")
	gitRun(t, stacks, "-c", "user.name=t", "-c", "user.email=t@t", "commit", "-qm", "init")
	s, _, err := importFile(s.File.Path, owner)
	if err != nil {
		t.Fatal(err)
	}
	return stateDir(), stacks, database{"git": s}
}

func stubProjects(t *testing.T, owner string) {
	t.Helper()
	t.Setenv("DROVER_LOCAL_NODE", owner)
	fakeDocker(t, func(w http.ResponseWriter, _ *http.Request, _ string) { fmt.Fprint(w, "[]") })
}

func TestRenameCommand(t *testing.T) {
	dir, stacks, db := renameFixture(t, "srv-a")
	stubProjects(t, "srv-a")
	checks := stubRenameCheck(t, nil)
	st := &store{dir: dir}
	file := db["git"].File.Path
	for args, want := range map[string]string{"git": "already registered", "Bad": "invalid name"} {
		if err := cli([]string{"stack", "git", "rename", args}, db, st, &recorder{}); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatal(args, err)
		}
	}
	r := &recorder{}
	if err := cli([]string{"stack", "git", "rename", "forge", "--dry-run"}, db, st, r); err != nil || len(r.calls) != 0 {
		t.Fatal(r.calls, err)
	}
	if raw, _ := os.ReadFile(file); string(raw) != example {
		t.Fatal("a dry run changed the file")
	}
	if want := []string{"srv-a:git:forge:[data db]"}; !slices.Equal(*checks, want) {
		t.Fatalf("checks %v", *checks)
	}
	if err := cli([]string{"stack", "git", "rename", "forge"}, db, st, r); err != nil {
		t.Fatal(err)
	}
	if want := []string{"file:srv-a", "down:git:srv-a", "volumes:srv-a", "start:srv-a"}; !slices.Equal(r.calls, want) {
		t.Fatalf("calls %v, want %v", r.calls, want)
	}
	if got := strings.TrimSpace(gitRun(t, stacks, "log", "-1", "--format=%s")); got != "Rename git to forge" {
		t.Fatal(got)
	}
	if got := gitRun(t, stacks, "status", "--porcelain"); got != "" {
		t.Fatal("left in the checkout:", got)
	}
	saved, err := loadDB(dir)
	if err != nil {
		t.Fatal(err)
	}
	s, ok := saved["forge"]
	if _, old := saved["git"]; !ok || old || s.Owner != "srv-a" || s.Rename != nil || len(s.Pending) != 0 {
		t.Fatalf("%v %+v", slices.Collect(maps.Keys(saved)), s)
	}
}

// A name changed in Git is a rename; one that cannot be done leaves the stack as it is.
func TestRenameFromGit(t *testing.T) {
	dir, stacks, db := renameFixture(t, "srv-a")
	rewrite(t, db["git"].File.Path, "services:", "name: forge\nservices:")
	none := func(string) ([]string, error) { return nil, nil }
	st := &store{dir: dir}
	refresh := func(r *recorder) error { return st.refresh(t.Context(), db, stacks, r, none, selection{}) }

	stubRenameCheck(t, errors.New("volume forge_data already exists"))
	r := &recorder{}
	if err := refresh(r); err == nil || !strings.Contains(err.Error(), "rename from git") || len(r.calls) != 0 {
		t.Fatal(r.calls, err)
	}
	if _, ok := db["git"]; !ok || len(db) != 1 {
		t.Fatal("registration changed", db)
	}

	stubRenameCheck(t, nil)
	r = &recorder{fail: "volumes:srv-a"}
	if err := refresh(r); err == nil || slices.Contains(r.calls, "start:srv-a") {
		t.Fatal("started without its volumes", r.calls, err)
	}
	s, ok := db["forge"]
	if !ok || len(db) != 1 || !s.renaming("srv-a") || !pending(stateFile{Stacks: db}) {
		t.Fatalf("%+v", db)
	}
	for _, args := range [][]string{{"stack", "forge", "apply"}, {"move", "forge", "srv-b"}, {"stack", "forge", "rename", "other"}} {
		r = &recorder{}
		if err := cli(args, maps.Clone(db), st, r); err == nil || len(r.calls) != 0 {
			t.Fatal(args, r.calls, err)
		}
	}
	r = &recorder{}
	if err := refresh(r); err != nil {
		t.Fatal(err)
	}
	if want := []string{"file:srv-a", "down:git:srv-a", "volumes:srv-a", "start:srv-a"}; !slices.Equal(r.calls, want) || db["forge"].Rename != nil {
		t.Fatalf("calls %v, %+v", r.calls, db["forge"].Rename)
	}
}

func TestFinishRenameGlobal(t *testing.T) {
	s := each("a", "b")
	s.Pending, s.Held = []string{"a", "b"}, nil
	s.Rename = &Renaming{From: "old", Nodes: []string{"a", "b"}}
	db := database{"git": s}
	write := func(s Stack) error { db["git"] = s; return nil }
	none := func(string) ([]string, error) { return nil, nil }
	// The node without the file keeps running the old project.
	r := &recorder{fail: "file:b"}
	err := reconcileRefresh(maps.Clone(db), db, nil, r, none, write, selection{})
	if want := []string{"file:a", "down:old:a", "volumes:a", "file:b", "start:a"}; err == nil || !slices.Equal(r.calls, want) {
		t.Fatalf("calls %v, %v", r.calls, err)
	}
	if got := db["git"]; !slices.Equal(got.Rename.Nodes, []string{"b"}) || !slices.Equal(got.Pending, []string{"b"}) {
		t.Fatalf("%+v", got)
	}
	r = &recorder{}
	db["git"] = held(db["git"], "b")
	if err := reconcileRefresh(maps.Clone(db), db, nil, r, none, write, selection{}); err != nil {
		t.Fatal(err)
	}
	if want := []string{"file:b", "down:old:b", "volumes:b"}; !slices.Equal(r.calls, want) || db["git"].Rename != nil {
		t.Fatalf("calls %v", r.calls)
	}
}

// TestRenameVolumesDocker renames volumes of the real daemon, so it needs
// root beside it. DROVER_TEST_IMAGE is as for TestComposeLibraryFile.
func TestRenameVolumesDocker(t *testing.T) {
	if os.Getuid() != 0 {
		t.Skip("needs root")
	}
	image := cmp.Or(os.Getenv("DROVER_TEST_IMAGE"), "alpine:latest")
	previous := dockerSocket
	dockerSocket = "/var/run/docker.sock"
	t.Cleanup(func() { dockerSocket = previous })
	c, err := client.New(client.WithHost("unix://" + dockerSocket))
	if err != nil {
		t.Skip(err)
	}
	defer c.Close()
	ctx := context.Background()
	if _, err := c.ImageInspect(ctx, image); err != nil {
		t.Skip("test image unavailable: ", err)
	}
	n := localCtx()
	n.dir = t.TempDir()
	old := fmt.Sprintf("drovertest%d", time.Now().UnixNano())
	to := old + "new"
	dir := filepath.Join(n.dir, stacksName, "app")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "compose.yml")
	run := func(project, action, command string) error {
		body := fmt.Sprintf("name: %s\nservices:\n  app:\n    image: %s\n    init: true\n    command: [sh, -c, %q]\n    volumes: ['data:/data', 'empty:/empty']\nvolumes: {data: , empty: }\n", project, image, command)
		if err := os.WriteFile(file, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		hash, err := stackHash(file)
		if err != nil {
			t.Fatal(err)
		}
		_, err = runCompose(n, composeParams{Project: project, Action: action, File: file, Hash: hash, Wait: 30, Pull: "never"})
		return err
	}
	t.Cleanup(func() {
		for _, p := range []string{old, to} {
			run(p, "down", "true")
			for _, k := range []string{"data", "empty"} {
				c.VolumeRemove(ctx, p+"_"+k, client.VolumeRemoveOptions{})
			}
		}
	})
	if err := run(old, "up", "echo kept > /data/f; chmod 700 /data; chown 5:6 /empty; sleep 300"); err != nil {
		t.Fatal(err)
	}
	params := renameParams{From: old, To: to, Volumes: []string{"data", "empty", "undeclared"}}
	check := params
	check.Check = true
	if _, err := opVolumesRename(n, check); err != nil {
		t.Fatal("check", err)
	}
	if _, err := opVolumesRename(n, params); err == nil || !strings.Contains(err.Error(), "used by containers") {
		t.Fatal("renamed a volume in use", err)
	}
	if err := run(old, "down", "true"); err != nil {
		t.Fatal(err)
	}
	// As left by an attempt interrupted between the rename and the removal.
	from, err := n.volume(old + "_data")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.VolumeCreate(ctx, client.VolumeCreateOptions{Name: to + "_data", Labels: map[string]string{api.ProjectLabel: to, api.VolumeLabel: "data", renameLabel: old + "_data"}}); err != nil {
		t.Fatal(err)
	}
	created, err := n.volume(to + "_data")
	if err != nil {
		t.Fatal(err)
	}
	if err := exec.Command("rmdir", created.Mountpoint).Run(); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(from.Mountpoint, created.Mountpoint); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, err := opVolumesRename(n, params); err != nil {
			t.Fatal(err)
		}
	}
	names, err := opVolumeList(n, none{})
	if err != nil || slices.Contains(names, old+"_data") || slices.Contains(names, old+"_empty") || slices.Contains(names, to+"_undeclared") {
		t.Fatal(names, err)
	}
	if _, err := opVolumesRename(n, check); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatal("check passed with the volumes there", err)
	}
	if err := run(to, "up", `[ "$(cat /data/f)" = kept ] && [ "$(stat -c %a /data)" = 700 ] && [ "$(stat -c %u:%g /empty)" = 5:6 ] && exec sleep 300; exit 9`); err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Second)
	cs, err := opProjectsStatus(n, none{})
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range cs {
		if s.Project == to && s.State != "running" {
			t.Fatal("data was not carried over", s)
		}
	}
}
