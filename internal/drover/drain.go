package drover

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
)

// errPinned marks a stack whose placement leaves it nowhere to go.
var errPinned = errors.New("placement allows no other node")

type plannedMove struct{ name, to string }

// drainCommand moves every singleton off node, or with back set returns those
// an earlier drain moved off it. Every stack is checked before any moves.
func drainCommand(node string, back bool, args []string, db database, write func(Stack) error, b backend) error {
	verb := "drain"
	if back {
		verb = "undrain"
	}
	flags := newFlags(verb)
	var opts runOptions
	var pre preflightOptions
	var to string
	opts.flags(flags, true)
	flags.BoolVar(&pre.dryRun, "dry-run", false, "run preflight only")
	flags.BoolVar(&pre.skipVersion, "skip-compose-version-check", false, "skip the Compose version comparison")
	flags.BoolVar(&pre.replace, "replace-volumes", false, "delete the stacks' volumes already on the destination")
	skip := flags.Bool("skip-pinned", false, "leave stacks whose placement allows no other node")
	if !back {
		flags.StringVar(&to, "to", "", "the node to move stacks to")
	}
	if err := parseFlags(flags, args); err != nil {
		return err
	}
	if strings.EqualFold(to, node) {
		return fmt.Errorf("cannot drain %s to itself", node)
	}
	known := func(n string) bool {
		for _, s := range db {
			if slices.ContainsFunc(s.nodes(), func(h string) bool { return strings.EqualFold(h, n) }) {
				return true
			}
		}
		return false
	}
	for _, n := range []string{node, to} {
		if n != "" && !known(n) {
			return fmt.Errorf("no stack is placed on %s", n)
		}
	}

	var moves []plannedMove
	var blocked []error
	var staying []string
	for _, name := range slices.Sorted(maps.Keys(db)) {
		s := db[name]
		if s.multi() {
			if !back && (selection{node: node}).covers(s) {
				staying = append(staying, name)
			}
			continue
		}
		if m := s.Move; m != nil {
			if strings.EqualFold(m.From, node) || strings.EqualFold(m.To, node) {
				blocked = append(blocked, fmt.Errorf("%s: a move %s -> %s is unfinished; resume or abort it first", name, m.From, m.To))
			}
			continue
		}
		if back && !strings.EqualFold(s.DrainedFrom, node) || !back && !strings.EqualFold(s.Owner, node) {
			continue
		}
		dest, err := drainDestination(s, node, to, back, b, pre)
		switch {
		case err == nil:
			step(output, name, "can move ", nodeSpan(s.Owner), " -> ", nodeSpan(dest))
			moves = append(moves, plannedMove{name, dest})
		case *skip && errors.Is(err, errPinned):
			warnf(output, "%s stays on %s: %v", name, s.Owner, err)
			staying = append(staying, name)
		default:
			blocked = append(blocked, fmt.Errorf("%s: %w", name, err))
		}
	}
	if len(blocked) > 0 {
		err := fmt.Errorf("nothing was moved:\n%w", errors.Join(blocked...))
		if errors.Is(err, errPinned) {
			err = fmt.Errorf("%w\nadd nodes to a stack's placement, or leave those stacks with --skip-pinned", err)
		}
		if errors.Is(err, errVolumeExists) {
			err = fmt.Errorf("%w\ndelete volumes already on the destination with --replace-volumes", err)
		}
		return err
	}
	if pre.dryRun {
		stepf(output, node, "dry run complete: %d to move", len(moves))
		return nil
	}
	for i, m := range moves {
		s := db[m.name]
		if !back && s.DrainedFrom == "" {
			s.DrainedFrom = s.Owner
		}
		step(output, m.name, fmt.Sprintf("moving (%d of %d) ", i+1, len(moves)), nodeSpan(s.Owner), " -> ", nodeSpan(m.to))
		if err := migrate(s, m.to, b, write, opts, pre); err != nil {
			fix := ""
			if db[m.name].Move != nil {
				fix = fmt.Sprintf("drover resume %s or drover abort %s, then ", m.name, m.name)
			}
			return fmt.Errorf("%s: %w\nmoved %d of %d; fix the cause, then run %sdrover node %s %s again", m.name, err, i, len(moves), fix, node, verb)
		}
	}
	stepf(output, node, "%s complete: %d moved", verb, len(moves))
	if len(staying) > 0 {
		stepf(output, node, "still placed here: %s", strings.Join(staying, ", "))
	}
	return nil
}

func (sel selection) covers(s Stack) bool {
	return slices.ContainsFunc(s.targets(), func(h string) bool { return sel.has("", h) })
}

// drainDestination returns the first node in s's placement that passes the
// checks of a move: node when going back, else one other than the owner.
func drainDestination(s Stack, node, to string, back bool, b backend, pre preflightOptions) (string, error) {
	if _, err := s.project(); err != nil {
		return "", err
	}
	var errs []error
	for _, n := range s.Meta.Placement.Nodes {
		if strings.EqualFold(n, s.Owner) || back && !strings.EqualFold(n, node) || to != "" && !strings.EqualFold(n, to) {
			continue
		}
		err := checkMove(s, n, b, pre)
		if err == nil {
			return n, nil
		}
		errs = append(errs, fmt.Errorf("to %s: %w", n, err))
	}
	if len(errs) > 0 {
		return "", errors.Join(errs...)
	}
	allowed := strings.Join(s.Meta.Placement.Nodes, ", ")
	if want := to; back || want != "" {
		if back {
			want = node
		}
		return "", fmt.Errorf("%w: wanted %s, allowed on %s", errPinned, want, allowed)
	}
	return "", fmt.Errorf("%w: allowed on %s", errPinned, allowed)
}
