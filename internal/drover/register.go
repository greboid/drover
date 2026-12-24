package drover

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/compose-spec/compose-go/v2/loader"
	"gopkg.in/yaml.v3"
)

func hostProjects(host string) ([]string, error) {
	return call[[]string](host, "projects", nil)
}

// hostVolumes lists the volumes on host. Tests replace it.
var hostVolumes = func(host string) ([]string, error) {
	return call[[]string](host, "volume.list", nil)
}

func ownVolumesOn(host string, s Stack) ([]string, error) {
	p, err := s.project()
	if err != nil {
		return nil, err
	}
	own := p.ownVolumes()
	if len(own) == 0 {
		return nil, nil
	}
	have, err := hostVolumes(host)
	if err != nil {
		return nil, err
	}
	var found []string
	for _, v := range own {
		if slices.Contains(have, v.Name) {
			found = append(found, v.Name)
		}
	}
	slices.Sort(found)
	return found, nil
}

// inventoryCache asks each node for its projects at most once.
type inventoryCache struct {
	inventory func(string) ([]string, error)
	nodes     map[string]nodeInventory
	failures  []error
}

type nodeInventory struct {
	projects map[string]bool
	err      error
}

func newInventoryCache(inventory func(string) ([]string, error)) *inventoryCache {
	return &inventoryCache{inventory: inventory, nodes: make(map[string]nodeInventory)}
}

func (c *inventoryCache) hasProject(node, name string) (bool, error) {
	result, ok := c.nodes[node]
	if !ok {
		projects, err := c.inventory(node)
		if err != nil {
			result.err = fmt.Errorf("inspect projects on %s: %w", node, err)
			c.failures = append(c.failures, result.err)
		} else {
			result.projects = make(map[string]bool, len(projects))
			for _, project := range projects {
				result.projects[project] = true
			}
		}
		c.nodes[node] = result
	}
	return result.projects[name], result.err
}

func summary(name string, s Stack) string {
	return summaryWith(name, s, func(n string) string { return n })
}

func summaryWith(name string, s Stack, node func(string) string) string {
	if s.multi() {
		return fmt.Sprintf("%s %s nodes=%s", name, s.Meta.Placement.Mode, nodeList(s.Meta.Placement.Nodes, node))
	}
	return fmt.Sprintf("%s owner=%s", name, node(s.Owner))
}

func nodeList(nodes []string, node func(string) string) string {
	out := make([]string, len(nodes))
	for i, n := range nodes {
		out[i] = node(n)
	}
	return strings.Join(out, ",")
}

func composeFiles(path string) ([]string, bool, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, false, err
	}
	if !info.IsDir() {
		return []string{path}, false, nil
	}
	var files []string
	err = filepath.WalkDir(path, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if d.Name() == ".git" {
				return filepath.SkipDir
			}
			return nil
		}
		switch d.Name() {
		case "compose.yml", "compose.yaml", "docker-compose.yml", "docker-compose.yaml":
			files = append(files, p)
		}
		return nil
	})
	return files, true, err
}

// importEach imports each Compose file under path and passes the managed
// ones to f until it returns false. Unmanaged files are skipped when path is a
// directory; other import failures are returned.
func importEach(path, owner string, f func(file, name string, s Stack) bool) ([]error, []string, error) {
	files, batch, err := composeFiles(path)
	if err != nil {
		return nil, nil, err
	}
	var failures []error
	var failed []string
	for _, file := range files {
		s, name, err := importFile(file, owner)
		if batch && errors.Is(err, errUnmanaged) {
			continue
		}
		if err != nil {
			failures = append(failures, fmt.Errorf("%s: %w", file, err))
			if abs, err := filepath.Abs(file); err == nil {
				failed = append(failed, abs)
			}
			continue
		}
		if !f(file, name, s) {
			break
		}
	}
	return failures, failed, nil
}

func findStack(stacks, name string) (string, Stack, error) {
	var file string
	var found Stack
	failures, _, err := importEach(stacks, "", func(f, n string, s Stack) bool {
		if n == name {
			file, found = f, s
		}
		return file == ""
	})
	if err != nil || file != "" {
		return file, found, err
	}
	return "", Stack{}, errors.Join(append([]error{fmt.Errorf("no managed stack %s in %s", name, stacks)}, failures...)...)
}

func registerPath(path, owner string, db database, st *store, inventory func(string) ([]string, error)) error {
	_, _, _, err := registerFiles(path, owner, db, st, inventory)
	return err
}

