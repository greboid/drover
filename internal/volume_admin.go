package internal

import (
	"io/fs"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// ClearVolume removes everything under root, keeping root itself.
func ClearVolume(root *os.Root) error {
	dir, err := root.OpenFile(".", unix.O_DIRECTORY|unix.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	names, err := dir.Readdirnames(-1)
	dir.Close()
	if err != nil {
		return err
	}
	for _, name := range names {
		if err := root.RemoveAll(name); err != nil {
			return err
		}
	}
	return nil
}

// walkVolume calls fn for root and every entry under it, without following symlinks.
func walkVolume(root *os.Root, fn func(name string, info fs.FileInfo) error) error {
	var visit func(string) error
	visit = func(name string) error {
		info, err := root.Lstat(name)
		if err != nil {
			return err
		}
		if err = fn(name, info); err != nil {
			return err
		}
		if !info.IsDir() {
			return nil
		}
		dir, err := root.OpenFile(name, unix.O_DIRECTORY|unix.O_NOFOLLOW, 0)
		if err != nil {
			return err
		}
		names, err := dir.Readdirnames(-1)
		dir.Close()
		if err != nil {
			return err
		}
		for _, child := range names {
			if err := visit(filepath.Join(name, child)); err != nil {
				return err
			}
		}
		return nil
	}
	return visit(".")
}

// ChmodVolume sets mode, chmod's octal permission and special bits, on root
// and every entry under it except symlinks.
func ChmodVolume(root *os.Root, mode uint32) error {
	m := fs.FileMode(mode & 0o777)
	if mode&unix.S_ISUID != 0 {
		m |= fs.ModeSetuid
	}
	if mode&unix.S_ISGID != 0 {
		m |= fs.ModeSetgid
	}
	if mode&unix.S_ISVTX != 0 {
		m |= fs.ModeSticky
	}
	return walkVolume(root, func(name string, info fs.FileInfo) error {
		if info.Mode()&fs.ModeSymlink != 0 {
			return nil
		}
		return root.Chmod(name, m)
	})
}

// ChownVolume sets the owner of root and every entry under it, symlinks
// included; -1 leaves the uid or gid unchanged.
func ChownVolume(root *os.Root, uid, gid int) error {
	return walkVolume(root, func(name string, _ fs.FileInfo) error {
		return root.Lchown(name, uid, gid)
	})
}
