package drover

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/charmbracelet/x/ansi"

	"g5d.dev/drover/internal"
)

type fakeContainer struct {
	id, service, image, state, status, health string
	job                                       bool
}

type deployEngine struct {
	mu         sync.Mutex
	containers []fakeContainer
	// tags maps references to image IDs.
	tags map[string]string
}

func (e *deployEngine) set(cs ...fakeContainer) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.containers = cs
}

func (e *deployEngine) tag(ref, id string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.tags[ref] = id
}

func (e *deployEngine) serve(w http.ResponseWriter, r *http.Request, path string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if path == "/containers/json" {
		items := []map[string]any{}
		for i, c := range e.containers {
			labels := map[string]string{"com.docker.compose.project": "git", "com.docker.compose.service": c.service}
			if c.job {
				labels[engineJobLabel] = "1"
			}
			items = append(items, map[string]any{"Id": c.id, "Image": "reg/app:1", "ImageID": c.image, "State": c.state, "Status": c.status, "Created": 1000 + i, "Labels": labels, "Health": map[string]any{"Status": c.health}})
		}
		replyJSON(w, items)
		return
	}
	if ref, ok := strings.CutPrefix(path, "/images/"); ok {
		ref = strings.TrimSuffix(ref, "/json")
		id := e.tags[ref]
		if strings.HasPrefix(ref, "sha256:") {
			id = ref
		}
		if id == "" {
			replyError(w, http.StatusNotFound, "no such image")
			return
		}
		replyJSON(w, map[string]any{"Id": id, "RepoDigests": []string{"other/app@sha256:other", "reg/app@" + strings.Replace(id, "id", "digest", 1)}})
		return
	}
	unexpected(w, r)
}

func running(id, image, health string) fakeContainer {
	return fakeContainer{id: id, service: "db", image: "sha256:id-" + image, state: "running", status: "Up", health: health}
}

func deployTest(t *testing.T) (*deployEngine, *daemon, Stack) {
	t.Helper()
	t.Setenv("DROVER_LOCAL_NODE", "a")
	s := checkedOut(t, registered())
	e := &deployEngine{tags: map[string]string{}}
	fakeDocker(t, e.serve)
	if err := (&store{dir: stateDir()}).save(database{"git": s}); err != nil {
		t.Fatal(err)
	}
	d := newDaemon(stateDir(), nil, nil)
	d.name = "a"
	return e, d, s
}

