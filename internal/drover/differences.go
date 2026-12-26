package drover

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	ccli "github.com/compose-spec/compose-go/v2/cli"
	"github.com/compose-spec/compose-go/v2/types"
	"github.com/compose-spec/compose-go/v2/utils"
	"github.com/docker/cli/cli/command"
	"github.com/docker/compose/v5/pkg/api"
	composesvc "github.com/docker/compose/v5/pkg/compose"
)

const (
	changeCreate   = "create"
	changeRecreate = "recreate"
	changeRestart  = "restart"
	changeRemove   = "remove"
)

// pendingChange is what an apply would do to one service, network or volume.
type pendingChange struct {
	// Kind is service, network or volume.
	Kind, Name, Action string
	Reasons            []string `json:",omitempty"`
	// Dependents are the services that depend on one that is replaced.
	Dependents []string `json:",omitempty"`
}

// stackDifference is how a stack's containers on a node differ from what its
// checkout would start there.
type stackDifference struct {
	Node    string          `json:",omitempty"`
	Changes []pendingChange `json:",omitempty"`
	// Absent is set when the stack has no containers on the node.
	Absent bool `json:",omitempty"`
	// Deployed is the commit of the last successful deployment, and Checkout
	// the current one. They are set only when there are changes.
	Deployed *stackCommit `json:",omitempty"`
	Checkout *stackCommit `json:",omitempty"`
	Error    string       `json:",omitempty"`
}

func (d stackDifference) empty() bool { return len(d.Changes) == 0 && d.Error == "" }

// Commits says what the changes come from, when that is known.
func (d stackDifference) Commits() string {
	c := d.Checkout
	if c == nil {
		return ""
	}
	text := "checkout at " + c.Short() + " " + diagnosticText(c.Subject)
	if c.Modified {
		text += " (Compose file modified)"
	}
	switch {
	case d.Deployed == nil:
	case d.Deployed.Hash == c.Hash:
		text = "same commit as last deployed, " + strings.TrimPrefix(text, "checkout at ")
	default:
		text += ", last deployed " + d.Deployed.Short() + " " + diagnosticText(d.Deployed.Subject)
	}
	return text
}

// differenceParams names a stack to compare. Files are its registered bound files.
type differenceParams struct {
	Project, File string
	Files         []BoundFile `json:",omitempty"`
}

func (s Stack) differenceParams() (differenceParams, bool) {
	p, err := s.project()
	if err != nil || s.File == nil || s.Move != nil {
		return differenceParams{}, false
	}
	return differenceParams{Project: p.Name, File: s.File.Path, Files: s.Files}, true
}

type composeEvents struct {
	mu   sync.Mutex
	seen map[string][]string
}

func (e *composeEvents) Start(context.Context, string) {}
func (e *composeEvents) Done(string, bool)             {}
func (e *composeEvents) On(events ...api.Resource) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, r := range events {
		e.seen[r.ID] = append(e.seen[r.ID], r.Text)
	}
}

// action returns what the statuses of a resource amount to, or "".
func (e *composeEvents) action(id string) string {
	texts := e.seen[id]
	has := func(s string) bool { return slices.Contains(texts, s) }
	switch {
	case has("Recreate"), has(api.StatusRemoving) && has(api.StatusCreating):
		return changeRecreate
	case has(api.StatusCreating):
		return changeCreate
	case has(api.StatusRemoving):
		return changeRemove
	case has(api.StatusStopping):
		return changeRestart
	}
	return ""
}

