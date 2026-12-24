package drover

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"

	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"g5d.dev/drover/internal"
)

// Exercise the native sender and receiver. Each node serves from
// this machine, while the Docker shim models two independent volume namespaces.
func TestColdVolumeTransfer(t *testing.T) {
	for _, local := range []string{"", "a", "b"} {
		t.Run("local-"+local, func(t *testing.T) { testVolumeRoute(t, local) })
	}
}
func testVolumeRoute(t *testing.T, local string) {
	t.Setenv("DROVER_LOCAL_NODE", local)
	root := t.TempDir()
	write := func(path, data string, mode os.FileMode) {
		t.Helper()
		if e := os.WriteFile(filepath.Join(root, path), []byte(data), mode); e != nil {
			t.Fatal(e)
		}
	}
	// Each node's daemon keeps its volume in <host>.json.
	sockets := map[string]string{}
	for _, h := range []string{"a", "b"} {
		sockets[h] = serveDocker(t, func(w http.ResponseWriter, r *http.Request, path string) {
			switch {
			case path == "/containers/json":
				replyJSON(w, []any{})
			case path == "/volumes/create" && r.Method == http.MethodPost:
				body, _ := io.ReadAll(r.Body)
				os.WriteFile(filepath.Join(root, "create.json"), body, 0600)
				if _, e := os.Stat(filepath.Join(root, h+".json")); os.IsNotExist(e) {
					tmpl, _ := os.ReadFile(filepath.Join(root, "template.json"))
					os.WriteFile(filepath.Join(root, h+".json"), tmpl, 0600)
				}
				replyJSON(w, map[string]string{"Name": "git_data"})
			case strings.HasPrefix(path, "/volumes/"):
				var vols []volumeInfo
				raw, e := os.ReadFile(filepath.Join(root, h+".json"))
				if e != nil || json.Unmarshal(raw, &vols) != nil || len(vols) != 1 || "/volumes/"+vols[0].Name != path {
					replyError(w, http.StatusNotFound, "no such volume")
					return
				}
				replyJSON(w, vols[0])
			default:
				unexpected(w, r)
			}
		})
	}
	t.Setenv("DOCKER_CONFIG", t.TempDir())
	previousSocket := dockerSocket
	dockerSocket = cmp.Or(sockets[local], dockerSocket)
	t.Cleanup(func() { dockerSocket = previousSocket })
	write("a.id", "source\n", 0600)
	write("b.id", "destination", 0600)
	previous := machineIDFile
	machineIDFile = filepath.Join(root, local+".id")
	t.Cleanup(func() { machineIDFile = previous })
	// The local node also serves, as its daemon would, so the source can push to it.
	for _, h := range []string{"a", "b"} {
		id := filepath.Join(root, h+".id")
		startNode(t, h, t.TempDir(), func(d *daemon) { d.machineIDFile = id; d.docker = sockets[h] })
	}
	if err := checkRoute("a", "b"); err != nil {
		t.Fatal(err)
	}
	if err := checkRoute("a", "a"); err == nil {
		t.Fatal("accepted same machine")
	}
	src := filepath.Join(root, "src")
	dst := filepath.Join(root, "dst")
	for _, dir := range []string{src, dst} {
		if e := os.Mkdir(dir, 0700); e != nil {
			t.Fatal(e)
		}
	}
	write("src/repository", "draft", 0600)
	s := registered()
	s.Config = json.RawMessage(`{"name":"git","services":{"app":{"image":"app","volumes":[{"type":"volume","source":"data","target":"/data"}]}},"volumes":{"data":{"name":"git_data"}}}`)
	s.Move = &Migration{From: "a", To: "b", ID: "123", Phase: "copy"}
	v := volumeInfo{Name: "git_data", Driver: "local", Mountpoint: src, Labels: map[string]string{"com.docker.compose.project": "git", "com.docker.compose.volume": "data", "com.docker.compose.version": "2.40", "com.docker.compose.config-hash": "hash"}}
	volume := func(file string) {
		data, e := json.Marshal([]volumeInfo{v})
		if e != nil {
			t.Fatal(e)
		}
		write(file, string(data), 0600)
	}
	volume("a.json")
	v.Mountpoint = dst
	v.Labels["drover.transaction"] = "123"
	volume("template.json")
	write("src/stale", "removed before shutdown", 0600)
	if e := (remote{}).presync(s); e != nil {
		t.Fatal(e)
	}
	b, e := os.ReadFile(filepath.Join(dst, "stale"))
	if e != nil || string(b) != "removed before shutdown" {
		t.Fatal("live copy failed", e)
	}
	if e = os.Remove(filepath.Join(src, "stale")); e != nil {
		t.Fatal(e)
	}
	write("src/repository", "commit", 0600)
	if e := (remote{}).sync(s); e != nil {
		t.Fatal(e)
	}
	b, e = os.ReadFile(filepath.Join(dst, "repository"))
	if e != nil || string(b) != "commit" {
		t.Fatal("copy failed", e)
	}
	if _, e = os.Stat(filepath.Join(dst, "stale")); !os.IsNotExist(e) {
		t.Fatal("cold copy kept deleted file", e)
	}
	var created struct {
		Name, Driver string
		Labels       map[string]string
	}
	raw, e := os.ReadFile(filepath.Join(root, "create.json"))
	if e != nil || json.Unmarshal(raw, &created) != nil || created.Name != "git_data" || created.Driver != "local" || created.Labels["com.docker.compose.config-hash"] != "hash" || created.Labels["drover.transaction"] != "123" {
		t.Fatal("unexpected volume creation", string(raw), e)
	}
	if e := (remote{}).sync(s); e != nil {
		t.Fatal("retry", e)
	}
	v.Labels["drover.transaction"] = "different"
	volume("b.json")
	write("dst/repository", "independent data", 0600)
	if e := (remote{}).sync(s); e == nil {
		t.Fatal("accepted unrelated destination volume")
	}
	b, e = os.ReadFile(filepath.Join(dst, "repository"))
	if e != nil || string(b) != "independent data" {
		t.Fatal("overwrote unrelated volume", e)
	}
}

