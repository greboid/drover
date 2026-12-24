package drover

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"g5d.dev/drover/internal"
)

const (
	resticURLName      = "RESTIC_REPOSITORY"
	resticPasswordName = "RESTIC_PASSWORD"
	// resticVolumeTag starts the snapshot tag that names a Docker volume.
	resticVolumeTag = "volume:"
	latestSnapshot  = "latest"

	resticTimeout   = 2 * time.Minute
	snapshotsTTL    = 5 * time.Minute
	snapshotsErrTTL = 30 * time.Second
)

var snapshotID = regexp.MustCompile(`^[0-9a-f]{4,64}$`)

type resticRepo struct{ url, password, cache string }

func resticOf(cfg internal.Config, dir string) (resticRepo, error) {
	v, err := credentials(cfg, dir, resticURLName, resticPasswordName)
	if err != nil {
		return resticRepo{}, err
	}
	if v[resticURLName] == "" || v[resticPasswordName] == "" {
		return resticRepo{}, fmt.Errorf("no restic repository; set %s and %s with drover cluster creds", resticURLName, resticPasswordName)
	}
	return resticRepo{v[resticURLName], v[resticPasswordName], filepath.Join(dir, "restic-cache")}, nil
}

// resticConfigured reports whether a repository is set, without decrypting it.
func resticConfigured(cfg internal.Config, dir string) bool {
	var stored []string
	if file, ok, err := credsFile(cfg, filepath.Join(dir, stacksName)); err == nil && ok {
		if raw, err := os.ReadFile(file); err == nil {
			stored, _ = documentKeys(raw)
		}
	}
	for _, name := range []string{resticURLName, resticPasswordName} {
		if os.Getenv(name) == "" && !slices.Contains(stored, name) {
			return false
		}
	}
	return true
}

// command returns a restic command, whose failure explain describes. Storage
// credentials other than the URL's come from the daemon's environment.
func (r resticRepo) command(ctx context.Context, args ...string) (cmd *exec.Cmd, explain func(error) error, err error) {
	bin, err := exec.LookPath("restic")
	if err != nil {
		return nil, nil, fmt.Errorf("restic is not installed on %s", localName())
	}
	cmd = exec.CommandContext(ctx, bin, args...)
	cmd.Env = slices.DeleteFunc(os.Environ(), func(v string) bool {
		// Such as a password file, which overrides the password, or a host,
		// which hides other hosts' snapshots.
		return strings.HasPrefix(v, "RESTIC_REPOSITORY") || strings.HasPrefix(v, "RESTIC_PASSWORD") || strings.HasPrefix(v, "RESTIC_HOST=")
	})
	cmd.Env = append(cmd.Env, resticURLName+"="+r.url, resticPasswordName+"="+r.password, "RESTIC_CACHE_DIR="+r.cache)
	// An interrupted restic removes its lock from the repository.
	cmd.Cancel = func() error { return cmd.Process.Signal(os.Interrupt) }
	cmd.WaitDelay = 30 * time.Second
	stderr := &tailBuffer{limit: 4 << 10}
	cmd.Stderr = stderr
	explain = func(err error) error {
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			err = ctx.Err()
		}
		text := strings.TrimSpace(diagnosticText(stderr.String()))
		var exit struct{ Message string }
		if lines := strings.Split(text, "\n"); json.Unmarshal([]byte(lines[len(lines)-1]), &exit) == nil && exit.Message != "" {
			text = exit.Message
		}
		text = strings.NewReplacer(r.password, "***", r.url, "the repository").Replace(text)
		if text == "" {
			return fmt.Errorf("restic %s: %w", args[0], err)
		}
		return fmt.Errorf("restic %s: %w: %s", args[0], err, text)
	}
	return cmd, explain, nil
}

func (r resticRepo) run(ctx context.Context, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, resticTimeout)
	defer cancel()
	cmd, explain, err := r.command(ctx, args...)
	if err != nil {
		return nil, err
	}
	var out bytes.Buffer
	cmd.Stdout = &out
	err = explain(cmd.Run())
	return out.Bytes(), err
}

