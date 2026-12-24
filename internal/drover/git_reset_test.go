package drover

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/go-git/go-git/v5/plumbing"

	"g5d.dev/drover/internal"
)

// resetFixture returns an origin with files a, b and c, and a state directory
// whose checkout is at its first commit.
func resetFixture(t *testing.T) (origin, dir, stacks string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("Git fixture unavailable")
	}
	origin, dir = t.TempDir(), t.TempDir()
	gitRun(t, origin, "init", "-b", "main")
	for _, name := range []string{"a", "b", "c"} {
		fixtureFile(t, origin, name, "base")
	}
	advance(t, origin, "base")
	cfg := internal.DefaultConfig()
	cfg.Git.URL = origin
	if err := checkout(t.Context(), dir, cfg); err != nil {
		t.Fatal(err)
	}
	return origin, dir, filepath.Join(dir, stacksName)
}

func advance(t *testing.T, repo, message string) {
	t.Helper()
	gitRun(t, repo, "add", ".")
	gitOK(t, "-C", repo, "commit", "-m", message)
}

func checkReset(t *testing.T, origin, stacks, status string) {
	t.Helper()
	if got, want := gitRun(t, stacks, "rev-parse", "HEAD"), gitRun(t, origin, "rev-parse", "HEAD"); got != want {
		t.Fatalf("HEAD %s, want %s", got, want)
	}
	if got := gitRun(t, stacks, "status", "--porcelain"); got != status {
		t.Fatalf("status %q, want %q", got, status)
	}
	gitRun(t, stacks, "fsck", "--strict")
	if err := pullStacks(t.Context(), stacks); err != nil {
		t.Fatal(err)
	}
}

func TestResetEditMatchingUpstream(t *testing.T) {
	origin, _, stacks := resetFixture(t)
	fixtureFile(t, origin, "a", "next")
	advance(t, origin, "next")
	fixtureFile(t, stacks, "a", "next")
	if err := pullStacks(t.Context(), stacks); err == nil {
		t.Fatal("pull was not blocked")
	}
	res, err := resetStacks(t.Context(), stacks, false)
	if err != nil || len(res.Files) != 0 || res.Saved != "" {
		t.Fatal(res, err)
	}
	checkReset(t, origin, stacks, "")
}

func TestResetDiscardsAndSaves(t *testing.T) {
	origin, _, stacks := resetFixture(t)
	fixtureFile(t, stacks, "c", "committed")
	advance(t, stacks, "local commit")
	local := gitRun(t, stacks, "rev-parse", "HEAD")
	fixtureFile(t, origin, "a", "next")
	fixtureFile(t, origin, "new", "upstream")
	advance(t, origin, "next")
	fixtureFile(t, stacks, "a", "edited")
	if err := os.Remove(filepath.Join(stacks, "b")); err != nil {
		t.Fatal(err)
	}
	fixtureFile(t, stacks, "new", "in the way")
	fixtureFile(t, stacks, "added", "staged")
	gitRun(t, stacks, "add", "added")
	fixtureFile(t, stacks, "notes", "untracked")
	fixtureFile(t, stacks, ".git/MERGE_HEAD", local)

	before := gitRun(t, stacks, "status", "--porcelain")
	dry, err := resetStacks(t.Context(), stacks, true)
	if err != nil {
		t.Fatal(err)
	}
	if got := gitRun(t, stacks, "status", "--porcelain"); got != before || gitRun(t, stacks, "rev-parse", "HEAD") != local {
		t.Fatalf("dry run changed the checkout: %q", got)
	}
	res, err := resetStacks(t.Context(), stacks, false)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"modified: a", "deleted: b", "untracked: new"}
	if !slices.Equal(res.Files, want) || !slices.Equal(dry.Files, want) || dry.Saved != "" {
		t.Fatal(res.Files, dry)
	}
	if len(res.Commits) != 1 || res.Commits[0] != (droppedCommit{local, "local commit"}) {
		t.Fatal(res.Commits)
	}
	checkFixtureFile(t, stacks, "a", "next")
	checkFixtureFile(t, stacks, "b", "base")
	checkFixtureFile(t, stacks, "c", "base")
	checkFixtureFile(t, stacks, "new", "upstream")
	checkFixtureFile(t, stacks, "added", "staged")
	checkFixtureFile(t, stacks, "notes", "untracked")
	for name, content := range map[string]string{"a": "edited", "c": "committed", "new": "in the way"} {
		if got := gitRun(t, stacks, "show", res.Saved+":"+name); got != content {
			t.Errorf("saved %s = %q", name, got)
		}
	}
	if got := gitRun(t, stacks, "ls-tree", "--name-only", res.Saved); got != "a\nc\nnew" {
		t.Errorf("saved files %q", got)
	}
	if got := gitRun(t, stacks, "rev-parse", res.Saved+"^"); got != local {
		t.Errorf("saved on %s", got)
	}
	checkReset(t, origin, stacks, "?? added\n?? notes")
}

