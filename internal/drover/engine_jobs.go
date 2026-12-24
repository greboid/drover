package drover

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"slices"
	"strings"
	"time"

	"github.com/docker/cli/cli/command"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
)

const (
	// overdueAfter is how late a scheduled run may start.
	overdueAfter = 5 * time.Minute
	// longRun is how long a scheduled run may take; the engine starts no other
	// run of the job meanwhile.
	longRun = 24 * time.Hour
)

// jobsAPI is the engine's jobs extension. Compose keeps its client internal,
// but importing Compose registers the message types.
const jobsAPI = "org.mobyproject.extension.jobs.api.v0."

// engineRun is the retained execution record from the jobs extension.
type engineRun struct {
	ID, State, Error, ContainerID string
	ContainerGone                 bool
	CreatedAtNano                 int64 `json:",string"`
	StartedAtNano                 int64 `json:",string"`
	FinishedAtNano                int64 `json:",string"`
}

type engineJob struct {
	ID, Name       string
	Paused         bool
	State          string
	NextFireAtNano int64 `json:",string"`
	LatestRun      engineRun
}

// jobRPC uses the descriptors registered by Compose to access the engine extension.
func jobRPC(ctx context.Context, conn *grpc.ClientConn, method string, params any, result any) error {
	req, err := protoregistry.GlobalTypes.FindMessageByName(protoreflect.FullName(jobsAPI + method + "Request"))
	if err != nil {
		return err
	}
	suffix := "Reply"
	if method == "Pause" || method == "Resume" {
		suffix = "Response"
	}
	reply, err := protoregistry.GlobalTypes.FindMessageByName(protoreflect.FullName(jobsAPI + method + suffix))
	if err != nil {
		return err
	}
	in, out := req.New().Interface(), reply.New().Interface()
	if params != nil {
		raw, err := json.Marshal(params)
		if err != nil {
			return err
		}
		if err := protojson.Unmarshal(raw, in); err != nil {
			return err
		}
	}
	if err := conn.Invoke(ctx, "/"+jobsAPI+"Jobs/"+method, in, out); err != nil {
		return err
	}
	if result == nil {
		return nil
	}
	raw, err := protojson.Marshal(out)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, result)
}

func withJobs[T any](n nodeCtx, f func(context.Context, *grpc.ClientConn) (T, error)) (T, error) {
	return withDocker(n, "jobs", func(ctx context.Context, d *command.DockerCli) (T, error) {
		ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		dial := d.Client().Dialer()
		conn, err := grpc.NewClient("passthrough:///docker", grpc.WithTransportCredentials(insecure.NewCredentials()),
			grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return dial(ctx) }))
		if err != nil {
			var zero T
			return zero, err
		}
		defer conn.Close()
		return f(ctx, conn)
	})
}

func listEngineJobs(ctx context.Context, conn *grpc.ClientConn) ([]engineJob, error) {
	var list struct{ Jobs []engineJob }
	err := jobRPC(ctx, conn, "List", nil, &list)
	return list.Jobs, err
}

func engineJobs(n nodeCtx) ([]engineJob, error) {
	return withJobs(n, listEngineJobs)
}

type jobWatch struct {
	missing map[string]int
	bad     problemSet
	failed  failureLog
}

// scheduledJobs returns the scheduled jobs that should be registered on node
// by the engine's name for them, as stack and job. Stacks still to start there,
// or held stopped, are left out.
func scheduledJobs(db database, node string) map[string][2]string {
	out := map[string][2]string{}
	for name, p := range localProjects(db, node) {
		if hasNode(db[name].Pending, node) || hasNode(db[name].Held, node) {
			continue
		}
		for k, j := range p.Jobs {
			if j.Triggers != nil && len(j.Triggers.Schedule) > 0 {
				out[p.Name+"."+k] = [2]string{name, k}
			}
		}
	}
	return out
}

// check compares the engine's jobs with those wanted. It returns a problem, or
// "", for each as "job stack/job", and the runs whose container never started;
// the others leave a container, which containerWatch reports.
func (w *jobWatch) check(want map[string][2]string, jobs []engineJob, now time.Time) (map[string]string, []failedJob) {
	found := map[string]string{}
	var failed []failedJob
	missing := map[string]int{}
	for id, ref := range want {
		source := "job " + ref[0] + "/" + ref[1]
		found[source] = ""
		i := slices.IndexFunc(jobs, func(j engineJob) bool { return j.Name == id })
		if i < 0 {
			missing[source] = w.missing[source] + 1
			if missing[source] >= missingChecks {
				found[source] = "not scheduled"
			}
			continue
		}
		j, run := jobs[i], jobs[i].LatestRun
		next := time.Unix(0, j.NextFireAtNano)
		switch {
		case j.State == "running" && run.CreatedAtNano != 0 && now.Sub(time.Unix(0, run.CreatedAtNano)) > longRun:
			found[source] = "running since " + time.Unix(0, run.CreatedAtNano).Format(time.DateTime) + ", which blocks later runs"
		case j.State != "running" && !j.Paused && j.NextFireAtNano != 0 && now.Sub(next) > overdueAfter:
			found[source] = fmt.Sprintf("did not run at %s", next.Format(time.DateTime))
		}
		if run.State == "failed" && run.StartedAtNano == 0 {
			failed = append(failed, failedJob{stack: ref[0], job: ref[1], id: run.ID, reason: run.Error})
		}
	}
	w.missing = missing
	slices.SortFunc(failed, func(a, b failedJob) int { return strings.Compare(a.id, b.id) })
	return found, failed
}

func (d *daemon) checkJobs(w *jobWatch) {
	st, err := readState(d.dir)
	if err != nil {
		return
	}
	want := scheduledJobs(st.Stacks, d.name)
	var jobs []engineJob
	if len(want) > 0 {
		jobs, err = engineJobs(d.nodeCtx())
	}
	if err == nil || !hasNode(st.Maintenance, d.name) {
		d.notify.report("job check", err)
	}
	if err != nil {
		return
	}
	found, failed := w.check(want, jobs, time.Now())
	muted := st.mutedOn(d.name)
	w.failed.notify(d.notify, failed, muted)
	w.bad.notify(d.notify, found, muted)
}
