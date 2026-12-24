package drover

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"g5d.dev/drover/internal"
)

const nodeMisses = 2

const (
	// missingChecks is how many checks in a row a service must have no
	// container, or a job no schedule, before it is reported, as an update
	// replaces both.
	missingChecks = 2
	// restartLimit restarts by Docker within troubleWindow are reported.
	restartLimit  = 3
	troubleWindow = 30 * time.Minute
)

// stoppedName lists the services last seen stopped on request, so that
// pruning their containers is not reported, even after the daemon restarts.
const stoppedName = "stopped.json"

// A requested stop exits with SIGTERM, or SIGKILL after the grace period.
var stopExitCodes = []int{0, 137, 143}

// stoppedOnRequest reports whether c exited as a stop leaves it. A container
// the kernel killed for memory also exits with 137.
func stoppedOnRequest(c containerStatus) bool {
	return c.State == "exited" && slices.Contains(stopExitCodes, c.ExitCode) && !(c.ExitCode == 137 && c.OOMKilled)
}

// containerProblem describes what is wrong with c, or returns "". looping is
// whether Docker keeps restarting it, and oom whether its service recently
// ran out of memory.
func containerProblem(c containerStatus, looping, oom bool) string {
	var why string
	switch {
	case looping && (c.State == "running" || c.State == "restarting"):
		why = "restarting repeatedly"
	case c.State == "restarting":
		why = "restarting"
	case c.State == "dead":
		why = "dead"
	case c.State == "exited" && !stoppedOnRequest(c):
		why = fmt.Sprintf("exited with code %d", c.ExitCode)
	case c.State == "running" && c.Health == "unhealthy":
		return "unhealthy"
	default:
		return ""
	}
	if oom || c.OOMKilled {
		why += ", out of memory"
	}
	return why
}

type failedJob struct {
	stack, job, id string
	exitCode       int
	reason         string
}

func (j failedJob) String() string {
	if j.reason != "" {
		return fmt.Sprintf("job %s/%s did not start: %s", j.stack, j.job, j.reason)
	}
	return fmt.Sprintf("job %s/%s failed with code %d (container %s)", j.stack, j.job, j.exitCode, j.id)
}

// localProjects returns the projects of the stacks that should run on node,
// less those being moved.
func localProjects(db database, node string) map[string]Project {
	out := map[string]Project{}
	for name, s := range db {
		if s.Move != nil || !hasNode(s.targets(), node) {
			continue
		}
		if p, err := s.project(); err == nil {
			out[name] = p
		}
	}
	return out
}

func hasNode(nodes []string, node string) bool {
	return slices.ContainsFunc(nodes, func(h string) bool { return strings.EqualFold(h, node) })
}

// problemSet reports problems by source, and their recovery.
type problemSet map[string]bool

// mutedStacks reports the stacks in maintenance; nil mutes none.
type mutedStacks func(stack string) bool

func (m mutedStacks) has(stack string) bool { return m != nil && m(stack) }

// source reports whether a problem's source, "stack/service" or
// "job stack/job", is muted.
func (m mutedStacks) source(source string) bool {
	stack, _, _ := strings.Cut(strings.TrimPrefix(source, "job "), "/")
	return m.has(stack)
}

// notify reports each source in found, whose problem is "" when it has none.
// A source no longer in found has recovered. Muted sources are left as last
// reported.
func (s *problemSet) notify(n *notifier, found map[string]string, muted mutedStacks) {
	last := *s
	*s = problemSet{}
	for source := range last {
		if muted.source(source) {
			(*s)[source] = true
		} else if _, ok := found[source]; !ok {
			n.report(source, nil)
		}
	}
	for _, source := range slices.Sorted(maps.Keys(found)) {
		if muted.source(source) {
			continue
		}
		var err error
		if why := found[source]; why != "" {
			err = errors.New(why)
			(*s)[source] = true
		}
		n.report(source, err)
	}
}

// failureLog reports each failed job run once, except those already present at
// the first check.
type failureLog struct {
	seeded bool
	seen   map[string]bool
}

func (l *failureLog) notify(n *notifier, jobs []failedJob, muted mutedStacks) {
	seen := map[string]bool{}
	for _, j := range jobs {
		seen[j.id] = true
		if l.seeded && !l.seen[j.id] && !muted.has(j.stack) {
			n.event(j.String())
		}
	}
	l.seen, l.seeded = seen, true
}

type restartCount struct {
	last  int
	times []time.Time
}