// compareStack finds what an up of the stack would change, with a dry run of
// Compose. Tests replace it.
var compareStack = func(n nodeCtx, p differenceParams) (stackDifference, error) {
	if !ident.MatchString(p.Project) || !n.inStacks(p.File) {
		return stackDifference{}, fmt.Errorf("invalid stack %q", p.Project)
	}
	files := slices.Clone(p.Files)
	for i, f := range files {
		if !n.inStacks(f.Path) {
			return stackDifference{}, fmt.Errorf("invalid stack file %q", f.Path)
		}
		// The registered revision may not be the one checked out.
		raw, err := os.ReadFile(f.Path)
		if err != nil {
			return stackDifference{}, err
		}
		files[i].Hash = sha256Hex(raw)
	}
	d, err := withDocker(n, "compare", func(ctx context.Context, cli *command.DockerCli) (stackDifference, error) {
		ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		project, err := loadUp(func(fns ...ccli.ProjectOptionsFn) (*types.Project, error) {
			return loadDeployed(ctx, n, p.Project, p.File, files, fns...)
		})
		if err != nil {
			return stackDifference{}, err
		}
		return dryRun(ctx, cli, project)
	})
	if err != nil || len(d.Changes) == 0 {
		return d, err
	}
	d.Checkout = noteCommit(n, p.File)
	deploymentsMu.Lock()
	l, _, err := readDeployments(n, p.Project)
	deploymentsMu.Unlock()
	if err != nil {
		slog.Warn("read deployments", "project", p.Project, "err", err)
		return d, nil
	}
	if i := slices.IndexFunc(l.Deployments, func(d deployment) bool { return d.Error == "" }); i >= 0 {
		d.Deployed = l.Deployments[i].Commit
	}
	return d, nil
}

func dryRun(ctx context.Context, cli command.Cli, project *types.Project) (stackDifference, error) {
	var out stackDifference
	svc, err := newComposeService(cli)
	if err != nil {
		return out, err
	}
	before, err := svc.Ps(ctx, project.Name, api.PsOptions{All: true})
	if err != nil {
		return out, err
	}
	before = slices.DeleteFunc(before, func(c api.ContainerSummary) bool {
		_, job := c.Labels[engineJobLabel]
		return job || c.Labels[api.OneoffLabel] == "True"
	})
	out.Absent = len(before) == 0

	// Compose reaches the engine's jobs past its dry-run client.
	project.Jobs = nil
	for name, s := range project.Services {
		// Only compare with images the node has; a dry run of a pull asks the registry.
		s.PullPolicy = types.PullPolicyNever
		project.Services[name] = s
	}
	opts := createOptions(project, recordedInputsChanged(project, before))
	orphans := opts.RemoveOrphans
	// Found below, as removing them also looks for jobs.
	opts.RemoveOrphans, opts.IgnoreOrphans, opts.SkipProviders = false, true, true
	events := &composeEvents{seen: map[string][]string{}}
	// The dry-run client's record of created containers is not safe for concurrent use.
	dry, err := composesvc.NewComposeService(cli, composesvc.WithPrompt(defaultPrompt), composesvc.WithMaxConcurrency(1), composesvc.WithEventProcessor(events), composesvc.WithDryRun)
	if err != nil {
		return out, err
	}
	if err = dry.Create(ctx, project, opts); err != nil {
		return out, err
	}
	// The dry run lists the containers it would have created beside the current ones.
	after, err := dry.Ps(ctx, project.Name, api.PsOptions{All: true})
	if err != nil {
		return out, err
	}

	ids := map[string]bool{}
	for _, c := range before {
		ids[c.ID] = true
	}
	created := map[string]api.ContainerSummary{}
	for _, c := range after {
		if !ids[c.ID] && c.Labels[api.OneoffLabel] != "True" {
			created[c.Service] = c
		}
	}
	changes := map[string]pendingChange{}
	for _, c := range before {
		_, wanted := project.Services[c.Service]
		_, disabled := project.DisabledServices[c.Service]
		if !wanted && !disabled {
			if orphans {
				changes[c.Service] = pendingChange{Action: changeRemove, Reasons: []string{"no longer in the Compose file"}}
			}
			continue
		}
		action := events.action("Container " + c.Name)
		if action == "" || changes[c.Service].Action == changeRecreate {
			continue
		}
		change := pendingChange{Action: action}
		switch action {
		case changeRecreate:
			change.Reasons = recreateReasons(project, c, created[c.Service])
		case changeRestart:
			change.Reasons = []string{"restarts with a service it depends on"}
		case changeRemove:
			change.Reasons = []string{"fewer replicas"}
		}
		changes[c.Service] = change
	}
	for name := range created {
		if _, ok := changes[name]; !ok {
			change := pendingChange{Action: changeCreate, Reasons: []string{"no container"}}
			if slices.ContainsFunc(before, func(c api.ContainerSummary) bool { return c.Service == name }) {
				change.Reasons = []string{"more replicas"}
			}
			changes[name] = change
		}
	}
	for _, name := range slices.Sorted(maps.Keys(changes)) {
		c := changes[name]
		c.Kind, c.Name = "service", name
		if c.Action == changeRecreate {
			for _, dep := range slices.Sorted(maps.Keys(project.Services)) {
				if _, ok := project.Services[dep].DependsOn[name]; ok && changes[dep].Action == "" {
					c.Dependents = append(c.Dependents, dep)
				}
			}
		}
		out.Changes = append(out.Changes, c)
	}
	for _, id := range slices.Sorted(maps.Keys(events.seen)) {
		kind, name, _ := strings.Cut(id, " ")
		if kind != "Network" && kind != "Volume" {
			continue
		}
		if action := events.action(id); action != "" {
			out.Changes = append(out.Changes, pendingChange{Kind: strings.ToLower(kind), Name: strings.Trim(name, `"`), Action: action})
		}
	}
	return out, nil
}

