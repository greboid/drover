package drover

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/fsnotify/fsnotify"

	"g5d.dev/drover/internal"
)

func gitOK(t *testing.T, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v: %s", args, err, b)
	}
}

func TestCheckout(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git unavailable")
	}
	src := t.TempDir()
	gitOK(t, "init", "-q", "-b", "main", src)
	gitOK(t, "-C", src, "commit", "-q", "--allow-empty", "-m", "init")
	dir := t.TempDir()
	var cfg internal.Config
	if err := checkout(t.Context(), dir, cfg); err == nil {
		t.Fatal("missing stacks without url accepted")
	}
	cfg.Git.URL = src
	cfg.Git.Branch = "main"
	if err := checkout(t.Context(), dir, cfg); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, stacksName, ".git")); err != nil {
		t.Fatal("stacks not cloned")
	}
	if _, err := os.Stat(filepath.Join(dir, ".stacks-clone")); err == nil {
		t.Fatal("temporary clone left behind")
	}
	if err := checkout(t.Context(), dir, cfg); err != nil {
		t.Fatalf("existing matching checkout rejected: %v", err)
	}
	cfg.Git.URL = t.TempDir()
	if err := checkout(t.Context(), dir, cfg); err == nil || !strings.Contains(err.Error(), "origin") {
		t.Fatalf("mismatched origin accepted: %v", err)
	}
}

func shortTempDir(t *testing.T) string {
	// Unix socket paths are limited to about 108 bytes.
	dir, err := os.MkdirTemp("", "drover")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return dir
}

func forward(t *testing.T, sock string, args []string, w io.Writer) error {
	t.Helper()
	c, err := dialLocal(sock)
	if err != nil {
		return err
	}
	defer c.Close()
	return exchange(c, c, args, w)
}