func deployments(t *testing.T) []deployment {
	t.Helper()
	out, err := opDeployments(localCtx(), nameParams{"git"})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestObserveDeployments(t *testing.T) {
	e, d, s := deployTest(t)
	e.set(running("c1", "one", "healthy"))
	d.observeDeployments()
	if got := deployments(t); len(got) != 0 {
		t.Fatalf("first observation recorded %+v", got)
	}

	e.tag(rollbackRef("git", "reg/app:1"), "sha256:id-one")
	e.set(running("c2", "two", "starting"), fakeContainer{id: "j1", service: "job", image: "sha256:id-j", state: "exited", status: "Exited (1)", job: true})
	lock, err := lockStack(t.Context(), filepath.Dir(s.File.Path))
	if err != nil {
		t.Fatal(err)
	}
	d.observeDeployments()
	if got := deployments(t); len(got) != 0 {
		t.Fatalf("recorded during an update: %+v", got)
	}
	lock.Close()
	d.observeDeployments()
	got := deployments(t)
	want := imageChange{Service: "db", Image: "reg/app:1", Previous: "sha256:digest-one", Current: "sha256:digest-two", State: "starting"}
	if len(got) != 1 || got[0].Trigger != triggerAdze || len(got[0].Changes) != 1 || got[0].Changes[0] != want || got[0].Time.Unix() != 1000 {
		t.Fatalf("adze update %+v", got)
	}

	e.set(running("c2", "two", "unhealthy"))
	d.observeDeployments()
	if got = deployments(t); len(got) != 1 || got[0].Outcome() != "unhealthy" {
		t.Fatalf("health not settled: %+v", got)
	}
	// Later changes in health are not the deployment's outcome.
	e.set(running("c2", "two", "healthy"))
	d.observeDeployments()
	if got = deployments(t); got[0].Outcome() != "unhealthy" {
		t.Fatalf("settled twice: %+v", got)
	}

	// The image kept for rollback is not the one replaced.
	e.set(running("c3", "three", "healthy"))
	d.observeDeployments()
	if got = deployments(t); len(got) != 2 || got[0].Trigger != triggerExternal {
		t.Fatalf("external update %+v", got)
	}
	// Removing containers is not a deployment.
	e.set()
	d.observeDeployments()
	if got = deployments(t); len(got) != 2 {
		t.Fatalf("down recorded: %+v", got)
	}
}

func TestDroverDeployments(t *testing.T) {
	e, _, s := deployTest(t)
	var after []fakeContainer
	var fail error
	recordCompose(t, func(n nodeCtx, p composeParams) error {
		if after != nil {
			e.set(after...)
		}
		return fail
	})
	deploy := func(cs ...fakeContainer) {
		t.Helper()
		after = cs
		defer triggeredBy([]string{"stack", "git", "update", "--wait-timeout", "1m"}, "b")()
		if err := (remote{}).start(s, time.Minute); !errors.Is(err, fail) && (err == nil) != (fail == nil) {
			t.Fatal(err)
		}
	}
	deploy(running("c1", "one", "healthy"))
	got := deployments(t)
	if len(got) != 1 || got[0].Trigger != "stack git update" || got[0].By != "b" || got[0].Changes[0].Previous != "" || got[0].Changes[0].Current != "sha256:digest-one" || got[0].Outcome() != "healthy" {
		t.Fatalf("first deployment %+v", got)
	}
	deploy()
	if got = deployments(t); len(got) != 1 {
		t.Fatalf("unchanged up recorded: %+v", got)
	}

	fail = errors.New("container unhealthy")
	deploy(running("c2", "two", "unhealthy"))
	deploy()
	deploy()
	if got = deployments(t); len(got) != 2 || got[0].Attempts != 3 || got[0].Outcome() != "failed" || got[0].Changes[0].Previous != "sha256:digest-one" || !strings.Contains(got[0].Failure(), "container unhealthy (3 attempts") {
		t.Fatalf("failures %+v", got)
	}
	fail = nil
	deploy()
	if got = deployments(t); len(got) != 3 || got[0].Error != "" || len(got[0].Changes) != 0 || got[0].Outcome() != "completed" {
		t.Fatalf("recovery %+v", got)
	}

	// Adze updated it since the last check.
	e.tag(rollbackRef("git", "reg/app:1"), "sha256:id-two")
	e.set(running("c3", "three", "healthy"))
	other := running("c5", "four", "healthy")
	other.service = "web"
	deploy(other)
	got = deployments(t)
	if len(got) != 5 || got[1].Trigger != triggerAdze || len(got[0].Changes) != 2 || got[0].Changes[0].Service != "web" || got[0].Changes[1].State != "removed" || got[0].Changes[1].Previous != "sha256:digest-three" {
		t.Fatalf("after adze %+v", got)
	}

	if err := renameDeployments(localCtx(), "git", "forge"); err != nil {
		t.Fatal(err)
	}
	if moved, err := opDeployments(localCtx(), nameParams{"forge"}); err != nil || len(moved) != 5 {
		t.Fatal(moved, err)
	}
	if _, err := opDeployments(localCtx(), nameParams{"../state"}); err == nil {
		t.Fatal("accepted a path")
	}
}

func TestDeploymentLimit(t *testing.T) {
	n := nodeCtx{ctx: t.Context(), dir: t.TempDir()}
	var l deploymentLog
	for i := range deploymentLimit + 5 {
		l.add(deployment{Time: time.Unix(int64(i), 0), Changes: []imageChange{{Service: "db"}}})
	}
	if err := l.save(n, "git"); err != nil {
		t.Fatal(err)
	}
	got, _, err := readDeployments(n, "git")
	if err != nil || len(got.Deployments) != deploymentLimit || got.Deployments[0].Time.Unix() != deploymentLimit+4 {
		t.Fatal(len(got.Deployments), err)
	}
}

func TestCommitOf(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git unavailable")
	}
	dir := t.TempDir()
	write := func(name, content string) string {
		file := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return file
	}
	file := write("git/compose.yml", "one")
	if _, err := commitOf(t.Context(), dir, file); !errors.Is(err, errNoCheckout) {
		t.Fatal(err)
	}
	commit := func(message string) {
		gitOK(t, "-C", dir, "add", ".")
		gitOK(t, "-C", dir, "commit", "-q", "-m", message)
	}
	gitOK(t, "init", "-q", "-b", "main", dir)
	commit("add git")
	gitOK(t, "-C", dir, "checkout", "-q", "-b", "side")
	write("git/.env", "A=1")
	commit("set A\n\nbody")
	gitOK(t, "-C", dir, "checkout", "-q", "main")
	write("other/compose.yml", "x")
	commit("add other")
	gitOK(t, "-C", dir, "merge", "-q", "--no-ff", "-m", "merge side", "side")
	want, err := exec.Command("git", "-C", dir, "log", "-1", "--format=%H", "--", "git").Output()
	if err != nil {
		t.Fatal(err)
	}
	c, err := commitOf(t.Context(), dir, file)
	if err != nil || c.Subject != "set A" || c.Hash != strings.TrimSpace(string(want)) || c.Modified {
		t.Fatalf("%+v %v, want %s", c, err, want)
	}
	write("git/compose.yml", "two")
	if c, err = commitOf(t.Context(), dir, file); err != nil || !c.Modified {
		t.Fatalf("%+v %v", c, err)
	}
}

