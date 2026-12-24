package drover

import (
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestShareStacks(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git unavailable")
	}
	gid := os.Getgid()
	t.Cleanup(func() { stacksGroup = func() (int, bool) { return 0, false } })
	stacksGroup = func() (int, bool) { return gid, true }
	stacks := t.TempDir()
	gitOK(t, "init", "-q", stacks)
	private := fixtureFile(t, stacks, "a/private", "x")
	readOnly := fixtureFile(t, stacks, "readonly", "x")
	if err := os.Chmod(readOnly, 0400); err != nil {
		t.Fatal(err)
	}
	r, err := openStacks(stacks)
	if err != nil {
		t.Fatal(err)
	}
	r.close()
	for p, want := range map[string]fs.FileMode{
		private:               0660,
		readOnly:              0440,
		filepath.Dir(private): fs.ModeDir | fs.ModeSetgid | 0770,
		filepath.Join(stacks, ".git", "drover.lock"): 0660,
	} {
		info, err := os.Lstat(p)
		if err != nil || info.Mode() != want {
			t.Errorf("%s: %v %v, want %v", p, info.Mode(), err, want)
		}
	}
	out, err := exec.Command("git", "-C", stacks, "config", "core.sharedRepository").Output()
	if err != nil || strings.TrimSpace(string(out)) != "group" {
		t.Fatalf("sharedRepository = %q %v", out, err)
	}
}