type containerWatch struct {
	// seeded is set after the first check; restarts before it are not counted.
	seeded   bool
	restarts map[string]restartCount
	// oom and oomTold hold when each service last ran out of memory, and when
	// that was last reported for one that kept running.
	oom, oomTold map[string]time.Time
	missing      map[string]int
	// stopped is nil until loaded or first checked.
	stopped map[string]bool
	muted   mutedStacks

	bad  problemSet
	jobs failureLog
}

// looping counts c's restarts and reports whether it reached restartLimit.
func (w *containerWatch) looping(c containerStatus, next map[string]restartCount, now time.Time) bool {
	r, known := w.restarts[c.ID]
	if !known && !w.seeded {
		r.last = c.Restarts
	}
	if c.Restarts < r.last {
		// Starting a container by hand resets its count.
		r = restartCount{}
	}
	times := slices.DeleteFunc(slices.Clone(r.times), func(t time.Time) bool { return now.Sub(t) >= troubleWindow })
	for range min(c.Restarts-r.last, restartLimit) {
		times = append(times, now)
	}
	next[c.ID] = restartCount{c.Restarts, times}
	return len(times) >= restartLimit
}

// check compares the containers cs on node with the stacks that should run
// there. It returns a problem, or "", for each service as "stack/service",
// the services that ran out of memory but have no problem now, and the failed
// job runs.
func (w *containerWatch) check(db database, node string, cs []containerStatus, ooms []oomEvent, now time.Time) (services map[string]string, survived []string, failed []failedJob) {
	expired := func(_ string, t time.Time) bool { return now.Sub(t) >= troubleWindow }
	if w.oom == nil {
		w.oom, w.oomTold = map[string]time.Time{}, map[string]time.Time{}
	}
	fresh := map[string]bool{}
	for _, e := range ooms {
		key := e.project + "/" + e.service
		w.oom[key], fresh[key] = e.at, true
	}
	maps.DeleteFunc(w.oom, expired)
	maps.DeleteFunc(w.oomTold, expired)

	services = map[string]string{}
	restarts, missing, stopped := map[string]restartCount{}, map[string]int{}, map[string]bool{}
	for name, p := range localProjects(db, node) {
		byService := map[string][]containerStatus{}
		for _, c := range cs {
			if c.Project != p.Name || c.Oneoff {
				continue
			}
			if _, ok := p.Jobs[c.Service]; ok {
				if c.State == "dead" || c.State == "exited" && c.ExitCode != 0 {
					failed = append(failed, failedJob{stack: name, job: c.Service, id: c.ID, exitCode: c.ExitCode})
				}
				continue
			}
			byService[c.Service] = append(byService[c.Service], c)
		}
		for k := range p.Services {
			key, oomKey := name+"/"+k, p.Name+"/"+k
			found := byService[k]
			if hasNode(db[name].Held, node) && !slices.ContainsFunc(found, func(c containerStatus) bool { return c.State != "exited" }) {
				services[key], stopped[key] = "", true
				continue
			}
			if len(found) == 0 {
				services[key] = ""
				switch {
				case w.stopped == nil || w.stopped[key]:
					// Without a record, assume that it was stopped.
					stopped[key] = true
				case hasNode(db[name].Pending, node):
				default:
					missing[key] = w.missing[key] + 1
					if missing[key] >= missingChecks {
						services[key] = "no container"
					}
				}
				continue
			}
			if !slices.ContainsFunc(found, func(c containerStatus) bool { return !stoppedOnRequest(c) }) {
				stopped[key] = true
			}
			if w.muted.has(name) {
				// Restarts and OOM kills in maintenance do not count after it.
				for _, c := range found {
					restarts[c.ID] = restartCount{last: c.Restarts}
				}
				delete(w.oom, oomKey)
				services[key] = ""
				continue
			}
			_, oom := w.oom[oomKey]
			var problems []string
			for _, c := range found {
				if why := containerProblem(c, w.looping(c, restarts, now), oom); why != "" && !slices.Contains(problems, why) {
					problems = append(problems, why)
				}
			}
			slices.Sort(problems)
			services[key] = strings.Join(problems, "; ")
			if _, told := w.oomTold[key]; fresh[oomKey] && !told && !strings.Contains(services[key], "out of memory") {
				w.oomTold[key] = now
				survived = append(survived, key)
			}
		}
	}
	w.restarts, w.missing, w.stopped, w.seeded = restarts, missing, stopped, true
	slices.Sort(survived)
	slices.SortFunc(failed, func(a, b failedJob) int { return strings.Compare(a.id, b.id) })
	return services, survived, failed
}

