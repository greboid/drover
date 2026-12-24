package drover

import (
	"encoding/json"
	"maps"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
)

// serveJobs answers the jobs API's List with reply, which protojson must accept.
func serveJobs(t *testing.T, reply string) string {
	t.Helper()
	return serveJobMethods(t, func(method string, req proto.Message) (string, string) {
		if method != "List" {
			t.Errorf("method %s", method)
		}
		return "ListReply", reply
	})
}

func serveJobMethods(t *testing.T, handle func(string, proto.Message) (string, string)) string {
	t.Helper()
	// Socket paths are limited to about 100 bytes, which t.TempDir can exceed.
	dir, err := os.MkdirTemp("", "dk")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	sock := filepath.Join(dir, "d.sock")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	message := func(name protoreflect.FullName, raw string) proto.Message {
		mt, err := protoregistry.GlobalTypes.FindMessageByName(jobsAPI + name)
		if err != nil {
			t.Fatal(err)
		}
		m := mt.New().Interface()
		if err := protojson.Unmarshal([]byte(raw), m); err != nil {
			t.Fatal(err)
		}
		return m
	}
	srv := grpc.NewServer(grpc.UnknownServiceHandler(func(_ any, s grpc.ServerStream) error {
		m, _ := grpc.MethodFromServerStream(s)
		method := strings.TrimPrefix(m, "/"+jobsAPI+"Jobs/")
		req := message(protoreflect.FullName(method+"Request"), "{}")
		if err := s.RecvMsg(req); err != nil {
			return err
		}
		typ, raw := handle(method, req)
		return s.SendMsg(message(protoreflect.FullName(typ), raw))
	}))
	go srv.Serve(l)
	t.Cleanup(srv.Stop)
	return sock
}

func TestEngineJobs(t *testing.T) {
	t.Setenv("DOCKER_CONFIG", t.TempDir())
	n := localCtx()
	n.docker = serveJobs(t, `{"jobs":[
		{"name":"git.backup","state":"idle","nextFireAtNano":"1797200700000000000","latestRun":{"id":"r1","state":"failed","createdAtNano":"5","error":"no such image"}},
		{"name":"git.new","paused":true}]}`)
	jobs, err := engineJobs(n)
	if err != nil {
		t.Fatal(err)
	}
	if len(jobs) != 2 || jobs[1].Name != "git.new" || !jobs[1].Paused {
		t.Fatalf("%+v", jobs)
	}
	j := jobs[0]
	if j.Name != "git.backup" || j.State != "idle" || j.NextFireAtNano != 1797200700000000000 ||
		j.LatestRun.ID != "r1" || j.LatestRun.State != "failed" || j.LatestRun.CreatedAtNano != 5 || j.LatestRun.Error != "no such image" {
		t.Fatalf("%+v", j)
	}
}

func TestJobWatch(t *testing.T) {
	s := registered()
	s.Config = json.RawMessage(`{"name":"git","services":{"db":{"image":"test"}},"jobs":{
		"late":{"image":"t","triggers":{"schedule":[{"cron":"0 1 * * *"}]}},
		"hung":{"image":"t","triggers":{"schedule":[{"cron":"0 1 * * *"}]}},
		"gone":{"image":"t","triggers":{"schedule":[{"cron":"0 1 * * *"}]}},
		"broken":{"image":"t","triggers":{"schedule":[{"cron":"0 1 * * *"}]}},
		"manual":{"image":"t","triggers":{"manual":true}}}}`)
	want := scheduledJobs(database{"git": s}, "a")
	if got := slices.Sorted(maps.Keys(want)); !slices.Equal(got, []string{"git.broken", "git.gone", "git.hung", "git.late"}) {
		t.Fatalf("scheduled %v", got)
	}
	pending := s
	pending.Pending = []string{"a"}
	if got := scheduledJobs(database{"git": pending}, "a"); len(got) != 0 {
		t.Fatalf("pending %v", got)
	}

	now := time.Now()
	late := engineJob{Name: "git.late", State: "idle", NextFireAtNano: now.Add(-time.Minute).UnixNano()}
	hung := engineJob{Name: "git.hung", State: "running"}
	hung.LatestRun.State, hung.LatestRun.CreatedAtNano = "running", now.Add(-time.Hour).UnixNano()
	broken := engineJob{Name: "git.broken", State: "idle", NextFireAtNano: now.Add(48 * time.Hour).UnixNano()}
	broken.LatestRun.ID, broken.LatestRun.State, broken.LatestRun.Error = "r1", "failed", "no such image"
	jobs := []engineJob{late, hung, broken}

	var w jobWatch
	found, failed := w.check(want, jobs, now)
	for source, why := range found {
		if why != "" {
			t.Errorf("%s: %s", source, why)
		}
	}
	if len(found) != 4 || len(failed) != 1 || failed[0].String() != "job git/broken did not start: no such image" {
		t.Fatalf("found %v, failed %v", found, failed)
	}
	later := now.Add(25 * time.Hour)
	found, _ = w.check(want, jobs, later)
	if found["job git/gone"] != "not scheduled" || found["job git/late"] == "" || found["job git/hung"] == "" || found["job git/broken"] != "" {
		t.Fatalf("later %v", found)
	}
}

func TestScheduledJobManagement(t *testing.T) {
	t.Setenv("DOCKER_CONFIG", t.TempDir())
	n := localCtx()
	n.docker = serveJobMethods(t, func(method string, req proto.Message) (string, string) {
		raw, err := protojson.Marshal(req)
		if err != nil {
			t.Error(err)
		}
		switch method {
		case "List":
			return "ListReply", `{"jobs":[{"id":"job-id","name":"git.backup","paused":true,"state":"idle"}]}`
		case "ListRuns":
			if !strings.Contains(string(raw), `"jobRef":"job-id"`) {
				t.Errorf("invalid list request %s", raw)
			}
			if strings.Contains(string(raw), `"before":"older"`) {
				return "ListRunsReply", `{"runs":[{"id":"old","state":"succeeded","startedAtNano":"1000000000","finishedAtNano":"2000000000"}]}`
			}
			return "ListRunsReply", `{"runs":[{"id":"recent","state":"failed"}],"nextCursor":"older"}`
		case "Pause", "Resume", "Cancel":
			if !strings.Contains(string(raw), `"jobRef":"git.backup"`) {
				t.Errorf("invalid control request %s", raw)
			}
			if method == "Cancel" {
				return "CancelReply", `{"runId":"recent"}`
			}
			return method + "Response", `{}`
		default:
			t.Errorf("unexpected job method %s", method)
			return "ListReply", `{}`
		}
	})
	rows, err := opJobStatus(n, jobStatusParams{[]string{"git.backup", "git.missing"}})
	if err != nil || len(rows) != 2 {
		t.Fatalf("status %+v: %v", rows, err)
	}
	j := rows[0]
	if j.ScheduleState() != "paused" || j.LastSuccess != 2000000000 || len(j.Runs) != 1 || !j.MoreRuns || j.Error != "" || rows[1].State != "not scheduled" {
		t.Fatalf("status %+v", rows)
	}
	for _, verb := range []string{"pause", "resume", "cancel"} {
		if _, err := opJobControl(n, jobControlParams{"git.backup", verb}); err != nil {
			t.Errorf("%s: %v", verb, err)
		}
	}
}
