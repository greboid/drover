package drover

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"

	"github.com/docker/cli/cli/command"
	"github.com/docker/compose/v5/pkg/api"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
	"golang.org/x/sys/unix"
	"gopkg.in/yaml.v3"
)

// Renaming is a rename still to finish: on Nodes, the project From has to be
// taken down and its volumes renamed before the stack may start.
type Renaming struct {
	From  string
	Nodes []string
}

var errRenamePending = errors.New("rename unfinished; run drover refresh")

func (s Stack) renaming(host string) bool { return s.Rename != nil && hasNode(s.Rename.Nodes, host) }

// renamedFrom returns the registered stack whose file now names the project
// name, or "". present holds the projects named by other files.
func renamedFrom(db database, name, path string, present func(string) bool) string {
	if _, ok := db[name]; ok {
		return ""
	}
	for _, old := range slices.Sorted(maps.Keys(db)) {
		if f := db[old].File; f != nil && f.Path == path && !present(old) {
			return old
		}
	}
	return ""
}

var checkRenameOn = func(host string, p renameParams) error {
	p.Check = true
	_, err := call[none](host, "volumes.rename", p)
	return err
}

// rename returns s registered in place of old, with the rename still to do.
// Nothing is changed.
func (s Stack) rename(from, to string, db database) (Stack, error) {
	old := db[from]
	p, err := s.project()
	if err != nil {
		return s, err
	}
	was, err := old.project()
	if err != nil {
		return s, err
	}
	nodes := slices.Sorted(slices.Values(old.Meta.Placement.Nodes))
	switch {
	case old.Move != nil:
		return s, errMovePending
	case old.Rename != nil:
		return s, errRenamePending
	case len(old.Drain) > 0:
		return s, fmt.Errorf("%s is still to be taken down on %s; run drover refresh once it is up", from, strings.Join(old.Drain, ", "))
	case old.Meta.Placement.Mode != s.Meta.Placement.Mode || !slices.Equal(nodes, slices.Sorted(slices.Values(s.Meta.Placement.Nodes))):
		return s, errors.New("change the placement and the name in separate commits")
	case !old.multi() && !slices.Contains(nodes, old.Owner):
		return s, fmt.Errorf("owner %s is outside the placement; move it first", old.Owner)
	}
	for _, name := range slices.Sorted(maps.Keys(db)) {
		if name == from {
			continue
		}
		other, err := db[name].project()
		if err != nil {
			continue
		}
		if shared := sharedResources(was, p, other); len(shared) > 0 {
			return s, fmt.Errorf("%s uses its %s, which the rename would remove; give it a fixed name: first", name, strings.Join(shared, ", "))
		}
	}
	s.Owner, s.DrainedFrom, s.Held, s.Maintenance = old.Owner, old.DrainedFrom, old.Held, old.Maintenance
	for _, h := range s.targets() {
		if err := checkRenameOn(h, p.renameParams(from)); err != nil {
			return s, fmt.Errorf("%s: %w", h, err)
		}
	}
	s.Pending, s.Rename = s.targets(), &Renaming{From: from, Nodes: s.targets()}
	return s, nil
}

// sharedResources lists the networks and volumes of was that other uses and
// that are named otherwise in next.
func sharedResources(was, next, other Project) []string {
	names := func(p Project, external bool) (nets, vols map[string]bool) {
		nets, vols = map[string]bool{}, map[string]bool{}
		for _, n := range p.Networks {
			if n.External == external && n.Driver != networkDriver {
				nets[n.Name] = true
			}
		}
		for _, v := range p.Volumes {
			if v.External == external {
				vols[v.Name] = true
			}
		}
		return nets, vols
	}
	wasNets, wasVols := names(was, false)
	nextNets, nextVols := names(next, false)
	nets, vols := names(other, true)
	var out []string
	for n := range nets {
		if wasNets[n] && !nextNets[n] {
			out = append(out, "network "+n)
		}
	}
	for v := range vols {
		if wasVols[v] && !nextVols[v] {
			out = append(out, "volume "+v)
		}
	}
	slices.Sort(out)
	return out
}

// warnOldNames lists the stacks whose configuration holds a drover network
// name of the stack from, which a rename changes.
func warnOldNames(db database, from, to string) {
	re := regexp.MustCompile(`[a-z0-9_-]+\.` + regexp.QuoteMeta(from) + `(\.[a-zA-Z0-9-]+)?\.` + strings.TrimSuffix(dnsSuffix, ".") + `\b`)
	for _, name := range slices.Sorted(maps.Keys(db)) {
		if m := re.Find(db[name].Config); m != nil {
			warnf(output, "%s refers to %s, which changes with the name %s", name, m, to)
		}
	}
}

func (p Project) renameParams(from string) renameParams {
	return renameParams{From: from, To: p.Name, Volumes: slices.Sorted(maps.Keys(p.ownVolumes()))}
}

