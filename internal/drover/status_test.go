package drover

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"

	"g5d.dev/drover/internal"
)

// registeredStatus is status for a state holding only registered().
const registeredStatus = "STACK  MODE       NODES  GIT      STATE  NOTES\n" +
	"git    singleton  a      removed  down\n"

func TestStackState(t *testing.T) {
	p := Project{Name: "git", Services: map[string]Service{"web": {}, "db": {Restart: "always"}, "init": {Restart: "no"}}}
	run := func(svc, health string) containerStatus {
		return containerStatus{Project: "git", Service: svc, State: "running", Health: health}
	}
	exited := func(svc string, code int) containerStatus {
		return containerStatus{Project: "git", Service: svc, State: "exited", ExitCode: code}
	}
	for _, tc := range []struct {
		cs   []containerStatus
		want string
	}{
		{nil, "down"},
		{[]containerStatus{run("web", "healthy"), run("db", ""), exited("init", 0)}, "running 3/3"},
		{[]containerStatus{run("web", "starting"), run("db", ""), exited("init", 0)}, "starting 2/3"},
		{[]containerStatus{run("web", "unhealthy"), run("db", ""), exited("init", 0)}, "unhealthy 2/3"},
		{[]containerStatus{run("web", ""), exited("init", 0)}, "partial 2/3"},
		{[]containerStatus{run("web", ""), run("db", ""), exited("init", 1)}, "partial 2/3"},
		{[]containerStatus{exited("web", 137), exited("db", 0), exited("init", 0)}, "stopped 1/3"},
	} {
		if got := stackState(p, tc.cs); got != tc.want {
			t.Errorf("%v: got %q, want %q", tc.cs, got, tc.want)
		}
	}
}

func TestStackStateJobsOnly(t *testing.T) {
	p := Project{Name: "cleanup", Jobs: map[string]Service{"prune": {}}}
	cs := []containerStatus{{Project: "cleanup", Service: "prune", State: "exited"}}
	for _, c := range [][]containerStatus{nil, cs} {
		if got := stackState(p, c); got != "jobs" {
			t.Errorf("%v: got %q, want jobs", c, got)
		}
	}
}

func stubContainers(t *testing.T, byNode map[string][]containerStatus) {
	previous := projectStatuses
	projectStatuses = func(n string) ([]containerStatus, error) { return byNode[n], nil }
	t.Cleanup(func() { projectStatuses = previous })
}

func captureOutput(t *testing.T) *bytes.Buffer {
	var buf bytes.Buffer
	prev := output
	output = &buf
	t.Cleanup(func() { output = prev })
	return &buf
}