// recordedInputsChanged is inputsChanged without the containers that carry no
// record of their inputs, such as those Adze created without KEEP_LABELS. An
// apply recreates these too, but whether anything differs is unknown.
func recordedInputsChanged(p *types.Project, containers []api.ContainerSummary) []string {
	var known []api.ContainerSummary
	for _, c := range containers {
		s, ok := p.Services[c.Service]
		if !ok {
			continue
		}
		labels := maps.Clone(s.CustomLabels)
		if labels == nil {
			labels = map[string]string{}
		}
		for _, label := range []string{secretsLabel, filesLabel} {
			if v, ok := c.Labels[label]; ok {
				labels[label] = v
			}
		}
		c.Labels = labels
		known = append(known, c)
	}
	return inputsChanged(p, known)
}

// recreateReasons compares a container with the one that would replace it.
func recreateReasons(p *types.Project, old, next api.ContainerSummary) []string {
	s := p.Services[old.Service]
	var out []string
	recorded := func(label string) bool {
		v, ok := old.Labels[label]
		return ok && v != s.CustomLabels[label]
	}
	image := next.Labels[api.ImageDigestLabel]
	switch {
	case image == "":
		out = append(out, "image "+s.Image+" is not on the node")
	case image != old.Labels[api.ImageDigestLabel]:
		out = append(out, "image "+s.Image+" is different")
	}
	if next.Labels[api.ConfigHashLabel] != old.Labels[api.ConfigHashLabel] {
		out = append(out, "configuration changed")
	}
	if recorded(secretsLabel) {
		out = append(out, "secrets changed")
	}
	if recorded(filesLabel) {
		out = append(out, "mounted files changed")
	}
	if len(out) == 0 {
		out = append(out, "a network, volume or service it uses is replaced")
	}
	return out
}

// createOptions converges project as an apply does, replacing the containers
// of the services in changed even if Compose sees no difference.
func createOptions(project *types.Project, changed []string) api.CreateOptions {
	// Containers and jobs of services removed from the file are cleaned up
	// unless the stack opts out with COMPOSE_IGNORE_ORPHANS.
	ignoreOrphans := utils.StringToBool(project.Environment["COMPOSE_IGNORE_ORPHANS"])
	// Services listed are recreated by force; the rest only when diverged.
	recreate := api.RecreateDiverged
	if len(changed) > 0 {
		recreate = api.RecreateForce
	}
	return api.CreateOptions{
		Services:             changed,
		RemoveOrphans:        !ignoreOrphans,
		IgnoreOrphans:        ignoreOrphans,
		Recreate:             recreate,
		RecreateDependencies: api.RecreateDiverged,
		Inherit:              true,
	}
}

