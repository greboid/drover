package drover

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestPublishFile(t *testing.T) {
	t.Setenv("DROVER_LOCAL_NODE", "n1")
	root := t.TempDir()
	if err := os.Chmod(root, 0700); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(root, "stack's files", "config.yml")
	raw := []byte("# keep comments and formatting\r\n" + example)
	install := func(dry bool) error { return publish("n1", raw, file, sha256Hex(raw), !dry, "host file") }
	if err := install(true); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Dir(file)); !os.IsNotExist(err) {
		t.Fatal("dry run created directory")
	}
	for range 2 {
		if err := install(false); err != nil {
			t.Fatal(err)
		}
	}
	data, err := os.ReadFile(file)
	if err != nil || string(data) != string(raw) {
		t.Fatal("published file differs", err)
	}
	info, err := os.Stat(file)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatal("unexpected installed permissions", err)
	}
	if err := os.WriteFile(file, []byte("local edits"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, dry := range []bool{true, false} {
		if err := install(dry); err == nil || !strings.Contains(err.Error(), "existing host file differs") {
			t.Fatal("expected a content conflict", err)
		}
	}
	data, err = os.ReadFile(file)
	if err != nil || string(data) != "local edits" {
		t.Fatal("overwrote local edits", err)
	}
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(file+".missing", file); err != nil {
		t.Fatal(err)
	}
	if err := install(false); err == nil {
		t.Fatal("accepted dangling symlink")
	}
}

func TestMoveNeedsRegisteredRevision(t *testing.T) {
	s := registered()
	s.File = nil
	r := &recorder{}
	if err := cli([]string{"move", "git", "b"}, database{"git": s}, &store{dir: t.TempDir()}, r); err == nil || len(r.calls) != 0 {
		t.Fatal("started move without a registered revision", r.calls, err)
	}
}

func TestPublishInheritsDestinationPermissions(t *testing.T) {
	t.Setenv("DROVER_LOCAL_NODE", "n1")
	root := t.TempDir()
	if err := os.Chmod(root, 0770|os.ModeSetgid); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(root, "stacks", "todo", "config.yml")
	install := func() error {
		return publish("n1", []byte(example), file, sha256Hex([]byte(example)), true, "host file")
	}
	if err := install(); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{filepath.Join(root, "stacks"), filepath.Dir(file)} {
		info, err := os.Stat(dir)
		if err != nil {
			t.Fatal(err)
		}
		if got := info.Mode() & (os.ModePerm | os.ModeSetgid); got != 0770|os.ModeSetgid {
			t.Fatalf("directory %s: mode %v", dir, got)
		}
	}
	info, err := os.Stat(file)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0660 {
		t.Fatalf("published file mode %v", info.Mode())
	}
	if err := os.Chmod(file, 0640); err != nil {
		t.Fatal(err)
	}
	if err := install(); err != nil {
		t.Fatal(err)
	}
	info, err = os.Stat(file)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0640 {
		t.Fatalf("retry changed existing permissions to %v", info.Mode())
	}
}

// Without setgid, normal creation uses the process group, even under a
// differently owned directory.
func TestPublishInheritsOwnership(t *testing.T) {
	base := t.TempDir()
	if err := os.Chmod(base, 0700); err != nil {
		t.Fatal(err)
	}
	_, uid, gid, err := fileAttrs(base)
	if err != nil {
		t.Fatal(err)
	}
	// Record the ownership operations as the test sandbox may only map one UID/GID.
	var chowns []string
	previous := fileChown
	fileChown = func(f *os.File, u, g int) error {
		info, err := f.Stat()
		if err != nil || u != uid || g != gid {
			return fmt.Errorf("chown %d:%d: %v", u, g, err)
		}
		chowns = append(chowns, map[bool]string{true: "dir", false: "file"}[info.IsDir()])
		return nil
	}
	t.Cleanup(func() { fileChown = previous })
	t.Setenv("DROVER_LOCAL_NODE", "b")
	file := filepath.Join(base, "git", "config.yml")
	if err := publish("b", []byte(example), file, sha256Hex([]byte(example)), true, "host file"); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(chowns, []string{"dir", "file"}) {
		t.Fatalf("ownership operations: %q", chowns)
	}
}

func TestStackCheck(t *testing.T) {
	dir := t.TempDir()
	n := nodeCtx{ctx: t.Context(), dir: dir}
	file := filepath.Join(dir, stacksName, "git", "compose.yml")
	if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(example), 0600); err != nil {
		t.Fatal(err)
	}
	hash, err := stackHash(file)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := opStackCheck(n, stackParams{File: file, Hash: hash}); err != nil {
		t.Fatal(err)
	}
	for _, p := range []stackParams{
		{File: filepath.Join(dir, "elsewhere", "compose.yml"), Hash: hash},
		{File: filepath.Join(dir, stacksName, "..", "compose.yml"), Hash: hash},
		{File: file},
	} {
		if _, err := opStackCheck(n, p); err == nil || !strings.Contains(err.Error(), "invalid Compose file") {
			t.Fatal("accepted", p, err)
		}
	}
	// .env is part of the revision; without a checkout the pull fails.
	if err := os.WriteFile(filepath.Join(filepath.Dir(file), ".env"), []byte("TAG=1\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := opStackCheck(n, stackParams{File: file, Hash: hash}); err == nil || !strings.Contains(err.Error(), "pull stacks") {
		t.Fatal("accepted a different revision", err)
	}
}
