package drover

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/docker/cli/cli/command"
	"github.com/moby/moby/client"

	"g5d.dev/drover/internal"
)

const (
	volumeCurrent   = "current"
	volumeLeftover  = "leftover"
	volumeMoving    = "moving"
	volumeOrphan    = "orphan"
	volumeUnmanaged = "unmanaged"
)

type volumeUser struct {
	Name    string
	Running bool `json:",omitempty"`
}

type volumeListing struct {
	Name, Driver, Project, Key string
	Users                      []volumeUser `json:",omitempty"`
}

func (v volumeListing) running() bool {
	return slices.ContainsFunc(v.Users, func(u volumeUser) bool { return u.Running })
}

func opVolumesList(n nodeCtx, _ none) ([]volumeListing, error) {
	return withDocker(n, "volume ls", func(ctx context.Context, d *command.DockerCli) ([]volumeListing, error) {
		vols, err := d.Client().VolumeList(ctx, client.VolumeListOptions{})
		if err != nil {
			return nil, err
		}
		cs, err := d.Client().ContainerList(ctx, client.ContainerListOptions{All: true})
		if err != nil {
			return nil, err
		}
		users := map[string][]volumeUser{}
		for _, c := range cs.Items {
			name := strings.TrimPrefix(firstName(c.Names), "/")
			for _, m := range c.Mounts {
				if m.Type == "volume" && m.Name != "" {
					users[m.Name] = append(users[m.Name], volumeUser{Name: name, Running: c.State == "running"})
				}
			}
		}
		out := make([]volumeListing, 0, len(vols.Items))
		for _, v := range vols.Items {
			u := users[v.Name]
			slices.SortFunc(u, func(a, b volumeUser) int { return strings.Compare(a.Name, b.Name) })
			out = append(out, volumeListing{
				Name:    v.Name,
				Driver:  v.Driver,
				Project: v.Labels["com.docker.compose.project"],
				Key:     v.Labels["com.docker.compose.volume"],
				Users:   u,
			})
		}
		slices.SortFunc(out, func(a, b volumeListing) int { return strings.Compare(a.Name, b.Name) })
		return out, nil
	})
}

type volumeModParams struct {
	Name string
	Mode uint32
	// UID and GID are the owner for volume.chown; -1 keeps one unchanged.
	UID, GID int
}

func notRunning(n nodeCtx, name string) error {
	ids, err := listContainers(n, make(client.Filters).Add("volume", name).Add("status", "running"), containerID)
	if err == nil && len(ids) > 0 {
		err = fmt.Errorf("volume %s is used by running containers %s", name, strings.Join(ids, ", "))
	}
	return err
}

// lockVolumeRoot locks a volume's mountpoint and opens it as a root through
// the locked descriptor.
func lockVolumeRoot(ctx context.Context, mountpoint string) (*os.Root, *os.File, error) {
	lock, err := internal.WaitLock(ctx, mountpoint)
	if err != nil {
		return nil, nil, err
	}
	root, err := os.OpenRoot(fmt.Sprintf("/proc/self/fd/%d", lock.Fd()))
	if err != nil {
		lock.Close()
		return nil, nil, err
	}
	return root, lock, nil
}

// modifyVolume runs f on the volume's root; idle refuses volumes running containers use.
func modifyVolume(n nodeCtx, name string, idle bool, f func(*os.Root) error) (none, error) {
	v, err := n.volume(name)
	if err == nil && idle {
		err = notRunning(n, name)
	}
	if err != nil {
		return none{}, err
	}
	root, lock, err := lockVolumeRoot(n.ctx, v.Mountpoint)
	if err != nil {
		return none{}, err
	}
	defer lock.Close()
	defer root.Close()
	return none{}, f(root)
}

func opVolumeClear(n nodeCtx, p volumeModParams) (none, error) {
	return modifyVolume(n, p.Name, true, internal.ClearVolume)
}

