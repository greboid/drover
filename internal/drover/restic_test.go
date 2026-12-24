package drover

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"g5d.dev/drover/internal"
)

// resticTest makes a repository, configures it and returns a function that
// takes a snapshot in it and returns its ID.
func resticTest(t *testing.T) (repo resticRepo, backup func(host, path string, tags ...string) string) {
	t.Helper()
	if _, err := exec.LookPath("restic"); err != nil {
		t.Skip("restic is not installed")
	}
	// Overrides the password unless dropped, as would the host for snapshots.
	t.Setenv("RESTIC_PASSWORD_FILE", "/nonexistent")
	t.Setenv("RESTIC_HOST", "other")
	t.Setenv(resticURLName, filepath.Join(t.TempDir(), "repo"))
	t.Setenv(resticPasswordName, "s3cret")
	snapshotsCache = snapshotCache{}
	t.Cleanup(func() { snapshotsCache = snapshotCache{} })
	repo, err := resticOf(internal.DefaultConfig(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repo.run(t.Context(), "init"); err != nil {
		t.Fatal(err)
	}
	return repo, func(host, path string, tags ...string) string {
		t.Helper()
		args := []string{"backup", "--json", "--host", host}
		for _, tag := range tags {
			args = append(args, "--tag", tag)
		}
		out, err := repo.run(t.Context(), append(args, path)...)
		if err != nil {
			t.Fatal(err)
		}
		var summary struct {
			ID string `json:"snapshot_id"`
		}
		lines := bytes.Split(bytes.TrimSpace(out), []byte("\n"))
		if err := json.Unmarshal(lines[len(lines)-1], &summary); err != nil || summary.ID == "" {
			t.Fatal(string(out), err)
		}
		return summary.ID
	}
}

func backupSource(t *testing.T, name string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "staging")
	if err := os.Mkdir(dir, 0o710); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), []byte(name), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestRestoreCommand(t *testing.T) {
	_, backup := resticTest(t)
	dir := backupSource(t, "first")
	first := backup("a", dir, "volume:git_data")
	second := backup("b", backupSource(t, "second"), "volume:git_data")
	other := backup("a", backupSource(t, "third"), "volume:other_data")
	tarred := backupSource(t, "notes")
	if err := os.WriteFile(filepath.Join(tarred, "dump.tar"), fileTar(t, "data/dumped", "x"), 0o600); err != nil {
		t.Fatal(err)
	}
	tarID := backup("a", tarred, "volume:git_data")
	both := []string{"halt:a", "start:a"}
	for _, tc := range []struct {
		name  string
		args  []string
		err   string
		files string
		mode  os.FileMode
		warn  string
		calls []string
	}{
		{name: "snapshot", args: []string{first}, files: "first", mode: 0o710, calls: both},
		{name: "short ID", args: []string{first[:8]}, files: "first", mode: 0o710, calls: both},
		{name: "another host", args: []string{second, "--node", "a"}, files: "second", mode: 0o710, calls: both},
		{name: "latest", args: []string{latestSnapshot}, files: "dump.tar notes", mode: 0o710, calls: both},
		{name: "another volume", args: []string{other}, files: "third", mode: 0o710, warn: "is of volume other_data", calls: both},
		{name: "parent", args: []string{first, "--path", filepath.Dir(dir), "--strip-components", "1"}, files: "first", calls: both},
		{name: "tar", args: []string{tarID, "--path", filepath.Join(tarred, "dump.tar"), "--strip-components", "1"}, files: "dumped", mode: 0o751, calls: both},
		{name: "plain file", args: []string{tarID, "--path", filepath.Join(tarred, "notes")}, err: "neither a directory nor a tar", files: "old", mode: 0o751},
		{name: "missing path", args: []string{first, "--path", "/nope"}, err: "has no /nope", files: "old", mode: 0o751},
		{name: "relative path", args: []string{first, "--path", "nope"}, err: "must be absolute", files: "old", mode: 0o751},
		{name: "unknown", args: []string{"00000000"}, err: "restic", files: "old", mode: 0o751},
		{name: "not an ID", args: []string{"--", "--help"}, err: "", files: "old", mode: 0o751},
		{name: "none", err: "", files: "old", mode: 0o751},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("DROVER_LOCAL_NODE", "a")
			mount := importVolume(t)
			var users []string
			volumeDocker(t, mount, &users)
			stubContainers(t, map[string][]containerStatus{"a": {{Project: "git", Service: "db", State: "running"}}})
			msgs := captureOutput(t)
			rec := &recorder{}
			err := cli(append([]string{"stack", "git", "volume", "data", "restore"}, tc.args...), database{"git": withData()}, &store{dir: t.TempDir()}, rec)
			if ok := len(tc.calls) > 0; ok != (err == nil) || err != nil && !strings.Contains(err.Error(), tc.err) {
				t.Fatalf("error %v, output %s", err, msgs)
			}
			if got := volumeFiles(t, mount); got != tc.files {
				t.Errorf("volume holds %q", got)
			}
			if !slices.Equal(rec.calls, tc.calls) {
				t.Errorf("calls %v", rec.calls)
			}
			if info, err := os.Stat(mount); err != nil || tc.mode != 0 && info.Mode().Perm() != tc.mode {
				t.Errorf("root: %v %v", info.Mode(), err)
			}
			if !strings.Contains(msgs.String(), tc.warn) {
				t.Errorf("output %s", msgs)
			}
		})
	}
}

