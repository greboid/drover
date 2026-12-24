package drover

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCheckCommand(t *testing.T) {
	t.Setenv("DROVER_STATE_DIR", "/var/drover")
	const bound = `x-drover:
  placement: {mode: global, nodes: [n1]}
  state: {type: local, migration: offline, host_directories: [".."]}
services:
  app: {image: test, volumes: ["/var/drover/stacks:/stacks"]}
`
	const secret = `x-drover:
  placement: {mode: singleton, nodes: [n1]}
  state: {type: local, migration: offline, host_files: [app.conf]}
services:
  app:
    image: test
    runtime: runcage
    volumes: ["./app.conf:/app.conf"]
    secrets: [{source: app, target: /run/sops/secrets.yaml}]
secrets:
  app: {file: ./secrets.sops.yaml}
`
	for _, tc := range []struct {
		name  string
		files map[string]string
		args  []string
		err   string
		out   []string
	}{
		{name: "good", files: map[string]string{"git/compose.yml": example, "other/compose.yml": "services: {}\n"}, out: []string{"git/compose.yml: ok, git singleton on srv-a, srv-b", "other/compose.yml: skipped"}},
		{name: "node path", files: map[string]string{"adze/compose.yml": bound}, out: []string{"adze/compose.yml: ok"}},
		{name: "start problems warn", files: map[string]string{"web/compose.yml": secret}, out: []string{"web/compose.yml: ok", "has no keys yet", "host file app.conf is not a file"}},
		{name: "plaintext secrets", files: map[string]string{"web/compose.yml": secret, "web/secrets.sops.yaml": "password: hunter2\n"}, err: "1 of 1 stacks would not register", out: []string{"web/compose.yml: failed"}},
		{name: "bad key", files: map[string]string{"git/compose.yml": example, "bad/compose.yml": strings.Replace(example, "mode:", "mood:", 1)}, err: "1 of 2", out: []string{"bad/compose.yml: failed", "mood", "git/compose.yml: ok"}},
		{name: "duplicate", files: map[string]string{"a/compose.yml": "name: git\n" + example, "b/compose.yml": "name: git\n" + example}, err: "1 of 2", out: []string{"b/compose.yml: failed: project git is already defined in a/compose.yml"}},
		{name: "one file", files: map[string]string{"git/compose.yml": example, "bad/compose.yml": "x-drover: {}\n"}, args: []string{"git/compose.yml"}, out: []string{"git/compose.yml: ok"}},
		{name: "unmanaged file", files: map[string]string{"git/compose.yml": "services: {}\n"}, args: []string{"git/compose.yml"}, err: "1 of 1", out: []string{"missing top-level x-drover"}},
		{name: "nothing", err: "no managed Compose files"},
		{name: "two paths", args: []string{"a", "b"}, err: "Usage: drover"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.Mkdir(filepath.Join(dir, ".git"), 0o700); err != nil {
				t.Fatal(err)
			}
			for name, body := range tc.files {
				path := filepath.Join(dir, name)
				if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			t.Chdir(dir)
			var out bytes.Buffer
			err := checkCommand(tc.args, &out)
			if tc.err == "" && err != nil || tc.err != "" && (err == nil || !strings.Contains(err.Error(), tc.err)) {
				t.Fatalf("error %v\n%s", err, out.String())
			}
			for _, want := range tc.out {
				if !strings.Contains(out.String(), want) {
					t.Errorf("no %q in\n%s", want, out.String())
				}
			}
			if strings.Contains(out.String(), "hunter2") {
				t.Error("printed a secret")
			}
			if checkRoot != "" {
				t.Error("left the checkout replaced")
			}
		})
	}
}
