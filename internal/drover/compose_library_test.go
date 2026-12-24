package drover

import (
	"cmp"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/docker/compose/v5/pkg/api"
	"github.com/moby/moby/client"
)

// TestComposeLibraryFile runs Compose in process against the real daemon from
// a file in the stacks checkout. DROVER_TEST_IMAGE names a local image with sh
// and sleep; the test skips without the daemon or that image.
func TestComposeLibraryFile(t *testing.T) {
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

	state := t.TempDir()
	project := fmt.Sprintf("drovertest%d", time.Now().UnixNano())
	dir := filepath.Join(state, stacksName, project)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "compose.yml")
	compose := fmt.Sprintf(`services:
  app:
    image: %s
    command: ["sh", "-c", "trap 'exit 0' TERM; sleep 300 & wait"]
    environment: {FROM_DOTENV: "${FROM_DOTENV}", FROM_PROCESS: "${DROVER_TEST_PROCESS:-unset}"}
`, image)
	if err := os.WriteFile(file, []byte(compose), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".env"), []byte("FROM_DOTENV=yes\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DROVER_TEST_PROCESS", "leaked")
	hash, err := stackHash(file)
	if err != nil {
		t.Fatal(err)
	}
	n := localCtx()
	n.dir = state
	run := func(action string) error {
		_, err := runCompose(n, composeParams{Project: project, Action: action, File: file, Hash: hash, Wait: 60, Pull: "never"})
		return err
	}
	t.Cleanup(func() { run("down") })

	for _, action := range []string{"config", "up"} {
		if err := run(action); err != nil {
			t.Fatal(action, err)
		}
	}
	list, err := c.ContainerList(ctx, client.ContainerListOptions{All: true, Filters: make(client.Filters).Add("label", api.ProjectLabel+"="+project)})
	if err != nil || len(list.Items) != 1 {
		t.Fatal("containers", list.Items, err)
	}
	inspect, err := c.ContainerInspect(ctx, list.Items[0].ID, client.ContainerInspectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	ctr := inspect.Container
	if !ctr.State.Running || !slices.Contains(ctr.Config.Env, "FROM_DOTENV=yes") || !slices.Contains(ctr.Config.Env, "FROM_PROCESS=unset") {
		t.Fatal("unexpected environment or not running", ctr.State.Running, ctr.Config.Env)
	}
	labels := ctr.Config.Labels
	if labels[api.ServiceLabel] != "app" || labels[api.VersionLabel] != api.ComposeVersion || labels[api.ConfigFilesLabel] != file || labels[api.WorkingDirLabel] != dir {
		t.Fatal("unexpected labels", labels)
	}
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	for _, action := range []string{"stop", "down"} {
		if err := run(action); err != nil {
			t.Fatal(action, err)
		}
	}
	if list, err = c.ContainerList(ctx, client.ContainerListOptions{All: true, Filters: make(client.Filters).Add("label", api.ProjectLabel+"="+project)}); err != nil || len(list.Items) != 0 {
		t.Fatal("down left containers", list.Items, err)
	}
}
