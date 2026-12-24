package drover

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"google.golang.org/grpc"

	"g5d.dev/drover/internal"
)

const (
	// maintenanceName lists the jobs maintenance paused on this node, so that
	// those paused by hand stay paused afterwards.
	maintenanceName = "maintenance.json"
	// maintenanceWait is how long starting maintenance waits for a running
	// deployment to release a stack's directory.
	maintenanceWait = 2 * time.Minute
)

// maintained reports whether the stack name is in maintenance on host, itself
// or because the whole node is.
func (s stateFile) maintained(name, host string) bool {
	return hasNode(s.Maintenance, host) || hasNode(s.Stacks[name].Maintenance, host)
}

func (st *store) maintained(name, host string) bool { return st.state.maintained(name, host) }

func (s stateFile) mutedOn(host string) mutedStacks {
	return func(name string) bool { return s.maintained(name, host) }
}

// stackLock is the flock on a stack's directory, or the use of the one
// maintenance holds.
type stackLock struct {
	file *os.File
	held *heldLock
}

func (l *stackLock) Close() error {
	if l.held == nil {
		return l.file.Close()
	}
	heldLocks.Lock()
	defer heldLocks.Unlock()
	l.held.busy = false
	if l.held.ending {
		return l.held.drop()
	}
	return nil
}

// heldLock is a directory's flock held for as long as maintenance lasts.
// Drover's own operations share it, one at a time, while other tools wait.
type heldLock struct {
	dir  string
	file *os.File
	busy bool
	// ending is set when maintenance ended during an operation.
	ending bool
}

func (h *heldLock) drop() error {
	delete(heldLocks.m, h.dir)
	return h.file.Close()
}

// heldLocks are the flocks maintenance holds in this process, by directory.
var heldLocks = struct {
	sync.Mutex
	m map[string]*heldLock
}{m: map[string]*heldLock{}}