func TestDaemonForward(t *testing.T) {
	t.Setenv("DROVER_LOCAL_NODE", "a")
	dir := shortTempDir(t)
	if err := (&store{dir: dir}).save(database{"git": registered()}); err != nil {
		t.Fatal(err)
	}
	r := &recorder{}
	d := newDaemon(dir, r, nil)
	gid := os.Getgid()
	stacksGroup = func() (int, bool) { return gid, true }
	t.Cleanup(func() { stacksGroup = func() (int, bool) { return 0, false } })
	sock := filepath.Join(dir, socketName)
	l, err := listenControl(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	for path, want := range map[string]os.FileMode{dir: 0o750, sock: 0o660} {
		if info, err := os.Stat(path); err != nil || info.Mode().Perm() != want {
			t.Fatalf("%s mode %v, want %v: %v", path, info.Mode().Perm(), want, err)
		}
	}
	go d.serve(l)

	var buf bytes.Buffer
	if err := forward(t, sock, []string{"status"}, &buf); err != nil || buf.String() != registeredStatus {
		t.Fatalf("status %q: %v", buf.String(), err)
	}
	if err := forward(t, sock, []string{"stack", "git", "apply"}, &buf); err != nil || !slices.Equal(r.calls, []string{"start:a"}) {
		t.Fatalf("apply %v: %v", r.calls, err)
	}
	// A local client is this node, whatever name its environment gives.
	t.Setenv("DROVER_LOCAL_NODE", "other")
	if err := forward(t, sock, []string{"update"}, &buf); err != nil || !slices.Equal(r.calls, []string{"start:a", "pull:a", "start:a"}) {
		t.Fatalf("local update %v: %v", r.calls, err)
	}
	if err := forward(t, sock, []string{"move", "git", "c"}, &buf); err == nil || !strings.Contains(err.Error(), "ineligible") {
		t.Fatalf("expected daemon error, got %v", err)
	}
	if err := forward(t, sock, []string{"daemon"}, &buf); err == nil {
		t.Fatal("nested daemon accepted")
	}
	if output != os.Stdout {
		t.Fatal("output writer not restored")
	}
	if err := forward(t, filepath.Join(dir, "missing.sock"), []string{"status"}, &buf); !errors.Is(err, errNoDaemon) {
		t.Fatalf("expected errNoDaemon, got %v", err)
	}
	l.Close()
	if err := forward(t, sock, []string{"status"}, &buf); !errors.Is(err, errNoDaemon) {
		t.Fatalf("closed socket: expected errNoDaemon, got %v", err)
	}
}

// The CLI needs no access to the state directory when a daemon answers.
func TestExecuteUsesDaemonWithoutState(t *testing.T) {
	t.Setenv("DROVER_LOCAL_NODE", "a")
	dir := shortTempDir(t)
	if err := (&store{dir: dir}).save(database{"git": registered()}); err != nil {
		t.Fatal(err)
	}
	d := newDaemon(dir, &recorder{}, nil)
	l, err := listenControl(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	go d.serve(l)
	t.Setenv("DROVER_STATE_DIR", dir)
	// The CLI would fail to read this config if it loaded it.
	if err := os.WriteFile(filepath.Join(dir, "config.yml"), []byte("debounce: -1s\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Execute([]string{"status"}); err != nil {
		t.Fatal(err)
	}
}

func TestWatchQueuesChanges(t *testing.T) {
	d := newDaemon(t.TempDir(), &recorder{}, nil)
	root := d.stacks
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, ".git"), 0700); err != nil {
		t.Fatal(err)
	}
	w, err := fsnotify.NewWatcher()
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	watchTree(w, root)
	if slices.Contains(w.WatchList(), filepath.Join(root, ".git")) {
		t.Fatal(".git watched")
	}
	go d.watch(t.Context(), w, 20*time.Millisecond)

	if err := os.WriteFile(filepath.Join(root, ".git", "HEAD"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	select {
	case <-d.kick:
		t.Fatal(".git change queued a refresh")
	case <-time.After(100 * time.Millisecond):
	}
	sub := filepath.Join(root, "git")
	if err := os.Mkdir(sub, 0700); err != nil {
		t.Fatal(err)
	}
	waitKick(t, d)
	// Directories created after startup are watched too.
	if err := os.WriteFile(filepath.Join(sub, "compose.yml"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	waitKick(t, d)
}

func waitKick(t *testing.T, d *daemon) {
	t.Helper()
	select {
	case <-d.kick:
	case <-time.After(2 * time.Second):
		t.Fatal("no refresh queued")
	}
}

func TestRefreshRegistersStacks(t *testing.T) {
	dir := t.TempDir()
	root := filepath.Join(dir, stacksName)
	if err := os.MkdirAll(filepath.Join(root, "git"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "git", "compose.yml"), []byte(example), 0600); err != nil {
		t.Fatal(err)
	}
	d := newDaemon(dir, &recorder{}, func(h string) ([]string, error) {
		if h == "srv-b" {
			return []string{"git"}, nil
		}
		return nil, nil
	})
	d.refresh()
	db, err := loadDB(dir)
	if err != nil || db["git"].Owner != "srv-b" {
		t.Fatalf("registration not saved: %v %+v", err, db)
	}
}

func TestGitTrustsStacksOwnedByAnotherUser(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git unavailable")
	}
	dir := t.TempDir()
	gitOK(t, "init", "-q", "-b", "main", dir)
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_TEST_ASSUME_DIFFERENT_OWNER", "1")
	if exec.Command("git", "-C", dir, "rev-parse", "--git-dir").Run() == nil {
		t.Skip("git does not honour GIT_TEST_ASSUME_DIFFERENT_OWNER")
	}
	r, err := openStacks(dir)
	if err != nil {
		t.Fatal(err)
	}
	r.close()
}

func TestStatusDoesNotWaitForOperation(t *testing.T) {
	dir := t.TempDir()
	if err := (&store{dir: dir}).save(database{"git": registered()}); err != nil {
		t.Fatal(err)
	}
	d := newDaemon(dir, &recorder{}, nil)
	d.mu.Lock()
	defer d.mu.Unlock()
	var buf bytes.Buffer
	if err := d.run([]string{"status"}, "", &buf); err != nil || buf.String() != registeredStatus {
		t.Fatalf("status %q: %v", buf.String(), err)
	}
}

func TestPeerUser(t *testing.T) {
	a, b, err := unixPair(t)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	defer b.Close()
	if got, want := peerUser(a), fmt.Sprintf("uid %d", os.Getuid()); !strings.Contains(got, want) {
		t.Fatalf("peer %q, want %q", got, want)
	}
}

func unixPair(t *testing.T) (*net.UnixConn, *net.UnixConn, error) {
	sock := filepath.Join(shortTempDir(t), "s")
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: sock, Net: "unix"})
	if err != nil {
		return nil, nil, err
	}
	defer l.Close()
	c, err := net.DialUnix("unix", nil, &net.UnixAddr{Name: sock, Net: "unix"})
	if err != nil {
		return nil, nil, err
	}
	s, err := l.AcceptUnix()
	return s, c, err
}

func TestRefreshSkipsStaleRegistration(t *testing.T) {
	dir := t.TempDir()
	root := filepath.Join(dir, stacksName)
	file := filepath.Join(root, "git", "compose.yml")
	if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(example), 0600); err != nil {
		t.Fatal(err)
	}
	r := &recorder{}
	d := newDaemon(dir, r, func(h string) ([]string, error) {
		if h == "srv-b" {
			return []string{"git"}, nil
		}
		return nil, nil
	})
	d.refresh()
	db, err := loadDB(dir)
	if err != nil || db["git"].Owner != "srv-b" {
		t.Fatalf("registration not saved: %v %+v", err, db)
	}
	s := db["git"]
	s.Pending = []string{"srv-b"}
	if err = (&store{dir: dir}).save(database{"git": s}); err != nil {
		t.Fatal(err)
	}
	bad := strings.Replace(example, "  data:\n  db:\n", "  data:\n    name: shared\n  db:\n", 1)
	if err = os.WriteFile(file, []byte(bad), 0600); err != nil {
		t.Fatal(err)
	}
	r.calls = nil
	d.refresh()
	if slices.Contains(r.calls, "start:srv-b") {
		t.Fatalf("stale registration started: %v", r.calls)
	}
}

// A file that fails to import holds back only the project it may name.
func TestRefreshDeregistersDespiteBrokenFile(t *testing.T) {
	dir := t.TempDir()
	root := filepath.Join(dir, stacksName)
	write := func(rel, body string) string {
		p := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	file := write("git/compose.yml", example)
	r := &recorder{}
	d := newDaemon(dir, r, func(h string) ([]string, error) {
		if h == "srv-b" {
			return []string{"git"}, nil
		}
		return nil, nil
	})
	d.refresh()
	if db, err := loadDB(dir); err != nil || db["git"].Owner != "srv-b" {
		t.Fatalf("registration not saved: %v %+v", err, db)
	}
	bad := strings.Replace(example, "  data:\n  db:\n", "  data:\n    name: shared\n  db:\n", 1)
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	// The broken file may now hold git, so git stays registered.
	held := write("moved/git/compose.yml", bad)
	write("other/compose.yml", bad)
	d.refresh()
	if db, _ := loadDB(dir); db["git"].File == nil {
		t.Fatal("held stack deregistered", r.calls)
	}
	if err := os.Remove(held); err != nil {
		t.Fatal(err)
	}
	r.calls = nil
	d.refresh()
	if db, _ := loadDB(dir); db["git"].File != nil || !slices.Contains(r.calls, "down:srv-b") {
		t.Fatalf("not deregistered: %v %+v", r.calls, db)
	}
}

func TestCloneRetries(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git unavailable")
	}
	src := filepath.Join(t.TempDir(), "remote")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	w, err := fsnotify.NewWatcher()
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	d := newDaemon(t.TempDir(), nil, nil)
	d.ctx, d.retry = ctx, 10*time.Millisecond
	d.cfg.Git.URL = src
	done := make(chan struct{})
	go func() {
		defer close(done)
		d.clone(w)
	}()
	// Neither may touch the state while there is nothing to read.
	d.refresh()
	d.pull()
	select {
	case <-done:
		t.Fatal("finished without a repository")
	case <-time.After(50 * time.Millisecond):
	}
	tmp := src + ".new"
	gitOK(t, "init", "-q", "-b", "main", tmp)
	gitOK(t, "-C", tmp, "commit", "-q", "--allow-empty", "-m", "init")
	if err := os.Rename(tmp, src); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("did not clone once the repository appeared")
	}
	if !slices.Contains(w.WatchList(), d.stacks) {
		t.Fatal("clone is not watched")
	}
	select {
	case <-d.kick:
	default:
		t.Fatal("no refresh queued")
	}
}