func TestLatestSnapshot(t *testing.T) {
	repo, backup := resticTest(t)
	dir := backupSource(t, "x")
	onA := backup("A", dir, "volume:git_data")
	onB := backup("b", dir, "volume:git_data")
	backup("a", dir, "volume:git_data2")
	for host, want := range map[string]string{"": onB, "a": onA, "b": onB} {
		if got, err := repo.latest(t.Context(), "git_data", host); err != nil || got.ID != want {
			t.Errorf("latest from %q: %s %v", host, got.ID, err)
		}
	}
	if _, err := repo.latest(t.Context(), "git_data", "c"); err == nil || !strings.Contains(err.Error(), "from c") {
		t.Error(err)
	}
}

func TestResticErrors(t *testing.T) {
	repo, backup := resticTest(t)
	source := backupSource(t, "big")
	incompressible := make([]byte, 1<<20)
	rand.Read(incompressible)
	if err := os.WriteFile(filepath.Join(source, "big"), incompressible, 0o600); err != nil {
		t.Fatal(err)
	}
	id := backup("a", source)
	wrong := repo
	wrong.password = "guess"
	if _, err := wrong.snapshots(t.Context()); err == nil || !strings.Contains(err.Error(), "wrong password") || strings.Contains(err.Error(), "guess") {
		t.Error(err)
	}
	missing := repo
	missing.url = filepath.Join(t.TempDir(), "absent")
	if _, err := missing.snapshots(t.Context()); err == nil || strings.Contains(err.Error(), missing.url) {
		t.Error(err)
	}

	// Data lost from the repository fails the restore before the stack stops.
	packs := 0
	err := filepath.WalkDir(filepath.Join(repo.url, "data"), func(p string, d os.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			if info, _ := d.Info(); info.Size() > 2<<10 {
				packs++
				return os.Remove(p)
			}
		}
		return err
	})
	if err != nil || packs == 0 {
		t.Fatal(packs, err)
	}
	t.Setenv("DROVER_LOCAL_NODE", "a")
	mount := importVolume(t)
	var users []string
	volumeDocker(t, mount, &users)
	msgs := captureOutput(t)
	rec := &recorder{}
	err = cli([]string{"stack", "git", "volume", "data", "restore", id}, database{"git": withData()}, &store{dir: t.TempDir()}, rec)
	if err == nil || !strings.Contains(err.Error(), "git_data is unchanged") || !strings.Contains(err.Error(), "restic dump") || len(rec.calls) > 0 || volumeFiles(t, mount) != "old" {
		t.Fatal(err, rec.calls, msgs)
	}

	t.Setenv("PATH", t.TempDir())
	if _, err := repo.snapshots(t.Context()); err == nil || !strings.Contains(err.Error(), "restic is not installed on a") {
		t.Error(err)
	}
	t.Setenv(resticPasswordName, "")
	if _, err := resticOf(internal.DefaultConfig(), t.TempDir()); err == nil || !strings.Contains(err.Error(), "cluster creds") {
		t.Error(err)
	}
}

