package drover

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"google.golang.org/grpc"
)

const jobHistoryLimit = 50

type jobStatusParams struct{ Names []string }
type jobControlParams struct{ Name, Verb string }
type jobControlResult struct{ RunID string }

type scheduledJobInfo struct {
	Name, Node, State, Error string
	Paused                   bool
	NextFireAtNano           int64
	SuccessUnknown           bool
	Runs                     []engineRun
	MoreRuns                 bool
	LastSuccess              int64
	Actions                  []action `json:",omitempty"`
}

func (j scheduledJobInfo) LatestRunStateRunning() bool {
	return len(j.Runs) > 0 && (j.Runs[0].State == "running" || j.Runs[0].State == "pending")
}
func (j scheduledJobInfo) ScheduleState() string {
	if j.Paused {
		if j.State == "running" {
			return "paused (running)"
		}
		return "paused"
	}
	return j.State
}
func jobTime(n int64) string {
	if n == 0 {
		return "—"
	}
	return time.Unix(0, n).Format(time.DateTime)
}
func (j scheduledJobInfo) Next() string { return jobTime(j.NextFireAtNano) }
func (j scheduledJobInfo) Success() string {
	if j.LastSuccess == 0 && j.SuccessUnknown {
		return "unknown"
	}
	return jobTime(j.LastSuccess)
}
func (r engineRun) Started() string  { return jobTime(r.StartedAtNano) }
func (r engineRun) Finished() string { return jobTime(r.FinishedAtNano) }
func (r engineRun) Duration() string {
	if r.StartedAtNano == 0 {
		return "—"
	}
	end := r.FinishedAtNano
	if end == 0 {
		end = time.Now().UnixNano()
	}
	return time.Duration(max(0, end-r.StartedAtNano)).Round(time.Second).String()
}

func opJobStatus(n nodeCtx, p jobStatusParams) ([]scheduledJobInfo, error) {
	return withJobs(n, func(ctx context.Context, conn *grpc.ClientConn) ([]scheduledJobInfo, error) {
		jobs, err := listEngineJobs(ctx, conn)
		if err != nil {
			return nil, err
		}
		out := make([]scheduledJobInfo, 0, len(p.Names))
		for _, name := range p.Names {
			info := scheduledJobInfo{Name: name, State: "not scheduled"}
			if i := slices.IndexFunc(jobs, func(j engineJob) bool { return j.Name == name }); i >= 0 {
				j := jobs[i]
				info.State, info.Paused, info.NextFireAtNano = j.State, j.Paused, j.NextFireAtNano
				ref := j.ID
				if ref == "" {
					ref = j.Name
				}
				// Retain one page for the UI. Continue through older pages only
				// until the last successful run is found.
				cursor := ""
				for {
					var page struct {
						Runs       []engineRun
						NextCursor string
					}
					err := jobRPC(ctx, conn, "ListRuns", map[string]any{"jobRef": ref, "limit": jobHistoryLimit, "before": cursor}, &page)
					if err != nil {
						info.Error = err.Error()
						info.SuccessUnknown = true
						if cursor == "" && j.LatestRun.ID != "" {
							info.Runs = []engineRun{j.LatestRun}
							if j.LatestRun.State == "succeeded" {
								info.LastSuccess = j.LatestRun.FinishedAtNano
							}
						}
						break
					}
					if cursor == "" {
						info.Runs, info.MoreRuns = page.Runs, page.NextCursor != ""
					}
					for _, r := range page.Runs {
						if r.State == "succeeded" {
							info.LastSuccess = r.FinishedAtNano
							break
						}
					}
					if info.LastSuccess != 0 || page.NextCursor == "" {
						break
					}
					if page.NextCursor == cursor {
						info.SuccessUnknown = true
						break
					}
					cursor = page.NextCursor
				}
			}
			out = append(out, info)
		}
		return out, nil
	})
}

func opJobControl(n nodeCtx, p jobControlParams) (jobControlResult, error) {
	method, ok := map[string]string{"pause": "Pause", "resume": "Resume", "cancel": "Cancel"}[p.Verb]
	if !ok {
		return jobControlResult{}, fmt.Errorf("unknown job action %q", p.Verb)
	}
	return controlPausedJob(n, p, func() (jobControlResult, error) {
		return withJobs(n, func(ctx context.Context, conn *grpc.ClientConn) (jobControlResult, error) {
			var result jobControlResult
			err := jobRPC(ctx, conn, method, map[string]string{"jobRef": p.Name}, &result)
			return result, err
		})
	})
}

func gatherJobStatus(name string, s Stack, p Project, health func(string) string) []scheduledJobInfo {
	var names []string
	for _, j := range slices.Sorted(maps.Keys(p.Jobs)) {
		if t := p.Jobs[j].Triggers; t != nil && len(t.Schedule) > 0 {
			names = append(names, p.Name+"."+j)
		}
	}
	if len(names) == 0 {
		return nil
	}
	rows, errs := gatherNodes(s.targets(), health, func(node string) ([]scheduledJobInfo, error) {
		return call[[]scheduledJobInfo](node, "job.status", jobStatusParams{names})
	})
	var out []scheduledJobInfo
	for _, node := range s.targets() {
		if e := errs[node]; e != "" {
			for _, j := range names {
				out = append(out, scheduledJobInfo{Name: strings.TrimPrefix(j, p.Name+"."), Node: node, State: "unavailable", Error: e})
			}
			continue
		}
		for _, j := range rows[node] {
			j.Name, j.Node = strings.TrimPrefix(j.Name, p.Name+"."), node
			if s.Move == nil && s.Rename == nil && j.State != "not scheduled" {
				verb := "pause"
				if j.Paused {
					verb = "resume"
				}
				j.Actions = append(j.Actions, jobControlAction(name, j.Name, node, verb))
				if j.State == "running" || j.LatestRunStateRunning() {
					j.Actions = append(j.Actions, jobControlAction(name, j.Name, node, "cancel"))
				}
			}
			out = append(out, j)
		}
	}
	return out
}

func jobControlAction(stack, job, node, verb string) action {
	return act("job", verb+" job "+job+" on "+node, "stack", stack, "job", job, verb, "--node", node).confirm(capitalize(verb) + " job " + job + " of " + stack + " on " + node + "?")
}
