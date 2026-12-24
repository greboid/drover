package internal

import (
	"archive/tar"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// TarVolume writes the tree under root to w as a PAX tar with numeric
// ownership, extended attributes and hard links. With live set, entries that
// vanish while it runs are skipped and files that shrink are padded with zeros.
func TarVolume(root *os.Root, live bool, w io.Writer) error {
	tw := tar.NewWriter(w)
	links := map[[2]uint64]string{}
	var visit func(string) error
	visit = func(name string) error {
		info, err := root.Lstat(name)
		if err != nil {
			return err
		}
		if info.Mode()&fs.ModeSocket != 0 {
			return nil
		}
		st := info.Sys().(*syscall.Stat_t)
		var target string
		if info.Mode()&fs.ModeSymlink != 0 {
			if target, err = root.Readlink(name); err != nil {
				return err
			}
		}
		hdr, err := tar.FileInfoHeader(info, target)
		if err != nil {
			return err
		}
		hdr.Name = filepath.ToSlash(name)
		if info.IsDir() {
			hdr.Name += "/"
		}
		hdr.Format = tar.FormatPAX
		hdr.Uid, hdr.Gid, hdr.Uname, hdr.Gname = int(st.Uid), int(st.Gid), "", ""
		hdr.ModTime = time.Unix(st.Mtim.Unix())
		hdr.AccessTime, hdr.ChangeTime = time.Time{}, time.Time{}
		var attrs map[string]string
		if err = volumePath(root, name, func(p string) error {
			attrs, err = readAttrs(p)
			return err
		}); err != nil {
			return err
		}
		for k, v := range attrs {
			if hdr.PAXRecords == nil {
				hdr.PAXRecords = map[string]string{}
			}
			hdr.PAXRecords["SCHILY.xattr."+k] = v
		}
		key := [2]uint64{uint64(st.Dev), st.Ino}
		if st.Nlink > 1 && info.Mode().IsRegular() {
			if first, ok := links[key]; ok {
				hdr.Typeflag, hdr.Linkname, hdr.Size = tar.TypeLink, first, 0
			} else {
				links[key] = hdr.Name
			}
		}
		if hdr.Typeflag == tar.TypeReg {
			f, err := openVolumeFile(root, name)
			if err != nil {
				return err
			}
			defer f.Close()
			if err = tw.WriteHeader(hdr); err != nil {
				return err
			}
			n, err := io.CopyN(tw, f, hdr.Size)
			if errors.Is(err, io.EOF) && live {
				_, err = io.CopyN(tw, zeroReader{}, hdr.Size-n)
			}
			if err != nil {
				return fmt.Errorf("%s: %w", name, err)
			}
		} else if err = tw.WriteHeader(hdr); err != nil {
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
		return nil
	}
	if err := visit("."); err != nil {
		return err
	}
	return tw.Close()
}

type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}
