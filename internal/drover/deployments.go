package drover

import (
	"bytes"
	"cmp"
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

	cerrdefs "github.com/containerd/errdefs"
	"github.com/docker/cli/cli/command"
	"github.com/docker/compose/v5/pkg/api"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"

	"g5d.dev/drover/internal"
)

const (
	deploymentsName = "deployments"
	// deploymentLimit is how many deployments of a stack each node keeps.
	deploymentLimit = 50
	// engineJobLabel marks the containers of job runs.
	engineJobLabel = "com.docker.job.id"

	triggerAdze     = "adze"
	triggerExternal = "external"
)

// deployment is a Compose up that failed or replaced containers on a node.
type deployment struct {
	Node string `json:",omitempty"`
	Time time.Time
	Took time.Duration `json:",omitempty"`
	// Trigger is the drover command, triggerAdze or triggerExternal, and By
	// the host that ran the command.
	Trigger string
	By      string        `json:",omitempty"`
	Commit  *stackCommit  `json:",omitempty"`
	Changes []imageChange `json:",omitempty"`
	Error   string        `json:",omitempty"`
	// Attempts counts failures in a row with the same trigger and commit, the
	// latest at Last.
	Attempts int       `json:",omitempty"`
	Last     time.Time `json:",omitzero"`
}

// imageChange is a service whose containers a deployment created or removed.
type imageChange struct {
	Service string
	Image   string `json:",omitempty"`
	// Previous and Current are digests; Previous is empty when unknown.
	Previous string `json:",omitempty"`
	Current  string `json:",omitempty"`
	State    string
}

// deployedService is what a service last ran on a node.
type deployedService struct {
	Containers             []string
	Image, ImageID, Digest string
	State                  string    `json:"-"`
	Created                time.Time `json:"-"`
}

// deploymentLog is a project's file in the deployments directory, newest
// deployment first.
type deploymentLog struct {
	Services    map[string]deployedService
	Deployments []deployment
}

// deploymentsMu guards the files in the deployments directory.
var deploymentsMu sync.Mutex

func (n nodeCtx) deploymentsFile(project string) string {
	return filepath.Join(n.dir, deploymentsName, project+".json")
}

func readDeployments(n nodeCtx, project string) (deploymentLog, bool, error) {
	l := deploymentLog{Services: map[string]deployedService{}}
	raw, err := os.ReadFile(n.deploymentsFile(project))
	if errors.Is(err, fs.ErrNotExist) {
		return l, false, nil
	}
	if err == nil {
		err = json.Unmarshal(raw, &l)
	}
	if l.Services == nil {
		l.Services = map[string]deployedService{}
	}
	return l, err == nil, err
}

func (l *deploymentLog) save(n nodeCtx, project string) error {
	l.Deployments = l.Deployments[:min(len(l.Deployments), deploymentLimit)]
	raw, err := json.Marshal(l)
	if err != nil {
		return err
	}
	file := n.deploymentsFile(project)
	if old, err := os.ReadFile(file); err == nil && bytes.Equal(old, raw) {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		return err
	}
	return internal.WriteAtomic(file, raw, 0o600)
}

func (old deployedService) replaced(now deployedService) bool {
	return slices.ContainsFunc(now.Containers, func(id string) bool { return !slices.Contains(old.Containers, id) })
}

// stale reports whether services has containers l has not recorded, or
// results for a health check that was still starting.
func (l *deploymentLog) stale(services map[string]deployedService) bool {
	for name, s := range services {
		if l.Services[name].replaced(s) {
			return true
		}
	}
	return l.settle(services)
}

// settle records the state of services that were starting when last deployed.
func (l *deploymentLog) settle(services map[string]deployedService) bool {
	if len(l.Deployments) == 0 {
		return false
	}
	settled := false
	for i, c := range l.Deployments[0].Changes {
		s, ok := services[c.Service]
		if ok && c.State == string(container.Starting) && s.State != c.State && !l.Services[c.Service].replaced(s) {
			l.Deployments[0].Changes[i].State = s.State
			settled = true
		}
	}
	return settled
}

// update makes services the last deployed and returns what changed. Services
// without containers count as removed only with removed set.
func (l *deploymentLog) update(services map[string]deployedService, removed bool) []imageChange {
	var out []imageChange
	for _, name := range slices.Sorted(maps.Keys(services)) {
		old, now := l.Services[name], services[name]
		if old.replaced(now) {
			out = append(out, imageChange{Service: name, Image: now.Image, Previous: old.Digest, Current: now.Digest, State: now.State})
		} else {
			// A tag moved since does not change what the containers run.
			now.Image, now.ImageID, now.Digest = old.Image, old.ImageID, old.Digest
		}
		l.Services[name] = now
	}
	if removed {
		for _, name := range slices.Sorted(maps.Keys(l.Services)) {
			if _, ok := services[name]; !ok {
				out = append(out, imageChange{Service: name, Image: l.Services[name].Image, Previous: l.Services[name].Digest, State: "removed"})
				delete(l.Services, name)
			}
		}
	}
	return out
}

