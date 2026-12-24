package internal

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/gob"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
)

type transferCounter struct {
	io.Writer
	bytes int
}

func (c *transferCounter) Write(p []byte) (int, error) {
	n, err := c.Writer.Write(p)
	c.bytes += n
	return n, err
}

// Count the entire source stream including manifest and framing.
func testVolumeStream(t *testing.T, src, dst *os.Root, p VolumeOptions) (int, string) {
	t.Helper()
	a, b := net.Pipe()
	defer a.Close()
	done := make(chan error, 1)
	go func() {
		defer b.Close()
		out := gob.NewEncoder(b)
		diff, err := ReceiveVolume(dst, p, gob.NewDecoder(b), out)
		if err == nil {
			err = out.Encode(VolumeRequest{Done: true, Difference: diff})
		}
		done <- err
	}()
	counter := &transferCounter{Writer: a}
	diff, err := SendVolume(src, p.Live, gob.NewDecoder(a), gob.NewEncoder(counter))
	a.Close()
	if e := <-done; e != nil {
		t.Fatal(e)
	}
	if err != nil {
		t.Fatal(err)
	}
	return counter.bytes, diff
}

func TestIncrementalVolumeBlocks(t *testing.T) {
	src, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	dst, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer dst.Close()
	data := bytes.Repeat([]byte("a"), 4*volumeBlock)
	clear(data[2*volumeBlock : 3*volumeBlock])
	if err := src.WriteFile("database", data, 0640); err != nil {
		t.Fatal(err)
	}
	if err := src.Link("database", "second"); err != nil {
		t.Fatal(err)
	}
	if err := src.Symlink("/outside", "symbolic"); err != nil {
		t.Fatal(err)
	}
	initial, _ := testVolumeStream(t, src, dst, VolumeOptions{Live: true})
	if initial < 3*volumeBlock || initial >= 4*volumeBlock {
		t.Fatalf("initial transfer %d bytes", initial)
	}
	change := volumeBlock + 5
	data[change] = 'b'
	if err := src.WriteFile("database", data, 0640); err != nil {
		t.Fatal(err)
	}
	if _, diff := testVolumeStream(t, src, dst, VolumeOptions{Verify: true}); diff == "" {
		t.Fatal("verify missed edit")
	}
	if got, err := dst.ReadFile("database"); err != nil || got[change] != 'a' {
		t.Fatal("verification wrote file", err)
	}
	sent, _ := testVolumeStream(t, src, dst, VolumeOptions{})
	if sent < volumeBlock || sent > volumeBlock+8192 {
		t.Fatalf("one changed block sent %d bytes", sent)
	}
	if got, err := dst.ReadFile("second"); err != nil || !bytes.Equal(got, data) {
		t.Fatal("hard link contents", err)
	}
	first, err := dst.Stat("database")
	if err != nil {
		t.Fatal(err)
	}
	second, err := dst.Stat("second")
	if err != nil || !os.SameFile(first, second) {
		t.Fatal("hard link lost", err)
	}
	if first.Sys().(*syscall.Stat_t).Blocks*512 >= first.Size() {
		t.Fatal("lost sparse region")
	}
	if target, err := dst.Readlink("symbolic"); err != nil || target != "/outside" {
		t.Fatal("symlink", target, err)
	}
	if sent, _ := testVolumeStream(t, src, dst, VolumeOptions{}); sent > 8192 {
		t.Fatalf("unchanged retry sent %d bytes", sent)
	}
	if _, diff := testVolumeStream(t, src, dst, VolumeOptions{Verify: true}); diff != "" {
		t.Fatal(diff)
	}
}

