package drover

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestDirectoryRegistration(t *testing.T) {
	root := t.TempDir()
	add := func(name, file, body string) {
		t.Helper()
		dir := filepath.Join(root, name)
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, file), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"todo", "fresh", "conflict", "absent"} {
		add(name, "compose.yml", example)
	}
	add("nested/proxy", "docker-compose.yaml", strings.Replace(example, "mode: singleton", "mode: global", 1))
	add("unmanaged", "compose.yaml", "services: {}\n")
	add("other", "compose.override.yml", "this file is not a project")
	calls := map[string]int{}
	scan := func(h string) ([]string, error) {
		calls[h]++
		if h == "srv-a" {
			return []string{"fresh", "conflict"}, nil
		}
		return []string{"conflict"}, nil
	}
	db := database{"todo": {Owner: "srv-b"}}
	state := t.TempDir()
	err := registerPath(root, "", db, &store{dir: state}, scan)
	if err == nil || !strings.Contains(err.Error(), "multiple eligible nodes") || !strings.Contains(err.Error(), "no project containers") {
		t.Fatal(err)
	}
	if len(db) != 3 || db["todo"].Owner != "srv-b" || db["fresh"].Owner != "srv-a" || db["proxy"].Meta.Placement.Mode != "each" {
		t.Fatal("incorrect registration results")
	}
	if calls["srv-a"] != 1 || calls["srv-b"] != 1 {
		t.Fatal(calls)
	}
	if err := registerPath(filepath.Join(root, "absent"), "", db, &store{dir: state}, func(string) ([]string, error) { return nil, errors.New("offline") }); err == nil || !strings.Contains(err.Error(), "offline") {
		t.Fatal(err)
	}
	offline := func(h string) ([]string, error) {
		if h == "srv-a" {
			return nil, errors.New("offline")
		}
		return []string{"absent"}, nil
	}
	// srv-a may also run it, so srv-b is not chosen while srv-a is unreachable.
	err = registerPath(filepath.Join(root, "absent"), "", db, &store{dir: state}, offline)
	if _, ok := db["absent"]; ok || err == nil || strings.Count(err.Error(), "inspect projects on srv-a: offline") != 1 || !strings.Contains(err.Error(), "cannot choose an owner with nodes unreachable (srv-a)") {
		t.Fatal(err, db["absent"].Owner)
	}
	add("duplicate", "compose.yml", "name: fresh\n"+example)
	err = registerPath(root, "srv-a", db, &store{dir: state}, scan)
	if err == nil || !strings.Contains(err.Error(), "duplicate project") {
		t.Fatal(err)
	}
}

func TestRemovedStacks(t *testing.T) {
	stacks := t.TempDir()
	write := func(rel, body string) string {
		p := filepath.Join(stacks, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	at := func(path string) Stack {
		s := registered()
		s.File = &ComposeFile{Path: path}
		return s
	}
	db := database{
		"kept":      at(write("kept/compose.yml", example)),
		"broken":    at(write("broken/compose.yml", example)),
		"gone":      at(filepath.Join(stacks, "gone/compose.yml")),
		"unmanaged": at(write("unmanaged/compose.yml", "services: {}\n")),
		"renamed":   at(write("renamed/compose.yml", example)),
		"moved":     at(filepath.Join(stacks, "old/compose.yml")),
		"outside":   at("/elsewhere/compose.yml"),
	}
	imported := map[string]string{
		filepath.Join(stacks, "kept/compose.yml"):    "kept",
		filepath.Join(stacks, "renamed/compose.yml"): "newname",
		filepath.Join(stacks, "new/compose.yml"):     "moved",
	}
	got := removedStacks(stacks, db, imported, nil)
	if want := []string{"gone", "renamed", "unmanaged"}; !slices.Equal(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestRemovedStacksHeld(t *testing.T) {
	stacks := t.TempDir()
	s := registered()
	s.File = &ComposeFile{Path: filepath.Join(stacks, "gone/compose.yml")}
	if got := removedStacks(stacks, database{"gone": s}, map[string]string{}, []string{"gone"}); len(got) != 0 {
		t.Fatal(got)
	}
}

func TestGuessProject(t *testing.T) {
	dir := t.TempDir()
	write := func(rel, body string) string {
		p := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	for _, tc := range []struct {
		file, want string
		ok         bool
	}{
		{write("My.App/compose.yml", "services: {}\n"), "myapp", true},
		{write("named/compose.yml", "name: other\n"), "other", true},
		{write("var/compose.yml", "name: ${N}\n"), "", false},
		{write("bad/compose.yml", "name: [\n"), "", false},
		{write("env/compose.yml", "services: {}\n"), "", false},
	} {
		if tc.file == filepath.Join(dir, "env/compose.yml") {
			write("env/.env", "COMPOSE_PROJECT_NAME=x\n")
		}
		if got, ok := guessProject(tc.file); got != tc.want || ok != tc.ok {
			t.Errorf("%s: got %q %v", tc.file, got, ok)
		}
	}
}
