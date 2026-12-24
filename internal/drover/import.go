package drover

import (
	"context"
	"encoding/gob"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"slices"
	"syscall"

	"github.com/docker/cli/cli/command"
	"github.com/moby/moby/client"
	"golang.org/x/sys/unix"

	"g5d.dev/drover/internal"
)

// importName is the directory beside a volume's data that an import is
// unpacked in, so that it can be checked and then swapped in by a rename.
const importName = "drover-import"

type importParams struct {
	Volume string
	Strip  int `json:",omitempty"`
	// File is the stack's Compose file, whose directory the swap locks.
	File string `json:",omitempty"`
}

func (n nodeCtx) importDir(name string) (data, staged string, err error) {
	v, err := n.volume(name)
	if err != nil {
		return "", "", err
	}
	info, err := os.Lstat(v.Mountpoint)
	if err != nil {
		return "", "", err
	}
	if !info.IsDir() || len(v.Options) > 0 {
		return "", "", fmt.Errorf("volume %s is not a plain directory", name)
	}
	return v.Mountpoint, filepath.Join(filepath.Dir(v.Mountpoint), importName), nil
}

// stageImport unpacks the tar r beside the volume's data, leaving the data alone.
func stageImport(n nodeCtx, p importParams, r io.Reader) (stats internal.UntarStats, err error) {
	if p.Strip < 0 {
		return stats, errors.New("cannot strip a negative number of path components")
	}
	data, staged, err := n.importDir(p.Volume)
	if err != nil {
		return stats, err
	}
	// The cluster lock allows one import, so this is left from a failed one.
	if err = os.RemoveAll(staged); err != nil {
		return stats, err
	}
	if err = os.Mkdir(staged, 0o700); err != nil {
		return stats, err
	}
	defer func() {
		if err != nil {
			os.RemoveAll(staged)
		}
	}()
	// A tar may have no entry for its root, which then stays as it is.
	info, err := os.Stat(data)
	if err != nil {
		return stats, err
	}
	st := info.Sys().(*syscall.Stat_t)
	if int(st.Uid) != os.Geteuid() || int(st.Gid) != os.Getegid() {
		if err = os.Chown(staged, int(st.Uid), int(st.Gid)); err != nil {
			return stats, err
		}
	}
	if err = os.Chmod(staged, info.Mode()&(fs.ModePerm|fs.ModeSetuid|fs.ModeSetgid|fs.ModeSticky)); err != nil {
		return stats, err
	}
	root, err := os.OpenRoot(staged)
	if err != nil {
		return stats, err
	}
	defer root.Close()
	return internal.UntarVolume(root, r, p.Strip)
}

// opVolumeImportCommit swaps a staged import with the volume's data and
// removes the old data.
func opVolumeImportCommit(n nodeCtx, p importParams) (none, error) {
	data, staged, err := n.importDir(p.Volume)
	if err != nil {
		return none{}, err
	}
	// Holds off other tools that would start the stack.
	stack, err := lockStackFile(n, stackParams{File: p.File}, false)
	if err != nil {
		return none{}, err
	}
	if stack != nil {
		defer stack.Close()
	}
	root, lock, err := lockVolumeRoot(n.ctx, data)
	if err != nil {
		return none{}, err
	}
	defer lock.Close()
	defer root.Close()
	if err = notRunning(n, p.Volume); err != nil {
		return none{}, err
	}
	if err = unix.Syncfs(int(lock.Fd())); err != nil {
		return none{}, err
	}
	if err = unix.Renameat2(unix.AT_FDCWD, staged, unix.AT_FDCWD, data, unix.RENAME_EXCHANGE); err != nil {
		return none{}, fmt.Errorf("swap in the imported data: %w", err)
	}
	if err = os.RemoveAll(staged); err != nil {
		slog.Warn("import: remove old data", "path", staged, "err", err)
	}
	if err = unix.Syncfs(int(lock.Fd())); err != nil {
		slog.Warn("import: sync", "volume", p.Volume, "err", err)
	}
	return none{}, nil
}

func opVolumeImportDiscard(n nodeCtx, p importParams) (none, error) {
	_, staged, err := n.importDir(p.Volume)
	if err == nil {
		err = os.RemoveAll(staged)
	}
	return none{}, err
}

// removeStaleImports deletes what interrupted imports left on this host. The
// caller holds the cluster lock, so none is running.
func removeStaleImports(n nodeCtx) error {
	dirs, err := withDocker(n, "volume ls", func(ctx context.Context, d *command.DockerCli) ([]string, error) {
		vols, err := d.Client().VolumeList(ctx, client.VolumeListOptions{})
		if err != nil {
			return nil, err
		}
		var dirs []string
		for _, v := range vols.Items {
			if v.Driver == "local" && pathOK(v.Mountpoint) {
				dirs = append(dirs, filepath.Join(filepath.Dir(v.Mountpoint), importName))
			}
		}
		return dirs, nil
	})
	if err != nil {
		return err
	}
	var errs []error
	for _, dir := range dirs {
		if _, err := os.Lstat(dir); err != nil {
			continue
		}
		slog.Info("import: removing interrupted import", "path", dir)
		errs = append(errs, os.RemoveAll(dir))
	}
	return errors.Join(errs...)
}

type importResult struct {
	Stats internal.UntarStats
	Error string
}