func loadUp(load func(...ccli.ProjectOptionsFn) (*types.Project, error)) (*types.Project, error) {
	project, err := load(ccli.WithoutEnvironmentResolution)
	if err != nil {
		return nil, err
	}
	return project.WithServicesEnvironmentResolved(true)
}

const (
	// differenceTTL is how long the overview uses a comparison.
	differenceTTL = time.Minute
	// differenceWait is how long the overview waits for a first comparison.
	differenceWait = 3 * time.Second
)

// differenceEntry is a stack's last comparison on this node.
type differenceEntry struct {
	d  *stackDifference
	at time.Time
	// running is closed when the comparison in progress ends.
	running chan struct{}
	// gen is raised by a deployment, whose result a comparison begun before it lacks.
	gen int
}

// differenceCache shares comparisons, which take a Compose run each, between
// callers. A stale one is returned while it is made again.
type differenceCache struct {
	mu      sync.Mutex
	entries map[string]*differenceEntry
}

var differences differenceCache

var differenceSlots = make(chan struct{}, 2)

func differenceKey(n nodeCtx, project string) string { return n.dir + "\x00" + project }

func (c *differenceCache) entry(key string) *differenceEntry {
	if c.entries == nil {
		c.entries = map[string]*differenceEntry{}
	}
	if c.entries[key] == nil {
		c.entries[key] = &differenceEntry{}
	}
	return c.entries[key]
}

// refresh begins a comparison unless a recent one exists, and returns a
// channel closed when it ends, or nil when there is a result to use already.
func (c *differenceCache) refresh(n nodeCtx, p differenceParams) <-chan struct{} {
	c.mu.Lock()
	defer c.mu.Unlock()
	e := c.entry(differenceKey(n, p.Project))
	if e.running == nil && (e.d == nil || time.Since(e.at) > differenceTTL) {
		done, gen := make(chan struct{}), e.gen
		e.running = done
		go func() {
			differenceSlots <- struct{}{}
			d := difference(n, p)
			<-differenceSlots
			c.mu.Lock()
			defer c.mu.Unlock()
			if e.gen == gen {
				e.d, e.at = &d, time.Now()
			}
			e.running = nil
			close(done)
		}()
	}
	if e.d != nil {
		return nil
	}
	return e.running
}

func (c *differenceCache) get(n nodeCtx, project string) (stackDifference, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e := c.entries[differenceKey(n, project)]; e != nil && e.d != nil {
		return *e.d, true
	}
	return stackDifference{}, false
}

func (c *differenceCache) put(n nodeCtx, project string, d stackDifference) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e := c.entry(differenceKey(n, project))
	e.d, e.at = &d, time.Now()
}

func (c *differenceCache) forget(n nodeCtx, project string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e := c.entries[differenceKey(n, project)]; e != nil {
		e.d = nil
		e.gen++
	}
}

func difference(n nodeCtx, p differenceParams) stackDifference {
	d, err := compareStack(n, p)
	if err != nil {
		d.Error = err.Error()
	}
	return d
}

func opStackDifference(n nodeCtx, p differenceParams) (stackDifference, error) {
	d := difference(n, p)
	if ident.MatchString(p.Project) {
		differences.put(n, p.Project, d)
	}
	return d, nil
}

// opStackDifferences returns the last comparison of each stack by project,
// leaving out those still to be made.
func opStackDifferences(n nodeCtx, ps []differenceParams) (map[string]stackDifference, error) {
	timeout := time.After(differenceWait)
	var waits []<-chan struct{}
	for _, p := range ps {
		if !ident.MatchString(p.Project) {
			return nil, fmt.Errorf("invalid project %q", p.Project)
		}
		if ch := differences.refresh(n, p); ch != nil {
			waits = append(waits, ch)
		}
	}
wait:
	for _, ch := range waits {
		select {
		case <-ch:
		case <-timeout:
			break wait
		case <-n.ctx.Done():
			return nil, n.ctx.Err()
		}
	}
	out := map[string]stackDifference{}
	for _, p := range ps {
		if d, ok := differences.get(n, p.Project); ok {
			out[p.Project] = d
		}
	}
	return out, nil
}