func loadStopped(dir string) map[string]bool {
	raw, err := os.ReadFile(filepath.Join(dir, stoppedName))
	if err != nil {
		return nil
	}
	var names []string
	if json.Unmarshal(raw, &names) != nil {
		return nil
	}
	out := map[string]bool{}
	for _, n := range names {
		out[n] = true
	}
	return out
}

func saveStopped(dir string, stopped map[string]bool) error {
	names := slices.AppendSeq([]string{}, maps.Keys(stopped))
	slices.Sort(names)
	raw, err := json.Marshal(names)
	if err != nil {
		return err
	}
	return internal.WriteAtomic(filepath.Join(dir, stoppedName), raw, 0o600)
}

// checkContainers reports whether Docker answered.
func (d *daemon) checkContainers(w *containerWatch, ooms *oomLog) bool {
	st, err := readState(d.dir)
	if err != nil {
		return false
	}
	cs, err := containerDetails(d.nodeCtx())
	if err == nil || !hasNode(st.Maintenance, d.name) {
		d.notify.report("container check", err)
	}
	if err != nil {
		return false
	}
	w.muted = st.mutedOn(d.name)
	before := w.stopped
	services, survived, failed := w.check(st.Stacks, d.name, cs, ooms.take(), time.Now())
	if before == nil || !maps.Equal(before, w.stopped) {
		if err := saveStopped(d.dir, w.stopped); err != nil {
			slog.Error("save stopped services", "err", err)
		}
	}
	w.notify(d.notify, services, survived, failed)
	return true
}

func (w *containerWatch) notify(n *notifier, services map[string]string, survived []string, failed []failedJob) {
	w.jobs.notify(n, failed, w.muted)
	for _, key := range survived {
		n.event(key + " ran out of memory, but is running")
	}
	w.bad.notify(n, services, w.muted)
}

// unreachableNodes describes what each node in nodes that is missing from up runs.
func unreachableNodes(st stateFile, self string, up []string) map[string]string {
	runs := map[string][]string{}
	add := func(node, what string) {
		if node != "" && !strings.EqualFold(node, self) {
			runs[node] = append(runs[node], what)
		}
	}
	for _, m := range st.Coordinators {
		add(m, "")
	}
	for _, name := range slices.Sorted(maps.Keys(st.Stacks)) {
		s := st.Stacks[name]
		if s.multi() {
			for _, n := range s.Meta.Placement.Nodes {
				add(n, s.Meta.Placement.Mode+" "+name)
			}
		} else {
			add(s.Owner, name)
		}
	}
	out := map[string]string{}
	for node, what := range runs {
		if slices.ContainsFunc(up, func(u string) bool { return strings.EqualFold(u, node) }) {
			continue
		}
		what = slices.DeleteFunc(what, func(w string) bool { return w == "" })
		if len(what) == 0 {
			out[node] = "unreachable"
		} else {
			out[node] = "unreachable; runs " + strings.Join(what, ", ")
		}
	}
	return out
}

// reports reports whether self is the node that reports unreachable nodes:
// the first by name of those up.
func reports(self string, up []string) bool {
	for _, u := range up {
		if strings.ToLower(u) < strings.ToLower(self) {
			return false
		}
	}
	return true
}

func (d *daemon) checkNodes(ctx context.Context, misses map[string]int) {
	st, err := readState(d.dir)
	if err != nil {
		return
	}
	peers, err := discoverPeers(ctx, d.dir, d.cfg.Discovery)
	if err != nil {
		return
	}
	down := unreachableNodes(st, d.name, peers)
	for node := range misses {
		if _, ok := down[node]; !ok {
			delete(misses, node)
			d.notify.report("node "+node, nil)
		}
	}
	report := reports(d.name, peers)
	for _, node := range slices.Sorted(maps.Keys(down)) {
		misses[node]++
		if misses[node] >= nodeMisses && report && !hasNode(st.Maintenance, node) {
			d.notify.report("node "+node, errors.New(down[node]))
		}
	}
}

func (d *daemon) monitor(ctx context.Context, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	w := containerWatch{stopped: loadStopped(d.dir)}
	var jobs jobWatch
	var ooms oomLog
	go ooms.watch(d.nodeCtx())
	misses := map[string]int{}
	d.syncMaintenance()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			d.syncMaintenance()
			if d.checkContainers(&w, &ooms) {
				d.checkJobs(&jobs)
				d.observeDeployments()
			}
			d.checkNodes(ctx, misses)
		}
	}
}
