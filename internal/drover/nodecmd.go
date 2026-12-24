package drover

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
)

type nodeCommand struct {
	verb string
	wait bool
	// anywhere allows a singleton whose owner left its placement.
	anywhere bool
	// starts marks commands that start a stopped stack.
	starts bool
	// dns points records at the owner, so skips multi-node stacks and, when
	// selecting more than one stack, stacks without vhosts.
	dns bool
	// pull fetches images for every target before any run, which is skipped where it failed.
	pull bool
	run  func(b backend, s Stack, host string, o runOptions, write func(Stack) error) error
}

var nodeCommands = map[string]nodeCommand{
	"apply": {verb: "applying", wait: true, starts: true, run: func(b backend, s Stack, h string, o runOptions, write func(Stack) error) error {
		if err := b.start(s.on(h), o.wait); err != nil {
			return err
		}
		return markStarted(&s, h, write)
	}},
	// Pulling everything first keeps registries served by a stack reachable.
	"update": {verb: "updating", wait: true, starts: true, pull: true, run: func(b backend, s Stack, h string, o runOptions, _ func(Stack) error) error {
		return b.start(s.on(h), o.wait)
	}},
	"start": {verb: "starting", wait: true, starts: true, run: func(b backend, s Stack, h string, o runOptions, _ func(Stack) error) error {
		return b.start(s.on(h), o.wait)
	}},
	"stop": {verb: "stopping", anywhere: true, run: func(b backend, s Stack, h string, _ runOptions, write func(Stack) error) error {
		if err := hold(&s, h, write); err != nil {
			return err
		}
		return b.halt(s.on(h))
	}},
	"rollback": {verb: "rolling back", wait: true, starts: true, run: func(b backend, s Stack, h string, o runOptions, _ func(Stack) error) error {
		if err := b.rollback(s.on(h)); err != nil {
			return err
		}
		return b.start(s.on(h), o.wait)
	}},
	"restart": serviceCommand("restart", nil),
	"dns": {verb: "updating DNS", dns: true, run: func(b backend, s Stack, h string, o runOptions, _ func(Stack) error) error {
		return b.dns(s, h, o.dryRun)
	}},
}

var serviceVerbs = map[string]string{"start": "starting", "stop": "stopping", "restart": "restarting"}

func serviceCommand(action string, services []string) nodeCommand {
	verb := serviceVerbs[action]
	if len(services) > 0 {
		verb += " " + strings.Join(services, ", ")
	}
	return nodeCommand{verb: verb, anywhere: action == "stop", starts: action != "stop", run: func(b backend, s Stack, h string, _ runOptions, _ func(Stack) error) error {
		return b.service(s.on(h), action, services)
	}}
}

func serviceAction(stack string, args []string, db database, write func(Stack) error, b backend) error {
	if len(args) < 2 || strings.HasPrefix(args[0], "-") {
		return errors.New(usage)
	}
	svc, action := args[0], args[1]
	if _, ok := serviceVerbs[action]; !ok {
		return fmt.Errorf("unknown service action %q; use start, stop or restart", action)
	}
	_, p, err := stackProject(db, stack)
	if err != nil {
		return err
	}
	if _, ok := p.Services[svc]; !ok {
		return fmt.Errorf("%s has no service %q", stack, svc)
	}
	return runSelected("service", serviceCommand(action, []string{svc}), args[2:], selection{stack: stack}, db, write, b)
}

// selection limits a node command to one stack, one node, or both; empty
// fields cover every stack or node.
type selection struct {
	stack, node string
	// skip, when set, reports what is in maintenance, which only commands
	// that name it act on.
	skip func(name, host string) bool
}

func (sel selection) skips(name, host string) bool { return sel.skip != nil && sel.skip(name, host) }

func (sel selection) has(name, host string) bool {
	return sel.matches(name, host) && !sel.skips(name, host)
}

func (sel selection) matches(name, host string) bool {
	return (sel.stack == "" || name == sel.stack) && (sel.node == "" || strings.EqualFold(host, sel.node))
}

func runNodeCommand(name string, args []string, sel selection, db database, write func(Stack) error, b backend) error {
	return runSelected(name, nodeCommands[name], args, sel, db, write, b)
}

