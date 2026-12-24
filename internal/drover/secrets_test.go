package drover

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"filippo.io/age"
	cageid "g5d.dev/runcage/identity"
	"g5d.dev/runcage/sops"
)

const sopsModel = `{"name":"app","services":{
	"web":{"image":"web","runtime":"runcage","annotations":{"g5d.dev/runcage/keys":"db","g5d.dev/runcage/owner":"65532:65532"},
		"secrets":[{"source":"app","target":"/run/sops/secrets.yaml"}]}},
	"secrets":{"app":{"name":"app_app","file":"/var/drover/stacks/app/s.sops.yaml"}}}`

func sopsStack(t *testing.T) Stack {
	t.Setenv("DROVER_STATE_DIR", "/var/drover")
	return Stack{Config: []byte(sopsModel)}
}

func TestProjectSecrets(t *testing.T) {
	s := sopsStack(t)
	if _, err := s.project(); err != nil {
		t.Fatal(err)
	}
	for name, edit := range map[string][2]string{
		"no runtime":         {`"runtime":"runcage",`, ``},
		"other runtime":      {`"runtime":"runcage"`, `"runtime":"runc"`},
		"outside sops dir":   {`"/run/sops/secrets.yaml"`, `"/run/secrets/secrets.yaml"`},
		"nested target":      {`"/run/sops/secrets.yaml"`, `"/run/sops/a/secrets.yaml"`},
		"two documents":      {`"secrets":[{"source":"app","target":"/run/sops/secrets.yaml"}]`, `"secrets":[{"source":"app","target":"/run/sops/a.yaml"},{"source":"app","target":"/run/sops/b.yaml"}]`},
		"undeclared":         {`"source":"app"`, `"source":"other"`},
		"outside stacks":     {`"/var/drover/stacks/app/s.sops.yaml"`, `"/var/drover/s.sops.yaml"`},
		"traversal":          {`"/var/drover/stacks/app/s.sops.yaml"`, `"/var/drover/stacks/../s.sops.yaml"`},
		"relative":           {`"/var/drover/stacks/app/s.sops.yaml"`, `"stacks/app/s.sops.yaml"`},
		"environment":        {`"file":"/var/drover/stacks/app/s.sops.yaml"`, `"environment":"X"`},
		"external":           {`"name":"app_app",`, `"external":true,`},
		"unknown annotation": {`"g5d.dev/runcage/keys"`, `"g5d.dev/runcage/mode"`},
		"named owner":        {`"65532:65532"`, `"app:app"`},
		"provider":           {`"web":{`, `"p":{"provider":{"type":"x","options":{}}},"web":{`},
	} {
		s := sopsStack(t)
		s.Config = []byte(strings.Replace(sopsModel, edit[0], edit[1], 1))
		if _, err := s.project(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestSopsRecipients(t *testing.T) {
	_, a := testKey(t)
	_, b := testKey(t)
	if r, err := sopsRecipients(encryptTo(t, "x", a, b)); err != nil || !slices.Equal(r, []string{a, b}) {
		t.Fatal(r, err)
	}
	for _, doc := range []string{"db: plain\n", "sops:\n    key_groups: []\n"} {
		if _, err := sopsRecipients([]byte(doc)); err == nil {
			t.Errorf("%q accepted", doc)
		}
	}
}

func TestRegisterSecrets(t *testing.T) {
	state := t.TempDir()
	t.Setenv("DROVER_STATE_DIR", state)
	dir := filepath.Join(state, stacksName, "app")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	compose := `x-drover:
  placement: {mode: singleton, nodes: [srv-a, srv-b]}
  state: {type: local, migration: offline}
services:
  web:
    image: web-test
    runtime: runcage
    annotations: {g5d.dev/runcage/keys: db}
    secrets: [{source: app, target: /run/sops/secrets.yaml}]
secrets:
  app: {file: ./s.sops.yaml}
`
	file := filepath.Join(dir, "compose.yml")
	os.WriteFile(file, []byte(compose), 0600)
	_, r := testKey(t)
	secret := filepath.Join(dir, "s.sops.yaml")
	os.WriteFile(secret, encryptTo(t, "x", r), 0600)
	s, _, err := importFile(file, "srv-a")
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(secret)
	if len(s.Secrets) != 1 || s.Secrets[0].Name != "app" || s.Secrets[0].Path != secret || string(s.Secrets[0].Content) != string(raw) {
		t.Fatal(s.Secrets)
	}
	doc := sopsEncrypt(t, "other.key: x\n", r)
	os.WriteFile(secret, doc, 0600)
	// A missing selected key registers, so stack encrypt can add it, but refuses to start.
	s, _, err = importFile(file, "srv-a")
	if err != nil {
		t.Fatal(err)
	}
	p, err := s.project()
	if err != nil {
		t.Fatal(err)
	}
	if err := s.secretsReady(p); err == nil || !strings.Contains(err.Error(), "key db is not in the document; add it with drover stack app encrypt db") {
		t.Fatal("missing selected key ready", err)
	}
	os.WriteFile(file, []byte(strings.Replace(compose, "    annotations: {g5d.dev/runcage/keys: db}\n", "", 1)), 0600)
	if _, _, err := importFile(file, "srv-a"); err == nil || !strings.Contains(err.Error(), "cannot be a secret file name") {
		t.Fatal("unusable key name accepted", err)
	}
	// A missing or empty document registers with no keys.
	for _, blank := range []func(){func() { os.Remove(secret) }, func() { os.WriteFile(secret, nil, 0600) }} {
		blank()
		if s, _, err := importFile(file, "srv-a"); err != nil || len(s.Secrets) != 1 || s.Secrets[0].Content != nil {
			t.Fatal("blank document refused", s.Secrets, err)
		}
	}
	os.WriteFile(file, []byte(compose), 0600)
	if _, _, err := importFile(file, "srv-a"); err != nil {
		t.Fatal("blank document with selected keys refused", err)
	}
}

func testKey(t *testing.T) (string, string) {
	t.Helper()
	id, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "key.txt")
	if err := os.WriteFile(file, []byte(id.String()+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	return file, id.Recipient().String()
}

func sopsEncrypt(t *testing.T, plain string, recipients ...string) []byte {
	t.Helper()
	doc, err := sops.Encrypt([]byte(plain), recipients, sops.DefaultLimits)
	if err != nil {
		t.Fatal(err)
	}
	return doc
}

// encryptTo returns a document holding db=value encrypted to recipients.
func encryptTo(t *testing.T, value string, recipients ...string) []byte {
	t.Helper()
	return sopsEncrypt(t, "db: "+value+"\n", recipients...)
}

func decryptWith(key string, doc []byte) (map[string]string, error) {
	ids, err := cageid.Load(context.Background(), cageid.Source{Path: key})
	if err != nil {
		return nil, err
	}
	secrets, err := sops.Decrypt(doc, ids, sops.DefaultLimits)
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, s := range secrets {
		out[s.Name] = s.Value
	}
	return out, nil
}

func useIdentity(t *testing.T, key string) {
	t.Helper()
	previous := identitySource
	identitySource = fileIdentity(key)
	t.Cleanup(func() { identitySource = previous })
}

func fileIdentity(key string) func() cageid.Source {
	return func() cageid.Source { return cageid.Source{Path: key} }
}

// secretNodes are srv-a, the local node, and srv-b, served in process. Each
// has its own identity.
type secretNodes struct {
	recipient, key map[string]string
	// rekeyed lists the nodes that ran each rekey.
	rekeyed []string
	stopB   func()
}

func newSecretNodes(t *testing.T) *secretNodes {
	t.Helper()
	t.Setenv("DROVER_LOCAL_NODE", "srv-a")
	n := &secretNodes{recipient: map[string]string{}, key: map[string]string{}}
	for _, h := range []string{"srv-a", "srv-b"} {
		n.key[h], n.recipient[h] = testKey(t)
	}
	useIdentity(t, n.key["srv-a"])
	rekey := nodeOps["secrets.rekey.v2"]
	nodeOps["secrets.rekey.v2"] = func(c nodeCtx, raw json.RawMessage) (any, error) {
		for h, k := range n.key {
			if c.identity().Path == k {
				n.rekeyed = append(n.rekeyed, h)
			}
		}
		return rekey(c, raw)
	}
	t.Cleanup(func() { nodeOps["secrets.rekey.v2"] = rekey })
	n.stopB = startNode(t, "srv-b", t.TempDir(), func(d *daemon) { d.identity = fileIdentity(n.key["srv-b"]) })
	return n
}

// secretCheckout commits a stack placed on srv-a and srv-b whose secret is
// encrypted to recipients, returning the state dir, checkout and secret path.
func secretCheckout(t *testing.T, recipients ...string) (string, string, string) {
	t.Helper()
	dir := t.TempDir()
	stacks := filepath.Join(dir, stacksName)
	app := filepath.Join(stacks, "app")
	os.MkdirAll(app, 0700)
	compose := `x-drover:
  placement: {mode: singleton, nodes: [srv-a, srv-b]}
services:
  web:
    image: web
    runtime: runcage
    secrets: [{source: app, target: /run/sops/secrets.yaml}]
secrets:
  app: {file: s.sops.yaml}
`
	os.WriteFile(filepath.Join(app, "compose.yml"), []byte(compose), 0600)
	secret := filepath.Join(app, "s.sops.yaml")
	os.WriteFile(secret, encryptTo(t, "x", recipients...), 0640)
	for _, args := range [][]string{{"init", "-q"}, {"add", "."}, {"-c", "user.name=t", "-c", "user.email=t@t", "commit", "-qm", "init"}} {
		if out, err := exec.Command("git", append([]string{"-C", stacks}, args...)...).CombinedOutput(); err != nil {
			t.Fatal(string(out), err)
		}
	}
	return dir, stacks, secret
}

func TestRekeyStacks(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git unavailable")
	}
	nodes := newSecretNodes(t)
	dir, stacks, secret := secretCheckout(t, nodes.recipient["srv-b"])
	st := &store{dir: dir}
	changed, _, err := st.rekeyStacks(context.Background(), stacks)
	if err != nil || !slices.Equal(changed, []string{secret}) {
		t.Fatal(changed, err)
	}
	raw, _ := os.ReadFile(secret)
	if r, _ := sopsRecipients(raw); !slices.Equal(r, []string{nodes.recipient["srv-b"], nodes.recipient["srv-a"]}) {
		t.Fatal(r)
	}
	if !slices.Equal(nodes.rekeyed, []string{"srv-b"}) {
		t.Fatalf("rekeyed on %q, want the only node holding a key", nodes.rekeyed)
	}
	if _, err := decryptWith(nodes.key["srv-a"], raw); err != nil {
		t.Fatal("added node cannot decrypt", err)
	}
	if info, _ := os.Stat(secret); info.Mode().Perm() != 0640 {
		t.Fatal(info.Mode())
	}
	status, _ := exec.Command("git", "-C", stacks, "status", "--porcelain").Output()
	head, _ := exec.Command("git", "-C", stacks, "rev-parse", "HEAD").Output()
	if len(status) != 0 || st.commit != strings.TrimSpace(string(head)) {
		t.Fatal("rekey not committed", string(status))
	}
	saved, err := readState(dir)
	if err != nil || !slices.Equal(saved.NodeKeys["srv-a"], []string{nodes.recipient["srv-a"]}) || !slices.Equal(saved.NodeKeys["srv-b"], []string{nodes.recipient["srv-b"]}) {
		t.Fatal(saved.NodeKeys, err)
	}
	if changed, _, err = st.rekeyStacks(context.Background(), stacks); err != nil || len(changed) != 0 {
		t.Fatal(changed, err)
	}

	st.state.Coordinators = []string{"srv-a", "srv-b"}
	if err := st.updateMembers("srv-b"); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(st.state.Retired, []string{nodes.recipient["srv-b"]}) || st.state.NodeKeys["srv-b"] != nil {
		t.Fatal(st.state.Retired, st.state.NodeKeys)
	}
	nodes.stopB()
	if changed, _, _ = st.rekeyStacks(context.Background(), stacks); len(changed) != 1 {
		t.Fatal(changed)
	}
	raw, _ = os.ReadFile(secret)
	if r, _ := sopsRecipients(raw); !slices.Equal(r, []string{nodes.recipient["srv-a"]}) {
		t.Fatal(r)
	}
	if _, err := decryptWith(nodes.key["srv-b"], raw); err == nil {
		t.Fatal("retired node can still decrypt")
	}
}

func writeIdentities(t *testing.T, key string, ids ...fmt.Stringer) {
	t.Helper()
	var b strings.Builder
	for _, id := range ids {
		b.WriteString(id.String() + "\n")
	}
	if err := os.WriteFile(key, []byte(b.String()), 0600); err != nil {
		t.Fatal(err)
	}
}

func readIdentity(t *testing.T, key string) *age.X25519Identity {
	t.Helper()
	raw, err := os.ReadFile(key)
	if err != nil {
		t.Fatal(err)
	}
	id, err := age.ParseX25519Identity(strings.TrimSpace(string(raw)))
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func TestRotateNodeKey(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git unavailable")
	}
	nodes := newSecretNodes(t)
	oldB := nodes.recipient["srv-b"]
	dir, stacks, secret := secretCheckout(t, nodes.recipient["srv-a"], oldB)
	st := &store{dir: dir}
	if _, _, err := st.rekeyStacks(context.Background(), stacks); err != nil {
		t.Fatal(err)
	}

	oldID := readIdentity(t, nodes.key["srv-b"])
	newID, err := age.GenerateHybridIdentity()
	if err != nil {
		t.Fatal(err)
	}
	newB := newID.Recipient().String()
	writeIdentities(t, nodes.key["srv-b"], oldID, newID)
	st.keysChecked = nil
	changed, _, err := st.rekeyStacks(context.Background(), stacks)
	if err != nil || len(changed) != 1 {
		t.Fatal(changed, err)
	}
	raw, _ := os.ReadFile(secret)
	if r, _ := sopsRecipients(raw); !slices.Equal(r, []string{nodes.recipient["srv-a"], oldB, newB}) {
		t.Fatal("new key not added", r)
	}
	if !slices.Equal(st.state.NodeKeys["srv-b"], []string{oldB, newB}) || len(st.state.Retired) != 0 {
		t.Fatal(st.state.NodeKeys, st.state.Retired)
	}

	writeIdentities(t, nodes.key["srv-b"], newID)
	st.keysChecked = nil
	if changed, _, err = st.rekeyStacks(context.Background(), stacks); err != nil || len(changed) != 1 {
		t.Fatal(changed, err)
	}
	raw, _ = os.ReadFile(secret)
	if r, _ := sopsRecipients(raw); !slices.Equal(r, []string{nodes.recipient["srv-a"], newB}) {
		t.Fatal("old key not removed", r)
	}
	if !slices.Equal(st.state.NodeKeys["srv-b"], []string{newB}) || !slices.Equal(st.state.Retired, []string{oldB}) {
		t.Fatal(st.state.NodeKeys, st.state.Retired)
	}
	saved, err := readState(dir)
	if err != nil || saved.Format != oldestFormat || !slices.Equal(saved.NodeKeys["srv-b"], []string{newB}) {
		t.Fatal(saved.NodeKeys, err)
	}

	// Restoring a retired key does not add it back.
	writeIdentities(t, nodes.key["srv-b"], oldID, newID)
	st.keysChecked = nil
	if changed, _, err = st.rekeyStacks(context.Background(), stacks); err != nil || len(changed) != 0 {
		t.Fatal(changed, err)
	}

	// An unreachable node keeps its recorded keys.
	nodes.stopB()
	st.keysChecked = nil
	st.rekeyStacks(context.Background(), stacks)
	if !slices.Equal(st.state.NodeKeys["srv-b"], []string{newB}) || !slices.Equal(st.state.Retired, []string{oldB}) {
		t.Fatal(st.state.NodeKeys, st.state.Retired)
	}
}

func TestMigrateNodeKeys(t *testing.T) {
	s, err := decodeState([]byte(`{"Format":4,"Stacks":{},"Recipients":{"srv-a:identity":"age1a","srv-b:/etc/key.txt":"age1c",":backup":"age1b"}}`))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(s.NodeKeys["srv-a"], []string{"age1a"}) || len(s.NodeKeys) != 1 {
		t.Fatal(s.NodeKeys)
	}
	if len(s.Recipients) != 2 || s.Recipients[backupRecipient] != "age1b" {
		t.Fatal(s.Recipients)
	}
}

func TestIdentityWatch(t *testing.T) {
	t.Setenv("DROVER_LOCAL_NODE", "srv-a")
	key, r := testKey(t)
	n := nodeCtx{ctx: context.Background(), identity: fileIdentity(key)}
	s := stateFile{NodeKeys: map[string][]string{"srv-a": {r}}}
	var w identityWatch
	if w.changed(n, s) {
		t.Fatal("matching identity reported")
	}
	extra, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	writeIdentities(t, key, readIdentity(t, key), extra)
	if !w.changed(n, s) {
		t.Fatal("added key not reported")
	}
	if w.changed(n, s) {
		t.Fatal("unchanged file reported again")
	}
	s.Retired = []string{extra.Recipient().String()}
	w = identityWatch{}
	if w.changed(n, s) {
		t.Fatal("retired key reported")
	}
}

func TestStaleSecrets(t *testing.T) {
	_, a := testKey(t)
	_, b := testKey(t)
	s := Stack{Config: []byte(sopsModel), Meta: Metadata{}, Secrets: []SecretFile{{Name: "app", Content: encryptTo(t, "x", a)}}}
	s.Meta.Placement.Nodes = []string{"srv-a", "srv-b"}
	state := stateFile{NodeKeys: map[string][]string{"srv-a": {a}}, Recipients: map[string]string{}, Stacks: database{"app": s}}
	if state.staleSecrets() {
		t.Fatal("current file reported stale")
	}
	state.NodeKeys["srv-b"] = []string{b}
	if !state.staleSecrets() {
		t.Fatal("missing node key not reported")
	}
	state.NodeKeys["srv-b"] = nil
	state.NodeKeys["srv-a"] = []string{a, b}
	if !state.staleSecrets() {
		t.Fatal("missing second key not reported")
	}
	state.NodeKeys["srv-a"] = []string{a}
	state.Recipients[backupRecipient] = b
	if !state.staleSecrets() {
		t.Fatal("missing backup key not reported")
	}
	delete(state.Recipients, backupRecipient)
	state.Retired = []string{a}
	if !state.staleSecrets() {
		t.Fatal("retired key not reported")
	}
}

func TestVerifySecrets(t *testing.T) {
	key, recipient := testKey(t)
	useIdentity(t, key)
	t.Setenv("DROVER_LOCAL_NODE", "srv-a")
	s := sopsStack(t)
	s.Secrets = []SecretFile{{Name: "app", Content: encryptTo(t, "secret", recipient)}}
	p, err := s.project()
	if err != nil {
		t.Fatal(err)
	}
	if err := s.verifySecrets("srv-a", p); err != nil {
		t.Fatal(err)
	}
	_, other := testKey(t)
	s.Secrets[0].Content = encryptTo(t, "secret", other)
	if err := s.verifySecrets("srv-a", p); err == nil {
		t.Fatal("verification passed without decrypting")
	}
	s.Secrets[0].Content = nil
	if err := s.verifySecrets("srv-a", p); err == nil || !strings.Contains(err.Error(), "no keys yet") {
		t.Fatal("blank document verified", err)
	}
}

func TestBackupKey(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git unavailable")
	}
	nodes := newSecretNodes(t)
	dir := t.TempDir()
	stacks := filepath.Join(dir, stacksName)
	app := filepath.Join(stacks, "app")
	os.MkdirAll(app, 0700)
	compose := `x-drover:
  placement: {mode: singleton, nodes: [srv-a]}
services:
  web:
    image: web
    runtime: runcage
    secrets: [{source: app, target: /run/sops/secrets.yaml}]
secrets:
  app: {file: s.sops.yaml}
`
	os.WriteFile(filepath.Join(app, "compose.yml"), []byte(compose), 0600)
	secret := filepath.Join(app, "s.sops.yaml")
	os.WriteFile(secret, encryptTo(t, "x", nodes.recipient["srv-a"]), 0640)
	for _, args := range [][]string{{"init", "-q"}, {"add", "."}, {"-c", "user.name=t", "-c", "user.email=t@t", "commit", "-qm", "init"}} {
		if out, err := exec.Command("git", append([]string{"-C", stacks}, args...)...).CombinedOutput(); err != nil {
			t.Fatal(string(out), err)
		}
	}
	st := &store{dir: dir}
	if err := st.installBackupKey(t.Context(), stacks, "age1notakey"); err == nil {
		t.Fatal("accepted an invalid recipient")
	}
	first, identity, err := newBackupIdentity(time.Now())
	if err != nil || !strings.Contains(string(identity), "AGE-SECRET-KEY-PQ-1") || !strings.Contains(string(identity), "# public key: "+first+"\n") {
		t.Fatal(string(identity), err)
	}
	second, _, _ := newBackupIdentity(time.Now())
	for _, r := range []string{first, second} {
		if err := st.installBackupKey(t.Context(), stacks, r); err != nil {
			t.Fatal(err)
		}
		raw, _ := os.ReadFile(secret)
		if got, _ := sopsRecipients(raw); !slices.Equal(got, []string{nodes.recipient["srv-a"], r}) {
			t.Fatal(got)
		}
	}
	saved, err := readState(dir)
	if err != nil || saved.Recipients[backupRecipient] != second || !slices.Equal(saved.Retired, []string{first}) {
		t.Fatal(saved.Recipients, saved.Retired, err)
	}
}

func TestCheckoutSecrets(t *testing.T) {
	stacks := filepath.Join(t.TempDir(), stacksName)
	if err := os.MkdirAll(filepath.Join(stacks, "app"), 0700); err != nil {
		t.Fatal(err)
	}
	body := "x-drover:\n  placement: {mode: singleton, nodes: [a]}\n  state: {type: local, migration: offline}\n" +
		"services:\n  web:\n    image: web\n" +
		"secrets:\n  one: {file: ./s.sops.yaml}\n  two: {file: ../app/s.sops.yaml}\n  env: {environment: X}\n  out: {file: ../../x.yaml}\n"
	if err := os.WriteFile(filepath.Join(stacks, "app", "compose.yml"), []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	got, err := checkoutSecrets(stacks)
	if err != nil || len(got) != 1 || got[0].path != filepath.Join(stacks, "app", "s.sops.yaml") || !slices.Equal(got[0].nodes, []string{"a"}) {
		t.Fatalf("got %+v, %v", got, err)
	}
}

func TestVerifyRuntime(t *testing.T) {
	t.Setenv("DROVER_LOCAL_NODE", "srv-a")
	runtimes := []string{"runc"}
	previous := nodeOps["docker.runtimes"]
	nodeOps["docker.runtimes"] = func(nodeCtx, json.RawMessage) (any, error) { return runtimes, nil }
	t.Cleanup(func() { nodeOps["docker.runtimes"] = previous })
	p, err := sopsStack(t).project()
	if err != nil {
		t.Fatal(err)
	}
	if err := verifyRuntime("srv-a", p); err == nil || !strings.Contains(err.Error(), "runcage is not registered") {
		t.Fatal(err)
	}
	runtimes = append(runtimes, "runcage")
	if err := verifyRuntime("srv-a", p); err != nil {
		t.Fatal(err)
	}
}
