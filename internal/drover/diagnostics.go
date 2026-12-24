package drover

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/charmbracelet/x/ansi"
	cerrdefs "github.com/containerd/errdefs"
	"github.com/docker/cli/cli/command"
	"github.com/docker/compose/v5/pkg/api"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"

	"g5d.dev/drover/internal"
)

type diagnosticsParams struct{ Project, Service string }

// A diagnostic contains only runtime state and health results. The full
// Docker inspect response can include environment values and other secrets.
type containerDiagnostic struct {
	Node, Service, ID, Name    string
	InspectError               string `json:",omitempty"`
	State, Error               string `json:",omitempty"`
	Restarts                   int
	OOMKilled                  bool
	ExitCode                   *int              `json:",omitempty"`
	Created, Started, Finished time.Time         `json:",omitzero"`
	Health                     *healthDiagnostic `json:",omitempty"`
}

type healthDiagnostic struct {
	Status        string
	FailingStreak int
	Checks        []healthProbe `json:",omitempty"`
}

type healthProbe struct {
	Start, End time.Time
	ExitCode   int
	Output     string `json:",omitempty"`
}

type diagnosticsReport struct {
	Stack, Service string
	Containers     []containerDiagnostic
	Empty          []string          `json:",omitempty"`
	Errors         map[string]string `json:",omitempty"`
}

func dockerTime(s string) time.Time {
	t, _ := time.Parse(time.RFC3339Nano, s)
	return t
}

func diagnosticOf(c container.Summary, r container.InspectResponse) containerDiagnostic {
	d := containerDiagnostic{
		Service: c.Labels[api.ServiceLabel], ID: shortID(c.ID),
		Name:     strings.TrimPrefix(cmp.Or(r.Name, firstName(c.Names)), "/"),
		Restarts: r.RestartCount, Created: dockerTime(r.Created),
	}
	if r.State == nil {
		d.InspectError = "Docker did not report container state"
		return d
	}
	state := r.State
	d.State, d.Error = string(state.Status), state.Error
	d.OOMKilled = state.OOMKilled
	d.Started, d.Finished = dockerTime(state.StartedAt), dockerTime(state.FinishedAt)
	// ExitCode can be zero for a currently running container, including one
	// restarted after a failure. Only display it when Docker reports an exit.
	if state.Status == container.StateExited || state.Status == container.StateDead || state.Restarting || state.Status == container.StateRestarting || !state.Running && !d.Finished.IsZero() {
		d.ExitCode = &state.ExitCode
	}
	if h := state.Health; h != nil && h.Status != container.NoHealthcheck {
		d.Health = &healthDiagnostic{Status: string(h.Status), FailingStreak: h.FailingStreak}
		// Docker retains a short history, oldest first. Show the latest first.
		for _, log := range slices.Backward(h.Log) {
			if log != nil {
				d.Health.Checks = append(d.Health.Checks, healthProbe{log.Start, log.End, log.ExitCode, log.Output})
			}
		}
	} else if r.Config != nil && r.Config.Healthcheck != nil && len(r.Config.Healthcheck.Test) > 0 && r.Config.Healthcheck.Test[0] != "NONE" {
		// A configured check can have no runtime results yet (e.g. a created
		// container). Report that without exposing the healthcheck command.
		d.Health = &healthDiagnostic{Status: "not reported"}
	}
	return d
}