func TestVolumeXattrs(t *testing.T) {
	src, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	dst, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer dst.Close()
	const key = "user.drover.test"
	name := "file\xff"
	if err := src.WriteFile(name, nil, 0600); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(src.Name(), name)
	value := []byte{0xff, 0, 1}
	if err := unix.Setxattr(path, key, value, 0); errors.Is(err, unix.ENOTSUP) {
		t.Skip(err)
	} else if err != nil {
		t.Fatal(err)
	}
	testVolumeStream(t, src, dst, VolumeOptions{})
	buf := make([]byte, 20)
	target := filepath.Join(dst.Name(), name)
	n, err := unix.Getxattr(target, key, buf)
	if err != nil || !bytes.Equal(buf[:n], value) {
		t.Fatal("xattr", err)
	}
	if err := unix.Removexattr(path, key); err != nil {
		t.Fatal(err)
	}
	testVolumeStream(t, src, dst, VolumeOptions{})
	if _, err := unix.Getxattr(target, key, buf); !errors.Is(err, unix.ENODATA) {
		t.Fatal("stale xattr", err)
	}
}

func TestVolumeManifestPaths(t *testing.T) {
	root := volumeEntry{Path: ".", Mode: unix.S_IFDIR}
	for _, entries := range [][]volumeEntry{
		{root, {Path: "../escape"}}, {root, {Path: "/absolute"}}, {root, {Path: "a/../b"}},
		{root, {Path: "link", Mode: unix.S_IFLNK}, {Path: "link/file", Mode: unix.S_IFREG}},
		{root, {Path: "hard", Mode: unix.S_IFREG, Hardlink: "../outside"}},
	} {
		if _, err := indexVolume(entries); err == nil {
			t.Fatal("accepted", entries)
		}
	}
}

func TestInterruptedVolumeFile(t *testing.T) {
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if err := root.WriteFile("existing", []byte("original"), 0600); err != nil {
		t.Fatal(err)
	}
	entries, err := scanVolume(root, false)
	if err != nil {
		t.Fatal(err)
	}
	entry := entries[1]
	entry.Blocks = append(entry.Blocks[:0:0], sha256.Sum256([]byte("modified")))
	entry.Size = 8
	// The sender disconnects after the receiver requests the changed block.
	err = receiveVolumeFile(root, 1, entry, entries[1], false, gob.NewDecoder(bytes.NewReader(nil)), gob.NewEncoder(io.Discard))
	if !errors.Is(err, io.EOF) {
		t.Fatal(err)
	}
	if got, err := root.ReadFile("existing"); err != nil || string(got) != "original" {
		t.Fatal("lost original", err)
	}
	names, err := os.ReadDir(root.Name())
	if err != nil || len(names) != 1 {
		t.Fatal("left temporary file", err)
	}
}

func TestVolumePOSIXACL(t *testing.T) {
	src, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	dst, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer dst.Close()
	if err := src.WriteFile("data", nil, 0600); err != nil {
		t.Fatal(err)
	}
	// Linux POSIX ACL xattr version 2 with an explicit named-user entry.
	acl := binary.LittleEndian.AppendUint32(nil, 2)
	for _, entry := range []struct {
		tag, perm uint16
		id        uint32
	}{
		{1, 6, ^uint32(0)}, {2, 4, 12345}, {4, 0, ^uint32(0)}, {16, 4, ^uint32(0)}, {32, 0, ^uint32(0)},
	} {
		acl = binary.LittleEndian.AppendUint16(acl, entry.tag)
		acl = binary.LittleEndian.AppendUint16(acl, entry.perm)
		acl = binary.LittleEndian.AppendUint32(acl, entry.id)
	}
	key := "system.posix_acl_access"
	if err := unix.Setxattr(filepath.Join(src.Name(), "data"), key, acl, 0); errors.Is(err, unix.ENOTSUP) {
		t.Skip(err)
	} else if err != nil {
		t.Fatal(err)
	}
	testVolumeStream(t, src, dst, VolumeOptions{})
	buf := make([]byte, len(acl))
	n, err := unix.Getxattr(filepath.Join(dst.Name(), "data"), key, buf)
	if err != nil || !bytes.Equal(buf[:n], acl) {
		t.Fatal("ACL mismatch", err)
	}
	if _, diff := testVolumeStream(t, src, dst, VolumeOptions{Verify: true}); diff != "" {
		t.Fatal(diff)
	}
}
