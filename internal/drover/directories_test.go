package drover

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestHostDirectoryBind(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "adze", "compose.yml")
	if err := os.Mkdir(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	const raw = `x-drover:
  placement: {mode: singleton, nodes: [abu, n1]}
  state: {type: local, migration: offline, host_directories: ["../work"]}
services:
  updater:
    image: test/updater
    volumes: ["../work:/work:ro", "/var/run/docker.sock:/var/run/docker.sock"]
`
	if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	s, _, err := importFile(path, "abu")
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(root, "work")
	if dirs, err := s.allBinds(); err != nil || !slices.Equal(dirs, []string{want}) {
		t.Fatal(dirs, err)
	}
	t.Setenv("DROVER_LOCAL_NODE", "n1")
	for _, action := range []string{"config", "up"} {
		err := compose("n1", s, composeAction{Name: action, Wait: 1, Pull: "never"})
		if err == nil || !strings.Contains(err.Error(), "expected provisioned directory "+want) {
			t.Fatal(err)
		}
	}
	if _, err := os.Stat(want); !os.IsNotExist(err) {
		t.Fatal("created missing directory")
	}
	s.Meta.State.HostDirectories = nil
	if _, err = s.project(); err == nil {
		t.Fatal("accepted undeclared directory")
	}
}
