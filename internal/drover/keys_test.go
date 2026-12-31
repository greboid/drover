package drover

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"filippo.io/age"
)

// fakeCredential replaces runcage key with an in-memory credential.
type fakeCredential struct {
	keys     []string
	calls    [][]string
	restarts int
}

func useFakeCredential(t *testing.T, keys ...string) *fakeCredential {
	f := &fakeCredential{keys: keys}
	prevKey, prevRestart := runcageKey, restartDocker
	runcageKey = func(_ nodeCtx, args ...string) (string, error) {
		f.calls = append(f.calls, args)
		switch args[0] {
		case "list":
			return strings.Join(f.keys, "\n") + "\n", nil
		case "add":
			id, err := age.GenerateX25519Identity()
			if err != nil {
				return "", err
			}
			r := id.Recipient().String()
			f.keys = append(f.keys, r)
			return r + "\n", nil
		case "remove":
			r := args[len(args)-1]
			f.keys = slices.DeleteFunc(f.keys, func(k string) bool { return k == r })
			return "removed " + r + "\n", nil
		}
		return "", nil
	}
	restartDocker = func(nodeCtx) error { f.restarts++; return nil }
	t.Cleanup(func() { runcageKey, restartDocker = prevKey, prevRestart })
	return f
}

func TestKeyCommands(t *testing.T) {
	t.Setenv("DROVER_LOCAL_NODE", "a")
	id, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	old := id.Recipient().String()
	keyFile := filepath.Join(t.TempDir(), "age-key")
	if err := os.WriteFile(keyFile, []byte(id.String()+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	useIdentity(t, keyFile)
	f := useFakeCredential(t, old)

	s := registered()
	s.Secrets = []SecretFile{{Name: "db", Path: "git/secrets.sops.yaml", Content: encryptTo(t, "pw", old)}}
	dir := t.TempDir()
	st := &store{dir: dir}
	st.state.NodeKeys = map[string][]string{"a": {old}}
	st.state.Retired = []string{"age1retired"}
	db := database{"git": s}
	if err := st.save(db); err != nil {
		t.Fatal(err)
	}
	d := newDaemon(dir, &recorder{}, nil)

	var out bytes.Buffer
	if err := d.run([]string{"node", "a", "key", "list", "--full"}, "a", &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), old) || strings.Count(strings.ReplaceAll(out.String(), old, ""), "yes") != 3 {
		t.Fatalf("list:\n%s", out.String())
	}

	run := func(args ...string) error {
		return cli(append([]string{"node", "a", "key"}, args...), db, st, &recorder{})
	}
	var logged bytes.Buffer
	defer redirect(&logged)()
	if err := run("add"); err != nil {
		t.Fatal(err)
	}
	if got := f.calls[len(f.calls)-1]; !slices.Equal(got, []string{"add", "--with-key", "auto"}) {
		t.Fatalf("add args %v", got)
	}
	f.keys = f.keys[:1]
	if err := run("add", "--with-key", "tpm2"); err != nil {
		t.Fatal(err)
	}
	if len(f.keys) != 2 || !slices.Equal(f.calls[len(f.calls)-1], []string{"add", "--with-key", "tpm2"}) || f.restarts != 0 {
		t.Fatalf("keys %d calls %v restarts %d", len(f.keys), f.calls, f.restarts)
	}
	if !strings.Contains(logged.String(), "key reload") {
		t.Fatalf("output %q", logged.String())
	}
	added := f.keys[1]

	// The secrets file is only encrypted to the old key.
	if err := run("remove", old); err == nil || !strings.Contains(err.Error(), "git/secrets.sops.yaml") {
		t.Fatal(err)
	}
	if err := run("remove", "age1nomatch"); err == nil {
		t.Fatal("removed an unknown key")
	}
	s.Secrets[0].Content = encryptTo(t, "pw", old, added)
	db["git"] = s
	st.state.Stacks = db
	if err := run("remove", old[len(old)-10:], "--restart"); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(f.keys, []string{added}) || f.restarts != 1 {
		t.Fatalf("keys %v restarts %d", f.keys, f.restarts)
	}
	if err := run("reload"); err != nil || f.restarts != 2 {
		t.Fatal(f.restarts, err)
	}
	for _, args := range [][]string{{}, {"rotate"}, {"remove"}, {"add", "extra"}} {
		if err := run(args...); err == nil {
			t.Errorf("%v: ran", args)
		}
	}
}

func TestMatchKey(t *testing.T) {
	keys := []string{"age1aaaaaaaaaaaaxyz", "age1bbbbbbbbbbbbxyz"}
	for arg, want := range map[string]string{
		"age1bbbbbbbbbbbbxyz": keys[1],
		"age1bbbbbbbb":        keys[1],
		"aaaaaaaxyz":          keys[0],
		"bbbbxyz":             "",
		"bbbbbbbbbbbbxyz0":    "",
		"bbbbbbbbbbbbxy":      "",
		"bbbbbbbbbbbxyz"[:0]:  "",
		"age1":                "",
	} {
		got, err := matchKey(keys, arg)
		if got != want || (err == nil) != (want != "") {
			t.Errorf("%q: %q %v", arg, got, err)
		}
	}
	if _, err := matchKey([]string{"age1xxxxxxxxend", "age1xxxxxxxxend2"}, "age1xxxxxxxx"); err == nil {
		t.Fatal("ambiguous prefix matched")
	}
}
