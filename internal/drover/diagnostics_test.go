package drover

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"g5d.dev/drover/internal"
	"github.com/charmbracelet/x/ansi"
	"github.com/moby/moby/api/types/container"
)

func TestDiagnosticsAcrossNodes(t *testing.T) {
	t.Setenv("DROVER_LOCAL_NODE", "a")
	const created = "2026-12-21T08:00:00Z"
	const started = "2026-12-21T08:01:00Z"
	const finished = "2026-12-21T08:02:00Z"
	socket := fakeDocker(t, func(w http.ResponseWriter, r *http.Request, path string) {
		switch path {
		case "/containers/json":
			q := r.URL.Query()
			filters := q.Get("filters")
			if q.Get("all") != "1" || !strings.Contains(filters, "com.docker.compose.project=git") || !strings.Contains(filters, "com.docker.compose.service=db") {
				replyError(w, http.StatusBadRequest, "incorrect container selection")
				return
			}
			var items []map[string]any
			for _, id := range []string{"c2", "c4", "c3", "c1"} {
				items = append(items, map[string]any{"Id": id, "Names": []string{"/git-db-" + id}, "Labels": map[string]string{"com.docker.compose.project": "git", "com.docker.compose.service": "db"}})
			}
			replyJSON(w, items)
		case "/containers/c1/json":
			replyJSON(w, map[string]any{
				"Id": "c1", "Name": "/git-db-c1", "Created": created, "RestartCount": 3,
				"State": map[string]any{"Status": "running", "Running": true, "ExitCode": 137, "StartedAt": started,
					"Health": map[string]any{"Status": "unhealthy", "FailingStreak": 2, "Log": []any{
						map[string]any{"Start": started, "End": "2026-12-21T08:01:01Z", "ExitCode": 1, "Output": "previous check"},
						nil,
						map[string]any{"Start": "2026-12-21T08:01:30Z", "End": "2026-12-21T08:01:32Z", "ExitCode": 1, "Output": "\x1b[31mconnection refused\x1b[0m\nsecond line\n"},
					}}},
				"Config": map[string]any{"Env": []string{"TOKEN=private-value"}},
			})
		case "/containers/c2/json":
			replyJSON(w, map[string]any{"Id": "c2", "Name": "/git-db-c2", "Created": created, "State": map[string]any{"Status": "exited", "ExitCode": 137, "OOMKilled": true, "Error": "killed", "StartedAt": started, "FinishedAt": finished}})
		case "/containers/c3/json":
			replyError(w, http.StatusInternalServerError, "cannot inspect c3")
		case "/containers/c4/json":
			replyError(w, http.StatusNotFound, "container removed")
		default:
			unexpected(w, r)
		}
	})
	startNode(t, "b", t.TempDir(), func(d *daemon) { d.docker = socket })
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
	s := registered()
	s.Meta.Placement.Mode = modeEach
	s.Meta.Placement.Nodes = []string{"a", "b", "c"}
	s.Owner = ""
	dir := t.TempDir()
	if err := (&store{dir: dir}).save(database{"git": s}); err != nil {
		t.Fatal(err)
	}
	d := newDaemon(dir, nil, nil)
	d.lock([]string{"stack", "git", "update"}, "a", nil)
	defer d.unlock()
	get := func(args ...string) diagnosticsReport {
		t.Helper()
		var col collector
		if err := d.run(append([]string{"stack", "git", "diagnostics"}, args...), "a", &col); err != nil {
			t.Fatal(err)
		}
		for _, msg := range col {
			if msg.Kind != msgDiagnostics {
				continue
			}
			if strings.Contains(string(msg.Data), "private-value") {
				t.Fatal("container environment leaked")
			}
			var r diagnosticsReport
			if err := json.Unmarshal(msg.Data, &r); err != nil {
				t.Fatal(err)
			}
			return r
		}
		t.Fatal("no diagnostics report")
		return diagnosticsReport{}
	}
	r := get("db")
	if len(r.Containers) != 6 || r.Errors["c"] != "offline" || r.Containers[0].Node != "a" || r.Containers[3].Node != "b" {
		t.Fatalf("containers or nodes %+v", r)
	}
	running, exited, unavailable := r.Containers[0], r.Containers[1], r.Containers[2]
	if running.ID != "c1" || running.Restarts != 3 || running.ExitCode != nil || running.Health == nil || running.Health.FailingStreak != 2 || len(running.Health.Checks) != 2 || !strings.Contains(running.Health.Checks[0].Output, "connection refused") || running.Health.Checks[0].Duration() != "2s" || running.Created.Format(time.RFC3339) != created {
		t.Fatalf("running %+v", running)
	}
	if !exited.OOMKilled || exited.ExitCode == nil || *exited.ExitCode != 137 || exited.Health != nil || exited.Error != "killed" || exited.Finished.Format(time.RFC3339) != finished {
		t.Fatalf("exited %+v", exited)
	}
	if !strings.Contains(unavailable.InspectError, "cannot inspect c3") {
		t.Fatalf("inspection failure %+v", unavailable)
	}
	var b strings.Builder
	renderDiagnostics(&b, r)
	out := ansi.Strip(b.String())
	for _, want := range []string{"Restarts: 3", "Consecutive failures: 2", "OOM killed: Yes", "Exit code: 137", "connection refused\n    second line", "c: offline", "cannot inspect c3"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in %s", want, out)
		}
	}
	if filtered := get("db", "--node", "B"); len(filtered.Containers) != 3 || filtered.Containers[0].Node != "b" || len(filtered.Errors) > 0 {
		t.Fatalf("node selection %+v", filtered)
	}
	for _, args := range [][]string{{"missing"}, {"db", "--node", "missing"}, {"db", "db"}} {
		if err := d.run(append([]string{"stack", "git", "diagnostics"}, args...), "a", io.Discard); err == nil {
			t.Errorf("accepted %v", args)
		}
	}
}

