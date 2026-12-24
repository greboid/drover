package drover

import (
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestAddPlacementNode(t *testing.T) {
	const tail = "  state: {type: local, migration: offline}\nservices: {}\n"
	for name, tc := range map[string]struct{ in, out string }{
		"flow":     {"x-drover:\n  placement:\n    nodes: [n1] # only\n" + tail, "x-drover:\n  placement:\n    nodes: [n1, n2] # only\n" + tail},
		"quoted":   {"x-drover:\n  placement: {mode: singleton, nodes: [\"n0\", 'n1']}\n" + tail, "x-drover:\n  placement: {mode: singleton, nodes: [\"n0\", 'n1', n2]}\n" + tail},
		"block":    {"x-drover:\n  placement:\n    nodes:\n      - n0\n      - n1 # last\n" + tail, "x-drover:\n  placement:\n    nodes:\n      - n0\n      - n1 # last\n      - n2\n" + tail},
		"last":     {"x-drover:\n  placement:\n    nodes:\n    - n1", "x-drover:\n  placement:\n    nodes:\n    - n1\n    - n2\n"},
		"trailing": {"x-drover:\n  placement:\n    nodes: [\n      n1,\n    ]\n" + tail, "x-drover:\n  placement:\n    nodes: [\n      n1, n2,\n    ]\n" + tail},
		"anchor":   {"x-nodes: &n [n1]\nx-drover:\n  placement:\n    nodes: *n\n" + tail, ""},
		"empty":    {"x-drover:\n  placement:\n    nodes: []\n" + tail, ""},
		"none":     {"services: {}\n", ""},
	} {
		got, err := addPlacementNode([]byte(tc.in), "n2")
		if string(got) != tc.out || (err != nil) != (tc.out == "") {
			t.Errorf("%s: %v\n%s", name, err, got)
		}
	}
}

func TestBackupKeyArg(t *testing.T) {
	for _, args := range [][]string{{"recover", "git", "b", "--backup-key", "k", "--dry-run"}, {"recover", "--backup-key=k", "git", "b", "--dry-run"}} {
		rest, file, err := backupKeyArg(args)
		if err != nil || file != "k" || !slices.Equal(rest, []string{"recover", "git", "b", "--dry-run"}) {
			t.Error(rest, file, err)
		}
	}
	if _, _, err := backupKeyArg([]string{"recover", "git", "b", "--backup-key"}); err == nil {
		t.Error("accepted no file")
	}
}

// srv-b, the only node app is placed on, dies, and app is recovered on srv-a.
func TestRecoverOutsidePlacement(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git unavailable")
	}
	nodes := newSecretNodes(t)
	nodes.stopB()
	stubAlive(t)
	recipient, identity, err := newBackupIdentity(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	_, wrong, err := newBackupIdentity(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	t.Setenv("DROVER_STATE_DIR", dir)
	keyFile, wrongFile := filepath.Join(t.TempDir(), "backup.age"), filepath.Join(t.TempDir(), "wrong.age")
	stacks := filepath.Join(dir, stacksName)
	file, secret := filepath.Join(stacks, "app", "compose.yml"), filepath.Join(stacks, "app", "s.sops.yaml")
	const compose = `x-drover:
  placement: {mode: singleton, nodes: [srv-b]}
  state: {type: local, migration: offline}
services:
  web:
    image: web
    runtime: runcage
    volumes: [data:/data]
    secrets: [{source: app, target: /run/sops/secrets.yaml}]
volumes:
  data:
secrets:
  app: {file: s.sops.yaml}
`
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		t.Fatal(err)
	}
	for path, body := range map[string][]byte{keyFile: identity, wrongFile: wrong, file: []byte(compose), secret: encryptTo(t, "x", nodes.recipient["srv-b"])} {
		if err := os.WriteFile(path, body, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	gitRun := func(args ...string) string {
		t.Helper()
		out, err := exec.Command("git", append([]string{"-C", stacks, "-c", "user.name=t", "-c", "user.email=t@t"}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatal(string(out), err)
		}
		return strings.TrimSpace(string(out))
	}
	// The backup key was added while srv-b was up.
	raw, err := os.ReadFile(secret)
	if err != nil {
		t.Fatal(err)
	}
	withBackup, err := opSecretsRekey(nodeCtx{ctx: t.Context(), identity: fileIdentity(nodes.key["srv-b"])}, rekeyParams{Add: []string{recipient}, Content: raw})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(secret, []byte(withBackup+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitRun("init", "-q")
	gitRun("add", ".")
	gitRun("commit", "-qm", "init")

	s, _, err := importFile(file, "srv-b")
	if err != nil {
		t.Fatal(err)
	}
	db := database{"app": s}
	st := &store{dir: dir}
	if err := st.save(db); err != nil {
		t.Fatal(err)
	}
	r := &recorder{}
	var sent []string
	query := func(args []string, w io.Writer) error {
		sent = append(sent, args...)
		defer redirect(w)()
		return cli(args, db, st, r)
	}
	var out strings.Builder
	run := func(key string, args ...string) error {
		out.Reset()
		return recoverWithBackup(append([]string{"recover", "app"}, args...), key, false, &out, &out, query)
	}
	unchanged := func(when string) {
		t.Helper()
		if gitRun("status", "--porcelain") != "" || gitRun("rev-list", "--count", "HEAD") != "1" || db["app"].Owner != "srv-b" || slices.Contains(r.calls, "start:srv-a") {
			t.Fatalf("%s changed something", when)
		}
	}

	if err := query([]string{"recover", "app", "srv-a"}, &out); err == nil || !strings.Contains(err.Error(), "--add-placement") {
		t.Fatal(err)
	}
	if err := query([]string{"recover", "app", "srv-a", "--add-placement"}, &out); err == nil || !strings.Contains(err.Error(), "--backup-key") {
		t.Fatal(err)
	}
	if err := run(wrongFile, "srv-a", "--add-placement"); err == nil || !strings.Contains(err.Error(), "re-encrypt secret app") {
		t.Fatal(err)
	}
	if err := run(keyFile, "srv-a", "--add-placement", "--dry-run"); err != nil {
		t.Fatal(err)
	}
	if err := run(keyFile, "srv-a", "--add-placement"); err == nil || !strings.Contains(err.Error(), acceptDataLossFlag) {
		t.Fatal(err)
	}
	t.Setenv("DROVER_LOCAL_NODE", "srv-c")
	if err := query([]string{"recover", "app", "srv-a", "--add-placement"}, &out); err == nil || !strings.Contains(err.Error(), "run this on srv-a") {
		t.Fatal(err)
	}
	t.Setenv("DROVER_LOCAL_NODE", "srv-a")
	r.fail = "recovercheck:srv-a"
	if err := run(keyFile, "srv-a", "--add-placement", acceptDataLossFlag); err == nil {
		t.Fatal("ignored a failed check")
	}
	unchanged("a refused recovery")

	r.fail, r.calls = "start:srv-a", nil
	if err := run(keyFile, "srv-a", "--add-placement", acceptDataLossFlag); err == nil {
		t.Fatal("ignored a failed start")
	}
	saved, err := readState(dir)
	if err != nil {
		t.Fatal(err)
	}
	got := saved.Stacks["app"]
	if got.Owner != "srv-a" || !slices.Equal(got.Meta.Placement.Nodes, []string{"srv-b", "srv-a"}) || !slices.Equal(got.Drain, []string{"srv-b"}) || !slices.Equal(got.Pending, []string{"srv-a"}) {
		t.Fatalf("owner %s, nodes %v, drain %v, pending %v", got.Owner, got.Meta.Placement.Nodes, got.Drain, got.Pending)
	}
	if hash, err := stackHash(file); err != nil || hash != got.File.Hash || saved.Commit != gitRun("rev-parse", "HEAD") {
		t.Fatal("the registration does not match the checkout", err)
	}
	if gitRun("status", "--porcelain") != "" || gitRun("log", "-1", "--format=%s") != "Allow app on srv-a" {
		t.Fatal("not committed")
	}
	raw, err = os.ReadFile(secret)
	if err != nil {
		t.Fatal(err)
	}
	for _, node := range []string{"srv-a", "srv-b"} {
		if v, err := decryptWith(nodes.key[node], raw); err != nil || len(v) == 0 {
			t.Fatalf("%s: %v", node, err)
		}
	}
	for line := range strings.SplitSeq(string(identity), "\n") {
		if strings.HasPrefix(line, "AGE-SECRET-KEY") && strings.Contains(strings.Join(sent, " "), line) {
			t.Fatal("sent the backup key")
		}
	}
}

func TestCheckReencrypted(t *testing.T) {
	_, a := testKey(t)
	_, b := testKey(t)
	was := encryptTo(t, "x", a)
	if err := checkReencrypted(was, encryptTo(t, "x", a, b), sha256Hex(was)); err != nil {
		t.Error(err)
	}
	if err := checkReencrypted(was, encryptTo(t, "x", b), sha256Hex(was)); err == nil {
		t.Error("accepted a dropped recipient")
	}
	if err := checkReencrypted(was, encryptTo(t, "x", a, b), "other"); err == nil {
		t.Error("accepted a change to another document")
	}
}
