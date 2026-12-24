package internal

import (
	"archive/tar"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/sys/unix"
)

type UntarStats struct {
	Entries int
	Bytes   int64
}

type countReader struct {
	r io.Reader
	n int64
}

func (c *countReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

// UntarVolume extracts the tar r, as TarVolume writes it, under root, which
// should be empty. strip drops that many leading path components, which
// must be the same for every entry left. A tar without its end marker is refused as cut short.
func UntarVolume(root *os.Root, r io.Reader, strip int) (UntarStats, error) {
	var stats UntarStats
	in := &countReader{r: r}
	tr := tar.NewReader(in)
	var dirs []volumeEntry
	var stripped string
	for {
		before := in.n
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			// The end marker is two zero blocks; tar.Reader does not require it.
			if in.n-before < 1024 {
				return stats, errors.New("the tar is cut short")
			}
			break
		}
		if err != nil {
			return stats, err
		}
		if hdr.Typeflag == tar.TypeXGlobalHeader {
			continue
		}
		name, prefix, ok, err := stripPath(hdr.Name, strip)
		if err != nil {
			return stats, err
		}
		if !ok || name == "." && hdr.Typeflag != tar.TypeDir {
			if _, err := io.Copy(io.Discard, tr); err != nil {
				return stats, err
			}
			continue
		}
		if stats.Entries > 0 && prefix != stripped {
			return stats, fmt.Errorf("stripping %d components would merge %q and %q", strip, stripped, prefix)
		}
		stripped = prefix
		e, err := untarEntry(root, tr, hdr, name, strip)
		if err != nil {
			return stats, fmt.Errorf("%q: %w", hdr.Name, err)
		}
		if e.kind() == unix.S_IFDIR {
			dirs = append(dirs, e)
		}
		stats.Entries++
		stats.Bytes += e.Size
	}
	if _, err := io.Copy(io.Discard, in); err != nil {
		return stats, err
	}
	if stats.Entries == 0 {
		return stats, errors.New("the tar holds nothing to extract")
	}
	// Children alter directory timestamps, so restore parents last.
	for _, e := range slices.Backward(dirs) {
		if err := restoreVolumeMetadata(root, e); err != nil {
			return stats, fmt.Errorf("%q: %w", e.Path, err)
		}
	}
	return stats, nil
}

// stripPath cleans a tar entry's name and splits off its first strip
// components as prefix. ok is false for an entry above them.
func stripPath(name string, strip int) (rest, prefix string, ok bool, err error) {
	clean := path.Clean(strings.TrimLeft(name, "/"))
	if !filepath.IsLocal(clean) {
		return "", "", false, fmt.Errorf("tar entry %q is outside the volume", name)
	}
	var parts []string
	if clean != "." {
		parts = strings.Split(clean, "/")
	}
	if len(parts) < strip {
		return "", "", false, nil
	}
	return path.Join(".", path.Join(parts[strip:]...)), path.Join(parts[:strip]...), true, nil
}

func untarEntry(root *os.Root, r io.Reader, hdr *tar.Header, name string, strip int) (volumeEntry, error) {
	e := volumeEntry{
		Path: name, Mode: uint32(hdr.Mode & 0o7777), UID: uint32(hdr.Uid), GID: uint32(hdr.Gid),
		Mtime: unix.NsecToTimespec(hdr.ModTime.UnixNano()),
	}
	for k, v := range hdr.PAXRecords {
		if attr, ok := strings.CutPrefix(k, "SCHILY.xattr."); ok {
			if e.Attrs == nil {
				e.Attrs = map[string]string{}
			}
			e.Attrs[attr] = v
		}
	}
	if name != "." {
		if err := root.MkdirAll(filepath.Dir(name), 0o755); err != nil {
			return e, err
		}
		// A later entry of the same name replaces an earlier one.
		info, err := root.Lstat(name)
		if err == nil && !(info.IsDir() && hdr.Typeflag == tar.TypeDir) {
			err = root.Remove(name)
		}
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return e, err
		}
	}
	device := unix.Mkdev(uint32(hdr.Devmajor), uint32(hdr.Devminor))
	switch hdr.Typeflag {
	case tar.TypeDir:
		e.Mode |= unix.S_IFDIR
		return e, root.MkdirAll(name, 0o700)
	case tar.TypeLink:
		target, _, ok, err := stripPath(hdr.Linkname, strip)
		if err == nil && !ok {
			err = fmt.Errorf("links to %q, which is not extracted", hdr.Linkname)
		}
		if err != nil {
			return e, err
		}
		return e, root.Link(target, name)
	case tar.TypeReg, tar.TypeGNUSparse:
		e.Mode |= unix.S_IFREG
		e.Size = hdr.Size
		if err := untarFile(root, r, name, hdr.Size); err != nil {
			return e, err
		}
	case tar.TypeSymlink:
		e.Mode |= unix.S_IFLNK
		if err := root.Symlink(hdr.Linkname, name); err != nil {
			return e, err
		}
	case tar.TypeChar, tar.TypeBlock, tar.TypeFifo:
		e.Mode |= map[byte]uint32{tar.TypeChar: unix.S_IFCHR, tar.TypeBlock: unix.S_IFBLK, tar.TypeFifo: unix.S_IFIFO}[hdr.Typeflag]
		if err := volumePath(root, name, func(p string) error { return unix.Mknod(p, e.kind()|0o600, int(device)) }); err != nil {
			return e, err
		}
	default:
		return e, fmt.Errorf("unsupported tar entry type %q", hdr.Typeflag)
	}
	return e, restoreVolumeMetadata(root, e)
}

func untarFile(root *os.Root, r io.Reader, name string, size int64) error {
	f, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	buf := make([]byte, min(volumeBlock, size))
	for offset := int64(0); offset < size; offset += volumeBlock {
		block := buf[:min(volumeBlock, size-offset)]
		if _, err := io.ReadFull(r, block); err != nil {
			return err
		}
		if err := writeSparse(f, block, offset); err != nil {
			return err
		}
	}
	if err := f.Truncate(size); err != nil {
		return err
	}
	return f.Close()
}
