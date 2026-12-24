package internal

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

const volumeBlock = 1 << 20

var zeroVolumeBlock = sha256.Sum256(make([]byte, volumeBlock))

type volumeEntry struct {
	Path, Target, Hardlink string
	Mode, UID, GID         uint32
	Mtime                  unix.Timespec
	Device                 uint64
	Attrs                  map[string]string
	Size                   int64
	Blocks                 [][sha256.Size]byte
}

func (e volumeEntry) kind() uint32 { return e.Mode & unix.S_IFMT }
func (e volumeEntry) equal(b volumeEntry) bool {
	return e.Mode == b.Mode && e.UID == b.UID && e.GID == b.GID && e.Mtime == b.Mtime &&
		e.Device == b.Device && e.Target == b.Target && e.Hardlink == b.Hardlink &&
		e.Size == b.Size && slices.Equal(e.Blocks, b.Blocks) && maps.Equal(e.Attrs, b.Attrs)
}

// Pin the parent directory inside the volume for Linux operations without
// an os.Root equivalent. All operations on the final component use lstat semantics.
func volumePath(root *os.Root, name string, fn func(string) error) error {
	dir, err := root.Open(filepath.Dir(name))
	if err != nil {
		return err
	}
	defer dir.Close()
	return fn(fmt.Sprintf("/proc/self/fd/%d/%s", dir.Fd(), filepath.Base(name)))
}

func readAttrs(path string) (map[string]string, error) {
	// Linux limits both the list and individual values to 64 KiB.
	var buf [65536]byte
	n, err := unix.Llistxattr(path, buf[:])
	if errors.Is(err, unix.ENOTSUP) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var attrs map[string]string
	for name := range strings.SplitSeq(string(buf[:n]), "\x00") {
		if name == "" {
			continue
		}
		n, err = unix.Lgetxattr(path, name, buf[:])
		if err != nil {
			return nil, err
		}
		if attrs == nil {
			attrs = make(map[string]string)
		}
		attrs[name] = string(buf[:n])
	}
	return attrs, nil
}

func openVolumeFile(root *os.Root, name string) (*os.File, error) {
	// Inspect an O_PATH descriptor before opening for I/O. A live rename
	// must never redirect a data read into a device, FIFO or symlink.
	f, err := root.OpenFile(name, unix.O_PATH|unix.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s changed type", name)
	}
	return os.Open(fmt.Sprintf("/proc/self/fd/%d", f.Fd()))
}

func volumeFileHashes(root *os.Root, name string, size int64, buf []byte) ([][sha256.Size]byte, error) {
	f, err := openVolumeFile(root, name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var blocks [][sha256.Size]byte
	for size > 0 {
		block := buf[:min(size, int64(len(buf)))]
		if _, err := io.ReadFull(f, block); err != nil {
			return nil, err
		}
		blocks = append(blocks, sha256.Sum256(block))
		size -= int64(len(block))
	}
	return blocks, nil
}

func scanVolume(root *os.Root, live bool) ([]volumeEntry, error) {
	var entries []volumeEntry
	links := map[[2]uint64]string{}
	buf := make([]byte, volumeBlock)
	var visit func(string) error
	visit = func(name string) error {
		info, err := root.Lstat(name)
		if err != nil {
			return err
		}
		st := info.Sys().(*syscall.Stat_t)
		e := volumeEntry{Path: name, Mode: st.Mode, UID: st.Uid, GID: st.Gid, Mtime: unix.Timespec(st.Mtim), Device: uint64(st.Rdev)}
		err = volumePath(root, name, func(p string) error {
			var err error
			e.Attrs, err = readAttrs(p)
			return err
		})
		if err != nil {
			return err
		}
		key := [2]uint64{uint64(st.Dev), st.Ino}
		if st.Nlink > 1 && !info.IsDir() {
			e.Hardlink = links[key]
		}
		if e.Hardlink == "" {
			switch e.kind() {
			case unix.S_IFLNK:
				e.Target, err = root.Readlink(name)
			case unix.S_IFREG:
				e.Size = info.Size()
				e.Blocks, err = volumeFileHashes(root, name, e.Size, buf)
				if live && (errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)) {
					return nil
				}
			}
		}
		if err != nil {
			return err
		}
		if st.Nlink > 1 && !info.IsDir() && e.Hardlink == "" {
			links[key] = name
		}
		entries = append(entries, e)
		if info.IsDir() {
			dir, err := root.OpenFile(name, unix.O_DIRECTORY|unix.O_NOFOLLOW, 0)
			if err != nil {
				return err
			}
			names, err := dir.Readdirnames(-1)
			dir.Close()
			if err != nil {
				return err
			}
			slices.Sort(names)
			for _, child := range names {
				err := visit(filepath.Join(name, child))
				if live && errors.Is(err, os.ErrNotExist) {
					continue
				}
				if err != nil {
					return err
				}
			}
		}
		return nil
	}
	err := visit(".")
	return entries, err
}

func restoreVolumeMetadata(root *os.Root, e volumeEntry) error {
	return volumePath(root, e.Path, func(p string) error {
		var st unix.Stat_t
		if err := unix.Lstat(p, &st); err != nil {
			return err
		}
		if st.Uid != e.UID || st.Gid != e.GID {
			if err := unix.Lchown(p, int(e.UID), int(e.GID)); err != nil {
				return err
			}
		}
		if e.kind() != unix.S_IFLNK {
			if err := root.Chmod(e.Path, os.FileMode(e.Mode&0777)|specialMode(e.Mode)); err != nil {
				return err
			}
		}
		attrs, err := readAttrs(p)
		if err != nil {
			return err
		}
		for k := range attrs {
			if _, ok := e.Attrs[k]; !ok {
				if err := unix.Lremovexattr(p, k); err != nil {
					return err
				}
			}
		}
		for k, v := range e.Attrs {
			if old, ok := attrs[k]; !ok || old != v {
				if err := unix.Lsetxattr(p, k, []byte(v), 0); err != nil {
					return err
				}
			}
		}
		return unix.UtimesNanoAt(unix.AT_FDCWD, p, []unix.Timespec{{Nsec: unix.UTIME_OMIT}, e.Mtime}, unix.AT_SYMLINK_NOFOLLOW)
	})
}

func specialMode(mode uint32) os.FileMode {
	var m os.FileMode
	if mode&unix.S_ISUID != 0 {
		m |= os.ModeSetuid
	}
	if mode&unix.S_ISGID != 0 {
		m |= os.ModeSetgid
	}
	if mode&unix.S_ISVTX != 0 {
		m |= os.ModeSticky
	}
	return m
}

// Leave zero pages unwritten, including holes within a changed block.
func writeSparse(f *os.File, block []byte, offset int64) error {
	const page = 4096
	start := 0
	for pos := 0; pos < len(block); pos += page {
		end := min(pos+page, len(block))
		if len(bytes.Trim(block[pos:end], "\x00")) != 0 {
			continue
		}
		if start < pos {
			if _, err := f.WriteAt(block[start:pos], offset+int64(start)); err != nil {
				return err
			}
		}
		start = end
	}
	if start == len(block) {
		return nil
	}
	_, err := f.WriteAt(block[start:], offset+int64(start))
	return err
}