// finishRename takes s's former project down and renames its volumes on the
// nodes still to do that sel covers. Every step can be repeated.
func finishRename(name string, s Stack, b backend, write func(Stack) error, sel selection) (Stack, error) {
	var errs []error
	var left []string
	for _, h := range s.Rename.Nodes {
		if !sel.has(name, h) {
			left = append(left, h)
			continue
		}
		step(output, name, "renaming from "+s.Rename.From+" on ", nodeSpan(h))
		// The old project runs on until the node has the file to start the new one.
		err := b.checkCompose(s, h)
		if err == nil {
			err = b.downFormer(s, h)
		}
		if err == nil {
			err = b.renameVolumes(s, h)
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("rename from %s on %s: %w", s.Rename.From, h, err))
			left = append(left, h)
		}
	}
	if len(left) == len(s.Rename.Nodes) {
		return s, errors.Join(errs...)
	}
	r := &Renaming{From: s.Rename.From, Nodes: left}
	if len(left) == 0 {
		r = nil
	}
	s.Rename = r
	return s, errors.Join(append(errs, write(s))...)
}

func (remote) downFormer(s Stack, host string) error {
	params := s.composeParams(s.Rename.From, "down")
	_, err := call[none](host, "compose.v2", params)
	return err
}

func (remote) renameVolumes(s Stack, host string) error {
	p, err := s.project()
	if err != nil {
		return err
	}
	_, err = call[none](host, "volumes.rename", p.renameParams(s.Rename.From))
	return err
}

// renameLabel marks a volume created to take the data of the volume it names.
const renameLabel = "drover.renamed-from"

type renameParams struct {
	From, To string
	// Volumes are Compose volume keys.
	Volumes []string
	// Check only checks that the rename can be done.
	Check bool `json:",omitempty"`
}

// opVolumesRename renames a project's volumes. Docker cannot, so it creates
// each new volume, renames the old one's data directory over the new one's
// and removes the old one. Volumes already renamed are skipped.
func opVolumesRename(n nodeCtx, p renameParams) (none, error) {
	if !ident.MatchString(p.From) || !ident.MatchString(p.To) || p.From == p.To {
		return none{}, fmt.Errorf("invalid rename of %q to %q", p.From, p.To)
	}
	if p.Check {
		ids, err := opProjectContainers(n, nameParams{p.To})
		if err != nil {
			return none{}, err
		}
		if len(ids) > 0 {
			return none{}, fmt.Errorf("already has containers for %s", p.To)
		}
	}
	have, err := opVolumeList(n, none{})
	if err != nil {
		return none{}, err
	}
	for _, k := range p.Volumes {
		if !ident.MatchString(k) {
			return none{}, fmt.Errorf("invalid volume %q", k)
		}
		if err := renameVolume(n, p, k, have); err != nil {
			return none{}, err
		}
	}
	if !p.Check {
		if err := renameDeployments(n, p.From, p.To); err != nil {
			slog.Warn("rename deployment history", "from", p.From, "to", p.To, "err", err)
		}
	}
	return none{}, nil
}

func renameVolume(n nodeCtx, p renameParams, key string, have []string) error {
	from, to := p.From+"_"+key, p.To+"_"+key
	exists := slices.Contains(have, to)
	if p.Check && exists {
		return fmt.Errorf("volume %s already exists; remove it first", to)
	}
	if !slices.Contains(have, from) {
		return nil
	}
	old, err := n.volume(from)
	if err != nil {
		return err
	}
	if len(old.Options) > 0 {
		return fmt.Errorf("volume %s has driver options", from)
	}
	users, err := listContainers(n, make(client.Filters).Add("volume", from), func(c container.Summary) string {
		if p.Check && c.Labels[api.ProjectLabel] == p.From {
			return ""
		}
		return shortID(c.ID)
	})
	if err != nil {
		return err
	}
	if len(users) > 0 {
		return fmt.Errorf("volume %s is used by containers %s", from, strings.Join(users, ", "))
	}
	if p.Check {
		return nil
	}
	if !exists {
		// Without a config hash, Compose does not compare the volume with its file.
		labels := map[string]string{api.ProjectLabel: p.To, api.VolumeLabel: key, api.VersionLabel: api.ComposeVersion, renameLabel: from}
		if _, err = withDocker(n, "volume create", func(ctx context.Context, d *command.DockerCli) (none, error) {
			_, err := d.Client().VolumeCreate(ctx, client.VolumeCreateOptions{Name: to, Driver: "local", Labels: labels})
			return none{}, err
		}); err != nil {
			return err
		}
	}
	created, err := n.volume(to)
	if err != nil {
		return err
	}
	if created.Labels[renameLabel] != from {
		return fmt.Errorf("volume %s already exists", to)
	}
	// rename(2) replaces only an empty directory, so no data can be lost. The
	// old directory is missing when an earlier attempt got this far.
	if err = unix.Rename(old.Mountpoint, created.Mountpoint); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("rename %s to %s: %w", from, to, err)
	}
	dir, err := os.Open(created.Mountpoint)
	if err != nil {
		return err
	}
	err = unix.Syncfs(int(dir.Fd()))
	dir.Close()
	if err != nil {
		return err
	}
	_, err = opVolumeDelete(n, nameParams{from})
	return err
}