func TestResetStagedVersion(t *testing.T) {
	origin, _, stacks := resetFixture(t)
	fixtureFile(t, stacks, "a", "staged")
	gitRun(t, stacks, "add", "a")
	fixtureFile(t, stacks, "a", "base")
	res, err := resetStacks(t.Context(), stacks, false)
	if err != nil || !slices.Equal(res.Files, []string{"staged: a"}) {
		t.Fatal(res, err)
	}
	if got := gitRun(t, stacks, "show", res.Saved+":a"); got != "staged" {
		t.Fatal(got)
	}
	checkReset(t, origin, stacks, "")
}

func TestResetInterruptedUpdate(t *testing.T) {
	origin, _, stacks := resetFixture(t)
	base := gitRun(t, stacks, "rev-parse", "HEAD")
	fixtureFile(t, origin, "a", "next")
	fixtureFile(t, origin, "b", "next")
	advance(t, origin, "next")
	gitRun(t, stacks, "fetch")
	u := checkoutUpdate{Branch: "refs/heads/main", Before: plumbing.NewHash(base), After: plumbing.NewHash(gitRun(t, origin, "rev-parse", "HEAD")), TempName: ".drover-update-test"}
	raw, err := json.Marshal(u)
	if err != nil {
		t.Fatal(err)
	}
	fixtureFile(t, stacks, ".git/"+updateJournal, string(raw))
	fixtureFile(t, stacks, "a", "next")
	fixtureFile(t, stacks, "b", "edited")
	if err := pullStacks(t.Context(), stacks); err == nil {
		t.Fatal("pull was not blocked")
	}
	if res, err := resetStacks(t.Context(), stacks, false); err != nil || !slices.Equal(res.Files, []string{"modified: b"}) {
		t.Fatal(res, err)
	}
	checkReset(t, origin, stacks, "")
}

func TestResetFileDirectoryReplacement(t *testing.T) {
	origin, _, stacks := resetFixture(t)
	gitRun(t, origin, "rm", "a")
	fixtureFile(t, origin, "a/file", "next")
	advance(t, origin, "expand")
	fixtureFile(t, stacks, "a", "edited")
	if _, err := resetStacks(t.Context(), stacks, false); err != nil {
		t.Fatal(err)
	}
	checkFixtureFile(t, stacks, "a/file", "next")
	checkReset(t, origin, stacks, "")

	gitRun(t, origin, "rm", "-r", "a")
	fixtureFile(t, origin, "a", "file again")
	advance(t, origin, "collapse")
	fixtureFile(t, stacks, "a/private", "keep")
	old := gitRun(t, stacks, "rev-parse", "HEAD")
	if _, err := resetStacks(t.Context(), stacks, false); err == nil || !strings.Contains(err.Error(), "a/private") {
		t.Fatal(err)
	}
	checkFixtureFile(t, stacks, "a/private", "keep")
	checkFixtureFile(t, stacks, "a/file", "next")
	if gitRun(t, stacks, "rev-parse", "HEAD") != old {
		t.Fatal("moved the branch on a collision")
	}
}

// Registering an unpushed commit must not stop refreshes once it is discarded.
func TestResetRegisteredCommit(t *testing.T) {
	_, _, stacks := resetFixture(t)
	fixtureFile(t, stacks, "c", "local")
	advance(t, stacks, "local")
	dropped := gitRun(t, stacks, "rev-parse", "HEAD")
	st := &store{dir: t.TempDir()}
	st.state.Commit = dropped
	res, err := resetStacks(t.Context(), stacks, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.checkStacks(stacks); err != nil {
		// The local object still exists here but is no ancestor of HEAD.
		st.commit = ""
	} else {
		t.Fatal("discarded commit still accepted")
	}
	if err := st.forgetCommits(res, database{}); err != nil {
		t.Fatal(err)
	}
	if err := st.checkStacks(stacks); err != nil {
		t.Fatal(err)
	}
	if saved, err := readState(st.dir); err != nil || saved.Commit != res.After {
		t.Fatal(saved.Commit, err)
	}
}

func TestResetCheckoutCommand(t *testing.T) {
	origin, dir, stacks := resetFixture(t)
	t.Setenv("DROVER_STATE_DIR", dir)
	fixtureFile(t, origin, "proxy/compose.yaml", "name: proxy\n"+strings.Replace(example, "mode: singleton", "mode: global", 1))
	advance(t, origin, "add proxy")
	fixtureFile(t, stacks, "proxy/compose.yaml", "edited")
	run := func(args ...string) (database, error) {
		db := database{}
		return db, cli(append([]string{"node", localName(), "reset-checkout"}, args...), db, &store{dir: dir}, &recorder{})
	}
	if _, err := run("extra"); err == nil {
		t.Fatal("accepted an argument")
	}
	if _, err := run("--dry-run"); err != nil {
		t.Fatal(err)
	}
	checkFixtureFile(t, stacks, "proxy/compose.yaml", "edited")
	db, err := run()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := db["proxy"]; !ok {
		t.Fatal("reset did not refresh")
	}
	checkReset(t, origin, stacks, "")
}
