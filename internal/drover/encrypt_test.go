package drover

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestEncrypt(t *testing.T) {
	nodes := newSecretNodes(t)
	dir := t.TempDir()
	st := &store{dir: dir}
	_, backup := testKey(t)
	st.state.Recipients = map[string]string{backupRecipient: backup}
	var queried []string
	query := func(args []string, w io.Writer) error {
		queried = args
		defer redirect(w)()
		rest, _ := stripWithoutPeer(args)
		return cli(rest, nil, st, nil)
	}

	var out bytes.Buffer
	if err := encrypt([]string{"--nodes", "srv-a, srv-b,srv-a"}, false, strings.NewReader("db: x\n"), &out, io.Discard, query); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(queried, []string{recipientsCommand, "srv-a", "srv-b"}) {
		t.Fatal(queried)
	}
	if r, _ := sopsRecipients(out.Bytes()); !slices.Equal(r, []string{nodes.recipient["srv-a"], nodes.recipient["srv-b"], backup}) {
		t.Fatal(r)
	}
	if got, err := decryptWith(nodes.key["srv-b"], out.Bytes()); err != nil || got["db"] != "x" {
		t.Fatal(got, err)
	}
	saved, err := readState(dir)
	if err != nil || !slices.Equal(saved.NodeKeys["srv-b"], []string{nodes.recipient["srv-b"]}) {
		t.Fatal(saved.NodeKeys, err)
	}

	in := filepath.Join(t.TempDir(), "plain.yaml")
	os.WriteFile(in, []byte("db: y\n"), 0600)
	file := filepath.Join(t.TempDir(), "s.sops.yaml")
	if err := encrypt([]string{"--nodes", "srv-a", "--output", file, in}, true, nil, nil, nil, query); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(queried, []string{recipientsCommand, "srv-a", withoutPeerFlag}) {
		t.Fatal(queried)
	}
	raw, _ := os.ReadFile(file)
	if got, err := decryptWith(nodes.key["srv-a"], raw); err != nil || got["db"] != "y" {
		t.Fatal(got, err)
	}
	if err := encrypt([]string{"--nodes", "srv-a", "--output", file, in}, false, nil, nil, nil, query); err == nil {
		t.Fatal("overwrote an existing file")
	}

	for _, args := range [][]string{nil, {"--nodes", ""}, {"--nodes", "srv-a", "a", "b"}} {
		if err := encrypt(args, false, strings.NewReader("db: x\n"), io.Discard, io.Discard, query); err == nil {
			t.Fatalf("%q accepted", args)
		}
	}
	if err := encrypt([]string{"--nodes", "srv-a"}, false, strings.NewReader("db: x\n"), io.Discard, io.Discard, func([]string, io.Writer) error { return nil }); err == nil {
		t.Fatal("accepted an empty recipients reply")
	}
	var warn bytes.Buffer
	warned := func(args []string, w io.Writer) error {
		io.WriteString(w, "warning: peer discovery: down\n")
		return query(args, w)
	}
	if err := encrypt([]string{"--nodes", "srv-a"}, false, strings.NewReader("db: x\n"), io.Discard, &warn, warned); err != nil || warn.String() != "warning: peer discovery: down\n" {
		t.Fatal(warn.String(), err)
	}
}