func runSelected(name string, c nodeCommand, args []string, sel selection, db database, write func(Stack) error, b backend) error {
	flags := newFlags(name)
	if sel.stack != "" && (name == "apply" || name == "restart" || name == "rollback" || name == "service") {
		flags.StringVar(&sel.node, "node", "", "each and global stacks: only act on this node")
	}
	var opts runOptions
	if c.wait {
		opts.flags(flags, false)
	}
	if c.dns {
		flags.BoolVar(&opts.dryRun, "dry-run", false, "show changes only")
	}
	if err := parseFlags(flags, args); err != nil {
		return err
	}
	names := slices.Sorted(maps.Keys(db))
	if sel.stack != "" {
		s, ok := db[sel.stack]
		if !ok {
			return fmt.Errorf("unregistered stack %q", sel.stack)
		}
		if c.dns && s.multi() {
			return errors.New("each and global stacks have no owner to point DNS at")
		}
		names = []string{sel.stack}
	}
	// Commands for every stack leave those held stopped as they are.
	releases := sel.stack != "" || name == "start"
	type target struct {
		name, host string
	}
	var errs []error
	var targets []target
	found := false
	for _, n := range names {
		for _, h := range db[n].targets() {
			if !sel.matches(n, h) {
				continue
			}
			found = true
			if c.starts && sel.skips(n, h) {
				step(output, n, "left as it is on ", nodeSpan(h), ", in maintenance")
				continue
			}
			s := db[n]
			switch {
			case c.dns && (s.multi() || sel.stack == "" && len(s.vhosts()) == 0):
			case s.Move != nil:
				errs = append(errs, fmt.Errorf("%s: %w", n, errMovePending))
			case !c.dns && s.renaming(h):
				errs = append(errs, fmt.Errorf("%s on %s: %w", n, h, errRenamePending))
			case !c.anywhere && !slices.Contains(s.Meta.Placement.Nodes, h):
				errs = append(errs, fmt.Errorf("%s: owner %s is outside the placement; use move", n, h))
			case c.starts && !releases && hasNode(s.Held, h):
				step(output, n, "left stopped on ", nodeSpan(h), "; drover stack "+n+" start starts it")
			default:
				targets = append(targets, target{n, h})
			}
		}
	}
	if c.pull {
		// Read before any pull, as stacks may share an image.
		before := map[target]map[string]string{}
		ready := targets[:0]
		for _, t := range targets {
			images, err := b.images(db[t.name].on(t.host))
			if err != nil {
				errs = append(errs, fmt.Errorf("%s on %s: %w", t.name, t.host, err))
				continue
			}
			before[t] = images
			ready = append(ready, t)
		}
		targets = ready
		ready = targets[:0]
		for _, t := range targets {
			step(output, t.name, "pulling on ", nodeSpan(t.host))
			if err := b.pull(db[t.name].on(t.host), before[t]); err != nil {
				errs = append(errs, fmt.Errorf("%s on %s: %w", t.name, t.host, err))
				continue
			}
			ready = append(ready, t)
		}
		targets = ready
	}
	for _, t := range targets {
		// Read at run time so a write for an earlier node is kept.
		s := db[t.name]
		step(output, t.name, c.verb+" on ", nodeSpan(t.host))
		if c.starts {
			if err := release(&s, t.host, write); err != nil {
				errs = append(errs, fmt.Errorf("%s on %s: %w", t.name, t.host, err))
				continue
			}
		}
		if err := c.run(b, s, t.host, opts, write); err != nil {
			errs = append(errs, fmt.Errorf("%s on %s: %w", t.name, t.host, err))
		}
	}
	if !found {
		switch {
		case sel.stack != "" && sel.node != "":
			return fmt.Errorf("%s does not run on %s", sel.stack, sel.node)
		case sel.stack != "":
			return fmt.Errorf("%s has no node to run on", sel.stack)
		case sel.node != "":
			return fmt.Errorf("no stacks run on %s", sel.node)
		}
		return errors.New("no stacks registered")
	}
	return errors.Join(errs...)
}
