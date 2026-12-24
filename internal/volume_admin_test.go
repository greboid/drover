package internal

import (
	"os"
	"path/filepath"
	"testing"
)

func TestVolumeAdmin(t *testing.T) {
	dir := t.TempDir()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(os.MkdirAll(filepath.Join(dir, "sub", "deep"), 0o700))
	must(os.WriteFile(filepath.Join(dir, "sub", "f"), nil, 0o600))
	outside := filepath.Join(t.TempDir(), "outside")
	must(os.WriteFile(outside, nil, 0o600))
	must(os.Symlink(outside, filepath.Join(dir, "link")))
	root, err := os.OpenRoot(dir)
	must(err)
	defer root.Close()

	must(ChmodVolume(root, 0o2750))
	for _, name := range []string{".", "sub", "sub/deep", "sub/f"} {
		info, err := os.Lstat(filepath.Join(dir, name))
		must(err)
		if info.Mode().Perm() != 0o750 || info.Mode()&os.ModeSetgid == 0 {
			t.Errorf("%s: mode %v", name, info.Mode())
		}
	}
	if info, _ := os.Stat(outside); info.Mode().Perm() != 0o600 {
		t.Fatal("followed a symlink out of the volume")
	}
	must(ChownVolume(root, os.Getuid(), -1))

	must(ClearVolume(root))
	entries, err := os.ReadDir(dir)
	must(err)
	if len(entries) != 0 {
		t.Fatalf("left %v", entries)
	}
	if _, err := os.Stat(outside); err != nil {
		t.Fatal("removed a symlink target", err)
	}
}
