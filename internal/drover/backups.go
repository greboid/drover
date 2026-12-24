package drover

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"slices"
	"strings"
	"time"

	"g5d.dev/drover/internal"
)

type backupRow struct {
	ID         string
	Time       time.Time
	Host       string
	Volume     string `json:",omitempty"`
	Stack, Key string `json:",omitempty"`
	Paths      []string
	Bytes      *int64   `json:",omitempty"`
	Actions    []action `json:",omitempty"`
}

func (r backupRow) Short() string { return shortSnapshot(r.ID) }
func (r backupRow) When() string  { return r.Time.Local().Format(time.DateTime) }
func (r backupRow) Size() string  { return volumeRow{Bytes: r.Bytes}.Size() }

type backupsReport struct {
	Stack     string `json:",omitempty"`
	Snapshots []backupRow
}

type snapshotReport struct {
	ID, Path string
	Files    []resticNode
}

func backupsArgs(stack string) []string {
	if stack == "" {
		return []string{"backups"}
	}
	return []string{"stack", stack, "backups"}
}

func backupRows(db database, snapshots []resticSnapshot, stack string) []backupRow {
	type owner struct{ stack, key string }
	owners := map[string]owner{}
	for name, s := range db {
		if p, err := s.project(); err == nil {
			for k, v := range p.ownVolumes() {
				owners[v.Name] = owner{name, k}
			}
		}
	}
	var out []backupRow
	for _, snap := range snapshots {
		r := backupRow{ID: snap.ID, Time: snap.Time, Host: snap.Hostname, Volume: snap.volume(), Paths: snap.Paths}
		if o, ok := owners[r.Volume]; ok {
			r.Stack, r.Key = o.stack, o.key
		}
		if stack != "" && r.Stack != stack {
			continue
		}
		if snap.Summary != nil {
			r.Bytes = &snap.Summary.Bytes
		}
		r.Actions = append(restoreActions(r, db[r.Stack]), act("browse", "list files", "backups", r.ID))
		out = append(out, r)
	}
	return out
}

func restoreArgs(stack, key, node string, extra ...string) []string {
	return append([]string{"stack", stack, "volume", key, "restore", "--node", node}, extra...)
}

func restoreQuestion(volume, node, from string) string {
	return "Replace everything in " + volume + " on " + node + " with " + from + "? Its stack stops while the data is swapped, and the current data is not kept."
}

func restoreActions(r backupRow, s Stack) []action {
	if r.Stack == "" || len(r.Paths) != 1 || s.Move != nil || s.Rename != nil || s.File == nil {
		return nil
	}
	nodes := s.targets()
	// Each node of such a stack has data of its own.
	if s.multi() && hasNode(nodes, r.Host) {
		nodes = slices.DeleteFunc(slices.Clone(nodes), func(n string) bool { return !strings.EqualFold(n, r.Host) })
	}
	var out []action
	for _, n := range nodes {
		if n != "" {
			out = append(out, act("restore", "restore on "+n, restoreArgs(r.Stack, r.Key, n, r.ID)...).
				confirm(restoreQuestion(r.Volume, n, "the snapshot of "+r.Host+" from "+r.When())).options(waitOption))
		}
	}
	return out
}

func restoreVolumeAction(r volumeRow) action {
	return act("restore", "restore from a backup", restoreArgs(r.Stack, r.Key, r.Node)...).
		input("Snapshot ID, or " + latestSnapshot + ", for " + r.Name + " on " + r.Node).
		confirm(restoreQuestion(r.Name, r.Node, "that snapshot")).options(waitOption)
}

func backupsCommand(ctx context.Context, c cliCommand, dir string, cfg internal.Config, w io.Writer) error {
	pos, err := parseArgs(newFlags("backups"), c.args)
	if err != nil {
		return err
	}
	if len(pos) > 2 || c.group == "stack" && len(pos) > 0 {
		return errors.New(usage)
	}
	if len(pos) > 0 {
		return snapshotFiles(ctx, pos, dir, cfg, w)
	}
	db, err := loadDB(dir)
	if err != nil {
		return err
	}
	if _, ok := db[c.target]; c.target != "" && !ok {
		return fmt.Errorf("unregistered stack %q", c.target)
	}
	found, err := snapshotsCache.get(ctx, cfg, dir)
	if err != nil {
		return err
	}
	report(w, msgBackups, backupsReport{Stack: c.target, Snapshots: backupRows(db, found, c.target)})
	return nil
}

