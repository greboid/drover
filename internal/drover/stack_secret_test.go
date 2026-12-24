package drover

import (
	"bytes"
	"context"
	"encoding/base64"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"filippo.io/age"
	cageid "g5d.dev/runcage/identity"
)

func sealTo(t *testing.T, value string, recipients ...string) []byte {
	t.Helper()
	var rs []age.Recipient
	for _, r := range recipients {
		x, err := age.ParseX25519Recipient(r)
		if err != nil {
			t.Fatal(err)
		}
		rs = append(rs, x)
	}
	var buf bytes.Buffer
	w, err := age.Encrypt(&buf, rs...)
	if err != nil {
		t.Fatal(err)
	}
	io.WriteString(w, value)
	w.Close()
	return buf.Bytes()
}

func TestOpSecretsSet(t *testing.T) {
	key, recipient := testKey(t)
	other, otherRecipient := testKey(t)
	n := nodeCtx{ctx: context.Background(), identity: fileIdentity(key)}
	values := map[string]string{"plain": "x", "flag": "true", "num": "0123", "multi": "a: b\n  c\n", "quote": `"it's"`}
	var doc string
	for _, k := range slices.Sorted(maps.Keys(values)) {
		p := setParams{Key: k, Value: sealTo(t, values[k], recipient), Content: []byte(doc)}
		if doc == "" {
			p.Recipients = []string{recipient, otherRecipient}
		}
		out, err := opSecretsSet(n, p)
		if err != nil {
			t.Fatal(k, err)
		}
		doc = out
	}
	got, err := decryptWith(other, []byte(doc))
	if err != nil || len(got) != len(values) {
		t.Fatal(got, err)
	}
	for k, v := range values {
		if got[k] != v {
			t.Fatalf("%s = %q, want %q", k, got[k], v)
		}
	}
	keys, _ := documentKeys([]byte(doc))
	if !slices.Equal(keys, []string{"flag", "multi", "num", "plain", "quote"}) {
		t.Fatal("key order not kept", keys)
	}
	out, err := opSecretsSet(n, setParams{Key: "num", Value: sealTo(t, "9", recipient), Content: []byte(doc)})
	if err != nil {
		t.Fatal(err)
	}
	if got, _ = decryptWith(key, []byte(out)); got["num"] != "9" || len(got) != len(values) {
		t.Fatal("not replaced", got)
	}
	if r, _ := sopsRecipients([]byte(out)); !slices.Equal(r, []string{recipient, otherRecipient}) {
		t.Fatal("recipients changed", r)
	}
	if _, err := opSecretsSet(n, setParams{Key: "x", Value: sealTo(t, "v", otherRecipient), Content: []byte(doc)}); err == nil {
		t.Fatal("accepted a value sealed to another host")
	}
}

func TestStackSecretFile(t *testing.T) {
	stacks := filepath.Join(t.TempDir(), stacksName)
	os.MkdirAll(filepath.Join(stacks, "app"), 0700)
	file := filepath.Join(stacks, "app", "compose.yml")
	body := "x-drover:\n  placement: {mode: singleton, nodes: [a]}\n" +
		"secrets:\n  one: {file: ./one.sops.yaml}\n  two: {file: ./two.sops.yaml}\n  env: {environment: X}\n"
	os.WriteFile(file, []byte(body), 0600)
	if _, err := stackSecretFile(stacks, file, ""); err == nil || !strings.Contains(err.Error(), "one, two") {
		t.Fatal(err)
	}
	if s, err := stackSecretFile(stacks, file, "two"); err != nil || s.path != filepath.Join(stacks, "app", "two.sops.yaml") || !slices.Equal(s.nodes, []string{"a"}) {
		t.Fatal(s, err)
	}
	if _, err := stackSecretFile(stacks, file, "env"); err == nil {
		t.Fatal("accepted a non-file secret")
	}
}

func TestStackEncryptClient(t *testing.T) {
	key, recipient := testKey(t)
	var queries [][]string
	var sealed []byte
	query := func(args []string, w io.Writer) error {
		queries = append(queries, args)
		if slices.Contains(args, secretRecipients) {
			io.WriteString(w, "warning: peer discovery: down\n"+recipient+"\n")
			return nil
		}
		i := slices.Index(args, secretInstall)
		sealed, _ = base64.StdEncoding.DecodeString(args[i+1])
		return nil
	}
	var warn bytes.Buffer
	value := func(k string) (string, error) { return "s3cret", nil }
	if err := stackEncrypt("app", []string{"db", "--secret", "app"}, true, value, io.Discard, &warn, query); err != nil {
		t.Fatal(err)
	}
	want := [][]string{
		{"stack", "app", "encrypt", "--secret", "app", secretRecipients, withoutPeerFlag},
		{"stack", "app", "encrypt", "--secret", "app", secretInstall, base64.StdEncoding.EncodeToString(sealed), "db", withoutPeerFlag},
	}
	if !slices.EqualFunc(queries, want, slices.Equal) || warn.String() != "warning: peer discovery: down\n" {
		t.Fatal(queries, warn.String())
	}
	ids, _ := cageid.Load(context.Background(), cageid.Source{Path: key})
	r, err := age.Decrypt(bytes.NewReader(sealed), ids...)
	if err != nil {
		t.Fatal(err)
	}
	if plain, _ := io.ReadAll(r); string(plain) != "s3cret" {
		t.Fatal(string(plain))
	}
	for _, args := range [][]string{{}, {"a", "b"}, {"bad-key"}} {
		if err := stackEncrypt("app", args, false, value, io.Discard, io.Discard, query); err == nil {
			t.Fatal("accepted", args)
		}
	}
}