func TestStatusShowsUnhealthyAndUnregistered(t *testing.T) {
	dir := t.TempDir()
	write := func(rel, content string) string {
		p := filepath.Join(dir, stacksName, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	gitFile := write("git/compose.yml", example)
	hash, err := stackHash(gitFile)
	if err != nil {
		t.Fatal(err)
	}
	current := registered()
	current.File = &ComposeFile{Path: gitFile, Hash: hash}
	changed := registered()
	changed.Owner = "b"
	changed.File = &ComposeFile{Path: gitFile, Hash: "old"}
	changed.Config = json.RawMessage(`{"name":"app","services":{"db":{"image":"test"}}}`)
	if err := (&store{dir: dir}).save(database{"git": current, "app": changed}); err != nil {
		t.Fatal(err)
	}
	write("web/compose.yml", "x-drover:\n  placement: {mode: singleton, nodes: [a, gone]}\n  state: {type: local, migration: offline}\nservices: {}\n")
	write("other/compose.yml", "name: Proxy\nx-drover:\n  placement: {mode: global, nodes: [b]}\n  state: {type: local, migration: offline}\nservices: {}\n")
	write("plain/compose.yml", "services: {}\n")

	previous := nodeHealth
	nodeHealth = func(context.Context, internal.DiscoveryConfig) (func(string) string, error) {
		return func(n string) string {
			return map[string]string{"a": "offline", "gone": "unknown"}[n]
		}, nil
	}
	t.Cleanup(func() { nodeHealth = previous })
	stubContainers(t, map[string][]containerStatus{
		"b": {
			{Project: "app", Service: "db", State: "running", Health: "starting"},
			{Project: "git", Service: "db", State: "running"},
		},
	})
	oldResources := resourceStatuses
	resourceStatuses = func(node, project string) ([]containerUsage, error) { return nil, nil }
	t.Cleanup(func() { resourceStatuses = oldResources })
	buf := captureOutput(t)

	if err := runCommand(t.Context(), []string{"status"}, "", dir, internal.Config{}, &recorder{}); err != nil {
		t.Fatal(err)
	}
	want := "STACK  MODE       NODES                     GIT      STATE         NOTES\n" +
		"app    singleton  b                         changed  starting 0/1\n" +
		"git    singleton  a(offline)                current  ?             also on b\n" +
		"proxy  each       b                         new      -             unregistered other/compose.yml\n" +
		"web    singleton  a(offline),gone(unknown)  new      -             unregistered web/compose.yml\n"
	if buf.String() != want {
		t.Fatalf("got\n%s", buf.String())
	}
	buf.Reset()
	if err := runCommand(t.Context(), []string{"node", "b"}, "", dir, internal.Config{}, &recorder{}); err != nil {
		t.Fatal(err)
	}
	want = "b resources: no running containers\n" +
		"STACK  MODE       NODES  GIT      STATE         NOTES\n" +
		"app    singleton  b      changed  starting 0/1\n" +
		"proxy  each       b      new      -             unregistered other/compose.yml\n"
	if buf.String() != want {
		t.Fatalf("node status got\n%s", buf.String())
	}
	if err := runCommand(t.Context(), []string{"node", "b", "status", "extra"}, "", dir, internal.Config{}, &recorder{}); err == nil {
		t.Fatal("extra argument accepted")
	}
}

func TestStatusStackDetail(t *testing.T) {
	newFakeDNS(t)
	dir := t.TempDir()
	s := vhostStack("example.com", "www.example.com", "new.example.com")
	s.Meta.Placement.Mode = "singleton"
	if err := (&store{dir: dir}).save(database{"git": s}); err != nil {
		t.Fatal(err)
	}
	stubContainers(t, map[string][]containerStatus{
		"a": {{Project: "git", Service: "db", State: "running", Health: "healthy", Image: "test", Status: "Up 2 hours (healthy)"}},
	})
	buf := captureOutput(t)

	if err := runCommand(t.Context(), []string{"stack", "git"}, "", dir, internal.Config{}, &recorder{}); err != nil {
		t.Fatal(err)
	}
	for _, line := range []string{
		"owner      a",
		"git        removed",
		"state      a: running 1/1",
		"db       a     running  healthy  test   Up 2 hours (healthy)",
		"example.com      (A,AAAA) $a.dns.test  ok",
		"new.example.com  -                     missing",
		"www.example.com  (A,AAAA) $b.dns.test  want (A,AAAA) $a.dns.test",
	} {
		if !strings.Contains(buf.String(), line+"\n") {
			t.Errorf("missing %q in\n%s", line, buf.String())
		}
	}
	if err := runCommand(t.Context(), []string{"stack", "nope"}, "", dir, internal.Config{}, &recorder{}); err == nil {
		t.Fatal("unknown stack accepted")
	}
}

func TestEncryptSecretNames(t *testing.T) {
	old := stackReport{Secrets: 3, Services: []serviceInfo{{Secrets: []string{"git"}}, {Secrets: []string{"runner"}}, {Secrets: []string{"git"}}, {}, {Secrets: []string{"depbot"}}}}
	if got := encryptSecretNames(old); !slices.Equal(got, []string{"depbot", "git", "runner"}) {
		t.Errorf("from services: %q", got)
	}
	if got := encryptSecretNames(stackReport{SecretNames: []string{"a", "b"}, Services: old.Services}); !slices.Equal(got, []string{"a", "b"}) {
		t.Errorf("reported: %q", got)
	}
}

func TestSecretKeys(t *testing.T) {
	_, recipient := testKey(t)
	got := secretKeysOf([]SecretFile{
		{Name: "git", Content: sopsEncrypt(t, "PASSWD: a\nTOKEN: b\n", recipient)},
		{Name: "runner", Content: sopsEncrypt(t, "RUNNER_TOKEN: c\n", recipient)},
	})
	want := []secretKeys{{"git", []string{"PASSWD", "TOKEN"}}, {"runner", []string{"RUNNER_TOKEN"}}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("keys %v", got)
	}
	var b strings.Builder
	stackInfoTable(stackReport{Name: "git", Secrets: 2, SecretKeys: got}).write(&b)
	text := ansi.Strip(b.String())
	for _, line := range []string{"git: PASSWD, TOKEN", "runner: RUNNER_TOKEN"} {
		if !strings.Contains(text, line) {
			t.Errorf("text lacks %q:\n%s", line, text)
		}
	}
	d := stackDetailOf(stackReport{Name: "git", Secrets: 2, Services: []serviceInfo{{Secrets: []string{"git"}}, {Secrets: []string{"runner"}}}}, "")
	if !reflect.DeepEqual(d.SecretFiles, []secretKeys{{Name: "git"}, {Name: "runner"}}) {
		t.Errorf("old daemon files %v", d.SecretFiles)
	}
}