// renameStack names the stack's project to in its Compose file, commits that
// and refreshes the stack, which renames it on its nodes.
func (st *store) renameStack(ctx context.Context, name string, args []string, db database, stacks string, b backend) error {
	flags := newFlags("rename")
	dryRun := flags.Bool("dry-run", false, "run checks only")
	pos, err := parseArgs(flags, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return errors.New(usage)
	}
	to := pos[0]
	if _, _, err = stackProject(db, name); err != nil {
		return err
	}
	for _, h := range db[name].targets() {
		if st.maintained(name, h) {
			return fmt.Errorf("%s is in maintenance on %s, which defers changes from git; end it first", name, h)
		}
	}
	switch _, taken := db[to]; {
	case !ident.MatchString(to):
		return fmt.Errorf("invalid name %q; use lower-case letters, digits, - and _", to)
	case taken:
		return fmt.Errorf("a stack named %s is already registered", to)
	case db[name].File == nil:
		return missingComposeFile(db[name].Owner)
	}
	if err := pullStacksWait(ctx, stacks); err != nil && !errors.Is(err, errNoCheckout) && !errors.Is(err, plumbing.ErrReferenceNotFound) {
		return fmt.Errorf("git pull: %w", err)
	}
	if err := st.checkStacks(stacks); err != nil {
		return err
	}
	s := db[name]
	path := s.File.Path
	if file, err := (stackParams{File: path, Hash: s.File.Hash, Files: s.checkedFiles()}).stale(); err != nil {
		return err
	} else if file != "" {
		return fmt.Errorf("%s differs from the registered revision; run drover refresh first", file)
	}
	if file, _, _ := findStack(stacks, to); file != "" {
		return fmt.Errorf("%s already names its project %s", file, to)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	edited, err := setProjectName(raw, to)
	if err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	next, err := importEdited(path, edited, to)
	if err != nil {
		return err
	}
	st.placeOnMembers(&next)
	if _, err = next.rename(name, to, db); err != nil {
		return fmt.Errorf("cannot rename %s: %w", name, err)
	}
	warnOldNames(db, name, to)
	if *dryRun {
		step(output, name, "dry run complete for the rename to "+to)
		return nil
	}
	if err = replaceFile(path, edited); err != nil {
		return err
	}
	if err = commitFiles(ctx, stacks, fmt.Sprintf("Rename %s to %s", name, to), []string{path}); err != nil {
		return errors.Join(fmt.Errorf("commit %s: %w", path, err), replaceFile(path, raw))
	}
	if err = st.checkStacks(stacks); err != nil {
		return err
	}
	st.pushCommit()
	if err = st.refresh(ctx, db, stacks, b, hostProjects, selection{stack: to}); err != nil {
		return err
	}
	if s, ok := db[to]; !ok || s.Rename != nil {
		return errRenamePending
	}
	return nil
}

// importEdited imports raw as the content of the Compose file path, which is
// left as it is, and checks that its project is name.
func importEdited(path string, raw []byte, name string) (Stack, error) {
	f, err := os.CreateTemp(filepath.Dir(path), ".drover-rename-")
	if err != nil {
		return Stack{}, err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(raw)
	if err = errors.Join(err, f.Close()); err != nil {
		return Stack{}, err
	}
	s, got, err := importFile(f.Name(), "")
	if err != nil {
		return s, err
	}
	if got != name {
		return s, fmt.Errorf("the project would still be named %s; remove COMPOSE_PROJECT_NAME from the .env beside %s", got, path)
	}
	s.File.Path = path
	return s, nil
}

// setProjectName sets the top-level name of a Compose file, leaving the rest
// of the file as it is.
func setProjectName(raw []byte, name string) ([]byte, error) {
	manual := errors.New("cannot set its top-level name; edit and commit the file")
	var doc yaml.Node
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return nil, err
	}
	if len(doc.Content) != 1 || doc.Content[0].Kind != yaml.MappingNode || doc.Content[0].Style&yaml.FlowStyle != 0 || len(doc.Content[0].Content) == 0 {
		return nil, manual
	}
	root := doc.Content[0]
	lines := bytes.SplitAfter(raw, []byte("\n"))
	entry := []byte("name: " + name + "\n")
	at := root.Content[0].Line - 1
	for i := 0; i+1 < len(root.Content); i += 2 {
		if k, v := root.Content[i], root.Content[i+1]; k.Value == "name" {
			if v.Kind != yaml.ScalarNode || v.Line != k.Line {
				return nil, manual
			}
			at = k.Line - 1
			lines[at] = nil
		}
	}
	out := bytes.Join(slices.Insert(lines, at, entry), nil)
	var before, after map[string]any
	if yaml.Unmarshal(raw, &before) != nil || yaml.Unmarshal(out, &after) != nil {
		return nil, manual
	}
	before["name"] = name
	if !reflect.DeepEqual(before, after) {
		return nil, manual
	}
	return out, nil
}