// add records d, merging a retry that failed again without changing anything.
func (l *deploymentLog) add(d deployment) {
	var last *deployment
	if len(l.Deployments) > 0 {
		last = &l.Deployments[0]
	}
	failed := last != nil && last.Error != ""
	switch {
	case len(d.Changes) > 0:
	case d.Error == "" && !failed:
		return
	case d.Error != "" && failed && last.Trigger == d.Trigger && last.Commit.same(d.Commit):
		last.Error, last.Attempts, last.Last = d.Error, max(last.Attempts, 1)+1, d.Time
		return
	}
	l.Deployments = slices.Insert(l.Deployments, 0, d)
}

func stateOf(c container.Summary) string {
	switch health := healthOf(c); {
	case c.State == container.StateRunning && health != "":
		return health
	case c.State == container.StateExited:
		m := exitCode.FindStringSubmatch(c.Status)
		if m == nil {
			return "exited"
		}
		if m[1] == "0" {
			return "completed"
		}
		return "exited with code " + m[1]
	}
	return string(c.State)
}

func worseState(a, b string) string {
	if a == "" || toneRank[toneOf(b)] > toneRank[toneOf(a)] {
		return b
	}
	return a
}

// deployedServices returns the services with containers on n by project, or
// those of one project. Images are resolved only for one project.
func deployedServices(n nodeCtx, project string) (map[string]map[string]deployedService, error) {
	return withDocker(n, "deployments", func(ctx context.Context, d *command.DockerCli) (map[string]map[string]deployedService, error) {
		ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		label := api.ProjectLabel
		if project != "" {
			label += "=" + project
		}
		r, err := d.Client().ContainerList(ctx, client.ContainerListOptions{All: true, Filters: make(client.Filters).Add("label", label)})
		if err != nil {
			return nil, err
		}
		out := map[string]map[string]deployedService{}
		for _, c := range r.Items {
			name, service := c.Labels[api.ProjectLabel], c.Labels[api.ServiceLabel]
			if _, job := c.Labels[engineJobLabel]; job || name == "" || service == "" || c.Labels[api.OneoffLabel] == "True" {
				continue
			}
			if out[name] == nil {
				out[name] = map[string]deployedService{}
			}
			s := out[name][service]
			s.Containers = append(s.Containers, shortID(c.ID))
			slices.Sort(s.Containers)
			s.State = worseState(s.State, stateOf(c))
			if created := time.Unix(c.Created, 0); s.ImageID == "" || created.After(s.Created) {
				s.Created, s.ImageID, s.Image = created, c.ImageID, c.Image
				if project != "" {
					if s.Image, s.Digest, err = containerImage(ctx, d, c); err != nil {
						return nil, err
					}
				}
			}
			out[name][service] = s
		}
		return out, nil
	})
}

// containerImage returns the reference c was created from and the digest it
// was pulled by, or its image ID when it has none.
func containerImage(ctx context.Context, d *command.DockerCli, c container.Summary) (ref, digest string, err error) {
	ref = c.Image
	// Docker lists a container by image ID once its tag has moved.
	if strings.HasPrefix(ref, "sha256:") {
		r, err := d.Client().ContainerInspect(ctx, c.ID, client.ContainerInspectOptions{})
		if err != nil && !cerrdefs.IsNotFound(err) {
			return "", "", err
		}
		if err == nil && r.Container.Config != nil {
			ref = cmp.Or(r.Container.Config.Image, ref)
		}
	}
	r, err := d.Client().ImageInspect(ctx, c.ImageID)
	if cerrdefs.IsNotFound(err) {
		return ref, c.ImageID, nil
	}
	if err != nil {
		return "", "", err
	}
	repo, _, _ := strings.Cut(ref, "@")
	if i := strings.LastIndex(repo, ":"); i > strings.LastIndex(repo, "/") {
		repo = repo[:i]
	}
	digest = c.ImageID
	for i, full := range r.RepoDigests {
		name, sum, ok := strings.Cut(full, "@")
		if ok && (i == 0 || name == repo) {
			digest = sum
		}
	}
	return ref, digest, nil
}

func deployStack(n nodeCtx, p composeParams) error {
	note := func(err error) {
		if err != nil {
			slog.Warn("record deployment", "project", p.Project, "err", err)
		}
	}
	// Changes made since the last check are not this deployment's.
	note(observeDeployment(n, p.Project, p.File))
	d := deployment{Time: time.Now(), Trigger: cmp.Or(p.Trigger, "drover"), By: p.TriggeredBy}
	err := composeRun(n, p)
	d.Took = time.Since(d.Time).Round(time.Millisecond)
	if err != nil {
		d.Error = err.Error()
	}
	// Record it even when the daemon is stopping.
	n.ctx = context.WithoutCancel(n.ctx)
	note(recordDeployment(n, p.Project, p.File, d))
	return err
}