func TestHistoryAcrossNodes(t *testing.T) {
	t.Setenv("DROVER_LOCAL_NODE", "a")
	dirs := map[string]string{"a": t.TempDir(), "b": t.TempDir()}
	t.Setenv("DROVER_STATE_DIR", dirs["a"])
	for i, node := range []string{"a", "b"} {
		l := deploymentLog{Deployments: []deployment{{Time: time.Unix(int64(100*i), 0), Trigger: "refresh", By: "daemon", Took: 3 * time.Second,
			Commit: &stackCommit{Hash: "0123456789", Subject: "bump\x1b[31m"}, Error: "boom\nmore",
			Changes: []imageChange{{Service: "db", Image: "reg/app:1", Previous: "sha256:0123456789abcdef", Current: "sha256:fedcba9876543210", State: "unhealthy"}}}}}
		if err := l.save(nodeCtx{dir: dirs[node]}, "git"); err != nil {
			t.Fatal(err)
		}
	}
	startNode(t, "b", dirs["b"], nil)
	previous := nodeHealth
	nodeHealth = func(context.Context, internal.DiscoveryConfig) (func(string) string, error) {
		return func(node string) string {
			if node == "c" {
				return "offline"
			}
			return ""
		}, nil
	}
	t.Cleanup(func() { nodeHealth = previous })
	// b no longer runs the stack, but did.
	s := registered()
	s.Meta.Placement.Nodes = []string{"a"}
	st := &store{dir: dirs["a"]}
	st.state.Coordinators = []string{"a", "b", "c"}
	if err := st.save(database{"git": s}); err != nil {
		t.Fatal(err)
	}
	d := newDaemon(dirs["a"], nil, nil)
	get := func(args ...string) deploymentsReport {
		t.Helper()
		var col collector
		if err := d.run(append(historyArgs("git"), args...), "a", &col); err != nil {
			t.Fatal(err)
		}
		i := slices.IndexFunc(col, func(m message) bool { return m.Kind == msgDeployments })
		if i < 0 {
			t.Fatal("no report")
		}
		var r deploymentsReport
		if err := json.Unmarshal(col[i].Data, &r); err != nil {
			t.Fatal(err)
		}
		return r
	}
	r := get()
	if len(r.Deployments) != 2 || r.Deployments[0].Node != "b" || r.Deployments[1].Node != "a" || r.Errors["c"] != "offline" {
		t.Fatalf("%+v", r)
	}
	var b strings.Builder
	renderDeployments(&b, r)
	if strings.Contains(b.String(), "bump\x1b[31m") {
		t.Error("control sequence kept")
	}
	out := ansi.Strip(b.String())
	for _, want := range []string{"b  refresh by daemon  failed  (3s)", "commit 0123456 bump", "sha256:0123456789ab -> sha256:fedcba987654", "unhealthy", "  boom\n  more", "c: offline"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in\n%s", want, out)
		}
	}
	if r = get("--node", "A"); len(r.Deployments) != 1 || len(r.Errors) != 0 {
		t.Fatalf("node selection %+v", r)
	}
	if err := d.run(append(historyArgs("git"), "--node", "x"), "a", &collector{}); err == nil {
		t.Fatal("accepted an unknown node")
	}
}
