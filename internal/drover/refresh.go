package drover

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
)

// reconcileRefresh starts stacks where they are pending, moves singletons
// whose owner left placement, and takes multi-node stacks down outside placement.
// All derive from state so are retried each refresh. Only stacks and nodes
// sel covers are acted on; the rest are left for a later refresh.
func reconcileRefresh(before, db database, coordinators []string, b backend, inventory func(string) ([]string, error), write func(Stack) error, sel selection) error {
	var errs []error
	fail := func(name string, err error) { errs = append(errs, fmt.Errorf("%s: %w", name, err)) }
	nodes := slices.Clone(coordinators)
	for _, stacks := range []database{before, db} {
		for _, s := range stacks {
			nodes = append(nodes, s.Meta.Placement.Nodes...)
			if s.Owner != "" {
				nodes = append(nodes, s.Owner)
			}
		}
	}
	slices.Sort(nodes)
	nodes = slices.Compact(nodes)
	scans := newInventoryCache(inventory)
	// Docker starts a stopped container with restart: always when it restarts.
	keepStopped := func(name string, s Stack) {
		services, err := b.running(s)
		if err != nil || len(services) == 0 {
			return
		}
		step(output, name, "stopping on ", nodeSpan(s.Owner), ", where it is held stopped")
		if err := b.service(s, "stop", services); err != nil {
			fail(name, err)
		}
	}
	names := slices.Sorted(maps.Keys(db))
	for _, name := range names {
		if old, ok := before[name]; !ok || !sameRegistration(old, db[name]) {
			say(output, goodSpan("registered"), " "+summary(name, db[name]))
		}
	}
	for _, name := range names {
		s := db[name]
		if s.Move != nil {
			continue
		}
		if s.Rename != nil {
			renamed, err := finishRename(name, s, b, write, sel)
			if err != nil {
				fail(name, err)
			}
			s = renamed
			if s.Rename != nil && !s.multi() {
				continue
			}
		}
		for _, h := range s.Pending {
			if sel.matches(name, h) && sel.skips(name, h) {
				step(output, name, "start deferred on ", nodeSpan(h), ", in maintenance")
			}
		}
		placement := s.Meta.Placement.Nodes
		next := s
		switch {
		case s.multi():
			// A draining node stays listed until it is seen without the project.
			next.Drain = nil
			for _, h := range slices.Compact(slices.Sorted(slices.Values(slices.Concat(nodes, s.Drain)))) {
				if slices.Contains(placement, h) {
					continue
				}
				if !sel.has(name, h) {
					if slices.Contains(s.Drain, h) {
						next.Drain = append(next.Drain, h)
					}
					continue
				}
				running, err := scans.hasProject(h, name)
				if err != nil {
					fail(name, err)
				} else if running {
					step(output, name, badSpan("down"), " on ", nodeSpan(h), ", outside the placement")
					err = b.down(s, h)
					if err != nil {
						fail(name, err)
					}
				}
				if err != nil && slices.Contains(s.Drain, h) {
					next.Drain = append(next.Drain, h)
				}
			}
			next.Pending = nil
			for _, h := range s.targets() {
				if hasNode(s.Held, h) && sel.has(name, h) {
					keepStopped(name, s.on(h))
					continue
				}
				if !slices.Contains(s.Pending, h) {
					continue
				}
				if !sel.has(name, h) || s.renaming(h) {
					next.Pending = append(next.Pending, h)
					continue
				}
				step(output, name, "starting on ", nodeSpan(h))
				if err := deployOn(b, s, h, defaultWait); err != nil {
					fail(name, err)
					next.Pending = append(next.Pending, h)
				}
			}
		case hasNode(s.Held, s.Owner) && slices.Contains(placement, s.Owner):
			if sel.has(name, s.Owner) {
				next.Pending = nil
				keepStopped(name, s)
			}
		case !slices.Contains(placement, s.Owner):
			if !sel.has(name, s.Owner) && (len(placement) != 1 || !sel.has(name, placement[0])) {
				continue
			}
			if sel.skips(name, s.Owner) || len(placement) == 1 && sel.skips(name, placement[0]) {
				step(output, name, "move off ", nodeSpan(s.Owner), " deferred, in maintenance")
				continue
			}
			if len(placement) != 1 {
				fail(name, fmt.Errorf("owner %s is outside the placement; run drover move %s NODE", s.Owner, name))
				continue
			}
			step(output, name, "moving ", nodeSpan(s.Owner), " -> ", nodeSpan(placement[0]), ", owner left the placement")
			if err := migrate(s, placement[0], b, write, runOptions{wait: defaultWait}, preflightOptions{}); err != nil {
				fail(name, fmt.Errorf("move to %s: %w", placement[0], err))
			}
			continue
		case slices.Contains(s.Pending, s.Owner) && !sel.has(name, s.Owner):
			continue
		case slices.Contains(s.Pending, s.Owner):
			step(output, name, "starting on ", nodeSpan(s.Owner))
			next.Pending = nil
			if err := b.start(s, defaultWait); err != nil {
				fail(name, err)
				next.Pending = []string{s.Owner}
			}
		default:
			// Pending starts on a former owner are dropped.
			next.Pending = nil
		}
		if !s.multi() {
			next.Drain = nil
			for _, h := range s.Drain {
				if strings.EqualFold(h, s.Owner) {
					continue
				}
				// A recovered stack's former owner is likely still gone.
				if sel.has(name, h) {
					if _, err := scans.hasProject(h, name); err == nil {
						step(output, name, badSpan("down"), " on ", nodeSpan(h), ", recovered on ", nodeSpan(s.Owner))
						if err = b.down(s, h); err == nil {
							continue
						}
						fail(name, err)
					}
				}
				next.Drain = append(next.Drain, h)
			}
			// Unreachable nodes are skipped; a move leaves no containers on its source.
			for _, h := range nodes {
				if !sel.has(name, h) || slices.Contains(s.Drain, h) {
					continue
				}
				if running, err := scans.hasProject(h, name); err == nil && running && !strings.EqualFold(h, s.Owner) {
					fail(name, fmt.Errorf("running on %s, which does not own it (owner %s)", h, s.Owner))
				}
			}
		}
		if !slices.Equal(next.Drain, s.Drain) || !slices.Equal(next.Pending, s.Pending) {
			if err := write(next); err != nil {
				fail(name, err)
			}
		}
	}
	return errors.Join(errs...)
}