func TestBackupsCommand(t *testing.T) {
	_, backup := resticTest(t)
	source := backupSource(t, "file")
	git := backup("a", source, "volume:git_data")
	loose := backup("a", source)
	dir := t.TempDir()
	list := func(args ...string) (string, error) {
		t.Helper()
		c, err := parseCommand(args)
		if err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		err = backupsCommand(t.Context(), c, dir, internal.DefaultConfig(), &out)
		return out.String(), err
	}
	st := &store{dir: dir}
	if err := st.writer(database{})(withData()); err != nil {
		t.Fatal(err)
	}
	all, err := list("backups")
	if err != nil || !strings.Contains(all, git[:8]) || !strings.Contains(all, loose[:8]) || !strings.Contains(all, "git/data") {
		t.Fatal(all, err)
	}
	own, err := list("stack", "git", "backups")
	if err != nil || !strings.Contains(own, git[:8]) || strings.Contains(own, loose[:8]) {
		t.Fatal(own, err)
	}
	if _, err := list("stack", "nope", "backups"); err == nil {
		t.Fatal("listed an unregistered stack")
	}
	for _, args := range [][]string{{"backups", git[:8]}, {"backups", git, source}, {"backups", git, filepath.Join(source, "file")}} {
		if files, err := list(args...); err != nil || !strings.Contains(files, "file") || !strings.Contains(files, "-rw-------") {
			t.Fatal(files, err)
		}
	}
	if root, err := list("backups", git, "/"); err != nil || !strings.Contains(root, "/\n") || strings.Contains(root, "-rw-------") {
		t.Fatal(root, err)
	}
}

func TestRestoreActions(t *testing.T) {
	r := backupRow{ID: "0123456789", Host: "B", Volume: "git_data", Stack: "git", Key: "data", Paths: []string{"/data"}}
	nodes := func(r backupRow, s Stack) string {
		var out []string
		for _, a := range restoreActions(r, s) {
			out = append(out, a.Args[slices.Index(a.Args, "--node")+1])
		}
		return strings.Join(out, " ")
	}
	s := withData()
	if got := nodes(r, s); got != "a" {
		t.Errorf("singleton: %q", got)
	}
	moving := withData()
	moving.Move = &Migration{From: "a", To: "b", ID: "x"}
	several := r
	several.Paths = []string{"/a", "/b"}
	if nodes(r, moving) != "" || nodes(several, s) != "" || nodes(backupRow{Paths: r.Paths}, Stack{}) != "" {
		t.Error("offered an impossible restore")
	}
}

func TestRestoreGrantAndLock(t *testing.T) {
	restore := []string{"stack", "git", "volume", "data", "restore", latestSnapshot}
	for want, args := range map[string][]string{
		"stack volume restore": restore,
		"stack backups":        {"stack", "git", "backups"},
		"backups":              {"backups", "0123abcd", "/data"},
	} {
		if got := commandName(args); got != want {
			t.Errorf("%v needs %q", args, got)
		}
	}
	if ok, err := unlockedCommand(restore, t.TempDir(), io.Discard); ok {
		t.Fatal("restore ran without the cluster lock:", err)
	}
}