func recordDeployment(n nodeCtx, project, file string, d deployment) error {
	all, scanErr := deployedServices(n, project)
	if scanErr != nil && d.Error == "" {
		return scanErr
	}
	deploymentsMu.Lock()
	defer deploymentsMu.Unlock()
	l, _, err := readDeployments(n, project)
	if err != nil {
		return err
	}
	if scanErr == nil {
		d.Changes = l.update(all[project], d.Error == "")
	}
	d.Commit = noteCommit(n, file)
	l.add(d)
	return errors.Join(scanErr, l.save(n, project))
}

// observeDeployment records containers of project that drover did not create.
// The first time, it only notes what runs. The caller holds the stack's lock.
func observeDeployment(n nodeCtx, project, file string) error {
	all, err := deployedServices(n, project)
	if err != nil {
		return err
	}
	services := all[project]
	deploymentsMu.Lock()
	defer deploymentsMu.Unlock()
	l, known, err := readDeployments(n, project)
	if err != nil {
		return err
	}
	l.settle(services)
	before := maps.Clone(l.Services)
	changes := l.update(services, false)
	if known && len(changes) > 0 {
		d := deployment{Trigger: triggerExternal, Changes: changes}
		for _, c := range changes {
			if created := services[c.Service].Created; created.After(d.Time) {
				d.Time = created
			}
			if d.Trigger != triggerAdze && updatedByAdze(n, project, before[c.Service], services[c.Service]) {
				d.Trigger = triggerAdze
			}
		}
		d.Commit = noteCommit(n, file)
		l.add(d)
	}
	return l.save(n, project)
}

// updatedByAdze reports whether the image now replaced is kept for rollback.
// Drover's own updates also keep it, but are recorded when they run.
func updatedByAdze(n nodeCtx, project string, before, now deployedService) bool {
	if before.ImageID == "" || before.ImageID == now.ImageID {
		return false
	}
	kept, err := opImageID(n, imageParams{rollbackRef(project, now.Image)})
	return err == nil && kept.ID == before.ImageID
}

func noteCommit(n nodeCtx, file string) *stackCommit {
	c, err := commitOf(n.ctx, filepath.Join(n.dir, stacksName), file)
	if err != nil {
		if !errors.Is(err, errNoCheckout) {
			slog.Warn("find commit", "file", file, "err", err)
		}
		return nil
	}
	return &c
}

// observeDeployments records deployments made outside drover, such as by Adze.
func (d *daemon) observeDeployments() {
	st, err := readState(d.dir)
	if err != nil {
		return
	}
	n := d.nodeCtx()
	all, err := deployedServices(n, "")
	if err != nil {
		// The container check reports that Docker does not answer.
		return
	}
	for name, p := range localProjects(st.Stacks, d.name) {
		s := st.Stacks[name]
		if s.File == nil || s.renaming(d.name) || len(all[p.Name]) == 0 {
			continue
		}
		if err := d.observe(n, p.Name, s.File.Path, all[p.Name]); err != nil {
			slog.Warn("record deployment", "project", p.Name, "err", err)
		}
	}
}

func (d *daemon) observe(n nodeCtx, project, file string, services map[string]deployedService) error {
	deploymentsMu.Lock()
	l, known, err := readDeployments(n, project)
	deploymentsMu.Unlock()
	if err != nil || known && !l.stale(services) {
		return err
	}
	// Whoever is deploying the stack holds its lock; the next check sees the result.
	lock, err := tryLockStack(filepath.Dir(file))
	switch {
	case errors.Is(err, syscall.EWOULDBLOCK):
		return nil
	case err != nil:
		return err
	case lock != nil:
		defer lock.Close()
	}
	return observeDeployment(n, project, file)
}

func opDeployments(n nodeCtx, p nameParams) ([]deployment, error) {
	if !ident.MatchString(p.Name) {
		return nil, fmt.Errorf("invalid project %q", p.Name)
	}
	deploymentsMu.Lock()
	defer deploymentsMu.Unlock()
	l, _, err := readDeployments(n, p.Name)
	return l.Deployments, err
}

// renameDeployments keeps the history of a renamed project.
func renameDeployments(n nodeCtx, from, to string) error {
	deploymentsMu.Lock()
	defer deploymentsMu.Unlock()
	err := os.Rename(n.deploymentsFile(from), n.deploymentsFile(to))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

// trigger is the command deployments are recorded with; like output, the
// daemon sets it for each operation.
var trigger operation

func triggeredBy(args []string, client string) func() {
	previous := trigger
	trigger = operation{Args: args, Client: client}
	return func() { trigger = previous }
}

// Omit flags from deployment history because they may contain ciphertext.
func (o operation) triggerName() string {
	args := o.Args
	if i := slices.IndexFunc(args, func(a string) bool { return strings.HasPrefix(a, "-") }); i >= 0 {
		args = args[:i]
	}
	return strings.Join(args, " ")
}
