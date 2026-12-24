package internal

import (
	"archive/tar"
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func untarTo(t *testing.T, raw []byte, strip int) (string, UntarStats, error) {
	t.Helper()
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	stats, err := UntarVolume(root, bytes.NewReader(raw), strip)
	return dir, stats, err
}

func TestUntarVolumeRoundTrip(t *testing.T) {
	src := t.TempDir()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	big := make([]byte, 2*volumeBlock+5)
	big[volumeBlock+1] = 1
	past := time.Unix(1_000_000_000, 5000)
	must(os.MkdirAll(filepath.Join(src, "sub"), 0o700))
	must(os.WriteFile(filepath.Join(src, "sub", "a.txt"), []byte("hello"), 0o640))
	must(os.Link(filepath.Join(src, "sub", "a.txt"), filepath.Join(src, "b.txt")))
	must(os.Symlink("../outside", filepath.Join(src, "link")))
	must(os.WriteFile(filepath.Join(src, "big"), big, 0o600))
	must(os.WriteFile(filepath.Join(src, "empty"), nil, 0o400))
	must(unix.Mkfifo(filepath.Join(src, "fifo"), 0o600))
	must(os.Chmod(filepath.Join(src, "sub"), 0o550|os.ModeSetgid))
	t.Cleanup(func() { os.Chmod(filepath.Join(src, "sub"), 0o700) })
	must(os.Chtimes(filepath.Join(src, "sub"), past, past))
	xattr := unix.Setxattr(filepath.Join(src, "b.txt"), "user.test", []byte("v"), 0) == nil
	root, err := os.OpenRoot(src)
	must(err)
	defer root.Close()
	var buf, again bytes.Buffer
	must(TarVolume(root, false, &buf))
	raw := buf.Bytes()

	dir, stats, err := untarTo(t, raw, 0)
	must(err)
	t.Cleanup(func() { os.Chmod(filepath.Join(dir, "sub"), 0o700) })
	if stats.Entries != 8 || stats.Bytes != int64(len(big)+5) {
		t.Errorf("stats %+v", stats)
	}
	out, err := os.OpenRoot(dir)
	must(err)
	defer out.Close()
	must(TarVolume(out, false, &again))
	if !bytes.Equal(raw, again.Bytes()) {
		t.Error("the extracted volume differs from the original")
	}
	if xattr {
		if n, err := unix.Getxattr(filepath.Join(dir, "sub", "a.txt"), "user.test", nil); err != nil || n != 1 {
			t.Errorf("xattr: %d %v", n, err)
		}
	}

	for _, cut := range []int{0, 100, len(raw) / 2, len(raw) - 1024, len(raw) - 512} {
		if _, _, err := untarTo(t, raw[:cut], 0); err == nil {
			t.Errorf("accepted %d of %d bytes", cut, len(raw))
		}
	}
}

func tarOf(t *testing.T, headers ...tar.Header) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, h := range headers {
		h.Uid, h.Gid = os.Getuid(), os.Getgid()
		if h.Mode == 0 {
			h.Mode = 0o700
		}
		body := ""
		if h.Typeflag == tar.TypeReg {
			body = "body"
			h.Size = int64(len(body))
		}
		if err := tw.WriteHeader(&h); err != nil {
			t.Fatal(err)
		}
		tw.Write([]byte(body))
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestUntarVolumeStrip(t *testing.T) {
	raw := tarOf(t,
		tar.Header{Name: "top", Typeflag: tar.TypeReg},
		tar.Header{Name: "/data/", Typeflag: tar.TypeDir, Mode: 0o711},
		tar.Header{Name: "/data/x/y", Typeflag: tar.TypeReg},
		tar.Header{Name: "/data/z", Linkname: "/data/x/y", Typeflag: tar.TypeLink},
		tar.Header{Name: "/data/x/y2", Typeflag: tar.TypeReg},
	)
	dir, stats, err := untarTo(t, raw, 1)
	if err != nil || stats.Entries != 4 {
		t.Fatal(stats, err)
	}
	for _, f := range []string{"x/y", "z", "x/y2"} {
		if b, err := os.ReadFile(filepath.Join(dir, f)); err != nil || string(b) != "body" {
			t.Errorf("%s: %q %v", f, b, err)
		}
	}
	if info, err := os.Stat(dir); err != nil || info.Mode().Perm() != 0o711 {
		t.Errorf("root: %v %v", info.Mode(), err)
	}
	if _, err := os.Stat(filepath.Join(dir, "top")); err == nil {
		t.Error("kept an entry above the stripped directory")
	}
	two := tarOf(t, tar.Header{Name: "config/", Typeflag: tar.TypeDir}, tar.Header{Name: "data/", Typeflag: tar.TypeDir})
	if _, _, err := untarTo(t, two, 1); err == nil || !strings.Contains(err.Error(), "would merge") {
		t.Errorf("merged two directories: %v", err)
	}
	if _, _, err := untarTo(t, raw, 4); err == nil {
		t.Error("accepted a tar with nothing left")
	}
}

func TestUntarVolumeRefuses(t *testing.T) {
	for name, tc := range map[string]struct {
		headers []tar.Header
		err     string
	}{
		"parent":       {[]tar.Header{{Name: "../x", Typeflag: tar.TypeReg}}, "outside the volume"},
		"through link": {[]tar.Header{{Name: "l", Linkname: "/tmp", Typeflag: tar.TypeSymlink}, {Name: "l/x", Typeflag: tar.TypeReg}}, "l/x"},
		"link target":  {[]tar.Header{{Name: "x", Linkname: "../../etc/passwd", Typeflag: tar.TypeLink}}, "outside the volume"},
		"unknown":      {[]tar.Header{{Name: "x", Typeflag: 'Z'}}, "unsupported"},
		"empty":        {nil, "nothing"},
	} {
		if _, _, err := untarTo(t, tarOf(t, tc.headers...), 0); err == nil || !strings.Contains(err.Error(), tc.err) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestUntarVolumeDuplicates(t *testing.T) {
	dir, _, err := untarTo(t, tarOf(t,
		tar.Header{Name: "x", Linkname: "/etc/passwd", Typeflag: tar.TypeSymlink},
		tar.Header{Name: "x", Typeflag: tar.TypeReg},
	), 0)
	if err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "x")); err != nil || string(b) != "body" {
		t.Fatalf("%q %v", b, err)
	}
}