func opVolumeChmod(n nodeCtx, p volumeModParams) (none, error) {
	if p.Mode > 0o7777 {
		return none{}, fmt.Errorf("invalid mode %o", p.Mode)
	}
	return modifyVolume(n, p.Name, false, func(r *os.Root) error { return internal.ChmodVolume(r, p.Mode) })
}

func opVolumeChown(n nodeCtx, p volumeModParams) (none, error) {
	if p.UID < -1 || p.GID < -1 || p.UID == -1 && p.GID == -1 {
		return none{}, fmt.Errorf("invalid owner %d:%d", p.UID, p.GID)
	}
	return modifyVolume(n, p.Name, false, func(r *os.Root) error { return internal.ChownVolume(r, p.UID, p.GID) })
}

func opVolumeDelete(n nodeCtx, p nameParams) (none, error) {
	ids, err := listContainers(n, make(client.Filters).Add("volume", p.Name), containerID)
	if err != nil {
		return none{}, err
	}
	if len(ids) > 0 {
		return none{}, fmt.Errorf("volume %s is used by containers %s", p.Name, strings.Join(ids, ", "))
	}
	return withDocker(n, "volume rm", func(ctx context.Context, d *command.DockerCli) (none, error) {
		_, err := d.Client().VolumeRemove(ctx, p.Name, client.VolumeRemoveOptions{})
		return none{}, err
	})
}

func volumeOwner(db database, node string, v volumeListing) (stack, key, state string) {
	on := func(nodes ...string) bool {
		return slices.ContainsFunc(nodes, func(n string) bool { return strings.EqualFold(n, node) })
	}
	for _, name := range slices.Sorted(maps.Keys(db)) {
		s := db[name]
		if s.renaming(node) && v.Project == s.Rename.From {
			return name, v.Key, volumeMoving
		}
		p, err := s.project()
		if err != nil {
			continue
		}
		key = ""
		for k, pv := range p.Volumes {
			if pv.Name == v.Name {
				key = k
			}
		}
		if key == "" && (v.Project == "" || v.Project != p.Name) {
			continue
		}
		switch {
		case s.Move != nil && on(s.Move.From, s.Move.To) || s.renaming(node):
			state = volumeMoving
		case key != "" && on(s.targets()...):
			state = volumeCurrent
		default:
			state = volumeLeftover
		}
		return name, cmp.Or(key, v.Key), state
	}
	if v.Project != "" {
		return "", v.Key, volumeOrphan
	}
	return "", "", volumeUnmanaged
}

type volumeRow struct {
	Node, Name, Driver string
	Stack, Key         string `json:",omitempty"`
	State              string
	Users              []volumeUser `json:",omitempty"`
	Actions            []action     `json:",omitempty"`
	Bytes              *int64       `json:",omitempty"`
}

func (r volumeRow) Size() string {
	if r.Bytes == nil {
		return "—"
	}
	return diskSizeText(*r.Bytes)
}

type volumesReport struct {
	Disk    []diskUsage `json:",omitempty"`
	Volumes []volumeRow
	Errors  map[string]string `json:",omitempty"`
}

// canRemove, canClear and canChange are the rules volume commands enforce.
func (r volumeRow) canRemove() bool {
	return r.State != volumeCurrent && r.State != volumeMoving && len(r.Users) == 0
}

func (r volumeRow) canClear() bool {
	return r.State != volumeMoving && !volumeListing{Users: r.Users}.running()
}

// canChange reports whether chmod and chown may run, which they may while containers use the volume.
func (r volumeRow) canChange() bool {
	return r.State != volumeMoving
}

