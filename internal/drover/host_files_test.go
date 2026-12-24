package drover

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// remoteNodes serves a and b from this machine, neither of them local.
func remoteNodes(t *testing.T) {
	t.Helper()
	t.Setenv("DROVER_LOCAL_NODE", "unused-local-name")
	for _, h := range []string{"a", "b"} {
		startNode(t, h, t.TempDir(), nil)
	}
}

func hostFileStack(t *testing.T, root string) (Stack, string) {
	t.Helper()
	file := filepath.Join(root, "src", "webhooks", "compose.yml")
	source := filepath.Join(filepath.Dir(file), "config.yml")
	config, err := json.Marshal(map[string]any{
		"name": "webhooks",
		"services": map[string]any{"hook": map[string]any{
			"image":   "test/hook",
			"volumes": []any{map[string]any{"type": "bind", "source": source, "target": "/config.yml"}},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	s := Stack{File: &ComposeFile{Path: file, Hash: "h"}, Owner: "a", Config: config}
	s.Meta.Placement.Nodes = []string{"a", "b"}
	s.Meta.State.HostFiles = []string{"config.yml"}
	return s, source
}

func TestRelativeHostFile(t *testing.T) {
	root := t.TempDir()
	s, source := hostFileStack(t, root)
	_, files, err := s.hostBinds()
	if err != nil || len(files) != 1 || files[0] != source {
		t.Fatal(files, err)
	}
	if _, err = s.project(); err != nil {
		t.Fatal(err)
	}
	s.Meta.State.HostFiles = nil
	if _, err = s.project(); err == nil {
		t.Fatal("accepted undeclared file bind")
	}
	s.Meta.State.HostFiles = []string{"config.yml"}
	s.Meta.State.HostDirectories = []string{"config.yml"}
	if _, err = s.project(); err == nil {
		t.Fatal("accepted a path as both file and directory")
	}
}

func TestCopyHostFile(t *testing.T) {
	remoteNodes(t)
	root := t.TempDir()
	_, source := hostFileStack(t, root)
	dest := filepath.Join(root, "stacks", "webhooks", "config.yml")
	if err := os.MkdirAll(filepath.Dir(source), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "stacks"), 0755); err != nil {
		t.Fatal(err)
	}
	content := "token: x\n\n"
	if err := os.WriteFile(source, []byte(content), 0640); err != nil {
		t.Fatal(err)
	}
	if _, err := checkHostFile("a", source, "b", dest, true); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Dir(dest)); !os.IsNotExist(err) {
		t.Fatal("check created the destination")
	}
	for range 2 {
		if err := copyHostFile("a", source, "b", dest); err != nil {
			t.Fatal(err)
		}
	}
	data, err := os.ReadFile(dest)
	if err != nil || string(data) != content {
		t.Fatalf("copied %q: %v", data, err)
	}
	if info, err := os.Stat(dest); err != nil || info.Mode().Perm() != 0640 {
		t.Fatal("mode not copied", err)
	}
	if err = os.WriteFile(dest, []byte("local edits"), 0640); err != nil {
		t.Fatal(err)
	}
	if err = copyHostFile("a", source, "b", dest); err == nil || !strings.Contains(err.Error(), "differs") {
		t.Fatal("expected a content conflict", err)
	}
	if data, _ = os.ReadFile(dest); string(data) != "local edits" {
		t.Fatal("overwrote destination")
	}
	if err = os.Remove(source); err != nil {
		t.Fatal(err)
	}
	if _, err = checkHostFile("a", source, "b", dest, true); err == nil || !strings.Contains(err.Error(), "expected host file") {
		t.Fatal(err)
	}
}

func TestMoveCopiesHostFiles(t *testing.T) {
	for _, dry := range []bool{true, false} {
		s := registered()
		s.Meta.State.HostFiles = []string{"/etc/hook.yml"}
		args := []string{"move", "git", "b"}
		want := []string{"preflight", "file:b"}
		if dry {
			args = append(args, "--dry-run")
		} else {
			want = append(want, "hostfiles:b", "presync:a", "stop:a", "copy:a", "start:b")
		}
		r := &recorder{}
		if err := cli(args, database{"git": s}, &store{dir: t.TempDir()}, r); err != nil || strings.Join(r.calls, ",") != strings.Join(want, ",") {
			t.Fatal(err, r.calls)
		}
	}
}