// deregister takes each removed stack down where it runs, keeping its
// volumes, and drops its registration. A stack whose down fails stays
// registered so the next refresh retries it, as does one with a node sel
// does not cover. A node no longer among members, such as a forgotten one, is
// not taken down; with no members recorded every node is.
func deregister(names []string, db database, members []string, b backend, save func(database) error, sel selection) error {
	gone := func(h string) bool {
		return len(members) > 0 && !localNode(h) && !slices.ContainsFunc(members, func(m string) bool { return strings.EqualFold(m, h) })
	}
	var errs []error
	for _, name := range names {
		s := db[name]
		hosts := append([]string{s.Owner}, s.Drain...)
		if s.multi() {
			hosts = slices.Concat(s.Meta.Placement.Nodes, s.Drain)
		}
		if !slices.ContainsFunc(hosts, func(h string) bool { return sel.has(name, h) }) {
			if slices.ContainsFunc(hosts, func(h string) bool { return sel.matches(name, h) }) {
				step(output, name, "removed from stacks; left running, in maintenance")
			}
			continue
		}
		if s.Move != nil {
			errs = append(errs, fmt.Errorf("%s: removed from stacks: %w", name, errMovePending))
			continue
		}
		failed := false
		for _, h := range hosts {
			if !sel.has(name, h) {
				failed = true
				continue
			}
			if gone(h) {
				step(output, name, "skipping ", nodeSpan(h), ", no longer a member")
				continue
			}
			step(output, name, badSpan("down"), " on ", nodeSpan(h), ", removed from stacks")
			err := b.down(s, h)
			if s.renaming(h) {
				err = errors.Join(err, b.downFormer(s, h))
			}
			if err != nil {
				errs = append(errs, fmt.Errorf("%s: %w", name, err))
				failed = true
			}
		}
		if failed {
			continue
		}
		delete(db, name)
		if err := save(db); err != nil {
			return errors.Join(append(errs, err)...)
		}
		say(output, warnSpan("deregistered"), " ", boldSpan(name))
	}
	return errors.Join(errs...)
}
