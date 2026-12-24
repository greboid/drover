package drover

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/compose-spec/compose-go/v2/types"
	"github.com/docker/compose/v5/pkg/api"
)

func stubCompare(t *testing.T, f func(nodeCtx, differenceParams) (stackDifference, error)) {
	previous, cache := compareStack, differences.entries
	compareStack, differences.entries = f, nil
	t.Cleanup(func() { compareStack, differences.entries = previous, cache })
}

func TestStackDifferences(t *testing.T) {
	t.Setenv("DROVER_LOCAL_NODE", "a")
	healthy := func(string) string { return "" }
	var d stackDifference
	var err error
	stubCompare(t, func(_ nodeCtx, p differenceParams) (stackDifference, error) {
		if p.Project != "git" {
			t.Errorf("compared %+v", p)
		}
		return d, err
	})
	s := registered()
	rows := func() []stackRow {
		differences.forget(localCtx(), "git")
		r := []stackRow{{Name: "git"}, {Name: "new", Unregistered: true}}
		noteDifferences(r, database{"git": s}, healthy)
		return r
	}
	if got := stackDifferences(s, healthy); got != nil || rows()[0].Notes != nil {
		t.Fatalf("a stack without changes shows %+v", got)
	}
	d.Changes = []pendingChange{
		{Kind: "service", Name: "db", Action: changeRecreate, Reasons: []string{"configuration changed", "secrets changed"}, Dependents: []string{"app"}},
		{Kind: "network", Name: "git_x", Action: changeCreate},
	}
	d.Deployed, d.Checkout = &stackCommit{Hash: "aaaaaaaaaa", Subject: "old"}, &stackCommit{Hash: "bbbbbbbbbb", Subject: "new"}
	got := stackDifferences(s, healthy)
	if len(got) != 1 || got[0].Node != "a" {
		t.Fatalf("%+v", got)
	}
	note := rows()[0].Notes
	if len(note) != 1 || !strings.Contains(renderSpans(note[0]), "create network git_x; recreate db") {
		t.Errorf("note %v", note)
	}
	var b strings.Builder
	renderDifferences(&b, got)
	for _, want := range []string{"configuration changed, secrets changed", "used by app", "network git_x", "checkout at bbbbbbb new, last deployed aaaaaaa old"} {
		if !strings.Contains(b.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, b.String())
		}
	}
	// The state already tells that a stack has no containers.
	d.Absent = true
	if n := rows()[0].Notes; n != nil {
		t.Errorf("absent stack has note %v", n)
	}
	d, err = stackDifference{}, errors.New("no such network")
	if got := stackDifferences(s, healthy); len(got) != 1 || got[0].Error != "no such network" {
		t.Errorf("failure: %+v", got)
	}
	if n := rows()[0].Notes; n != nil {
		t.Errorf("failure has note %v", n)
	}
	if got := stackDifferences(s, func(string) string { return "down" }); got != nil {
		t.Errorf("compared on an unreachable node: %+v", got)
	}
	s.Move = &Migration{From: "a", To: "b"}
	if got := stackDifferences(s, healthy); got != nil {
		t.Errorf("compared a moving stack: %+v", got)
	}
}

func TestDifferenceCache(t *testing.T) {
	var runs atomic.Int32
	block := make(chan struct{})
	stubCompare(t, func(_ nodeCtx, _ differenceParams) (stackDifference, error) {
		n := runs.Add(1)
		if n == 2 {
			<-block
		}
		return stackDifference{Changes: []pendingChange{{Name: fmt.Sprint(n)}}}, nil
	})
	n, p := localCtx(), differenceParams{Project: "git"}
	last := func() string {
		t.Helper()
		m, err := opStackDifferences(n, []differenceParams{p})
		if err != nil {
			t.Fatal(err)
		}
		if d, ok := m["git"]; ok {
			return d.Changes[0].Name
		}
		return ""
	}
	if last() != "1" || last() != "1" {
		t.Fatal("not cached")
	}
	// A stale result is served while it is replaced.
	differences.mu.Lock()
	e := differences.entry(differenceKey(n, "git"))
	e.at = time.Now().Add(-2 * differenceTTL)
	differences.mu.Unlock()
	if last() != "1" {
		t.Fatal("stale result not served")
	}
	differences.mu.Lock()
	running := e.running
	differences.mu.Unlock()
	// A comparison begun before a deployment does not describe what it left.
	differences.forget(n, "git")
	close(block)
	<-running
	if got := last(); got != "3" {
		t.Fatalf("after a deployment: %q", got)
	}
}

func TestRecordedInputsChanged(t *testing.T) {
	p := &types.Project{Services: types.Services{"app": {Name: "app", CustomLabels: map[string]string{secretsLabel: "new"}}}}
	for _, tc := range []struct {
		service string
		labels  map[string]string
		want    bool
	}{
		{"app", nil, false},
		{"app", map[string]string{secretsLabel: "new"}, false},
		{"app", map[string]string{secretsLabel: "old"}, true},
		{"app", map[string]string{secretsLabel: "new", filesLabel: "gone"}, true},
		{"removed", map[string]string{secretsLabel: "old"}, false},
	} {
		if got := recordedInputsChanged(p, []api.ContainerSummary{{Service: tc.service, Labels: tc.labels}}); (len(got) > 0) != tc.want {
			t.Errorf("%s %v: %v", tc.service, tc.labels, got)
		}
	}
}

