package drover

import (
	"encoding/json"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/transport/client"
	githttp "github.com/go-git/go-git/v5/plumbing/transport/http"

	"g5d.dev/drover/internal"
)

func fixtureFile(t *testing.T, root, name, contents string) string {
	t.Helper()
	p := filepath.Join(root, name)
	if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(contents), 0600); err != nil {
		t.Fatal(err)
	}
	return p
}

func checkFixtureFile(t *testing.T, root, name, expected string) {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(root, name))
	if err != nil || string(b) != expected {
		t.Fatalf("%s = %q, %v; want %q", name, b, err, expected)
	}
}

// Only the remote server and independent verification use the Git executable.
func TestStacksHTTPSWithoutGit(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("Git fixture unavailable")
	}
	root := t.TempDir()
	// Alpine packages the HTTP backend separately from git.
	httpBackend := filepath.Join(gitRun(t, root, "--exec-path"), "git-http-backend")
	if _, err := os.Stat(httpBackend); err != nil {
		t.Skip("git-http-backend unavailable")
	}
	t.Setenv("HOME", root)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_TOKEN", "test-token")
	remote := filepath.Join(root, "remote.git")
	seed := filepath.Join(root, "seed")
	gitRun(t, root, "init", "--bare", "-b", "main", remote)
	gitRun(t, remote, "config", "http.receivepack", "true")
	gitRun(t, root, "init", "-b", "main", seed)
	fixtureFile(t, seed, "compose.yaml", "base")
	gitRun(t, seed, "add", ".")
	gitOK(t, "-C", seed, "commit", "-m", "base")
	gitRun(t, seed, "push", remote, "main")
	fixturePath := os.Getenv("PATH")
	backend := &cgi.Handler{Path: httpBackend, Env: []string{"PATH=" + fixturePath, "GIT_PROJECT_ROOT=" + root, "GIT_HTTP_EXPORT_ALL=1", "HOME=" + root, "GIT_CONFIG_NOSYSTEM=1"}}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		want := ""
		if strings.Contains(r.URL.Path+r.URL.RawQuery, "git-receive-pack") {
			want = "token test-token"
		}
		if r.Header.Get("Authorization") != want {
			t.Error("unexpected Git authorization")
			http.Error(w, "invalid credentials", 403)
			return
		}
		backend.ServeHTTP(w, r)
	}))
	defer srv.Close()
	prior := client.Protocols["https"]
	client.InstallProtocol("https", githttp.NewClient(srv.Client()))
	defer client.InstallProtocol("https", prior)
	cfg := internal.DefaultConfig()
	cfg.Git.URL = srv.URL + "/remote.git"
	cfg.Git.Branch = "main"
	empty := t.TempDir()
	t.Setenv("PATH", empty)
	dir := t.TempDir()
	stacks := filepath.Join(dir, stacksName)
	if err := checkout(t.Context(), dir, cfg); err != nil {
		t.Fatal(err)
	}
	if err := checkout(t.Context(), dir, cfg); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", fixturePath)
	fixtureFile(t, stacks, "operator", "staged")
	gitRun(t, stacks, "add", "operator")
	fixtureFile(t, stacks, "operator", "worktree")
	t.Setenv("PATH", empty)
	secret := fixtureFile(t, stacks, "app/secret", "local")
	if err := commitFiles(t.Context(), stacks, "rekey", []string{secret}); err != nil {
		t.Fatal(err)
	}
	st := store{}
	if err := st.checkStacks(stacks); err != nil {
		t.Fatal(err)
	}
	st.state.Commit = st.commit
	t.Setenv("PATH", fixturePath)
	fixtureFile(t, seed, "app/compose.yaml", "remote")
	gitRun(t, seed, "add", ".")
	gitOK(t, "-C", seed, "commit", "-m", "advance")
	gitRun(t, seed, "push", remote, "main")
	other := gitRun(t, seed, "rev-parse", "HEAD")
	t.Setenv("PATH", empty)
	if err := pullStacks(t.Context(), stacks); err == nil {
		t.Fatal("periodic pull merged divergence")
	}
	if pending, err := pushStacks(t.Context(), cfg, dir, stacks); pending || err != nil {
		t.Fatal(pending, err)
	}
	if err := st.checkStacks(stacks); err != nil || st.commit == st.state.Commit {
		t.Fatal("ancestry", st.commit, err)
	}
	checkFixtureFile(t, stacks, "app/compose.yaml", "remote")
	checkFixtureFile(t, stacks, "operator", "worktree")
	t.Setenv("PATH", fixturePath)
	if parents := gitRun(t, remote, "log", "-1", "--format=%P", "main"); parents != st.state.Commit+" "+other {
		t.Fatal(parents)
	}
	if status := gitRun(t, stacks, "status", "--porcelain"); status != "AM operator" {
		t.Fatal(status)
	}
	if staged := gitRun(t, stacks, "show", ":operator"); staged != "staged" {
		t.Fatal(staged)
	}
	if files := gitRun(t, remote, "ls-tree", "-r", "--name-only", "main"); files != "app/compose.yaml\napp/secret\ncompose.yaml" {
		t.Fatal(files)
	}
	if gitRun(t, remote, "show", "main:app/secret") != "local" {
		t.Fatal("missing local content")
	}
	gitRun(t, seed, "fetch", remote, "main")
	gitRun(t, seed, "merge", "--ff-only", "FETCH_HEAD")
	fixtureFile(t, seed, "compose.yaml", "next")
	gitOK(t, "-C", seed, "commit", "-am", "next")
	gitRun(t, seed, "push", remote, "main")
	t.Setenv("PATH", empty)
	if err := pullStacks(t.Context(), stacks); err != nil {
		t.Fatal(err)
	}
	checkFixtureFile(t, stacks, "compose.yaml", "next")
}