type resticSnapshot struct {
	ID       string    `json:"id"`
	Time     time.Time `json:"time"`
	Hostname string    `json:"hostname"`
	Paths    []string  `json:"paths"`
	Tags     []string  `json:"tags"`
	Summary  *struct {
		Bytes int64 `json:"total_bytes_processed"`
	} `json:"summary"`
}

// volume returns the Docker volume the snapshot is tagged with, or "".
func (s resticSnapshot) volume() string {
	for _, t := range s.Tags {
		if name, ok := strings.CutPrefix(t, resticVolumeTag); ok {
			return name
		}
	}
	return ""
}

// List matching snapshots newest first.
func (r resticRepo) snapshots(ctx context.Context, args ...string) ([]resticSnapshot, error) {
	// Reading without a lock does not wait for a prune.
	raw, err := r.run(ctx, append([]string{"snapshots", "--json", "--no-lock"}, args...)...)
	if err != nil {
		return nil, err
	}
	var out []resticSnapshot
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("restic snapshots: %w", err)
	}
	slices.SortStableFunc(out, func(a, b resticSnapshot) int { return b.Time.Compare(a.Time) })
	return out, nil
}

func (r resticRepo) snapshot(ctx context.Context, id string) (resticSnapshot, error) {
	if !snapshotID.MatchString(id) {
		return resticSnapshot{}, fmt.Errorf("invalid snapshot ID %q", id)
	}
	found, err := r.snapshots(ctx, id)
	if err != nil {
		return resticSnapshot{}, err
	}
	if len(found) != 1 {
		return resticSnapshot{}, fmt.Errorf("no snapshot %s", id)
	}
	return found[0], nil
}

// latest returns the newest snapshot tagged with volume, from host if set.
func (r resticRepo) latest(ctx context.Context, volume, host string) (resticSnapshot, error) {
	found, err := r.snapshots(ctx, "--tag", resticVolumeTag+volume)
	if err != nil {
		return resticSnapshot{}, err
	}
	for _, s := range found {
		if host == "" || strings.EqualFold(s.Hostname, host) {
			return s, nil
		}
	}
	from := ""
	if host != "" {
		from = " from " + host
	}
	return resticSnapshot{}, fmt.Errorf("no snapshot%s is tagged %s%s", from, resticVolumeTag, volume)
}

type resticNode struct {
	Struct string      `json:"struct_type"`
	Name   string      `json:"name"`
	Type   string      `json:"type"`
	Path   string      `json:"path"`
	UID    int         `json:"uid"`
	GID    int         `json:"gid"`
	Size   int64       `json:"size"`
	Mode   fs.FileMode `json:"mode"`
	Mtime  time.Time   `json:"mtime"`
}

// list returns the entry at dir in a snapshot, which "/" has none of, and
// what it directly contains.
func (r resticRepo) list(ctx context.Context, id, dir string) (self *resticNode, children []resticNode, err error) {
	raw, err := r.run(ctx, "ls", "--json", "--no-lock", id, dir)
	if err != nil {
		return nil, nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	for {
		var n resticNode
		if err := dec.Decode(&n); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			return nil, nil, fmt.Errorf("restic ls: %w", err)
		}
		switch {
		case n.Struct != "node":
		case n.Path == dir:
			self = &n
		case path.Dir(n.Path) == dir:
			children = append(children, n)
		}
	}
	if self == nil && dir != "/" {
		return nil, nil, fmt.Errorf("snapshot %s has no %s", shortSnapshot(id), dir)
	}
	return self, children, nil
}

func shortSnapshot(id string) string { return id[:min(len(id), 8)] }