func TestAutomaticLocalRouting(t *testing.T) {
	host, err := os.Hostname()
	if err != nil || host == "" {
		t.Fatal("test requires a hostname", err)
	}
	t.Setenv("DROVER_LOCAL_NODE", "")
	dir := t.TempDir()
	if kind, err := call[string](host, "path.kind", pathParams{dir}); err != nil || kind != "dir" {
		t.Fatalf("local route: %q, %v", kind, err)
	}
	peer := host + "-peer"
	if _, err := call[string](peer, "path.kind", pathParams{dir}); err == nil {
		t.Fatal("unreachable peer executed locally")
	}
	t.Setenv("DROVER_LOCAL_NODE", peer)
	if localNode(host) || !localNode(peer) {
		t.Fatal("explicit alias must take precedence")
	}
}

func TestComposeWaitsForProjectLock(t *testing.T) {
	ran := false
	recordCompose(t, func(nodeCtx, composeParams) error {
		ran = true
		return nil
	})
	state := t.TempDir()
	dir := filepath.Join(state, stacksName, "git")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	// Other tools running Compose for the stack flock its directory.
	held, err := os.Open(dir)
	if err == nil {
		err = internal.TryLock(held)
	}
	if err != nil {
		t.Fatal(err)
	}
	p := composeParams{Project: "git", Action: "stop", File: filepath.Join(dir, "compose.yml")}
	n := localCtx()
	n.dir = state
	// Fake clock: the deadline elapses without real waiting.
	synctest.Test(t, func(t *testing.T) {
		n := n
		ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
		defer cancel()
		n.ctx = ctx
		if _, err := runCompose(n, p); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatal("ran without the project lock", err)
		}
	})
	if ran {
		t.Fatal("Compose ran while the lock was held")
	}
	held.Close()
	if _, err := runCompose(n, p); err != nil {
		t.Fatal(err)
	}
	if !ran {
		t.Fatal("Compose did not run")
	}
}
