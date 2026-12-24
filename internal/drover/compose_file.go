package drover

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

func missingComposeFile(owner string) error {
	return fmt.Errorf("Compose file revision missing from registration; run drover refresh, or drover node %s adopt STACK", owner)
}

// Tests can replace chown when only one UID and GID are mapped.
var fileChown = (*os.File).Chown

// publishFile publishes a complete, verified file with a no-clobber hard link.
// If another process creates the target first, only an identical regular file
// is accepted. Without an explicit mode and owner the file inherits them from
// its directory.
func publishFile(p publishParams) error {
	if _, err := os.Lstat(p.Path); err == nil {
		if err := checkPublished(p); err != nil {
			return err
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	} else if p.Install {
		if err := installFile(p); err != nil {
			return err
		}
	}
	if p.Install {
		syscall.Sync()
	}
	return nil
}

func checkPublished(p publishParams) error {
	r, err := opFileHash(nodeCtx{}, pathParams{p.Path})
	switch {
	case err != nil:
		return fmt.Errorf("could not checksum %s: %w", p.Path, err)
	case r.Missing || r.Irregular:
		return errors.New("destination is not a regular file or is a symlink")
	case r.Hash != p.Hash:
		return fmt.Errorf("existing %s differs from the expected content", p.Label)
	}
	return nil
}

func installFile(p publishParams) error {
	if sha256Hex(p.Content) != p.Hash {
		return fmt.Errorf("staged %s failed checksum verification", p.Label)
	}
	dir := filepath.Dir(p.Path)
	if err := ensureDir(dir); err != nil {
		return err
	}
	mode, uid, gid, err := fileAttrs(dir)
	if err != nil {
		return err
	}
	mode &= 0o666
	if p.Mode != "" || p.Owner != "" {
		if mode, uid, gid, err = parseAttrs(p.Mode, p.Owner); err != nil {
			return err
		}
	}
	stage, err := os.MkdirTemp(dir, ".drover-compose.")
	if err != nil {
		return fmt.Errorf("could not create staging directory: %w", err)
	}
	defer os.RemoveAll(stage)
	tmp := filepath.Join(stage, filepath.Base(p.Path))
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("could not write staged %s: %w", p.Label, err)
	}
	defer f.Close()
	if _, err := f.Write(p.Content); err != nil {
		return fmt.Errorf("could not write staged %s: %w", p.Label, err)
	}
	if err := setAttrs(f, uid, gid, mode, p.Label); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("could not write staged %s: %w", p.Label, err)
	}
	if err := os.Link(tmp, p.Path); err != nil {
		if _, e := os.Lstat(p.Path); e != nil {
			return fmt.Errorf("could not link staged %s into %s: %w", p.Label, dir, err)
		}
		return checkPublished(p)
	}
	return nil
}

// ensureDir creates dir and its missing parents, each with its parent's mode and owner.
func ensureDir(dir string) error {
	if info, err := os.Stat(dir); err == nil && info.IsDir() {
		return nil
	}
	parent := filepath.Dir(dir)
	if err := ensureDir(parent); err != nil {
		return err
	}
	mode, uid, gid, err := fileAttrs(parent)
	if err != nil {
		return err
	}
	if err := os.Mkdir(dir, 0o700); err != nil {
		if info, e := os.Stat(dir); e == nil && info.IsDir() {
			return nil
		}
		return fmt.Errorf("could not create project directory %s: %w", dir, err)
	}
	f, err := os.Open(dir)
	if err != nil {
		return fmt.Errorf("could not enter new project directory %s: %w", dir, err)
	}
	defer f.Close()
	return setAttrs(f, uid, gid, mode, "project directory")
}

func setAttrs(f *os.File, uid, gid int, mode uint32, what string) error {
	if err := fileChown(f, uid, gid); err != nil {
		return fmt.Errorf("could not set %s ownership: %w", what, err)
	}
	if err := syscall.Fchmod(int(f.Fd()), mode); err != nil {
		return fmt.Errorf("could not set %s permissions: %w", what, err)
	}
	return nil
}

// fileAttrs returns path's permission bits, including setuid, setgid and sticky, and owner.
func fileAttrs(path string) (mode uint32, uid, gid int, err error) {
	var st syscall.Stat_t
	if err := syscall.Stat(path, &st); err != nil {
		return 0, 0, 0, fmt.Errorf("could not read permissions of %s: %w", path, err)
	}
	return st.Mode & 0o7777, int(st.Uid), int(st.Gid), nil
}

func parseAttrs(mode, owner string) (uint32, int, int, error) {
	m, err := strconv.ParseUint(mode, 8, 32)
	if err != nil || m > 0o7777 {
		return 0, 0, 0, fmt.Errorf("invalid mode %q", mode)
	}
	u, g, ok := strings.Cut(owner, ":")
	uid, e1 := strconv.Atoi(u)
	gid, e2 := strconv.Atoi(g)
	if !ok || e1 != nil || e2 != nil || uid < 0 || gid < 0 {
		return 0, 0, 0, fmt.Errorf("invalid owner %q", owner)
	}
	return uint32(m), uid, gid, nil
}

// checkCompose checks that host's stacks checkout holds the registered
// revision of s, pulling it there when it does not.
func (remote) checkCompose(s Stack, host string) error {
	if s.File == nil || s.File.Hash == "" {
		return missingComposeFile(s.Owner)
	}
	_, err := call[none](host, "stack.check", stackParams{File: s.File.Path, Hash: s.File.Hash, Files: s.checkedFiles()})
	return err
}