// sole returns the only path a snapshot was taken of.
func (s resticSnapshot) sole() (string, error) {
	if len(s.Paths) != 1 || !path.IsAbs(s.Paths[0]) {
		return "", fmt.Errorf("snapshot %s holds %s; choose one with --path", shortSnapshot(s.ID), strings.Join(s.Paths, ", "))
	}
	return s.Paths[0], nil
}

// open streams what the snapshot holds at dir as a tar: a directory with its
// contents at the tar's root, or a tar file as it is.
func (r resticRepo) open(ctx context.Context, id, dir string) (io.ReadCloser, error) {
	self, _, err := r.list(ctx, id, dir)
	if err != nil {
		return nil, err
	}
	// Holds a lock, so a prune cannot remove what is being read.
	args := []string{"dump", "--quiet", "--retry-lock", "2m"}
	var head bytes.Buffer
	switch {
	case self == nil:
		args = append(args, "--archive", "tar", id, "/")
	case self.Type == "dir":
		// restic leaves out the directory itself, and so its owner and mode.
		if err := writeRootEntry(&head, *self); err != nil {
			return nil, err
		}
		args = append(args, "--archive", "tar", id+":"+dir, "/")
	case self.Type == "file" && strings.HasSuffix(dir, ".tar"):
		args = append(args, id, dir)
	default:
		return nil, fmt.Errorf("%s in snapshot %s is neither a directory nor a tar", dir, shortSnapshot(id))
	}
	ctx, cancel := context.WithCancel(ctx)
	cmd, explain, err := r.command(ctx, args...)
	var out io.ReadCloser
	if err == nil {
		out, err = cmd.StdoutPipe()
	}
	if err == nil {
		err = cmd.Start()
	}
	if err != nil {
		cancel()
		return nil, err
	}
	wait := sync.OnceValue(func() error { return explain(cmd.Wait()) })
	return &resticStream{Reader: io.MultiReader(&head, &processReader{out, wait}), stop: func() { cancel(); wait() }}, nil
}

func writeRootEntry(w io.Writer, n resticNode) error {
	mode := int64(n.Mode.Perm())
	for flag, bit := range map[fs.FileMode]int64{fs.ModeSetuid: 0o4000, fs.ModeSetgid: 0o2000, fs.ModeSticky: 0o1000} {
		if n.Mode&flag != 0 {
			mode |= bit
		}
	}
	tw := tar.NewWriter(w)
	if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeDir, Name: "./", Mode: mode, Uid: n.UID, Gid: n.GID, ModTime: n.Mtime, Format: tar.FormatPAX}); err != nil {
		return err
	}
	// restic's tar follows, so there is no end marker yet.
	return tw.Flush()
}

type resticStream struct {
	io.Reader
	stop func()
}

func (s *resticStream) Close() error {
	s.stop()
	return nil
}

// processReader reads a process's output, ending with its failure if it had one.
type processReader struct {
	out  io.Reader
	wait func() error
}

func (p *processReader) Read(b []byte) (int, error) {
	n, err := p.out.Read(b)
	if err != nil {
		if werr := p.wait(); werr != nil {
			err = werr
		}
	}
	return n, err
}

// snapshotCache holds the repository's snapshots, as listing them reads the
// credentials and the remote repository.
type snapshotCache struct {
	mu    sync.Mutex
	dir   string
	until time.Time
	list  []resticSnapshot
	err   error
}

var snapshotsCache snapshotCache

func (c *snapshotCache) get(ctx context.Context, cfg internal.Config, dir string) ([]resticSnapshot, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.dir == dir && time.Now().Before(c.until) {
		return c.list, c.err
	}
	r, err := resticOf(cfg, dir)
	c.list, c.err = nil, err
	if err == nil {
		c.list, c.err = r.snapshots(ctx)
	}
	if ctx.Err() != nil {
		c.until = time.Time{}
		return nil, c.err
	}
	ttl := snapshotsTTL
	if c.err != nil {
		ttl = snapshotsErrTTL
	}
	c.dir, c.until = dir, time.Now().Add(ttl)
	return c.list, c.err
}
