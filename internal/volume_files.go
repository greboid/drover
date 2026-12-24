package internal

import (
	"cmp"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"slices"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// VolumeUploadName is where an upload is written before it takes its name.
// Uploads hold the volume's lock, so an existing one was interrupted.
const VolumeUploadName = ".drover-upload"

const maxVolumeLinks = 40

type VolumeFile struct {
	Name string
	// Type is dir, file, symlink, fifo, socket or device.
	Type     string
	Target   string `json:",omitempty"`
	Mode     fs.FileMode
	UID, GID uint32
	Size     int64
	Mtime    time.Time
}

func volumeFileType(m fs.FileMode) string {
	switch {
	case m.IsDir():
		return "dir"
	case m.IsRegular():
		return "file"
	case m&fs.ModeSymlink != 0:
		return "symlink"
	case m&fs.ModeNamedPipe != 0:
		return "fifo"
	case m&fs.ModeSocket != 0:
		return "socket"
	}
	return "device"
}

// StatVolumeFile describes name itself, not what it links to.
func StatVolumeFile(root *os.Root, name string) (VolumeFile, error) {
	info, err := root.Lstat(name)
	if err != nil {
		return VolumeFile{}, err
	}
	st := info.Sys().(*syscall.Stat_t)
	f := VolumeFile{Name: path.Base(name), Type: volumeFileType(info.Mode()), Mode: info.Mode(), UID: st.Uid, GID: st.Gid, Size: info.Size(), Mtime: info.ModTime()}
	if f.Type == "symlink" {
		f.Target, err = root.Readlink(name)
	}
	return f, err
}

// ResolveVolumeFile follows the symlinks name ends in, within root.
func ResolveVolumeFile(root *os.Root, name string) (string, VolumeFile, error) {
	for range maxVolumeLinks {
		f, err := StatVolumeFile(root, name)
		if err != nil || f.Type != "symlink" {
			return name, f, err
		}
		if path.IsAbs(f.Target) {
			return "", f, fmt.Errorf("%s links to %s, which is an absolute path in the container", name, f.Target)
		}
		// Not cleaned, as a directory before a ".." may be a symlink.
		name = path.Dir(name) + "/" + strings.TrimRight(f.Target, "/")
	}
	return "", VolumeFile{}, fmt.Errorf("%s: too many symlinks", name)
}

// ListVolumeDir describes up to limit entries of the directory name,
// directories first, and reports whether there are more.
func ListVolumeDir(root *os.Root, name string, limit int) ([]VolumeFile, bool, error) {
	dir, err := root.OpenFile(name, unix.O_DIRECTORY|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, false, err
	}
	names, err := dir.Readdirnames(limit + 1)
	dir.Close()
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, false, err
	}
	more := len(names) > limit
	files := make([]VolumeFile, 0, len(names))
	for _, n := range names[:min(len(names), limit)] {
		f, err := StatVolumeFile(root, name+"/"+n)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, false, err
		}
		files = append(files, f)
	}
	slices.SortFunc(files, func(a, b VolumeFile) int {
		if ad, bd := a.Type == "dir", b.Type == "dir"; ad != bd {
			if ad {
				return -1
			}
			return 1
		}
		return cmp.Compare(a.Name, b.Name)
	})
	return files, more, nil
}

// OpenVolumeFile opens the regular file name, which must not be a symlink.
func OpenVolumeFile(root *os.Root, name string) (*os.File, error) {
	return openVolumeFile(root, name)
}

// VolumeWrite says how WriteVolumeFile creates a file.
type VolumeWrite struct {
	// UID and GID are the owner, and Mode the permissions. A negative one is
	// that of the file replaced, or else the directory's owner and 0644.
	UID, GID, Mode int
	Replace        bool
}

// WriteVolumeFile writes r to name, which appears only once complete. The
// caller holds the volume's lock.
func WriteVolumeFile(root *os.Root, name string, r io.Reader, opt VolumeWrite) (size int64, err error) {
	if base := path.Base(name); base == "." || base == "/" || base == ".." || base == VolumeUploadName {
		return 0, fmt.Errorf("cannot upload to %s; give the path of a file", name)
	}
	dir := path.Dir(name)
	parent, err := root.Stat(dir)
	if err != nil {
		return 0, err
	}
	if !parent.IsDir() {
		return 0, fmt.Errorf("%s is not a directory", dir)
	}
	like, mode := parent.Sys().(*syscall.Stat_t), uint32(0o644)
	existing := func() (fs.FileInfo, error) {
		info, err := root.Lstat(name)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			return nil, nil
		case err != nil:
			return nil, err
		case !info.Mode().IsRegular():
			return nil, fmt.Errorf("%s exists and is not a regular file", name)
		case !opt.Replace:
			return nil, fmt.Errorf("%s already exists", name)
		}
		return info, nil
	}
	old, err := existing()
	if err != nil {
		return 0, err
	}
	if old != nil {
		like = old.Sys().(*syscall.Stat_t)
		mode = like.Mode & 0o7777
	}
	uid, gid := int(like.Uid), int(like.Gid)
	if opt.UID >= 0 {
		uid = opt.UID
	}
	if opt.GID >= 0 {
		gid = opt.GID
	}
	if opt.Mode >= 0 {
		mode = uint32(opt.Mode)
	}

	tmp := dir + "/" + VolumeUploadName
	if err = root.RemoveAll(tmp); err != nil {
		return 0, err
	}
	f, err := root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return 0, err
	}
	defer func() {
		f.Close()
		if err != nil {
			root.Remove(tmp)
		}
	}()
	if size, err = io.Copy(f, r); err != nil {
		return 0, err
	}
	// Changing the owner clears setuid and setgid, so the mode is set after it.
	if err = f.Chown(uid, gid); err != nil {
		return 0, err
	}
	if err = f.Chmod(fs.FileMode(mode&0o777) | specialMode(mode)); err != nil {
		return 0, err
	}
	if err = f.Sync(); err != nil {
		return 0, err
	}
	if err = f.Close(); err != nil {
		return 0, err
	}
	// A container may have created the file during the upload.
	if _, err = existing(); err != nil {
		return 0, err
	}
	if err = root.Rename(tmp, name); err != nil {
		return 0, err
	}
	d, err := root.Open(dir)
	if err != nil {
		return size, nil
	}
	defer d.Close()
	d.Sync()
	return size, nil
}

// DeleteVolumeFile removes name, or the symlink there. A directory that is
// not empty is removed only when recursive is set.
func DeleteVolumeFile(root *os.Root, name string, recursive bool) error {
	if path.Clean(name) == "." {
		return errors.New("cannot delete the volume's root")
	}
	if _, err := root.Lstat(name); err != nil {
		return err
	}
	if recursive {
		return root.RemoveAll(name)
	}
	err := root.Remove(name)
	if errors.Is(err, unix.ENOTEMPTY) {
		return fmt.Errorf("%s is a directory that is not empty", name)
	}
	return err
}

// RenameVolumeFile moves name, or the symlink there, to a path that must not exist.
func RenameVolumeFile(root *os.Root, name, to string) error {
	if path.Clean(name) == "." || path.Clean(to) == "." {
		return errors.New("cannot rename the volume's root")
	}
	if _, err := root.Lstat(name); err != nil {
		return err
	}
	if _, err := root.Lstat(to); err == nil {
		return fmt.Errorf("%s already exists", to)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return root.Rename(name, to)
}