func TestCheckoutUpdateRecovery(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("Git fixture unavailable")
	}
	dir := t.TempDir()
	gitRun(t, dir, "init", "-b", "main")
	for _, name := range []string{"a", "b"} {
		fixtureFile(t, dir, name, "before")
	}
	gitRun(t, dir, "add", ".")
	gitOK(t, "-C", dir, "commit", "-m", "base")
	base := gitRun(t, dir, "rev-parse", "HEAD")
	for _, name := range []string{"a", "b"} {
		fixtureFile(t, dir, name, "after")
	}
	gitOK(t, "-C", dir, "commit", "-am", "next")
	next := gitRun(t, dir, "rev-parse", "HEAD")
	gitRun(t, dir, "reset", "--hard", base)
	fixtureFile(t, dir, "operator", "staged")
	gitRun(t, dir, "add", "operator")
	fixtureFile(t, dir, "operator", "modified")
	u := checkoutUpdate{Branch: plumbing.NewBranchReferenceName("main"), Before: plumbing.NewHash(base), After: plumbing.NewHash(next), TempName: ".drover-update-test"}
	// An interruption left one path written, the old index and branch tip, and
	// both native Git locks. A user edited the second path before restart.
	meta := filepath.Join(dir, ".git")
	data, err := json.Marshal(u)
	if err != nil {
		t.Fatal(err)
	}
	fixtureFile(t, meta, updateJournal, string(data))
	source := fixtureFile(t, meta, "drover.lock", "")
	for _, name := range []string{"index.lock", "refs/heads/main.lock"} {
		if err := os.Link(source, filepath.Join(meta, name)); err != nil {
			t.Fatal(err)
		}
	}
	fixtureFile(t, dir, "a", "after")
	fixtureFile(t, dir, "b", "manual")
	if _, err := openStacks(dir); err == nil {
		t.Fatal("recovery overwrote an operator edit")
	}
	checkFixtureFile(t, dir, "b", "manual")
	fixtureFile(t, dir, "b", "before")
	r, err := openStacks(dir)
	if err != nil {
		t.Fatal(err)
	}
	r.close()
	checkFixtureFile(t, dir, "a", "after")
	checkFixtureFile(t, dir, "b", "after")
	if tip := gitRun(t, dir, "rev-parse", "HEAD"); tip != next {
		t.Fatal(tip)
	}
	if status := gitRun(t, dir, "status", "--porcelain"); status != "AM operator" {
		t.Fatal(status)
	}
	for _, name := range []string{updateJournal, "index.lock", "refs/heads/main.lock"} {
		if _, err := os.Stat(filepath.Join(meta, name)); !os.IsNotExist(err) {
			t.Fatalf("recovery left %s: %v", name, err)
		}
	}
	// A crash after moving HEAD only leaves journal cleanup. An edit made
	// afterwards must survive reopening.
	fixtureFile(t, meta, updateJournal, string(data))
	fixtureFile(t, dir, "a", "post-commit edit")
	r, err = openStacks(dir)
	if err != nil {
		t.Fatal(err)
	}
	r.close()
	checkFixtureFile(t, dir, "a", "post-commit edit")

}

func TestPullFileDirectoryReplacement(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("Git fixture unavailable")
	}
	origin := t.TempDir()
	gitRun(t, origin, "init", "-b", "main")
	fixtureFile(t, origin, "app", "old")
	gitRun(t, origin, "add", ".")
	gitOK(t, "-C", origin, "commit", "-m", "base")
	dir := t.TempDir()
	cfg := internal.DefaultConfig()
	cfg.Git.URL = origin
	if err := checkout(t.Context(), dir, cfg); err != nil {
		t.Fatal(err)
	}
	stacks := filepath.Join(dir, stacksName)
	gitRun(t, origin, "rm", "app")
	fixtureFile(t, origin, "app/manifest", "new")
	if err := os.Symlink("manifest", filepath.Join(origin, "app/current")); err != nil {
		t.Fatal(err)
	}
	gitRun(t, origin, "add", ".")
	gitOK(t, "-C", origin, "commit", "-m", "expand")
	if err := pullStacks(t.Context(), stacks); err != nil {
		t.Fatal(err)
	}
	checkFixtureFile(t, stacks, "app/manifest", "new")
	if target, err := os.Readlink(filepath.Join(stacks, "app/current")); err != nil || target != "manifest" {
		t.Fatalf("symlink target %q, error %v", target, err)
	}
	fixtureFile(t, stacks, "app/private", "keep")
	gitRun(t, origin, "rm", "-r", "app")
	fixtureFile(t, origin, "app", "replacement")
	gitRun(t, origin, "add", ".")
	gitOK(t, "-C", origin, "commit", "-m", "collapse")
	old := gitRun(t, stacks, "rev-parse", "HEAD")
	if err := pullStacks(t.Context(), stacks); err == nil {
		t.Fatal("overwrote untracked file")
	}
	checkFixtureFile(t, stacks, "app/private", "keep")
	if gitRun(t, stacks, "rev-parse", "HEAD") != old {
		t.Fatal("moved branch on collision")
	}
	if err := os.Remove(filepath.Join(stacks, "app/private")); err != nil {
		t.Fatal(err)
	}
	if err := pullStacks(t.Context(), stacks); err != nil {
		t.Fatal(err)
	}
	checkFixtureFile(t, stacks, "app", "replacement")
	if got := gitRun(t, stacks, "status", "--porcelain"); got != "" {
		t.Fatal(got)
	}
}

