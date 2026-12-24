package drover

import (
	"bytes"
	"context"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestJobProject(t *testing.T) {
	file := filepath.Join(t.TempDir(), "compose.yml")
	raw := `name: git
services:
  db: {image: test}
  web: {image: test}
jobs:
  prep: {image: tool, triggers: {manual: true}}
  backup:
    image: tool
    triggers: {manual: true}
    depends_on: [db, prep]
  locked:
    image: tool
    triggers: {manual: false}
  after:
    image: tool
    triggers: {manual: true}
    depends_on: [locked]
`
	if err := os.WriteFile(file, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	project, err := loadStack(context.Background(), file)
	if err != nil {
		t.Fatal(err)
	}
	got, err := jobProject(project, "backup")
	if err != nil {
		t.Fatal(err)
	}
	if names := slices.Sorted(maps.Keys(got.Services)); !slices.Equal(names, []string{"backup", "db", "prep"}) {
		t.Fatalf("services %v", names)
	}
	if got.Services["backup"].CustomLabels["com.docker.compose.project"] != "git" {
		t.Fatalf("labels %v", got.Services["backup"].CustomLabels)
	}
	for _, job := range []string{"locked", "after", "missing"} {
		if _, err := jobProject(project, job); err == nil {
			t.Errorf("%s: ran", job)
		}
	}
}

func TestJobRunCommand(t *testing.T) {
	t.Setenv("DROVER_LOCAL_NODE", "a")
	s := registered()
	s.Config = json.RawMessage(`{"name":"git","services":{"db":{"image":"test"}},"jobs":{"backup":{"image":"tool"}}}`)
	s = checkedOut(t, s)
	dir := stateDir()
	if err := (&store{dir: dir}).save(database{"git": s}); err != nil {
		t.Fatal(err)
	}
	var runs []jobParams
	code := 0
	previous := jobRun
	jobRun = func(_ nodeCtx, p jobParams) jobResult {
		runs = append(runs, p)
		return jobResult{ExitCode: code, Output: "backed up"}
	}
	t.Cleanup(func() { jobRun = previous })
	d := newDaemon(dir, &recorder{}, nil)
	// The job runs while another command holds the lock.
	d.lock([]string{"stack", "git", "apply"}, "b", nil)
	defer d.unlock()
	var out bytes.Buffer
	if err := d.run([]string{"stack", "git", "job", "backup", "run"}, "a", &out); err != nil {
		t.Fatal(err)
	}
	if len(runs) != 1 || runs[0] != (jobParams{Project: "git", File: s.File.Path, Hash: s.File.Hash, Job: "backup"}) {
		t.Fatalf("runs %+v", runs)
	}
	if !strings.Contains(out.String(), "backed up") {
		t.Fatalf("output %q", out.String())
	}
	code = 3
	if err := d.run([]string{"stack", "git", "job", "backup", "run"}, "a", &out); err == nil || !strings.Contains(err.Error(), "exited with code 3") {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"stack", "git", "job", "other", "run"},
		{"stack", "git", "job", "backup"},
		{"stack", "git", "job", "backup", "run", "--node", "b"},
		{"stack", "nope", "job", "backup", "run"},
	} {
		if err := d.run(args, "a", &out); err == nil {
			t.Errorf("%v: ran", args)
		}
	}
}
