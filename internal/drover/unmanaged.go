package drover

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/docker/cli/cli/command"
	"github.com/docker/compose/v5/pkg/api"
	"github.com/moby/moby/client"

	"g5d.dev/drover/internal"
)

const (
	unmanagedJob        = "forgejo job"
	unmanagedProject    = "compose project"
	unmanagedLeftover   = "leftover"
	unmanagedStandalone = "standalone"
)

// runnerContainer matches the names Forgejo's runner gives the containers of
// a task: the job's, its steps', and its services', whose names are cut short.
var runnerContainer = regexp.MustCompile(`^(?:FORGEJO|GITEA)-ACTIONS-TASK-(\d+)-(?:.*-JOB-(.+?)(?:_STEP-(.+))?$)?`)

type containerListing struct {
	containerStatus
	Name    string
	Created time.Time
	Ports   []containerPort `json:",omitempty"`
}

func opContainersList(n nodeCtx, _ none) ([]containerListing, error) {
	return withDocker(n, "ps", func(ctx context.Context, d *command.DockerCli) ([]containerListing, error) {
		r, err := d.Client().ContainerList(ctx, client.ContainerListOptions{All: true})
		if err != nil {
			return nil, err
		}
		out := make([]containerListing, 0, len(r.Items))
		for _, c := range r.Items {
			out = append(out, containerListing{
				Project: c.Labels[api.ProjectLabel], Service: c.Labels[api.ServiceLabel], ID: shortID(c.ID), Image: c.Image, State: string(c.State), Health: healthOf(c), Status: c.Status,
				Name:    strings.TrimPrefix(firstName(c.Names), "/"),
				Created: time.Unix(c.Created, 0),
				Ports:   publishedPorts(c.Ports),
			})
		}
		return out, nil
	})
}

// unmanagedRow is a container that is not part of a stack registered to run on its node.
type unmanagedRow struct {
	Node, Name, ID, Image, State, Status string
	Health                               string `json:",omitempty"`
	Kind                                 string
	// Origin is what the container belongs to, if known.
	Origin  string `json:",omitempty"`
	Stack   string `json:",omitempty"`
	Created time.Time
	Ports   []portRow `json:",omitempty"`
}

func (r unmanagedRow) CreatedAt() string { return r.Created.Local().Format(time.DateTime) }

func (r unmanagedRow) Published() string {
	out := make([]string, len(r.Ports))
	for i, p := range r.Ports {
		out[i] = p.Published() + " -> " + p.Target()
	}
	return strings.Join(out, ", ")
}

func (r unmanagedRow) Tone() string { return toneOf(r.State) }

type unmanagedReport struct {
	Containers []unmanagedRow
	Errors     map[string]string `json:",omitempty"`
}

// projectStack returns the stack a Compose project belongs to, and whether
// that stack involves node.
func projectStack(db networkDB, node, project string) (stack string, here bool) {
	if project == "" {
		return "", false
	}
	for _, name := range slices.Sorted(maps.Keys(db.stacks)) {
		s := db.stacks[name]
		if s.Rename != nil && s.Rename.From == project {
			return name, s.renaming(node)
		}
		// A stack whose stored configuration is invalid still has its name.
		if cmp.Or(db.projects[name].Name, name) == project {
			return name, involves(s, node)
		}
	}
	return "", false
}

func unmanagedRows(db database, listings map[string][]containerListing) []unmanagedRow {
	projects := newNetworkDB(db)
	var out []unmanagedRow
	for _, node := range slices.Sorted(maps.Keys(listings)) {
		start := len(out)
		for _, c := range listings[node] {
			stack, here := projectStack(projects, node, c.Project)
			if here {
				continue
			}
			r := unmanagedRow{Node: node, Name: c.Name, ID: c.ID, Image: c.Image, State: c.State, Status: c.Status, Health: c.Health, Stack: stack, Created: c.Created,
				Kind: unmanagedStandalone, Ports: portRows(node, stack, networkContainer{Name: c.Name, Service: c.Service, Ports: c.Ports})}
			job := runnerContainer.FindStringSubmatch(c.Name)
			switch {
			case stack != "":
				r.Kind, r.Origin = unmanagedLeftover, "stack "+stack+", which does not run on "+node
			case c.Project != "":
				r.Kind, r.Origin = unmanagedProject, strings.TrimSuffix(c.Project+"/"+c.Service, "/")
			case job != nil:
				r.Kind, r.Origin = unmanagedJob, "task "+job[1]
				if job[2] != "" {
					r.Origin += ", job " + job[2]
				}
				if job[3] != "" {
					r.Origin += ", step " + job[3]
				}
			}
			out = append(out, r)
		}
		slices.SortFunc(out[start:], func(a, b unmanagedRow) int {
			return cmp.Or(strings.Compare(a.Kind, b.Kind), strings.Compare(a.Origin, b.Origin), strings.Compare(a.Name, b.Name))
		})
	}
	return out
}

func unmanagedCommand(ctx context.Context, c cliCommand, dir string, cfg internal.Config, w io.Writer) error {
	flags := newFlags("unmanaged")
	node := flags.String("node", "", "only this node")
	if err := parseFlags(flags, c.args); err != nil {
		return err
	}
	st, err := readState(dir)
	if err != nil {
		return err
	}
	nodes := volumeNodes(st)
	if *node != "" {
		i := slices.IndexFunc(nodes, func(n string) bool { return strings.EqualFold(n, *node) })
		if i < 0 {
			return fmt.Errorf("unknown node %q", *node)
		}
		nodes = nodes[i : i+1]
	}
	health, err := nodeHealth(ctx, cfg.Discovery)
	if err != nil {
		warnf(w, "node health: %v", err)
	}
	listings, errs := gatherNodes(nodes, health, func(n string) ([]containerListing, error) {
		return call[[]containerListing](n, "containers.list", nil)
	})
	report(w, msgUnmanaged, unmanagedReport{Containers: unmanagedRows(st.Stacks, listings), Errors: errs})
	return nil
}

func renderUnmanaged(b *strings.Builder, r unmanagedReport) {
	for _, n := range slices.Sorted(maps.Keys(r.Errors)) {
		b.WriteString(warnStyle.bold().render("warning:") + " " + n + ": " + diagnosticText(r.Errors[n]) + "\n")
	}
	if len(r.Containers) == 0 {
		b.WriteString("no unmanaged containers\n")
		return
	}
	var t table
	t.header("NODE", "CONTAINER", "KIND", "ORIGIN", "STATE", "STATUS", "CREATED", "IMAGE", "PORTS")
	for _, c := range r.Containers {
		kind := dimSpan(c.Kind)
		if c.Kind == unmanagedLeftover {
			kind = warnSpan(c.Kind)
		}
		t.row(nodeStyle.render(c.Node), boldStyle.render(c.Name), renderSpans([]span{kind}), cmp.Or(c.Origin, "-"), renderSpans([]span{stateSpan(c.State)}), c.Status, c.CreatedAt(), c.Image, cmp.Or(c.Published(), "-"))
	}
	t.write(b)
}