func stackDifferences(s Stack, health func(string) string) []stackDifference {
	p, ok := s.differenceParams()
	if !ok {
		return nil
	}
	hosts := slices.DeleteFunc(s.targets(), func(h string) bool { return health(h) != "" || s.renaming(h) })
	found, errs := gatherNodes(hosts, health, func(h string) (stackDifference, error) {
		return call[stackDifference](h, "stack.difference", p)
	})
	var out []stackDifference
	for _, h := range hosts {
		d := found[h]
		if e := errs[h]; e != "" {
			d.Error = e
		}
		if d.Node = h; !d.empty() {
			out = append(out, d)
		}
	}
	return out
}

// noteDifferences adds to rows a note for each stack that differs from its
// checkout on a node. Failures are left to the stack's own page.
func noteDifferences(rows []stackRow, db database, health func(string) string) {
	params := map[string][]differenceParams{}
	projects := map[string]string{}
	for name, s := range db {
		p, ok := s.differenceParams()
		if !ok {
			continue
		}
		projects[name] = p.Project
		for _, h := range s.targets() {
			if !s.renaming(h) {
				params[h] = append(params[h], p)
			}
		}
	}
	found, _ := gatherNodes(slices.Sorted(maps.Keys(params)), health, func(h string) (map[string]stackDifference, error) {
		return call[map[string]stackDifference](h, "stacks.differences", params[h])
	})
	for i, r := range rows {
		s, ok := db[r.Name]
		if !ok || r.Unregistered {
			continue
		}
		for _, h := range s.targets() {
			// The state tells when a stack has no containers.
			d, ok := found[h][projects[r.Name]]
			if ok && !d.Absent && len(d.Changes) > 0 {
				rows[i].Notes = append(rows[i].Notes, spans(warnSpan("differs"), " on ", nodeSpan(h), ": "+d.summary()))
			}
		}
	}
}

func (d stackDifference) summary() string {
	byAction := map[string][]string{}
	for _, c := range d.Changes {
		name := c.Name
		if c.Kind != "service" {
			name = c.Kind + " " + name
		}
		byAction[c.Action] = append(byAction[c.Action], name)
	}
	var out []string
	for _, a := range []string{changeCreate, changeRecreate, changeRestart, changeRemove} {
		if names := byAction[a]; len(names) > 0 {
			out = append(out, a+" "+strings.Join(names, ", "))
		}
	}
	return strings.Join(out, "; ")
}

func (c pendingChange) Tone() string {
	if c.Action == changeCreate {
		return toneIdle
	}
	return toneWarn
}

func (c pendingChange) Why() string { return strings.Join(c.Reasons, ", ") }

func (c pendingChange) UsedBy() string { return strings.Join(c.Dependents, ", ") }

func renderDifferences(b *strings.Builder, ds []stackDifference) {
	for _, d := range ds {
		fmt.Fprintf(b, "\n%s %s\n", boldStyle.render("an apply would change on"), nodeSpan(d.Node).render())
		if d.Error != "" {
			b.WriteString("  " + badStyle.render("cannot compare: "+diagnosticText(d.Error)) + "\n")
			continue
		}
		var t table
		for _, c := range d.Changes {
			why := diagnosticText(c.Why())
			if len(c.Dependents) > 0 {
				why += dimStyle.render(" (used by " + c.UsedBy() + ")")
			}
			name := c.Name
			if c.Kind != "service" {
				name = c.Kind + " " + name
			}
			t.row("  "+warnStyle.render(c.Action), boldStyle.render(diagnosticText(name)), why)
		}
		t.write(b)
		if text := d.Commits(); text != "" {
			b.WriteString("  " + dimStyle.render(text) + "\n")
		}
	}
}
