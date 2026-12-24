package drover

import (
	"bytes"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"g5d.dev/drover/internal"
)

func TestUnmanagedRows(t *testing.T) {
	moving := withData()
	moving.Move = &Migration{From: "a", To: "b", ID: "x"}
	draining := withData()
	draining.Drain = []string{"b"}
	renaming := withData()
	renaming.Rename = &Renaming{From: "old", Nodes: []string{"a"}}
	broken := withData()
	broken.Config = json.RawMessage(`{`)
	for _, tc := range []struct {
		name          string
		stack         Stack
		node, project string
		container     string
		kind, origin  string
	}{
		{name: "managed", stack: withData(), node: "A", project: "git"},
		{name: "invalid configuration", stack: broken, node: "a", project: "git"},
		{name: "moving", stack: moving, node: "b", project: "git"},
		{name: "draining", stack: draining, node: "b", project: "git"},
		{name: "renaming", stack: renaming, node: "a", project: "old"},
		{name: "elsewhere", stack: withData(), node: "b", project: "git", kind: unmanagedLeftover, origin: "stack git, which does not run on b"},
		{name: "renamed elsewhere", stack: renaming, node: "b", project: "old", kind: unmanagedLeftover, origin: "stack git, which does not run on b"},
		{name: "project", stack: withData(), node: "a", project: "other", kind: unmanagedProject, origin: "other/db"},
		{name: "standalone", stack: withData(), node: "a", container: "test", kind: unmanagedStandalone},
		{name: "job", stack: withData(), node: "a", container: "FORGEJO-ACTIONS-TASK-37097-WORKFLOW-0a1b-JOB-build-1", kind: unmanagedJob, origin: "task 37097, job build-1"},
		{name: "job's step", stack: withData(), node: "a", container: "FORGEJO-ACTIONS-TASK-32542-WORKFLOW-0a1b-JOB-build-1_STEP-9", kind: unmanagedJob, origin: "task 32542, job build-1, step 9"},
		{name: "job's service", stack: withData(), node: "a", container: "FORGEJO-ACTIONS-TASK-37097-WORKFLOW-0a1b2c-9f8e", kind: unmanagedJob, origin: "task 37097"},
	} {
		c := containerListing{Name: tc.container}
		c.Project, c.Service = tc.project, "db"
		rows := unmanagedRows(database{"git": tc.stack}, map[string][]containerListing{tc.node: {c}})
		if tc.kind == "" {
			if len(rows) != 0 {
				t.Errorf("%s: %+v", tc.name, rows)
			}
			continue
		}
		if len(rows) != 1 || rows[0].Kind != tc.kind || rows[0].Origin != tc.origin {
			t.Errorf("%s: %+v", tc.name, rows)
		}
	}
}

func TestUnmanagedCommand(t *testing.T) {
	t.Setenv("DROVER_LOCAL_NODE", "a")
	fakeDocker(t, func(w http.ResponseWriter, r *http.Request, path string) {
		if path != "/containers/json" || r.URL.Query().Get("all") != "1" {
			unexpected(w, r)
			return
		}
		replyJSON(w, []map[string]any{
			{"Id": "1", "Names": []string{"/git-db-1"}, "State": "running", "Labels": map[string]string{"com.docker.compose.project": "git"}},
			{"Id": "2", "Names": []string{"/loose"}, "Image": "nginx", "State": "running", "Status": "Up 2 hours", "Created": 1700000000,
				"Ports": []map[string]any{{"IP": "0.0.0.0", "PublicPort": 8080, "PrivatePort": 80, "Type": "tcp"}, {"IP": "::", "PublicPort": 8080, "PrivatePort": 80, "Type": "tcp"}}},
		})
	})
	dir := t.TempDir()
	raw, _ := json.Marshal(stateFile{Stacks: database{"git": withData()}})
	if err := os.WriteFile(filepath.Join(dir, stateName), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) (string, error) {
		t.Helper()
		var out bytes.Buffer
		ok, err := readOnlyCommand(t.Context(), args, "", dir, internal.DefaultConfig(), nil, &out)
		if !ok {
			t.Fatalf("%v is not read-only", args)
		}
		return out.String(), err
	}
	for _, args := range [][]string{{"unmanaged"}, {"unmanaged", "--node", "A"}} {
		out, err := run(args...)
		if err != nil || strings.Contains(out, "git-db-1") {
			t.Errorf("%v: %s %v", args, out, err)
		}
		for _, want := range []string{"loose", "standalone", "Up 2 hours", "0.0.0.0:8080, [::]:8080 -> 80/tcp"} {
			if !strings.Contains(out, want) {
				t.Errorf("%v lacks %q: %s", args, want, out)
			}
		}
	}
	for _, args := range [][]string{{"unmanaged", "--node", "z"}, {"unmanaged", "x"}} {
		if _, err := run(args...); err == nil {
			t.Errorf("%v accepted", args)
		}
	}
}
