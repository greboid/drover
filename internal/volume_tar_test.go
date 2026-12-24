package internal

import (
	"archive/tar"
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"golang.org/x/sys/unix"
)

func TestTarVolume(t *testing.T) {
	dir := t.TempDir()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(os.MkdirAll(filepath.Join(dir, "sub"), 0o750))
	must(os.WriteFile(filepath.Join(dir, "sub", "a.txt"), []byte("hello"), 0o640))
	must(os.Link(filepath.Join(dir, "sub", "a.txt"), filepath.Join(dir, "b.txt")))
	must(os.Symlink("sub/a.txt", filepath.Join(dir, "link")))
	xattr := unix.Setxattr(filepath.Join(dir, "b.txt"), "user.test", []byte("v"), 0) == nil
	root, err := os.OpenRoot(dir)
	must(err)
	defer root.Close()
	var buf bytes.Buffer
	must(TarVolume(root, false, &buf))

	type entry struct {
		name, link, body string
		kind             byte
	}
	var got []entry
	attrs := map[string]string{}
	tr := tar.NewReader(&buf)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		must(err)
		body, err := io.ReadAll(tr)
		must(err)
		if h.Uid != os.Getuid() || h.Uname != "" {
			t.Errorf("%s: owner %d %q", h.Name, h.Uid, h.Uname)
		}
		got = append(got, entry{h.Name, h.Linkname, string(body), h.Typeflag})
		for k, v := range h.PAXRecords {
			attrs[h.Name+" "+k] = v
		}
	}
	// b.txt sorts before sub, so it holds the data and sub/a.txt links to it.
	want := []entry{
		{"./", "", "", tar.TypeDir},
		{"b.txt", "", "hello", tar.TypeReg},
		{"link", "sub/a.txt", "", tar.TypeSymlink},
		{"sub/", "", "", tar.TypeDir},
		{"sub/a.txt", "b.txt", "", tar.TypeLink},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("entries %+v", got)
	}
	if xattr && attrs["b.txt SCHILY.xattr.user.test"] != "v" {
		t.Fatalf("attrs %v", attrs)
	}
}