// registerFiles is registerPath that also returns the project name of each
// Compose file it imported, by absolute path. held lists the projects that
// files which failed to import may name. The map is nil when path could not be
// listed or such a project is unknown.
// stale lists registered stacks whose file failed to import or register, so
// their registration no longer matches the checkout.
func registerFiles(path, owner string, db database, st *store, inventory func(string) ([]string, error)) (imported map[string]string, held, stale []string, err error) {
	type candidate struct {
		file  string
		stack Stack
	}
	candidates := map[string]candidate{}
	var names []string
	var duplicate error
	imported = map[string]string{}
	failures, failed, err := importEach(path, owner, func(file, name string, s Stack) bool {
		imported[s.File.Path] = name
		if previous, ok := candidates[name]; ok {
			duplicate = fmt.Errorf("duplicate project %s in %s and %s", name, previous.file, file)
			return false
		}
		candidates[name] = candidate{file, s}
		names = append(names, name)
		return true
	})
	if err != nil {
		return nil, nil, nil, err
	}
	for name, s := range db {
		if s.File != nil && slices.Contains(failed, s.File.Path) {
			stale = append(stale, name)
		}
	}
	if len(failed) != len(failures) {
		imported = nil
	}
	for _, f := range failed {
		name, ok := guessProject(f)
		if !ok {
			imported = nil
			break
		}
		held = append(held, name)
	}
	if duplicate != nil {
		return imported, held, stale, duplicate
	}
	scans := newInventoryCache(inventory)
	// An unreachable node is reported once and skipped, so ownership is
	// decided from the nodes that answered.
	discover := func(name string, nodes []string) (string, error) {
		var hosts, unreachable []string
		for _, node := range nodes {
			running, err := scans.hasProject(node, name)
			if err != nil {
				unreachable = append(unreachable, node)
				continue
			}
			if running && !slices.Contains(hosts, node) {
				hosts = append(hosts, node)
			}
		}
		switch {
		case len(unreachable) > 0:
			// An unreachable node may also run the project, with newer data.
			return "", fmt.Errorf("cannot choose an owner with nodes unreachable (%s); retry, or adopt it with drover node NODE adopt %s", strings.Join(unreachable, ", "), name)
		case len(hosts) == 1:
			return hosts[0], nil
		case len(hosts) == 0 && len(nodes) == 1:
			found, err := ownVolumesOn(nodes[0], candidates[name].stack)
			if err != nil {
				return "", fmt.Errorf("cannot tell whether %s has volumes of it; retry, or adopt it with drover node %s adopt %s: %w", nodes[0], nodes[0], name, err)
			}
			if len(found) > 0 {
				return "", fmt.Errorf("%s already has its volumes (%s); to start it with them, adopt it with drover node %s adopt %s", nodes[0], strings.Join(found, ", "), nodes[0], name)
			}
			return nodes[0], nil
		case len(hosts) == 0:
			return "", fmt.Errorf("no project containers found on eligible nodes; adopt it with drover node NODE adopt %s", name)
		}
		return "", fmt.Errorf("project containers found on multiple eligible nodes: %s; check which holds the authoritative data, then drover node NODE adopt %s", strings.Join(hosts, ", "), name)
	}
	next := maps.Clone(db)
	accepted := false
	var renamed []string
	present := func(name string) bool { _, ok := candidates[name]; return ok || slices.Contains(held, name) }
	for _, name := range names {
		c := candidates[name]
		s := c.stack
		if s.Meta.allNodes() {
			if st.saveFormat() < eachFormat {
				failures = append(failures, fmt.Errorf("%s (%s): %w", name, c.file, errGlobalFormat))
				if _, ok := db[name]; ok {
					stale = append(stale, name)
				}
				continue
			}
		}
		st.placeOnMembers(&s)
		if from := renamedFrom(db, name, s.File.Path, present); from != "" {
			err := errors.New("it renames a registered stack; run drover refresh")
			if owner == "" {
				s, err = s.rename(from, name, db)
			}
			if err != nil {
				failures = append(failures, fmt.Errorf("%s (%s): rename from %s: %w", name, c.file, from, err))
				stale, held = append(stale, from), append(held, from)
				continue
			}
			next[name] = s
			delete(next, from)
			renamed = append(renamed, from)
			accepted = true
			continue
		}
		if err := registrationOwner(&s, db[name], name, discover); err != nil {
			failures = append(failures, fmt.Errorf("%s (%s): %w", name, c.file, err))
			if _, ok := db[name]; ok {
				stale = append(stale, name)
			}
			continue
		}
		s.Drain = drainNodes(db[name], s)
		if !s.multi() {
			s.DrainedFrom = db[name].DrainedFrom
		}
		s.Rename = db[name].Rename
		s.Held = slices.DeleteFunc(slices.Clone(db[name].Held), func(h string) bool { return !hasNode(s.targets(), h) })
		s.Maintenance = slices.DeleteFunc(slices.Clone(db[name].Maintenance), func(h string) bool { return !hasNode(s.targets(), h) && !hasNode(s.Drain, h) })
		old, existed := db[name]
		s.Pending = s.targets()
		if existed && sameRegistration(old, s) {
			s.Pending = old.Pending
		} else if msg := s.Meta.deprecation(); msg != "" {
			warnf(output, "%s (%s): %s", name, c.file, msg)
		}
		next[name] = s
		accepted = true
	}
	failures = append(scans.failures, failures...)
	if accepted {
		if err := st.save(next); err != nil {
			return imported, held, stale, err
		}
		maps.Copy(db, next)
		for _, from := range renamed {
			delete(db, from)
		}
	} else if len(failures) == 0 {
		return imported, held, stale, fmt.Errorf("no managed Compose files found in %s", path)
	}
	return imported, held, stale, errors.Join(failures...)
}