func opProjectDiagnostics(n nodeCtx, p diagnosticsParams) ([]containerDiagnostic, error) {
	if !ident.MatchString(p.Project) || p.Service != "" && !serviceName.MatchString(p.Service) {
		return nil, errors.New("invalid diagnostic selection")
	}
	return withDocker(n, "diagnostics", func(ctx context.Context, d *command.DockerCli) ([]containerDiagnostic, error) {
		ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		filters := make(client.Filters).Add("label", api.ProjectLabel+"="+p.Project)
		if p.Service != "" {
			filters = filters.Add("label", api.ServiceLabel+"="+p.Service)
		}
		cs, err := d.Client().ContainerList(ctx, client.ContainerListOptions{All: true, Filters: filters})
		if err != nil {
			return nil, err
		}
		out := make([]containerDiagnostic, 0, len(cs.Items))
		for _, c := range cs.Items {
			r, err := d.Client().ContainerInspect(ctx, c.ID, client.ContainerInspectOptions{})
			if cerrdefs.IsNotFound(err) {
				continue
			}
			if err != nil {
				out = append(out, containerDiagnostic{Service: c.Labels[api.ServiceLabel], ID: shortID(c.ID), Name: strings.TrimPrefix(firstName(c.Names), "/"), InspectError: err.Error()})
				continue
			}
			out = append(out, diagnosticOf(c, r.Container))
		}
		return out, nil
	})
}

func diagnosticsArgs(stack, service, node string) []string {
	args := []string{"stack", stack, "diagnostics"}
	if service != "" {
		args = append(args, service)
	}
	return withNode(args, node)
}

func diagnosticsCommand(ctx context.Context, c cliCommand, dir string, cfg internal.Config, w io.Writer) error {
	flags := newFlags("diagnostics")
	node := flags.String("node", "", "only inspect containers on this node")
	pos, err := parseArgs(flags, c.args)
	if err != nil {
		return err
	}
	if len(pos) > 1 {
		return errors.New("diagnostics takes at most one service or job")
	}
	db, err := loadDB(dir)
	if err != nil {
		return err
	}
	s, project, err := stackProject(db, c.target)
	if err != nil {
		return err
	}
	p := diagnosticsParams{Project: project.Name}
	if len(pos) == 1 {
		p.Service = pos[0]
		_, service := project.Services[p.Service]
		_, job := project.Jobs[p.Service]
		if !service && !job {
			return fmt.Errorf("%s has no service or job %q", c.target, p.Service)
		}
	}
	// Inspect the usual targets and any nodes retaining containers during a
	// move or drain. With an explicit node, other placement nodes are useful
	// for diagnosing a stray container as well.
	nodes := slices.Concat(s.targets(), s.Drain)
	if *node != "" {
		nodes = s.nodes()
	}
	if s.Move != nil {
		nodes = append(nodes, s.Move.From, s.Move.To)
	}
	if *node != "" {
		nodes = slices.DeleteFunc(nodes, func(n string) bool { return !strings.EqualFold(n, *node) })
	}
	slices.Sort(nodes)
	nodes = slices.Compact(nodes)
	if len(nodes) == 0 {
		return fmt.Errorf("%s has no target node for diagnostics", c.target)
	}
	health, err := nodeHealth(ctx, cfg.Discovery)
	if err != nil {
		warnf(w, "node health: %v", err)
	}
	cs, errs := gatherNodes(nodes, health, func(host string) ([]containerDiagnostic, error) {
		return call[[]containerDiagnostic](host, "project.diagnostics", p)
	})
	r := diagnosticsReport{Stack: c.target, Service: p.Service, Errors: errs}
	for _, n := range nodes {
		rows, ok := cs[n]
		if !ok {
			continue
		}
		if len(rows) == 0 {
			r.Empty = append(r.Empty, n)
		}
		slices.SortFunc(rows, func(a, b containerDiagnostic) int {
			return cmp.Or(strings.Compare(a.Service, b.Service), strings.Compare(a.Name, b.Name), strings.Compare(a.ID, b.ID))
		})
		for _, d := range rows {
			d.Node = n
			r.Containers = append(r.Containers, d)
		}
	}
	report(w, msgDiagnostics, r)
	return nil
}

type diagnosticField struct {
	Label, Value string
	Problem      bool
}