func TestMergeFileDirectoryConflict(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("Git fixture unavailable")
	}
	origin := t.TempDir()
	gitRun(t, origin, "init", "--bare", "-b", "main")
	seed := t.TempDir()
	gitRun(t, seed, "init", "-b", "main")
	gitOK(t, "-C", seed, "commit", "--allow-empty", "-m", "base")
	gitRun(t, seed, "push", origin, "main")
	dir := t.TempDir()
	cfg := internal.DefaultConfig()
	cfg.Git.URL = origin
	if err := checkout(t.Context(), dir, cfg); err != nil {
		t.Fatal(err)
	}
	stacks := filepath.Join(dir, stacksName)
	secret := fixtureFile(t, stacks, "app", "local")
	if err := commitFiles(t.Context(), stacks, "local", []string{secret}); err != nil {
		t.Fatal(err)
	}
	local := gitRun(t, stacks, "rev-parse", "HEAD")
	fixtureFile(t, seed, "app/config", "remote")
	gitRun(t, seed, "add", ".")
	gitOK(t, "-C", seed, "commit", "-m", "remote")
	gitRun(t, seed, "push", origin, "main")
	remote := gitRun(t, seed, "rev-parse", "HEAD")
	t.Setenv("GIT_TOKEN", "fixture")
	if pending, err := pushStacks(t.Context(), cfg, dir, stacks); !pending || err == nil || !strings.Contains(err.Error(), "file/directory conflict") {
		t.Fatal(pending, err)
	}
	if gitRun(t, stacks, "rev-parse", "HEAD") != local || gitRun(t, origin, "rev-parse", "main") != remote {
		t.Fatal("a branch moved")
	}
	checkFixtureFile(t, stacks, "app", "local")
}

func TestCommitWithoutHome(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("Git fixture unavailable")
	}
	origin := t.TempDir()
	gitRun(t, origin, "init", "--bare", "-b", "main")
	seed := t.TempDir()
	gitRun(t, seed, "init", "-b", "main")
	gitOK(t, "-C", seed, "commit", "--allow-empty", "-m", "base")
	gitRun(t, seed, "push", origin, "main")
	dir := t.TempDir()
	cfg := internal.DefaultConfig()
	cfg.Git.URL = origin
	if err := checkout(t.Context(), dir, cfg); err != nil {
		t.Fatal(err)
	}
	stacks := filepath.Join(dir, stacksName)
	secret := fixtureFile(t, stacks, "app/secret", "local")
	t.Setenv("HOME", "")
	if err := commitFiles(t.Context(), stacks, "rekey", []string{secret}); err != nil {
		t.Fatal(err)
	}
	if got := gitRun(t, stacks, "log", "-1", "--format=%ae"); got != "drover@"+localName() {
		t.Fatal(got)
	}
}

func TestPullCommand(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("Git fixture unavailable")
	}
	origin := t.TempDir()
	gitRun(t, origin, "init", "-b", "main")
	fixtureFile(t, origin, "README", "stacks")
	gitRun(t, origin, "add", ".")
	gitOK(t, "-C", origin, "commit", "-m", "base")
	dir := t.TempDir()
	cfg := internal.DefaultConfig()
	cfg.Git.URL = origin
	if err := checkout(t.Context(), dir, cfg); err != nil {
		t.Fatal(err)
	}
	fixtureFile(t, origin, "proxy/compose.yaml", "name: proxy\n"+strings.Replace(example, "mode: singleton", "mode: global", 1))
	gitRun(t, origin, "add", ".")
	gitOK(t, "-C", origin, "commit", "-m", "add proxy")
	db := database{}
	r := &recorder{}
	if err := cli([]string{"refresh"}, db, &store{dir: dir}, r); err != nil {
		t.Fatal(err)
	}
	if _, ok := db["proxy"]; !ok || !slices.Equal(r.calls, []string{"start:srv-a", "start:srv-b"}) {
		t.Fatalf("pull did not register and start proxy: %v", r.calls)
	}
}