func TestWebDifferences(t *testing.T) {
	r := stackReport{Name: "web", Differences: []stackDifference{{Node: "a", Changes: []pendingChange{{Kind: "service", Name: "app", Action: changeRecreate, Reasons: []string{"image <x> is different"}}}}, {Node: "b", Error: "offline"}}}
	render := func() string {
		out, err := renderTemplate("stack", webPage{Stack: stackDetailOf(r, "")})
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	body := render()
	for _, want := range []string{"Pending changes", "image &lt;x&gt; is different", "Cannot compare: offline"} {
		if !strings.Contains(body, want) {
			t.Errorf("page lacks %q", want)
		}
	}
	r.Differences = nil
	if strings.Contains(render(), "Pending changes") {
		t.Error("page shows changes for a stack without any")
	}
}

// TestCompareStackDocker compares a stack on a real engine. The image needs sh.
func TestCompareStackDocker(t *testing.T) {
	image := os.Getenv("DROVER_TEST_IMAGE")
	if image == "" {
		t.Skip("DROVER_TEST_IMAGE is not set")
	}
	previous := dockerSocket
	dockerSocket = "/var/run/docker.sock"
	t.Cleanup(func() { dockerSocket = previous })
	n := localCtx()
	n.ctx, n.dir = t.Context(), t.TempDir()
	project := fmt.Sprintf("drovertest%d", time.Now().UnixNano())
	dir := filepath.Join(n.dir, stacksName, "app")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	file, conf := filepath.Join(dir, "compose.yml"), filepath.Join(dir, "conf")
	write := func(path, body string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	compose := func(env, extra string) {
		t.Helper()
		write(file, fmt.Sprintf(`name: %[1]s
services:
  db:
    image: %[2]s
    entrypoint: [sh, -c, "sleep 600"]
    stop_signal: SIGKILL
    environment: {A: "%[3]s"}
  app:
    image: %[2]s
    entrypoint: [sh, -c, "sleep 600"]
    stop_signal: SIGKILL
    depends_on: [db]
    volumes: ["./conf:/conf:ro"]
%[4]s
`, project, image, env, extra))
	}
	write(conf, "1")
	compose("1", "")
	files := []BoundFile{{conf, sha256Hex([]byte("1"))}}
	up := func() {
		t.Helper()
		if err := runComposeLibrary(n, composeParams{Project: project, Action: "up", File: file, Files: files, Wait: 60, Pull: "never"}); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		c := localCtx()
		if err := runComposeLibrary(c, composeParams{Project: project, Action: "down"}); err != nil {
			t.Error(err)
		}
	})
	check := func(what string, want ...string) {
		t.Helper()
		before, err := opProjectContainers(n, nameParams{project})
		if err != nil {
			t.Fatal(err)
		}
		d, err := compareStack(n, differenceParams{Project: project, File: file, Files: files})
		if err != nil {
			t.Fatal(what, err)
		}
		var got []string
		for _, c := range d.Changes {
			text := c.Action + " " + c.Kind + " " + c.Name + ": " + c.Why()
			if len(c.Dependents) > 0 {
				text += "; " + c.UsedBy()
			}
			got = append(got, text)
		}
		if !slices.Equal(got, want) {
			t.Errorf("%s:\n got %q\nwant %q", what, got, want)
		}
		after, err := opProjectContainers(n, nameParams{project})
		slices.Sort(before)
		slices.Sort(after)
		if err != nil || !slices.Equal(before, after) {
			t.Fatalf("%s: the comparison changed containers: %v, %v, %v", what, before, after, err)
		}
	}
	check("absent", "create service app: no container", "create service db: no container", "create network "+project+"_default: ")
	up()
	check("deployed")
	compose("2", "")
	check("configuration", "recreate service db: configuration changed; app")
	compose("1", "  extra:\n    image: "+image+"\n    entrypoint: [sh, -c, \"sleep 600\"]\n    stop_signal: SIGKILL")
	check("new service", "create service extra: no container")
	up()
	check("new service deployed")
	compose("1", "")
	check("removed service", "remove service extra: no longer in the Compose file")
	up()
	write(conf, "2")
	check("bound file", "recreate service app: mounted files changed")
	write(conf, "1")
	compose("1", "")
	check("restored")
}

func TestCompareStackRejectsPaths(t *testing.T) {
	fakeDocker(t, func(w http.ResponseWriter, r *http.Request, _ string) { unexpected(w, r) })
	for _, p := range []differenceParams{{Project: "../x", File: "/x"}, {Project: "x", File: "/etc/passwd"}, {Project: "x", File: filepath.Join(localCtx().dir, stacksName, "x"), Files: []BoundFile{{Path: "/etc/shadow"}}}} {
		if _, err := compareStack(localCtx(), p); err == nil || !strings.Contains(err.Error(), "invalid stack") {
			t.Errorf("%+v: %v", p, err)
		}
	}
}