func volumeActions(r volumeRow) []action {
	cmd := func(verb string, extra ...string) []string {
		return append([]string{"node", r.Node, "volume", r.Name, verb}, extra...)
	}
	on := r.Name + " on " + r.Node
	var out []action
	if r.canChange() {
		out = append(out,
			act("chmod", "chmod -R", cmd("chmod")...).input("Mode (octal) for "+on).confirm("Change the mode of everything in "+on+"?"),
			act("chown", "chown -R", cmd("chown")...).input("Owner (uid[:gid]) for "+on).confirm("Change the owner of everything in "+on+"?"))
	}
	if r.canClear() {
		out = append(out, act("clear", "clear", cmd("clear")...).confirm("Delete everything in "+on+"? This cannot be undone."))
	}
	if r.canRemove() {
		out = append(out, act("remove", "remove", cmd("remove")...).confirm("Remove volume "+on+"? This cannot be undone."))
	}
	return out
}

func volumeNodes(st stateFile) []string {
	nodes := slices.Clone(st.Coordinators)
	for _, s := range st.Stacks {
		nodes = append(nodes, s.nodes()...)
	}
	if len(nodes) == 0 {
		nodes = []string{localName()}
	}
	slices.SortFunc(nodes, func(a, b string) int { return strings.Compare(strings.ToLower(a), strings.ToLower(b)) })
	return slices.CompactFunc(nodes, strings.EqualFold)
}

func volumeRows(db database, listings map[string][]volumeListing) []volumeRow {
	var rows []volumeRow
	for _, node := range slices.Sorted(maps.Keys(listings)) {
		for _, v := range listings[node] {
			stack, key, state := volumeOwner(db, node, v)
			r := volumeRow{Node: node, Name: v.Name, Driver: v.Driver, Stack: stack, Key: key, State: state, Users: v.Users}
			r.Actions = volumeActions(r)
			rows = append(rows, r)
		}
	}
	return rows
}

func volumesCommand(ctx context.Context, dir string, cfg internal.Config, brief bool, w io.Writer) error {
	st, err := readState(dir)
	if err != nil {
		return err
	}
	health, err := nodeHealth(ctx, cfg.Discovery)
	if err != nil {
		warnf(w, "node health: %v", err)
	}
	listings, errs := gatherNodes(volumeNodes(st), health, func(n string) ([]volumeListing, error) {
		return call[[]volumeListing](n, "volumes.list", nil)
	})
	r := volumesReport{Volumes: volumeRows(st.Stacks, listings)}
	if resticConfigured(cfg, dir) {
		for i, v := range r.Volumes {
			s := st.Stacks[v.Stack]
			if v.State != volumeCurrent || s.File == nil || s.Rename != nil {
				continue
			}
			if p, err := s.project(); err == nil && p.ownVolumes()[v.Key].Name == v.Name {
				r.Volumes[i].Actions = append(v.Actions, restoreVolumeAction(v))
			}
		}
	}
	if !brief {
		r.Disk = gatherDiskUsage(volumeNodes(st), health)
	}
	sizes := map[string]map[string]int64{}
	for _, d := range r.Disk {
		sizes[d.Node] = d.VolumeSizes
	}
	for i := range r.Volumes {
		v := &r.Volumes[i]
		if size, ok := sizes[v.Node][v.Name]; ok {
			v.Bytes = &size
		}
	}
	if len(errs) > 0 {
		r.Errors = errs
	}
	report(w, msgVolumes, r)
	return nil
}