func (d containerDiagnostic) Fields() []diagnosticField {
	if d.InspectError != "" {
		return nil
	}
	oom := "No"
	if d.OOMKilled {
		oom = "Yes"
	}
	out := []diagnosticField{{"State", d.State, d.State == "dead" || d.State == "restarting"}, {"Restarts", strconv.Itoa(d.Restarts), false}, {"OOM killed", oom, d.OOMKilled}}
	for _, row := range []struct {
		label string
		value time.Time
	}{{"Created", d.Created}, {"Started", d.Started}, {"Finished", d.Finished}} {
		if !row.value.IsZero() {
			out = append(out, diagnosticField{row.label, row.value.Local().Format(time.DateTime), false})
		}
	}
	if d.ExitCode != nil {
		out = append(out, diagnosticField{"Exit code", strconv.Itoa(*d.ExitCode), *d.ExitCode != 0})
	}
	if d.Error != "" {
		out = append(out, diagnosticField{"Error", d.Error, true})
	}
	if d.Health == nil {
		out = append(out, diagnosticField{"Healthcheck", "None", false})
	} else {
		out = append(out, diagnosticField{"Healthcheck", cmp.Or(d.Health.Status, "unknown"), d.Health.Status == "unhealthy"})
		if d.Health.Status != "not reported" {
			out = append(out, diagnosticField{"Consecutive failures", strconv.Itoa(d.Health.FailingStreak), d.Health.FailingStreak > 0})
		}
	}
	return out
}

func (p healthProbe) When() string {
	if p.Start.IsZero() {
		return "Unknown time"
	}
	return p.Start.Local().Format(time.DateTime)
}

func (p healthProbe) Text() string { return diagnosticText(p.Output) }

func (p healthProbe) Duration() string {
	if p.Start.IsZero() || p.End.IsZero() || p.End.Before(p.Start) {
		return ""
	}
	return p.End.Sub(p.Start).Round(time.Millisecond).String()
}

// Healthcheck output comes from a container. Keep its lines but strip terminal
// control sequences before displaying them.
func diagnosticText(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) && r != '\n' && r != '\t' {
			return -1
		}
		return r
	}, ansi.Strip(strings.ReplaceAll(s, "\r\n", "\n")))
}

func diagnosticUnavailable(err error) string {
	if err == nil {
		return ""
	}
	line, _, _ := strings.Cut(strings.TrimSpace(err.Error()), "\n")
	return line
}

func renderDiagnostics(b *strings.Builder, r diagnosticsReport) {
	for _, n := range slices.Sorted(maps.Keys(r.Errors)) {
		fmt.Fprintf(b, "%s: %s\n", nodeSpan(n).render(), badStyle.render(diagnosticText(r.Errors[n])))
	}
	for _, n := range r.Empty {
		fmt.Fprintf(b, "%s: no matching containers\n", nodeSpan(n).render())
	}
	for i, c := range r.Containers {
		if i > 0 || len(r.Errors)+len(r.Empty) > 0 {
			b.WriteByte('\n')
		}
		fmt.Fprintf(b, "%s %s (%s)\n", nodeSpan(c.Node).render(), boldStyle.render(diagnosticText(cmp.Or(c.Name, c.Service))), c.ID)
		if c.InspectError != "" {
			fmt.Fprintf(b, "  %s\n", badStyle.render(diagnosticText(c.InspectError)))
			continue
		}
		for _, f := range c.Fields() {
			value := diagnosticText(f.Value)
			if f.Problem {
				value = badStyle.render(value)
			}
			fmt.Fprintf(b, "  %s: %s\n", f.Label, value)
		}
		if c.Health == nil {
			continue
		}
		if len(c.Health.Checks) == 0 {
			b.WriteString("  No healthcheck results yet\n")
		}
		for _, p := range c.Health.Checks {
			result := fmt.Sprintf("exit code %d", p.ExitCode)
			if p.ExitCode != 0 {
				result = badStyle.render(result)
			} else {
				result = goodStyle.render(result)
			}
			fmt.Fprintf(b, "  %s  %s", p.When(), result)
			if took := p.Duration(); took != "" {
				fmt.Fprintf(b, "  (%s)", took)
			}
			b.WriteByte('\n')
			output := strings.TrimSuffix(p.Text(), "\n")
			if output == "" {
				output = "No output"
			}
			for line := range strings.SplitSeq(output, "\n") {
				fmt.Fprintf(b, "    %s\n", line)
			}
		}
	}
}