func serveImport(n nodeCtx, c net.Conn, dec *json.Decoder, enc *json.Encoder, raw json.RawMessage) {
	var p importParams
	if err := json.Unmarshal(raw, &p); err != nil {
		enc.Encode(nodeReply{Error: err.Error()})
		return
	}
	if enc.Encode(nodeReply{}) != nil {
		return
	}
	stop := context.AfterFunc(n.ctx, func() { c.Close() })
	defer stop()
	var result importResult
	in, err := internal.VolumeStream(dec, c)
	if err == nil {
		pr, pw := io.Pipe()
		go func() { pw.CloseWithError(readExport(in, pw)) }()
		result.Stats, err = stageImport(n, p, pr)
		// Drain what was not read, so the sender gets the result.
		io.Copy(io.Discard, pr)
	}
	if err != nil {
		result.Error = err.Error()
	}
	gob.NewEncoder(c).Encode(result)
}

func sendImport(host string, p importParams, r io.Reader) (internal.UntarStats, error) {
	if localNode(host) {
		return stageImport(localCtx(), p, r)
	}
	var result importResult
	nc, _, err := openStream(host, "volume.import", p)
	if err != nil {
		return result.Stats, err
	}
	defer nc.c.Close()
	out := newChunkStream(nc.c)
	_, err = io.Copy(out, r)
	err = out.close(err)
	dec, derr := internal.VolumeStream(nc.dec, nc.r)
	if derr == nil {
		derr = dec.Decode(&result)
	}
	switch {
	case derr != nil:
		return result.Stats, errors.Join(err, fmt.Errorf("%s: import result: %w", host, derr))
	case result.Error != "":
		return result.Stats, fmt.Errorf("%s: %s", host, result.Error)
	}
	return result.Stats, err
}

// isImport reports whether c is `stack STACK volume VOLUME import`, which
// unlike an export takes the cluster lock and has a grant of its own.
func isImport(c cliCommand) bool {
	return c.group == "stack" && c.verb == "volume" && len(c.args) > 1 && c.args[1] == "import"
}

type importTarget struct {
	stack        string
	s            Stack
	project      string
	volume, host string
}

// importTargetOf returns the volume c names, on node if the stack needs one.
func importTargetOf(c cliCommand, db database, node string) (importTarget, error) {
	key := c.args[0]
	s, p, err := stackProject(db, c.target)
	if err != nil {
		return importTarget{}, err
	}
	vol, ok := p.ownVolumes()[key]
	switch {
	case !ok:
		return importTarget{}, fmt.Errorf("%s has no volume %q of its own", c.target, key)
	case s.Move != nil:
		return importTarget{}, errMovePending
	case s.File == nil:
		return importTarget{}, missingComposeFile(s.Owner)
	}
	host, err := stackHost(c.target, s, node)
	return importTarget{stack: c.target, s: s, project: p.Name, volume: vol.Name, host: host}, err
}

func importCommand(c cliCommand, db database, write func(Stack) error, b backend) error {
	flags := newFlags("import")
	var opts runOptions
	opts.flags(flags, false)
	node := flags.String("node", "", "each and global stacks: the node to import on")
	strip := flags.Int("strip-components", 0, "leading path components to drop")
	if err := parseFlags(flags, c.args[2:]); err != nil {
		return err
	}
	t, err := importTargetOf(c, db, *node)
	if err != nil {
		return err
	}
	up := uploadOf(output)
	if up == nil {
		return errors.New("importing a volume needs a client that uploads; upgrade the CLI")
	}
	return t.replace(up, "an import", *strip, opts, write, b)
}

// replace swaps the volume's data for the tar r, described by what, stopping
// the stack only to swap it in.
func (t importTarget) replace(r io.Reader, what string, strip int, opts runOptions, write func(Stack) error, b backend) (err error) {
	s, host := t.s, t.host
	step(output, t.stack, "unpacking "+what+" into "+t.volume+" on ", nodeSpan(host))
	params := importParams{Volume: t.volume, Strip: strip, File: s.File.Path}
	stats, err := sendImport(host, params, r)
	if err != nil {
		return fmt.Errorf("%w; %s is unchanged", err, t.volume)
	}
	step(output, t.stack, fmt.Sprintf("unpacked %d entries, %s", stats.Entries, sizeText((stats.Bytes+1023)/1024)))

	committed := false
	defer func() {
		if !committed {
			if _, e := call[none](host, "volume.import-discard", params); e != nil {
				warnf(output, "unpacked import left on %s: %v", host, e)
			}
		}
	}()
	cs, err := projectStatuses(host)
	if err != nil {
		return err
	}
	running := slices.ContainsFunc(cs, func(c containerStatus) bool {
		return c.Project == t.project && !c.Oneoff && (c.State == "running" || c.State == "restarting")
	})
	at := s.on(host)
	if running {
		// A refresh starts the stack if this is interrupted.
		if !slices.Contains(s.Pending, host) || hasNode(s.Held, host) {
			s.Pending = append(without(s.Pending, host), host)
			s.Held = without(s.Held, host)
			if err = write(s); err != nil {
				return err
			}
		}
		step(output, t.stack, "stopping on ", nodeSpan(host))
		if err = b.halt(at); err != nil {
			err = fmt.Errorf("%w; %s is unchanged", err, t.volume)
		}
	}
	if err == nil {
		// A lost connection leaves it unknown whether the data was swapped.
		if _, err = call[none](host, "volume.import-commit", params); err != nil {
			err = fmt.Errorf("replace %s: %w", t.volume, err)
		}
		committed = err == nil
	}
	if committed {
		step(output, t.stack, "replaced "+t.volume+" on ", nodeSpan(host))
	}
	if !running {
		if committed {
			step(output, t.stack, "left stopped, as it was")
		}
		return err
	}
	step(output, t.stack, "starting on ", nodeSpan(host))
	if e := b.start(at, opts.wait); e != nil {
		return errors.Join(err, fmt.Errorf("start %s on %s: %w; the next refresh retries it", t.stack, host, e))
	}
	return errors.Join(err, markStarted(&s, host, write))
}
