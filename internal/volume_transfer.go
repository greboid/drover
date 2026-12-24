package internal

import (
	"bufio"
	"crypto/sha256"
	"encoding/gob"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"

	"golang.org/x/sys/unix"
)

type VolumeOptions struct {
	// Live tolerates files vanishing during the copy. Verify only lists differences.
	Live, Verify bool
}

// VolumeRequest is a destination message. After the JSON handshake the source sends
// its manifest; the destination requests missing blocks by manifest index and
// finishes with a result.
type VolumeRequest struct {
	File              int
	Blocks            []int
	Done              bool
	Difference, Error string
}

// VolumeStream returns the gob stream that follows the JSON handshake read by dec from r.
func VolumeStream(dec *json.Decoder, r io.Reader) (*gob.Decoder, error) {
	in := bufio.NewReader(io.MultiReader(dec.Buffered(), r))
	b, err := in.ReadByte()
	if err != nil {
		return nil, err
	}
	if b != '\n' {
		return nil, errors.New("missing volume stream delimiter")
	}
	return gob.NewDecoder(in), nil
}

// SendVolume streams the volume at root to a receiver and returns the difference
// it reports.
func SendVolume(root *os.Root, live bool, dec *gob.Decoder, enc *gob.Encoder) (string, error) {
	entries, err := scanVolume(root, live)
	if err != nil {
		return "", err
	}
	if err := enc.Encode(entries); err != nil {
		return "", err
	}
	for {
		var req VolumeRequest
		if err := dec.Decode(&req); err != nil {
			return "", err
		}
		if req.Error != "" {
			return "", errors.New(req.Error)
		}
		if req.Done {
			return req.Difference, nil
		}
		if req.File < 0 || req.File >= len(entries) {
			return "", errors.New("invalid volume file request")
		}
		e := entries[req.File]
		if e.kind() != unix.S_IFREG || e.Hardlink != "" {
			return "", errors.New("invalid volume block source")
		}
		if err := sendVolumeBlocks(root, e, req.Blocks, live, enc); err != nil {
			return "", err
		}
	}
}

func sendVolumeBlocks(root *os.Root, e volumeEntry, blocks []int, live bool, enc *gob.Encoder) error {
	f, err := openVolumeFile(root, e.Path)
	if err != nil {
		if live && errors.Is(err, os.ErrNotExist) {
			return enc.Encode([]byte{})
		}
		return err
	}
	defer f.Close()
	buf := make([]byte, min(volumeBlock, e.Size))
	for _, i := range blocks {
		if i < 0 || i >= len(e.Blocks) {
			return errors.New("invalid volume block index")
		}
		offset := int64(i) * volumeBlock
		block := buf[:min(volumeBlock, e.Size-offset)]
		if _, err = f.ReadAt(block, offset); err != nil && !(live && errors.Is(err, io.EOF)) {
			return err
		}
		if err != nil || sha256.Sum256(block) != e.Blocks[i] {
			if live {
				return enc.Encode([]byte{})
			}
			return fmt.Errorf("source file %q changed during cold transfer", e.Path)
		}
		if err := enc.Encode(block); err != nil {
			return err
		}
	}
	return nil
}

func indexVolume(entries []volumeEntry) (map[string]volumeEntry, error) {
	index := make(map[string]volumeEntry, len(entries))
	for i, e := range entries {
		if !filepath.IsLocal(e.Path) || filepath.Clean(e.Path) != e.Path || (i == 0) != (e.Path == ".") {
			return nil, errors.New("invalid volume path")
		}
		if _, ok := index[e.Path]; ok {
			return nil, fmt.Errorf("duplicate volume entry %q", e.Path)
		}
		if (i == 0 && e.kind() != unix.S_IFDIR) || (i > 0 && index[filepath.Dir(e.Path)].kind() != unix.S_IFDIR) {
			return nil, fmt.Errorf("invalid parent for %q", e.Path)
		}
		if e.Hardlink != "" {
			first, ok := index[e.Hardlink]
			if !ok || first.Hardlink != "" || first.kind() != e.kind() || first.kind() == unix.S_IFDIR {
				return nil, fmt.Errorf("invalid hard link %q", e.Path)
			}
		}
		blocks := e.Size / volumeBlock
		if e.Size%volumeBlock != 0 {
			blocks++
		}
		if e.Size < 0 || int64(len(e.Blocks)) != blocks {
			return nil, fmt.Errorf("invalid block count for %q", e.Path)
		}
		index[e.Path] = e
	}
	if len(entries) == 0 {
		return nil, errors.New("empty volume manifest")
	}
	return index, nil
}