func TestWebDiagnostics(t *testing.T) {
	s, _ := testWeb(t, grantWhoIs("*"), nil)
	original := s.run
	queried := false
	s.run = func(args []string, caller string, w io.Writer) error {
		if !slices.Equal(args, []string{"stack", "web", "diagnostics", "app", "--node", "a"}) {
			return original(args, caller, w)
		}
		queried = true
		code := 137
		r := diagnosticsReport{Stack: "web", Service: "app", Containers: []containerDiagnostic{{Node: "a", Service: "app", ID: "c1", Name: "web-app-1", State: "exited", Restarts: 4, OOMKilled: true, ExitCode: &code, Health: &healthDiagnostic{Status: "unhealthy", FailingStreak: 3, Checks: []healthProbe{{ExitCode: 1, Output: "<script>alert(1)</script>"}}}}}, Errors: map[string]string{"b": "offline"}}
		emit(w, reportMsg(t, msgDiagnostics, r))
		return nil
	}
	page := get(s.handler(), "/stacks/web/app?node=a")
	if page.Code != http.StatusOK || queried || !strings.Contains(page.Body.String(), "Container diagnostics") {
		t.Fatal("first page waited for diagnostics or does not show them as loading")
	}
	body := liveEvents(t, s.handler(), "/stacks/web/app?node=a", 1)[0]
	for _, want := range []string{"Container diagnostics", "web-app-1", "Restarts", "OOM killed", "Exit code", "137", "Healthcheck history (1)", `data-key="diagnostic-a-c1" open`, `&lt;script&gt;alert(1)&lt;/script&gt;`, "b: offline"} {
		if !strings.Contains(body, want) {
			t.Errorf("diagnostics page lacks %q", want)
		}
	}
	if !queried || strings.Contains(body, "<script>alert(1)</script>") {
		t.Fatal("diagnostics not selected or unescaped output")
	}
	queried = false
	get(s.handler(), "/logs/web?service=app&node=a")
	if queried {
		t.Fatal("log page fetched diagnostics unnecessarily")
	}
	denied, _ := testWeb(t, grantWhoIs("stack status"), nil)
	if body := get(denied.handler(), "/stacks/web/app").Body.String(); strings.Contains(body, "Container diagnostics") {
		t.Fatal("diagnostics visible without grant")
	}
}

func TestDiagnosticWithoutHealthResults(t *testing.T) {
	var r container.InspectResponse
	if err := json.Unmarshal([]byte(`{"State":{"Status":"created"},"Config":{"Healthcheck":{"Test":["CMD","secret-command"]}}}`), &r); err != nil {
		t.Fatal(err)
	}
	d := diagnosticOf(container.Summary{}, r)
	if d.Health == nil || d.Health.Status != "not reported" || len(d.Health.Checks) != 0 || d.ExitCode != nil {
		t.Fatalf("created container %+v", d)
	}
	for _, f := range d.Fields() {
		if f.Label == "Consecutive failures" {
			t.Fatal("unreported failure count shown")
		}
	}
	r.Config.Healthcheck.Test = []string{"NONE"}
	if d := diagnosticOf(container.Summary{}, r); d.Health != nil {
		t.Fatal("disabled healthcheck reported")
	}
}