// guessProject returns the project a Compose file names by default: its name
// key, else its directory. It fails when the name may come from elsewhere.
func guessProject(file string) (string, bool) {
	raw, err := os.ReadFile(file)
	if err != nil {
		return "", false
	}
	var doc struct {
		Name string `yaml:"name"`
	}
	if yaml.Unmarshal(raw, &doc) != nil || strings.Contains(doc.Name, "$") {
		return "", false
	}
	if env, err := os.ReadFile(filepath.Join(filepath.Dir(file), ".env")); err == nil && strings.Contains(string(env), "COMPOSE_PROJECT_NAME") {
		return "", false
	} else if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return "", false
	}
	if doc.Name != "" {
		return loader.NormalizeProjectName(doc.Name), true
	}
	return loader.NormalizeProjectName(filepath.Base(filepath.Dir(file))), true
}

// removedStacks lists stacks registered from a Compose file in stacks that is
// gone, no longer carries x-drover metadata, or now names another project.
// imported maps each file this refresh imported to its project; held
// projects are kept.
func removedStacks(stacks string, db database, imported map[string]string, held []string) []string {
	root, err := filepath.Abs(stacks)
	if err != nil {
		return nil
	}
	present := map[string]bool{}
	for _, name := range imported {
		present[name] = true
	}
	var removed []string
	for _, name := range slices.Sorted(maps.Keys(db)) {
		s := db[name]
		if present[name] || s.File == nil || slices.Contains(held, name) {
			continue
		}
		if rel, err := filepath.Rel(root, s.File.Path); err != nil || !filepath.IsLocal(rel) {
			continue
		}
		if _, ok := imported[s.File.Path]; ok {
			removed = append(removed, name)
			continue
		}
		if _, _, err := readMeta(s.File.Path); errors.Is(err, fs.ErrNotExist) || errors.Is(err, errUnmanaged) {
			removed = append(removed, name)
		}
	}
	return removed
}

// refresh registers every stack, then reconciles only the stacks and nodes sel covers.
func (st *store) refresh(ctx context.Context, db database, stacks string, b backend, inventory func(string) ([]string, error), sel selection) error {
	if err := st.checkStacks(stacks); err != nil {
		return err
	}
	changed, pending, err := st.rekeyStacks(ctx, stacks)
	if err != nil {
		warnf(output, "secrets: %v", err)
		// A checkout update may have stopped between files. Finish recovery before reading Compose files.
		if err := st.checkStacks(stacks); err != nil {
			return err
		}
	}
	if msg := rekeyWarning(changed, pending); msg != "" {
		warnf(output, "%s", msg)
	}
	sel.skip = st.maintained
	before := maps.Clone(db)
	imported, held, stale, err := registerFiles(stacks, "", db, st, inventory)
	var removeErr error
	if imported != nil {
		removeErr = deregister(removedStacks(stacks, db, imported, held), db, st.state.Coordinators, b, st.save, sel)
	}
	// A stale registration would fail its node's revision check, hiding err.
	current := maps.Clone(db)
	for _, name := range stale {
		delete(current, name)
	}
	return errors.Join(err, removeErr, reconcileRefresh(before, current, st.state.Coordinators, b, inventory, st.writer(db), sel))
}

func registrationOwner(s *Stack, old Stack, name string, discover func(string, []string) (string, error)) error {
	nodes := s.Meta.Placement.Nodes
	if old.Move != nil {
		return errMovePending
	}
	// Nodes leaving a placement are reconciled after registration.
	if s.multi() {
		return nil
	}
	if old.multi() {
		return fmt.Errorf("registration cannot convert a %s stack to singleton", old.Meta.Placement.Mode)
	}
	if old.Owner != "" {
		if s.Owner != "" && s.Owner != old.Owner {
			return fmt.Errorf("registration cannot change recorded owner %s; use drover move, or drover recover if that node is gone", old.Owner)
		}
		s.Owner = old.Owner
	}
	if s.Owner == "" {
		owner, err := discover(name, nodes)
		if err != nil {
			return err
		}
		s.Owner = owner
	}
	return nil
}