// openStackDir opens a stack's directory; a missing one returns no file.
func openStackDir(dir string) (*os.File, error) {
	f, err := os.Open(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err == nil && !info.IsDir() {
		err = fmt.Errorf("%s is not a directory", dir)
	}
	if err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

// tryLockStack locks a stack's directory, failing with EWOULDBLOCK if it is in
// use. A missing directory returns no lock.
func tryLockStack(dir string) (*stackLock, error) {
	heldLocks.Lock()
	defer heldLocks.Unlock()
	if h := heldLocks.m[dir]; h != nil {
		if h.busy {
			return nil, syscall.EWOULDBLOCK
		}
		h.busy = true
		return &stackLock{held: h}, nil
	}
	f, err := openStackDir(dir)
	if f == nil {
		return nil, err
	}
	if err := internal.TryLock(f); err != nil {
		f.Close()
		return nil, err
	}
	return &stackLock{file: f}, nil
}

// holdStackDir keeps dir's flock until releaseStackDir, waiting for it until
// ctx ends. A missing directory is not held.
func holdStackDir(ctx context.Context, dir string) error {
	for {
		done, err := tryHoldStackDir(dir)
		if done || err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%s is in use by a deployment or job", dir)
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func tryHoldStackDir(dir string) (bool, error) {
	heldLocks.Lock()
	defer heldLocks.Unlock()
	f, err := openStackDir(dir)
	if err != nil {
		return false, err
	}
	if h := heldLocks.m[dir]; h != nil {
		h.ending = false
		if f != nil && sameFile(f, h.file) {
			f.Close()
			return true, nil
		}
		// A pull replaced the directory, so others would lock the new one.
		if h.busy {
			if f != nil {
				f.Close()
			}
			return false, nil
		}
		h.drop()
	}
	if f == nil {
		return true, nil
	}
	if err := internal.TryLock(f); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return false, nil
		}
		return false, err
	}
	heldLocks.m[dir] = &heldLock{dir: dir, file: f}
	return true, nil
}

func sameFile(a, b *os.File) bool {
	x, errA := a.Stat()
	y, errB := b.Stat()
	return errA == nil && errB == nil && os.SameFile(x, y)
}

// keepStackDirs releases the directories under root held for stacks that are
// not in want, once an operation using them ends.
func keepStackDirs(root string, want map[string]bool) {
	heldLocks.Lock()
	defer heldLocks.Unlock()
	for dir, h := range heldLocks.m {
		if rel, err := filepath.Rel(root, dir); err != nil || !filepath.IsLocal(rel) || want[dir] {
			continue
		}
		if h.busy {
			h.ending = true
		} else {
			h.drop()
		}
	}
}

// maintenanceMu serializes changes to maintenanceName and the jobs it lists.
var maintenanceMu sync.Mutex

func readPausedJobs(dir string) (map[string]bool, error) {
	raw, err := os.ReadFile(filepath.Join(dir, maintenanceName))
	if errors.Is(err, fs.ErrNotExist) {
		return map[string]bool{}, nil
	}
	if err != nil {
		return nil, err
	}
	var names []string
	if err := json.Unmarshal(raw, &names); err != nil {
		return nil, fmt.Errorf("%s: %w", maintenanceName, err)
	}
	out := map[string]bool{}
	for _, n := range names {
		out[n] = true
	}
	return out, nil
}

func writePausedJobs(dir string, jobs map[string]bool) error {
	raw, err := json.Marshal(slices.AppendSeq([]string{}, maps.Keys(jobs)))
	if err != nil {
		return err
	}
	return internal.WriteAtomic(filepath.Join(dir, maintenanceName), raw, 0o600)
}

type maintenanceParams struct {
	// Wait is how many seconds to wait for running deployments.
	Wait int
}

// opMaintenanceSync makes this node match the maintenance recorded in its
// state: it holds the directories of the stacks in maintenance, so that no
// other tool deploys them, and pauses their scheduled jobs.
func opMaintenanceSync(n nodeCtx, p maintenanceParams) (none, error) {
	st, err := readState(n.dir)
	if err != nil {
		return none{}, err
	}
	node := localName()
	dirs, projects := map[string]bool{}, map[string]bool{}
	scheduled := false
	for name, s := range st.Stacks {
		if !hasNode(append(s.targets(), s.Drain...), node) || !st.maintained(name, node) {
			continue
		}
		if s.File != nil && n.inStacks(s.File.Path) {
			dirs[filepath.Dir(s.File.Path)] = true
		}
		if project, err := s.project(); err == nil {
			projects[project.Name] = true
			scheduled = scheduled || project.hasScheduledJobs()
		}
		if s.renaming(node) {
			projects[s.Rename.From] = true
		}
	}
	keepStackDirs(filepath.Join(n.dir, stacksName), dirs)
	ctx, cancel := context.WithTimeout(n.ctx, time.Duration(p.Wait)*time.Second)
	defer cancel()
	var errs []error
	for _, dir := range slices.Sorted(maps.Keys(dirs)) {
		errs = append(errs, holdStackDir(ctx, dir))
	}
	return none{}, errors.Join(append(errs, syncPausedJobs(n, projects, scheduled))...)
}

// syncPausedJobs pauses the scheduled jobs of projects and resumes those it
// paused for others. scheduled is whether any of projects has such jobs.
func syncPausedJobs(n nodeCtx, projects map[string]bool, scheduled bool) error {
	maintenanceMu.Lock()
	defer maintenanceMu.Unlock()
	paused, err := readPausedJobs(n.dir)
	if err != nil || !scheduled && len(paused) == 0 {
		return err
	}
	_, err = withJobs(n, func(ctx context.Context, conn *grpc.ClientConn) (none, error) {
		jobs, err := listEngineJobs(ctx, conn)
		if err != nil {
			return none{}, err
		}
		pause, resume := planPausedJobs(projects, paused, jobs)
		// Recorded first, so that an interruption cannot leave a job paused.
		if err := writePausedJobs(n.dir, paused); err != nil {
			return none{}, err
		}
		var errs []error
		for _, name := range pause {
			if err := jobRPC(ctx, conn, "Pause", map[string]string{"jobRef": name}, nil); err != nil {
				errs = append(errs, fmt.Errorf("pause job %s: %w", name, err))
			}
		}
		for _, name := range resume {
			if err := jobRPC(ctx, conn, "Resume", map[string]string{"jobRef": name}, nil); err != nil {
				errs = append(errs, fmt.Errorf("resume job %s: %w", name, err))
				continue
			}
			delete(paused, name)
		}
		if len(resume) > 0 {
			errs = append(errs, writePausedJobs(n.dir, paused))
		}
		return none{}, errors.Join(errs...)
	})
	return err
}

// planPausedJobs returns the jobs to pause and to resume. It adds those to
// pause to paused, and removes those with nothing left to resume.
func planPausedJobs(projects, paused map[string]bool, jobs []engineJob) (pause, resume []string) {
	inMaintenance := func(job string) bool {
		project, _, _ := strings.Cut(job, ".")
		return projects[project]
	}
	isPaused := map[string]bool{}
	for _, j := range jobs {
		isPaused[j.Name] = j.Paused
		// Jobs without a schedule have no next run.
		if inMaintenance(j.Name) && !j.Paused && (j.NextFireAtNano != 0 || j.State == "running") {
			pause = append(pause, j.Name)
			paused[j.Name] = true
		}
	}
	for name := range paused {
		switch {
		case inMaintenance(name):
		case isPaused[name]:
			resume = append(resume, name)
		default:
			delete(paused, name)
		}
	}
	slices.Sort(pause)
	slices.Sort(resume)
	return pause, resume
}

// controlPausedJob runs f, which pauses, resumes or cancels job on request. A
// job maintenance paused cannot be resumed; pausing it keeps it paused after.
func controlPausedJob(n nodeCtx, p jobControlParams, f func() (jobControlResult, error)) (jobControlResult, error) {
	if p.Verb == "cancel" {
		return f()
	}
	maintenanceMu.Lock()
	defer maintenanceMu.Unlock()
	paused, err := readPausedJobs(n.dir)
	if err != nil {
		return jobControlResult{}, err
	}
	if p.Verb == "resume" && paused[p.Name] {
		return jobControlResult{}, fmt.Errorf("%s is paused by maintenance and resumes when that ends", p.Name)
	}
	r, err := f()
	if err == nil && paused[p.Name] {
		delete(paused, p.Name)
		err = writePausedJobs(n.dir, paused)
	}
	return r, err
}

// syncMaintenance repeats what a restart of the daemon or Docker, or a change
// made elsewhere, undid.
func (d *daemon) syncMaintenance() {
	if _, err := opMaintenanceSync(d.nodeCtx(), maintenanceParams{}); err != nil {
		slog.Warn("maintenance", "err", err)
	}
}

// maintenanceCommand starts or ends maintenance of a stack, on one node or
// wherever it runs, or of a node.
func (st *store) maintenanceCommand(ctx context.Context, c cliCommand, db database, stacks string, b backend) error {
	flags := newFlags("maintenance")
	sel := selection{stack: c.target}
	if c.group == "stack" {
		flags.StringVar(&sel.node, "node", "", "each and global stacks: only act on this node")
	} else {
		sel = selection{node: c.target}
	}
	pos, err := parseArgs(flags, c.args)
	if err != nil {
		return err
	}
	if len(pos) != 1 || pos[0] != "on" && pos[0] != "off" {
		return errors.New(usage)
	}
	on := pos[0] == "on"
	set := func(nodes []string, host string) []string {
		nodes = without(nodes, host)
		if on {
			nodes = append(nodes, host)
			slices.Sort(nodes)
		}
		return nodes
	}

	var hosts []string
	if c.group == "node" {
		i := slices.IndexFunc(st.members(), func(m string) bool { return strings.EqualFold(m, c.target) })
		if i < 0 {
			return fmt.Errorf("%s is not a member", c.target)
		}
		hosts = []string{st.members()[i]}
		st.state.Maintenance = set(st.state.Maintenance, hosts[0])
	} else {
		s, ok := db[c.target]
		if !ok {
			return fmt.Errorf("unregistered stack %q", c.target)
		}
		targets := s.targets()
		if !on {
			// Nodes that left the placement are only taken down afterwards.
			targets = append(targets, slices.DeleteFunc(slices.Clone(s.Maintenance), func(h string) bool { return hasNode(targets, h) })...)
		}
		for _, h := range targets {
			if sel.has(c.target, h) {
				hosts = append(hosts, h)
				s.Maintenance = set(s.Maintenance, h)
			}
		}
		if len(hosts) == 0 {
			return fmt.Errorf("%s does not run on %s", c.target, sel.node)
		}
		db[c.target] = s
	}
	if err := st.save(db); err != nil {
		return err
	}
	verb, wait := "ending", 0
	if on {
		verb, wait = "starting", int(maintenanceWait/time.Second)
	}
	var errs []error
	for _, h := range hosts {
		step(output, c.target, verb+" maintenance on ", nodeSpan(h))
		if err := syncMaintenanceOn(h, maintenanceParams{Wait: wait}); err != nil {
			errs = append(errs, fmt.Errorf("maintenance is recorded but not fully applied; it is retried every minute: %w", err))
		}
		if !on && c.group == "stack" && hasNode(st.state.Maintenance, h) {
			warnf(output, "%s stays in maintenance on %s until that of the node ends", c.target, h)
		}
	}
	if !on {
		if err := st.pullRefresh(ctx, db, stacks, b, sel); err != nil {
			errs = append(errs, fmt.Errorf("maintenance ended, but not every deferred change was applied: %w", err))
		}
	}
	return errors.Join(errs...)
}

// syncMaintenanceOn applies the recorded maintenance on host. Tests replace it.
var syncMaintenanceOn = func(host string, p maintenanceParams) error {
	_, err := call[none](host, "maintenance.sync", p)
	return err
}
