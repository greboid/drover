package drover

import (
	"cmp"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/docker/compose/v5/pkg/api"
	"github.com/moby/moby/client"
)

func contains(err error, text string) bool { return strings.Contains(err.Error(), text) }

func rewrite(t *testing.T, path, old, new string) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err == nil {
		err = os.WriteFile(path, []byte(strings.Replace(string(raw), old, new, 1)), 0600)
	}
	if err != nil {
		t.Fatal(err)
	}
}

func TestBoundFiles(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git unavailable")
	}
	s := checkedOut(t, registered())
	dir := filepath.Dir(s.File.Path)
	stacks := filepath.Dir(dir)
	rewrite(t, s.File.Path, "migration: offline", `migration: offline, host_files: [app.conf, local.conf], host_directories: [conf]`)
	rewrite(t, s.File.Path, "volumes: [data:/data]", `volumes: [data:/data, "./app.conf:/app.conf:ro", "./local.conf:/local.conf", "./conf:/conf"]`)
	conf := filepath.Join(dir, "app.conf")
	if err := os.Mkdir(filepath.Join(dir, "conf"), 0700); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"app.conf", "local.conf", "conf/x"} {
		if err := os.WriteFile(filepath.Join(dir, f), []byte("one"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	load := func() Stack {
		t.Helper()
		s, _, err := importFile(s.File.Path, "srv-a")
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	if got := load(); got.Files != nil {
		t.Fatal("files without a repository", got.Files)
	}
	gitRun(t, stacks, "init", "-q")
	gitRun(t, stacks, "add", "git/compose.yml", "git/app.conf", "git/conf")
	before := load()
	// Only the tracked file is part of the registration.
	if len(before.Files) != 1 || before.Files[0] != (BoundFile{conf, sha256Hex([]byte("one"))}) {
		t.Fatal(before.Files)
	}
	n := nodeCtx{ctx: t.Context(), dir: stateDir()}
	check := func() error {
		_, err := opStackCheck(n, stackParams{File: before.File.Path, Hash: before.File.Hash, Files: before.Files})
		return err
	}
	if err := check(); err != nil || gitState(before) != "current" {
		t.Fatal(gitState(before), err)
	}
	if err := os.WriteFile(conf, []byte("two"), 0600); err != nil {
		t.Fatal(err)
	}
	if sameRegistration(before, load()) {
		t.Fatal("a changed file kept the registration")
	}
	if err := check(); err == nil || !contains(err, "app.conf differs") || gitState(before) != "changed" {
		t.Fatal(gitState(before), err)
	}
	if _, err := opStackCheck(n, stackParams{File: before.File.Path, Hash: before.File.Hash, Files: []BoundFile{{Path: "/etc/hostname"}}}); err == nil || !contains(err, "invalid stack file") {
		t.Fatal(err)
	}
}

// TestCheckedFilesSecrets checks that a changed secrets document makes the
// checkout stale, as stack encrypt on another node does.
func TestCheckedFilesSecrets(t *testing.T) {
	s := checkedOut(t, registered())
	path := filepath.Join(filepath.Dir(s.File.Path), "secrets.sops.yaml")
	if err := os.WriteFile(path, []byte("one"), 0600); err != nil {
		t.Fatal(err)
	}
	s.Secrets = []SecretFile{{Name: "web", Path: path, Content: []byte("one")}, {Name: "missing", Path: path + ".x"}}
	n := nodeCtx{ctx: t.Context(), dir: stateDir()}
	check := func() error {
		_, err := opStackCheck(n, stackParams{File: s.File.Path, Hash: s.File.Hash, Files: s.checkedFiles()})
		return err
	}
	if got := s.checkedFiles(); len(got) != 1 || got[0] != (BoundFile{path, sha256Hex([]byte("one"))}) {
		t.Fatal(got)
	}
	if err := check(); err != nil {
		t.Fatal(err)
	}
	s.Secrets[0].Content = []byte("two")
	if err := check(); err == nil || !contains(err, "secrets.sops.yaml differs") {
		t.Fatal(err)
	}
}

// TestComposeLibraryBoundFile checks against the real daemon that only the
// service mounting a replaced file is recreated. It skips as TestComposeLibraryFile does.
func TestComposeLibraryBoundFile(t *testing.T) {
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
	if _, err := c.Ping(ctx, client.PingOptions{}); err != nil {
		t.Skip("Docker daemon unavailable: ", err)
	}
	if _, err := c.ImageInspect(ctx, image); err != nil {
		t.Skip("test image unavailable: ", err)
	}
	n := localCtx()
	n.dir = t.TempDir()
	project := fmt.Sprintf("drovertest%d", time.Now().UnixNano())
	dir := filepath.Join(n.dir, stacksName, project)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	file, conf := filepath.Join(dir, "compose.yml"), filepath.Join(dir, "app.conf")
	const service = "    image: %s\n    init: true\n    command: [sleep, '300']\n"
	body := fmt.Sprintf("services:\n  app:\n"+service+"    volumes: ['./app.conf:/app.conf:ro']\n  other:\n"+service, image, image)
	if err := os.WriteFile(file, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	hash, err := stackHash(file)
	if err != nil {
		t.Fatal(err)
	}
	run := func(action string, files ...BoundFile) {
		t.Helper()
		if _, err := runCompose(n, composeParams{Project: project, Action: action, File: file, Hash: hash, Files: files, Wait: 60, Pull: "never"}); err != nil {
			t.Fatal(action, err)
		}
	}
	t.Cleanup(func() { run("down") })
	up := func(content string) map[string]string {
		t.Helper()
		// Renamed into place, as a checkout update does.
		if err := os.WriteFile(conf+".new", []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(conf+".new", conf); err != nil {
			t.Fatal(err)
		}
		run("up", BoundFile{conf, sha256Hex([]byte(content))})
		list, err := c.ContainerList(ctx, client.ContainerListOptions{Filters: make(client.Filters).Add("label", api.ProjectLabel+"="+project)})
		if err != nil || len(list.Items) != 2 {
			t.Fatal(list.Items, err)
		}
		ids := map[string]string{}
		for _, i := range list.Items {
			ids[i.Labels[api.ServiceLabel]] = i.ID
		}
		return ids
	}
	first, same, changed := up("one"), up("one"), up("two")
	if first["app"] != same["app"] || first["app"] == changed["app"] || first["other"] != changed["other"] {
		t.Fatal(first, same, changed)
	}
}