// ReceiveVolume updates the volume at root to match the manifest and blocks read
// from dec. With Verify it changes nothing and returns the first difference.
func ReceiveVolume(root *os.Root, p VolumeOptions, dec *gob.Decoder, enc *gob.Encoder) (string, error) {
	var source []volumeEntry
	if err := dec.Decode(&source); err != nil {
		return "", err
	}
	wanted, err := indexVolume(source)
	if err != nil {
		return "", err
	}
	dest, err := scanVolume(root, false)
	if err != nil {
		return "", err
	}
	have, err := indexVolume(dest)
	if err != nil {
		return "", err
	}
	for _, d := range slices.Backward(dest) {
		name := d.Path
		if _, ok := wanted[name]; !ok {
			if p.Verify {
				return fmt.Sprintf("%q", name), nil
			}
			if err := root.Remove(name); err != nil {
				return "", err
			}
		}
	}
	for i, e := range source {
		old, ok := have[e.Path]
		same := ok && e.equal(old)
		if p.Verify {
			if !same {
				return fmt.Sprintf("%q", e.Path), nil
			}
			continue
		}
		if e.Hardlink != "" {
			// Replacing the first name may have broken this link even if
			// both manifests originally recorded the same topology.
			a, err := root.Lstat(e.Hardlink)
			if err != nil {
				if p.Live && errors.Is(err, os.ErrNotExist) {
					continue
				}
				return "", err
			}
			b, err := root.Lstat(e.Path)
			same = err == nil && os.SameFile(a, b)
		}
		if same {
			continue
		}
		if err := applyVolumeEntry(root, i, e, old, p.Live, dec, enc); err != nil {
			return "", fmt.Errorf("%q: %w", e.Path, err)
		}
	}
	if !p.Verify {
		// Child changes alter directory timestamps. Restore parents last.
		for _, s := range slices.Backward(source) {
			if s.kind() == unix.S_IFDIR {
				if err := restoreVolumeMetadata(root, s); err != nil {
					return "", err
				}
			}
		}
	}
	return "", nil
}

func applyVolumeEntry(root *os.Root, index int, e, old volumeEntry, live bool, dec *gob.Decoder, enc *gob.Encoder) error {
	if e.kind() == unix.S_IFDIR && old.kind() == unix.S_IFDIR {
		return nil
	}
	if e.kind() == unix.S_IFREG && e.Hardlink == "" {
		return receiveVolumeFile(root, index, e, old, live, dec, enc)
	}
	if old.Path != "" {
		if err := root.Remove(e.Path); err != nil {
			return err
		}
	}
	if e.Hardlink != "" {
		return root.Link(e.Hardlink, e.Path)
	}
	var err error
	switch e.kind() {
	case unix.S_IFDIR:
		return root.Mkdir(e.Path, 0700)
	case unix.S_IFLNK:
		err = root.Symlink(e.Target, e.Path)
	case unix.S_IFCHR, unix.S_IFBLK, unix.S_IFIFO, unix.S_IFSOCK:
		err = volumePath(root, e.Path, func(p string) error { return unix.Mknod(p, e.kind()|0600, int(e.Device)) })
	default:
		return fmt.Errorf("unsupported file mode %o", e.Mode)
	}
	if err != nil {
		return err
	}
	return restoreVolumeMetadata(root, e)
}

func receiveVolumeFile(root *os.Root, index int, e, old volumeEntry, live bool, dec *gob.Decoder, enc *gob.Encoder) error {
	parent, err := root.Open(filepath.Dir(e.Path))
	if err != nil {
		return err
	}
	defer parent.Close()
	tmp, err := os.CreateTemp(fmt.Sprintf("/proc/self/fd/%d", parent.Fd()), ".drover-*")
	if err != nil {
		return err
	}
	defer tmp.Close()
	defer os.Remove(tmp.Name())
	var basis *os.File
	if len(old.Blocks) > 0 {
		basis, err = openVolumeFile(root, e.Path)
		if err != nil {
			return err
		}
		defer basis.Close()
	}
	var missing []int
	for i, digest := range e.Blocks {
		if digest != zeroVolumeBlock && (i >= len(old.Blocks) || old.Blocks[i] != digest) {
			missing = append(missing, i)
		}
	}
	if len(missing) > 0 {
		if err := enc.Encode(VolumeRequest{File: index, Blocks: missing}); err != nil {
			return err
		}
	}
	buf := make([]byte, min(volumeBlock, e.Size))
	for i, digest := range e.Blocks {
		offset := int64(i) * volumeBlock
		if digest == zeroVolumeBlock {
			continue
		}
		block := buf[:min(volumeBlock, e.Size-offset)]
		if i < len(old.Blocks) && old.Blocks[i] == digest {
			if _, err := basis.ReadAt(block, offset); err != nil {
				return err
			}
		} else {
			if err := dec.Decode(&block); err != nil {
				return err
			}
			if len(block) == 0 && live {
				return nil
			}
		}
		if int64(len(block)) != min(volumeBlock, e.Size-offset) || sha256.Sum256(block) != digest {
			return errors.New("volume block checksum mismatch")
		}
		if err := writeSparse(tmp, block, offset); err != nil {
			return err
		}
	}
	if err := tmp.Truncate(e.Size); err != nil {
		return err
	}
	name := filepath.Join(filepath.Dir(e.Path), filepath.Base(tmp.Name()))
	meta := e
	meta.Path = name
	if err := restoreVolumeMetadata(root, meta); err != nil {
		return err
	}
	if old.kind() == unix.S_IFDIR {
		if err := root.Remove(e.Path); err != nil {
			return err
		}
	}
	return root.Rename(name, e.Path)
}
