package drover

import (
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
)

var apiVersionPrefix = regexp.MustCompile(`^/v[0-9.]+`)

// dockerAPI answers a Docker API request; path has no version prefix.
type dockerAPI func(w http.ResponseWriter, r *http.Request, path string)

// serveDocker serves api on a new socket and returns its path.
func serveDocker(t *testing.T, api dockerAPI) string {
	t.Helper()
	// Socket paths are limited to about 100 bytes, which t.TempDir can exceed.
	dir, err := os.MkdirTemp("", "dk")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	sock := filepath.Join(dir, "docker.sock")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := apiVersionPrefix.ReplaceAllString(r.URL.Path, "")
		if path == "/_ping" {
			w.Header().Set("Api-Version", "1.52")
			w.Write([]byte("OK"))
			return
		}
		api(w, r, path)
	})}
	go srv.Serve(l)
	t.Cleanup(func() { srv.Close() })
	return sock
}

// fakeDocker serves api as the local daemon and isolates the Docker config.
func fakeDocker(t *testing.T, api dockerAPI) string {
	t.Helper()
	t.Setenv("DOCKER_CONFIG", t.TempDir())
	sock := serveDocker(t, api)
	previous := dockerSocket
	dockerSocket = sock
	t.Cleanup(func() { dockerSocket = previous })
	return sock
}

func replyJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

func replyError(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(map[string]string{"message": message})
}

func unexpected(w http.ResponseWriter, r *http.Request) {
	replyError(w, http.StatusInternalServerError, "unexpected request "+r.Method+" "+r.URL.Path)
}

func recordCompose(t *testing.T, f func(nodeCtx, composeParams) error) {
	t.Helper()
	previous := composeRun
	composeRun = f
	t.Cleanup(func() { composeRun = previous })
}

func TestContainerFieldsFormat(t *testing.T) {
	const id = "0123456789abcdef0123456789abcdef"
	fakeDocker(t, func(w http.ResponseWriter, r *http.Request, path string) {
		switch path {
		case "/containers/json":
			if got := r.URL.Query().Get("all"); got != "1" {
				replyError(w, http.StatusBadRequest, "not all containers: "+got)
				return
			}
			replyJSON(w, []map[string]any{{"Id": id, "Labels": map[string]string{"com.docker.compose.project": "git"}}, {"Id": "other"}})
		case "/containers/" + id + "/json":
			replyJSON(w, map[string]any{
				"Id":     id,
				"Image":  "sha256:img",
				"State":  map[string]any{"Running": false, "OOMKilled": true, "ExitCode": 137, "FinishedAt": "2026-11-20T10:00:00Z"},
				"Config": map[string]any{"Labels": map[string]string{"com.docker.compose.service": "db"}},
				"Mounts": []map[string]any{{"Type": "volume", "Name": "git_db", "Source": "/v", "Destination": "/data"}},
			})
		default:
			unexpected(w, r)
		}
	})
	n := localCtx()
	if projects, err := opProjects(n, none{}); err != nil || len(projects) != 1 || projects[0] != "git" {
		t.Fatal(projects, err)
	}
	ids, err := opProjectContainers(n, nameParams{"git"})
	if err != nil || len(ids) != 2 || ids[0] != id[:12] {
		t.Fatal(ids, err)
	}
	for field, want := range map[string]string{
		"service": "db",
		"image":   "sha256:img",
		"state":   "false true 137|db|2026-11-20T10:00:00Z",
	} {
		if got, err := opContainerInspect(n, containerParams{ID: id, Field: field}); err != nil || got != want {
			t.Errorf("%s: %q, %v", field, got, err)
		}
	}
	raw, err := opContainerInspect(n, containerParams{ID: id, Field: "mounts"})
	var mounts []containerMount
	if err != nil || json.Unmarshal([]byte(raw), &mounts) != nil || len(mounts) != 1 || mounts[0].Name != "git_db" || mounts[0].Destination != "/data" {
		t.Fatal(raw, err)
	}
	if _, err := opContainerInspect(n, containerParams{ID: id, Field: "other"}); err == nil {
		t.Fatal("accepted unknown field")
	}
}

func TestComposeModuleVersion(t *testing.T) {
	if api := composeModuleVersion(nil, false); api != "" {
		t.Fatal(api)
	}
	if v, err := opComposeVersion(localCtx(), none{}); err != nil || v == "" || v[0] == 'v' {
		t.Fatalf("%q, %v", v, err)
	}
}

