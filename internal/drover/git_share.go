package drover

import (
	"io/fs"
	"log/slog"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	gitconfig "github.com/go-git/go-git/v5/config"
)

const stacksGroupName = "docker"

// stacksGroup returns the group that may edit the stacks checkout. Tests
// replace it.
var stacksGroup = func() (int, bool) {
	g, err := user.LookupGroup(stacksGroupName)
	if err != nil {
		return 0, false
	}
	gid, err := strconv.Atoi(g.Gid)
	return gid, err == nil
}

// share gives the stacks group the owner's access to the checkout, as Git's
// core.sharedRepository=group does, and sets that option so the Git CLI
// keeps new files shared. Failures are logged; they never fail the command.
func (r *stacksRepo) share() {
	gid, ok := stacksGroup()
	if !ok {
		return
	}
	if err := r.shareConfig(); err != nil {
		slog.Warn("git: share", "path", r.root, "err", err)
	}
	dirs := []string{r.root}
	if rel, err := filepath.Rel(r.root, r.gitDir); err != nil || rel == ".." || strings.HasPrefix(rel, "../") {
		dirs = append(dirs, r.gitDir)
	}
	for _, dir := range dirs {
		err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.Type()&fs.ModeSymlink != 0 {
				return err
			}
			return shareFile(p, gid)
		})
		if err != nil {
			slog.Warn("git: share", "path", dir, "err", err)
		}
	}
}

func shareFile(p string, gid int) error {
	info, err := os.Lstat(p)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	const bits = fs.ModePerm | fs.ModeSetuid | fs.ModeSetgid | fs.ModeSticky
	mode := info.Mode()
	want := mode&bits&^0o070 | mode&0o700>>3
	if mode.IsDir() {
		want |= fs.ModeSetgid
	}
	if st, ok := info.Sys().(*syscall.Stat_t); ok && int(st.Gid) != gid {
		if err := os.Lchown(p, -1, gid); err != nil {
			return err
		}
	} else if want == mode&bits {
		return nil
	}
	// Chown clears setuid and setgid, so chmod after any group change.
	return os.Chmod(p, want)
}

func (r *stacksRepo) shareConfig() error {
	cfg, err := r.ConfigScoped(gitconfig.LocalScope)
	if err != nil {
		return err
	}
	core := cfg.Raw.Section("core")
	if core.Option("sharedRepository") == "group" {
		return nil
	}
	core.SetOption("sharedRepository", "group")
	return r.SetConfig(cfg)
}