func TestRefreshWithoutCheckoutKeepsStacks(t *testing.T) {
	dir := t.TempDir()
	stacks := filepath.Join(dir, stacksName)
	// As if only the credentials file had been written.
	if err := os.MkdirAll(stacks, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stacks, internal.DefaultCreds), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	db := database{"app": {File: &ComposeFile{Path: filepath.Join(stacks, "app", "compose.yml")}}}
	st := &store{dir: dir}
	st.cfg.Git.URL = "https://example/compose.git"
	if err := st.refresh(t.Context(), db, stacks, nil, nil, selection{}); !errors.Is(err, errNotCloned) {
		t.Fatalf("error %v", err)
	}
	if _, ok := db["app"]; !ok {
		t.Fatal("stack removed")
	}
}

func TestRefreshWithUnbornCheckoutKeepsStacks(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git unavailable")
	}
	dir := t.TempDir()
	stacks := filepath.Join(dir, stacksName)
	gitOK(t, "init", "-q", "-b", "main", stacks)
	s := registered()
	s.File.Path = filepath.Join(stacks, "git", "compose.yml")
	db := database{"git": s}
	st := &store{dir: dir, state: stateFile{Commit: strings.Repeat("a", 40), Stacks: db}}
	st.cfg.Git.URL = "https://example/compose.git"
	b := &recorder{}
	err := st.refresh(t.Context(), db, stacks, b, nil, selection{})
	if _, ok := db["git"]; !ok || len(b.calls) != 0 {
		t.Fatalf("refresh changed stacks: %v; calls: %v; error: %v", db, b.calls, err)
	}
	if err == nil || !strings.Contains(err.Error(), "no HEAD") {
		t.Fatalf("expected a missing HEAD error, got %v", err)
	}
}