func TestStackSecret(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git unavailable")
	}
	nodes := newSecretNodes(t)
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
	file := filepath.Join(app, "compose.yml")
	os.WriteFile(file, []byte(compose), 0600)
	// An empty document is filled in as a missing one is.
	os.WriteFile(filepath.Join(app, "s.sops.yaml"), nil, 0644)
	for _, args := range [][]string{{"init", "-q"}, {"add", "."}, {"-c", "user.name=t", "-c", "user.email=t@t", "commit", "-qm", "init"}} {
		if out, err := exec.Command("git", append([]string{"-C", stacks}, args...)...).CombinedOutput(); err != nil {
			t.Fatal(string(out), err)
		}
	}
	st := &store{dir: dir}
	reg := Stack{File: &ComposeFile{Path: file}, Owner: "srv-a"}
	reg.Meta.Placement.Mode, reg.Meta.Placement.Nodes = "singleton", []string{"srv-a", "srv-b"}
	db := database{"app": reg}
	var out bytes.Buffer
	defer redirect(&out)()
	if err := st.stackSecret(t.Context(), "app", []string{secretRecipients}, db, stacks); err != nil {
		t.Fatal(err)
	}
	keys := strings.Fields(out.String())
	if !slices.Equal(keys, []string{nodes.recipient["srv-a"], nodes.recipient["srv-b"]}) {
		t.Fatal(keys)
	}
	install := func(key, value string) {
		t.Helper()
		sealed := base64.StdEncoding.EncodeToString(sealTo(t, value, keys...))
		if err := st.stackSecret(t.Context(), "app", []string{secretInstall, sealed, key}, db, stacks); err != nil {
			t.Fatal(err)
		}
	}
	install("db", "one")
	secret := filepath.Join(app, "s.sops.yaml")
	nodes.stopB()
	install("api", "two")
	raw, _ := os.ReadFile(secret)
	got, err := decryptWith(nodes.key["srv-b"], raw)
	if err != nil || got["db"] != "one" || got["api"] != "two" || len(got) != 2 {
		t.Fatal(got, err)
	}
	status, _ := exec.Command("git", "-C", stacks, "status", "--porcelain").Output()
	log, _ := exec.Command("git", "-C", stacks, "log", "--format=%s").Output()
	if len(status) != 0 || string(log) != "Set app secret api\nSet app secret db\ninit\n" {
		t.Fatal(string(status), string(log))
	}
	if err := st.stackSecret(t.Context(), "other", []string{secretRecipients}, db, stacks); err == nil {
		t.Fatal("accepted an unregistered stack")
	}
	if err := st.stackSecret(t.Context(), "app", []string{"db"}, db, stacks); err == nil {
		t.Fatal("accepted a direct call")
	}
}

// hybridKey writes a post-quantum hybrid identity file.
func hybridKey(t *testing.T) (string, string) {
	t.Helper()
	id, err := age.GenerateHybridIdentity()
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "key.txt")
	if err := os.WriteFile(file, []byte(id.String()+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	return file, id.Recipient().String()
}

func TestSealValueMixedKeys(t *testing.T) {
	classicKey, classic := testKey(t)
	pqKey, pq := hybridKey(t)
	sealed, err := sealValue("v", []string{pq, classic})
	if err != nil {
		t.Fatal(err)
	}
	parts := strings.Split(sealed, ",")
	if len(parts) != 2 {
		t.Fatal("want one file per key kind", len(parts))
	}
	var values [][]byte
	for _, p := range parts {
		b, err := base64.StdEncoding.DecodeString(p)
		if err != nil {
			t.Fatal(err)
		}
		values = append(values, b)
	}
	for _, key := range []string{classicKey, pqKey} {
		n := nodeCtx{ctx: context.Background(), identity: fileIdentity(key)}
		out, err := opSecretsSet(n, setParams{Key: "k", Value: values[0], Values: values, Recipients: []string{classic, pq}})
		if err != nil {
			t.Fatal(key, err)
		}
		if got, err := decryptWith(pqKey, []byte(out)); err != nil || got["k"] != "v" {
			t.Fatal(got, err)
		}
	}
	// Builds before post-quantum keys read only Value, the X25519 file.
	old := nodeCtx{ctx: context.Background(), identity: fileIdentity(classicKey)}
	if _, err := opSecretsSet(old, setParams{Key: "k", Value: values[0], Recipients: []string{classic}}); err != nil {
		t.Fatal(err)
	}
	if single, _ := sealValue("v", []string{pq}); strings.Contains(single, ",") {
		t.Fatal("one kind sealed more than once")
	}
}