func volumeCommandOnNode(node string, args []string, db database) error {
	// file runs an action on one of the volume's files.
	var file func() error
	if len(args) < 2 || strings.HasPrefix(args[0], "-") {
		return errors.New(usage)
	}
	name, verb, rest := args[0], args[1], args[2:]
	params := volumeModParams{Name: name, UID: -1, GID: -1}
	switch verb {
	case "clear", "remove":
		if len(rest) != 0 {
			return errors.New(usage)
		}
	case "chmod":
		if len(rest) != 1 {
			return errors.New(usage)
		}
		mode, err := parseMode(rest[0])
		if err != nil {
			return err
		}
		params.Mode = mode
	case "chown":
		if len(rest) != 1 {
			return errors.New(usage)
		}
		uid, gid, err := parseOwner(rest[0])
		if err != nil {
			return err
		}
		params.UID, params.GID = uid, gid
	case "upload", "delete", "rename":
		var err error
		if file, err = volumeFileAction(node, name, verb, rest); err != nil {
			return err
		}
	default:
		return fmt.Errorf("unknown volume action %q; use files, download, upload, delete, rename, clear, remove, chmod or chown", verb)
	}
	vs, err := call[[]volumeListing](node, "volumes.list", nil)
	if err != nil {
		return err
	}
	i := slices.IndexFunc(vs, func(v volumeListing) bool { return v.Name == name })
	if i < 0 {
		return fmt.Errorf("no volume %s on %s", name, node)
	}
	stack, key, state := volumeOwner(db, node, vs[i])
	r := volumeRow{Node: node, Name: name, Stack: stack, Key: key, State: state, Users: vs[i].Users}
	switch {
	case verb == "remove" && state == volumeCurrent:
		return fmt.Errorf("%s is volume %s of %s, which runs on %s", name, key, stack, node)
	case state == volumeMoving:
		return fmt.Errorf("%s belongs to %s, which is moving; resume or abort the move first", name, stack)
	case verb == "remove" && !r.canRemove():
		return fmt.Errorf("%s is used by containers %s", name, userNames(r.Users))
	case verb == "clear" && !r.canClear():
		return fmt.Errorf("%s is used by running containers %s; stop them first", name, userNames(r.Users))
	}
	if file != nil {
		return file()
	}
	op := map[string]string{"clear": "volume.clear", "chmod": "volume.chmod", "chown": "volume.chown"}[verb]
	if verb == "remove" {
		_, err = call[none](node, "volume.delete", nameParams{name})
	} else {
		_, err = call[none](node, op, params)
	}
	if err == nil {
		step(output, name, verb+" on ", nodeSpan(node))
	}
	return err
}

func parseOwner(s string) (int, int, error) {
	u, g, hasGroup := strings.Cut(s, ":")
	parse := func(v string) (int, error) {
		if v == "" {
			return -1, nil
		}
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			return 0, fmt.Errorf("invalid owner %q; give numeric uid[:gid]", s)
		}
		return n, nil
	}
	uid, err := parse(u)
	if err != nil {
		return 0, 0, err
	}
	gid := -1
	if hasGroup {
		if gid, err = parse(g); err != nil {
			return 0, 0, err
		}
	}
	if uid == -1 && gid == -1 {
		return 0, 0, fmt.Errorf("invalid owner %q; give numeric uid[:gid]", s)
	}
	return uid, gid, nil
}

func userNames(users []volumeUser) string {
	names := make([]string, len(users))
	for i, u := range users {
		names[i] = u.Name
		if u.Running {
			names[i] += " (running)"
		}
	}
	return strings.Join(names, ", ")
}

func renderVolumes(b *strings.Builder, r volumesReport) {
	renderDiskUsage(b, r.Disk)
	volumesTable(r.Volumes).write(b)
	for _, n := range slices.Sorted(maps.Keys(r.Errors)) {
		b.WriteString(warnStyle.bold().render("warning:") + " " + n + ": " + r.Errors[n] + "\n")
	}
}

func volumesTable(rows []volumeRow) *table {
	var t table
	t.header("NODE", "VOLUME", "STACK", "STATE", "SIZE", "USED BY")
	for _, v := range rows {
		stack := "-"
		if v.Stack != "" || v.Key != "" {
			stack = cmp.Or(v.Stack, "?") + "/" + cmp.Or(v.Key, "?")
		}
		state := map[string]span{
			volumeCurrent:   goodSpan(v.State),
			volumeLeftover:  warnSpan(v.State),
			volumeOrphan:    warnSpan(v.State),
			volumeMoving:    warnSpan(v.State),
			volumeUnmanaged: dimSpan(v.State),
		}[v.State]
		t.row(renderSpans([]span{nodeSpan(v.Node)}), boldStyle.render(v.Name), stack, renderSpans([]span{state}), v.Size(), cmp.Or(userNames(v.Users), "-"))
	}
	return &t
}