func TestComposeConfigMatchesCLI(t *testing.T) {
	if err := exec.Command("docker", "compose", "version").Run(); err != nil {
		t.Skip("Compose CLI unavailable")
	}
	dir := filepath.Join(t.TempDir(), "app")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	const compose = `services:
  web:
    image: example/web:${DROVER_TEST_TAG}
    command: ["sh", "-c", "echo $$HOME"]
    env_file: [web.env]
    volumes: ["./data:/data", "cache:/cache"]
    profiles: [extra]
  db:
    image: example/db
    environment: {PASSWORD: "a$$b"}
volumes:
  cache:
`
	for name, body := range map[string]string{"compose.yml": compose, "web.env": "FROM_FILE=yes\n", ".env": "DROVER_TEST_TAG=1.2\n"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	file := filepath.Join(dir, "compose.yml")
	want, err := exec.Command("docker", "compose", "--profile", "*", "-f", file, "config", "--format", "json").Output()
	if err != nil {
		t.Fatal(err)
	}
	got, err := composeConfig(file)
	if err != nil {
		t.Fatal(err)
	}
	var a, b any
	if json.Unmarshal(got, &a) != nil || json.Unmarshal(want, &b) != nil || !reflect.DeepEqual(a, b) {
		t.Fatalf("library config differs from the CLI\nlibrary: %s\ncli: %s", got, want)
	}
	if err := os.WriteFile(file, []byte(strings.Replace(compose, "DROVER_TEST_TAG", "DROVER_TEST_UNSET", 1)), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := composeConfig(file); !errors.Is(err, errUnsetVariable) {
		t.Fatal("accepted an unset variable", err)
	}
	if err := os.WriteFile(file, []byte(strings.Replace(compose, "${DROVER_TEST_TAG}", "${DROVER_TEST_UNSET:-1}", 1)), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := composeConfig(file); err != nil {
		t.Fatal("rejected a defaulted variable", err)
	}
}

func TestDockerHost(t *testing.T) {
	if got := (nodeCtx{}).dockerHost(); got != "unix://"+dockerSocket {
		t.Errorf("default = %q", got)
	}
	t.Setenv("DOCKER_HOST", "unix:///run/user/1000/docker.sock")
	if got := (nodeCtx{}).dockerHost(); got != "unix:///run/user/1000/docker.sock" {
		t.Errorf("DOCKER_HOST = %q", got)
	}
	if got := (nodeCtx{docker: "/tmp/d.sock"}).dockerHost(); got != "unix:///tmp/d.sock" {
		t.Errorf("override = %q", got)
	}
}

func TestComposeService(t *testing.T) {
	var got []composeParams
	recordCompose(t, func(_ nodeCtx, p composeParams) error {
		got = append(got, p)
		return nil
	})
	n := localCtx()
	for _, p := range []composeParams{
		{Project: "git", Action: "restart"},
		{Project: "git", Action: "stop", Services: []string{"db"}},
	} {
		if _, err := opComposeService(n, p); err != nil {
			t.Fatal(err)
		}
	}
	if len(got) != 2 || got[1].Action != "stop" || !slices.Equal(got[1].Services, []string{"db"}) {
		t.Fatalf("ran %+v", got)
	}
	for _, p := range []composeParams{
		{Project: "git", Action: "up"},
		{Project: "git", Action: "down"},
		{Project: "git", Action: "start", Services: []string{"-x"}},
		{Project: "Bad", Action: "start"},
	} {
		if _, err := opComposeService(n, p); err == nil {
			t.Errorf("accepted %+v", p)
		}
	}
	for _, p := range []composeParams{
		{Project: "git", Action: "restart"},
		{Project: "git", Action: "stop", Services: []string{"db"}},
	} {
		if _, err := opCompose(n, p); err == nil {
			t.Errorf("compose.v2 accepted %+v", p)
		}
	}
	if len(got) != 2 {
		t.Fatalf("ran %+v", got)
	}
}

func TestComposeConfigJobsOnly(t *testing.T) {
	file := filepath.Join(t.TempDir(), "compose.yml")
	compose := `name: cleanup
jobs:
  prune:
    image: tool
    triggers:
      schedule:
        - cron: "0 3 * * *"
`
	if err := os.WriteFile(file, []byte(compose), 0600); err != nil {
		t.Fatal(err)
	}
	b, err := composeConfig(file)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := (Stack{Config: b}).project(); err != nil {
		t.Fatal(err)
	}
}
