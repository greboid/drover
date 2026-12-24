package drover

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"time"

	"g5d.dev/drover/internal"
)

type deploymentsReport struct {
	Stack       string
	Deployments []deployment
	Errors      map[string]string `json:",omitempty"`
}

func historyArgs(stack string) []string { return []string{"stack", stack, "history"} }

func historyCommand(ctx context.Context, c cliCommand, dir string, cfg internal.Config, w io.Writer) error {
	flags := newFlags("history")
	node := flags.String("node", "", "only show deployments on this node")
	if err := parseFlags(flags, c.args); err != nil {
		return err
	}
	st, err := readState(dir)
	if err != nil {
		return err
	}
	s, p, err := stackProject(st.Stacks, c.target)
	if err != nil {
		return err
	}
	// A stack that moved leaves history on its former nodes.
	var nodes []string
	for _, n := range slices.Concat(s.targets(), s.nodes(), st.Coordinators) {
		if n != "" && !hasNode(nodes, n) && (*node == "" || strings.EqualFold(n, *node)) {
			nodes = append(nodes, n)
		}
	}
	if len(nodes) == 0 {
		return fmt.Errorf("unknown node %q", *node)
	}
	health, err := nodeHealth(ctx, cfg.Discovery)
	if err != nil {
		warnf(w, "node health: %v", err)
	}
	found, errs := gatherNodes(nodes, health, func(host string) ([]deployment, error) {
		return call[[]deployment](host, "deployments.list", nameParams{p.Name})
	})
	r := deploymentsReport{Stack: c.target, Errors: errs}
	for _, n := range nodes {
		for _, d := range found[n] {
			d.Node = n
			r.Deployments = append(r.Deployments, d)
		}
	}
	slices.SortStableFunc(r.Deployments, func(a, b deployment) int { return b.Time.Compare(a.Time) })
	report(w, msgDeployments, r)
	return nil
}

func (d deployment) When() string { return d.Time.Local().Format(time.DateTime) }

func (d deployment) Duration() string {
	if d.Took == 0 {
		return ""
	}
	return d.Took.Round(time.Second).String()
}

// Outcome is "failed", or the worst state of the services deployed.
func (d deployment) Outcome() string {
	if d.Error != "" {
		return "failed"
	}
	out := ""
	for _, c := range d.Changes {
		if c.State != "removed" {
			out = worseState(out, c.State)
		}
	}
	return cmp.Or(out, "completed")
}

func (d deployment) Tone() string {
	if d.Error != "" {
		return toneBad
	}
	return toneOf(d.Outcome())
}

func (d deployment) Source() string {
	if d.By != "" {
		return d.Trigger + " by " + d.By
	}
	return d.Trigger
}

func (d deployment) Failure() string {
	if d.Error == "" || d.Attempts < 2 {
		return d.Error
	}
	return fmt.Sprintf("%s (%d attempts, last %s)", d.Error, d.Attempts, d.Last.Local().Format(time.DateTime))
}

func shortDigest(d string) string {
	algorithm, sum, ok := strings.Cut(d, ":")
	if !ok {
		return d
	}
	return algorithm + ":" + shortID(sum)
}

func (c imageChange) Digests() string {
	switch {
	case c.State == "removed":
		return shortDigest(c.Previous)
	case c.Previous == "":
		return shortDigest(c.Current)
	case c.Previous == c.Current:
		return shortDigest(c.Current) + " (unchanged)"
	}
	return shortDigest(c.Previous) + " -> " + shortDigest(c.Current)
}

func (c imageChange) Tone() string {
	if c.State == "removed" {
		return toneIdle
	}
	return toneOf(c.State)
}

func renderDeployments(b *strings.Builder, r deploymentsReport) {
	for _, n := range slices.Sorted(maps.Keys(r.Errors)) {
		fmt.Fprintf(b, "%s: %s\n", nodeSpan(n).render(), badStyle.render(diagnosticText(r.Errors[n])))
	}
	if len(r.Deployments) == 0 {
		b.WriteString("no deployments recorded\n")
	}
	for i, d := range r.Deployments {
		if i > 0 {
			b.WriteByte('\n')
		}
		outcome := stateSpan(d.Outcome())
		if d.Error != "" {
			outcome = badSpan("failed")
		}
		fmt.Fprintf(b, "%s  %s  %s  %s", boldStyle.render(d.When()), nodeSpan(d.Node).render(), diagnosticText(d.Source()), outcome.render())
		if took := d.Duration(); took != "" {
			b.WriteString(dimStyle.render("  (" + took + ")"))
		}
		b.WriteByte('\n')
		if c := d.Commit; c != nil {
			fmt.Fprintf(b, "  commit %s %s", c.Short(), diagnosticText(c.Subject))
			if c.Modified {
				b.WriteString(warnStyle.render(" (Compose file modified)"))
			}
			b.WriteByte('\n')
		}
		var t table
		for _, c := range d.Changes {
			state := stateSpan(c.State)
			if c.State == "removed" {
				state = dimSpan(c.State)
			}
			t.row("  "+boldStyle.render(c.Service), dimStyle.render(c.Image), c.Digests(), state.render())
		}
		t.write(b)
		if e := d.Failure(); e != "" {
			for line := range strings.SplitSeq(diagnosticText(e), "\n") {
				fmt.Fprintf(b, "  %s\n", badStyle.render(line))
			}
		}
	}
}