func snapshotFiles(ctx context.Context, args []string, dir string, cfg internal.Config, w io.Writer) error {
	repo, err := resticOf(cfg, dir)
	if err != nil {
		return err
	}
	snap, err := repo.snapshot(ctx, args[0])
	if err != nil {
		return err
	}
	at := "/"
	if len(args) == 2 {
		if at, err = snapshotPath(args[1]); err != nil {
			return err
		}
	} else if p, err := snap.sole(); err == nil {
		at = p
	}
	self, files, err := repo.list(ctx, snap.ID, at)
	if err != nil {
		return err
	}
	if self != nil && self.Type != "dir" {
		files = []resticNode{*self}
	}
	report(w, msgSnapshot, snapshotReport{ID: snap.ID, Path: at, Files: files})
	return nil
}

func snapshotPath(p string) (string, error) {
	if !path.IsAbs(p) {
		return "", fmt.Errorf("path %q in a snapshot must be absolute", p)
	}
	return path.Clean(p), nil
}

// isRestore reports whether c is `stack STACK volume VOLUME restore`, which
// takes the cluster lock and has a grant of its own, as an import does.
func isRestore(c cliCommand) bool {
	return c.group == "stack" && c.verb == "volume" && len(c.args) > 1 && c.args[1] == "restore"
}

func restoreCommand(ctx context.Context, c cliCommand, db database, st *store, b backend) error {
	flags := newFlags("restore")
	var opts runOptions
	opts.flags(flags, false)
	node := flags.String("node", "", "each and global stacks: the node to restore on")
	from := flags.String("path", "", "the volume's directory, or a tar of it, in the snapshot")
	strip := flags.Int("strip-components", 0, "leading path components to drop")
	pos, err := parseArgs(flags, c.args[2:])
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return errors.New(usage)
	}
	t, err := importTargetOf(c, db, *node)
	if err != nil {
		return err
	}
	repo, err := resticOf(st.cfg, st.dir)
	if err != nil {
		return err
	}
	var snap resticSnapshot
	if pos[0] == latestSnapshot {
		host := ""
		if t.s.multi() {
			host = t.host
		}
		snap, err = repo.latest(ctx, t.volume, host)
	} else {
		snap, err = repo.snapshot(ctx, pos[0])
	}
	if err != nil {
		return err
	}
	if v := snap.volume(); v != "" && v != t.volume {
		warnf(output, "snapshot %s is of volume %s, not %s", shortSnapshot(snap.ID), v, t.volume)
	}
	dir := ""
	if *from != "" {
		dir, err = snapshotPath(*from)
	} else {
		dir, err = snap.sole()
	}
	if err != nil {
		return err
	}
	step(output, c.target, fmt.Sprintf("snapshot %s of %s from %s, %s", shortSnapshot(snap.ID), snap.Hostname, snap.Time.Local().Format(time.DateTime), dir))
	r, err := repo.open(ctx, snap.ID, dir)
	if err != nil {
		return err
	}
	defer r.Close()
	return t.replace(r, "snapshot "+shortSnapshot(snap.ID), *strip, opts, st.writer(db), b)
}

func renderBackups(b *strings.Builder, r backupsReport) {
	if len(r.Snapshots) == 0 {
		b.WriteString("no snapshots\n")
		return
	}
	var t table
	t.header("SNAPSHOT", "TIME", "HOST", "VOLUME", "STACK", "SIZE", "PATHS")
	for _, s := range r.Snapshots {
		stack := "-"
		if s.Stack != "" {
			stack = s.Stack + "/" + s.Key
		}
		t.row(boldStyle.render(s.Short()), s.When(), nodeStyle.render(diagnosticText(s.Host)), diagnosticText(cmp.Or(s.Volume, "-")), stack, s.Size(), dimStyle.render(diagnosticText(strings.Join(s.Paths, ", "))))
	}
	t.write(b)
}

func renderSnapshot(b *strings.Builder, r snapshotReport) {
	fmt.Fprintf(b, "%s %s\n", boldStyle.render(shortSnapshot(r.ID)), diagnosticText(r.Path))
	if len(r.Files) == 0 {
		b.WriteString("empty\n")
		return
	}
	var t table
	for _, f := range r.Files {
		name, size := diagnosticText(f.Name), diskSizeText(f.Size)
		if f.Type != "file" {
			size = "-"
		}
		if f.Type == "dir" {
			name += "/"
		}
		t.row(f.Mode.String(), fmt.Sprintf("%d:%d", f.UID, f.GID), size, f.Mtime.Local().Format(time.DateTime), name)
	}
	t.write(b)
}
