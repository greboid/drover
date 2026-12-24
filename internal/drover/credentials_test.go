package drover

import (
	"bytes"
	"context"
	"encoding/base64"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"g5d.dev/drover/internal"
)

func TestCredentials(t *testing.T) {
	key, recipient := testKey(t)
	useIdentity(t, key)
	dir := t.TempDir()
	t.Setenv("A", "")
	t.Setenv("B", "")
	if c, err := credentials(internal.DefaultConfig(), dir, "A"); err != nil || len(c) != 0 {
		t.Fatal("missing file should give no values", c, err)
	}
	os.MkdirAll(filepath.Join(dir, stacksName), 0700)
	file := filepath.Join(dir, stacksName, internal.DefaultCreds)
	os.WriteFile(file, sopsEncrypt(t, "A: file-a\nB: file-b\n", recipient), 0600)
	t.Setenv("A", "env-a")
	c, err := credentials(internal.DefaultConfig(), dir, "A", "B")
	if err != nil || c["A"] != "env-a" || c["B"] != "file-b" {
		t.Fatal(c, err)
	}
	// With every value in the environment the file is not decrypted.
	os.WriteFile(file, []byte("not sops"), 0600)
	if c, err = credentials(internal.DefaultConfig(), dir, "A"); err != nil || c["A"] != "env-a" {
		t.Fatal(c, err)
	}
	if _, err = credentials(internal.DefaultConfig(), dir, "B"); err == nil {
		t.Fatal("decrypted an invalid file")
	}
}

func TestRekeyCredentials(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git unavailable")
	}
	nodes := newSecretNodes(t)
	dir := t.TempDir()
	stacks := filepath.Join(dir, stacksName)
	os.MkdirAll(stacks, 0700)
	creds := filepath.Join(stacks, internal.DefaultCreds)
	os.WriteFile(creds, encryptTo(t, "x", nodes.recipient["srv-a"]), 0600)
	gitRun(t, stacks, "init", "-q")
	gitRun(t, stacks, "add", ".")
	gitRun(t, stacks, "-c", "user.name=t", "-c", "user.email=t@t", "commit", "-qm", "init")
	st := &store{dir: dir, cfg: internal.DefaultConfig()}
	st.state.Coordinators = []string{"srv-a", "srv-b"}
	changed, pending, err := st.rekeyStacks(context.Background(), stacks)
	if err != nil || pending || !slices.Equal(changed, []string{creds}) {
		t.Fatal(changed, pending, err)
	}
	raw, _ := os.ReadFile(creds)
	if r, _ := sopsRecipients(raw); !slices.Equal(r, []string{nodes.recipient["srv-a"], nodes.recipient["srv-b"]}) {
		t.Fatal(r)
	}
	if !slices.Equal(nodes.rekeyed, []string{"srv-a"}) {
		t.Fatalf("rekeyed on %q", nodes.rekeyed)
	}
}

func gitRun(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput()
	if err != nil {
		t.Fatal(string(out), err)
	}
	return strings.TrimSpace(string(out))
}

func TestPushStacks(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git unavailable")
	}
	t.Setenv("GIT_TOKEN", "")
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	root := t.TempDir()
	remote := filepath.Join(root, "remote.git")
	gitRun(t, root, "init", "-q", "--bare", "-b", "main", remote)
	other := filepath.Join(root, "other")
	gitRun(t, root, "clone", "-q", remote, other)
	commit := func(repo, file, content string) {
		os.WriteFile(filepath.Join(repo, file), []byte(content), 0600)
		gitRun(t, repo, "add", file)
		gitRun(t, repo, "-c", "user.name=t", "-c", "user.email=t@t", "commit", "-qm", file)
	}
	commit(other, "a", "1")
	gitRun(t, other, "push", "-q", "origin", "HEAD")
	dir := t.TempDir()
	stacks := filepath.Join(dir, stacksName)
	gitRun(t, root, "clone", "-q", remote, stacks)
	ctx := context.Background()
	ahead := func() string { return gitRun(t, stacks, "rev-list", "--count", "@{upstream}..HEAD") }

	if pending, err := pushStacks(ctx, internal.DefaultConfig(), dir, stacks); pending || err != nil {
		t.Fatal("nothing to push", pending, err)
	}
	commit(stacks, "b", "1")
	if pending, err := pushStacks(ctx, internal.DefaultConfig(), dir, stacks); !pending || err != nil {
		t.Fatal("pushed without a token", pending, err)
	}
	t.Setenv("GIT_TOKEN", "secret")
	hook := filepath.Join(remote, "hooks", "pre-receive")
	// Without Git's templates, init creates no hooks directory.
	if err := os.MkdirAll(filepath.Dir(hook), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(hook, []byte("#!/bin/sh\necho attempted >> attempts\nexit 1\n"), 0755); err != nil {
		t.Fatal(err)
	}
	if pending, err := pushStacks(ctx, internal.DefaultConfig(), dir, stacks); !pending || err == nil || !strings.Contains(err.Error(), "hook declined") {
		t.Fatal("expected hook rejection", pending, err)
	}
	if attempts, err := os.ReadFile(filepath.Join(remote, "attempts")); err != nil || string(attempts) != "attempted\n" {
		t.Fatalf("hook attempts %q, error %v", attempts, err)
	}
	if err := os.Remove(hook); err != nil {
		t.Fatal(err)
	}
	if pending, err := pushStacks(ctx, internal.DefaultConfig(), dir, stacks); pending || err != nil || ahead() != "0" {
		t.Fatal(pending, err, ahead())
	}

	gitRun(t, other, "pull", "-q")
	commit(other, "c", "1")
	gitRun(t, other, "push", "-q", "origin", "HEAD")
	commit(stacks, "d", "1")
	localTip := gitRun(t, stacks, "rev-parse", "HEAD")
	remoteTip := gitRun(t, remote, "rev-parse", "main")
	if pending, err := pushStacks(ctx, internal.DefaultConfig(), dir, stacks); pending || err != nil || ahead() != "0" {
		t.Fatal("rejected push not merged", pending, err, ahead())
	}
	if parents := gitRun(t, remote, "log", "-1", "--format=%P", "main"); parents != localTip+" "+remoteTip {
		t.Fatalf("merge parents %q", parents)
	}

	gitRun(t, other, "pull", "-q")
	commit(other, "a", "2")
	gitRun(t, other, "push", "-q", "origin", "HEAD")
	commit(stacks, "a", "3")
	if pending, err := pushStacks(ctx, internal.DefaultConfig(), dir, stacks); !pending || err == nil {
		t.Fatal("conflict not reported", pending, err)
	}
	if _, err := os.Stat(filepath.Join(stacks, ".git", "rebase-merge")); err == nil {
		t.Fatal("rebase left in progress")
	}
	if strings.Contains(err2s(pushStacks(ctx, internal.DefaultConfig(), dir, stacks)), "secret") {
		t.Fatal("token in error")
	}
}

func err2s(_ bool, err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func TestPromptCreds(t *testing.T) {
	key, recipient := testKey(t)
	useIdentity(t, key)
	decrypt := func(doc []byte) map[string]string {
		t.Helper()
		got, err := decryptWith(key, doc)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	dir := t.TempDir()
	answers := map[string]string{"MYDNSHOST_API_USER": "user", "MYDNSHOST_API_KEY": "key: with colon", "GIT_TOKEN": "token", "NOTIFY_KEY": "notify", "NOTIFY_SECRET": "signing", "RESTIC_REPOSITORY": "rest:https://backup", "RESTIC_PASSWORD": "restic"}
	var hidden []string
	ask := func(prompt string, h bool) (string, error) {
		if h {
			hidden = append(hidden, prompt)
		}
		return answers[strings.TrimSuffix(strings.Fields(prompt)[0], ":")], nil
	}
	out, err := promptCreds(internal.DefaultConfig(), dir, ask)
	if err != nil || !bytes.HasSuffix(out, []byte("\n")) || bytes.HasSuffix(out, []byte("\n\n")) {
		t.Fatal(string(out), err)
	}
	if len(hidden) != 6 || !strings.HasPrefix(hidden[0], "MYDNSHOST_API_KEY") || !strings.HasPrefix(hidden[1], "GIT_TOKEN") || !strings.HasPrefix(hidden[2], "NOTIFY_KEY") || !strings.HasPrefix(hidden[3], "NOTIFY_SECRET") || !strings.HasPrefix(hidden[4], "RESTIC_REPOSITORY") || !strings.HasPrefix(hidden[5], "RESTIC_PASSWORD") {
		t.Fatal(hidden)
	}
	if got := decrypt(out); !maps.Equal(got, answers) {
		t.Fatal(got)
	}

	os.MkdirAll(filepath.Join(dir, stacksName), 0700)
	current := sopsEncrypt(t, "MYDNSHOST_API_USER: old-user\nGIT_TOKEN: old-token\nEXTRA: x\n", recipient)
	os.WriteFile(filepath.Join(dir, stacksName, internal.DefaultCreds), current, 0600)
	answers = map[string]string{"MYDNSHOST_API_KEY": "new-key"}
	var prompts []string
	out, err = promptCreds(internal.DefaultConfig(), dir, func(p string, h bool) (string, error) { prompts = append(prompts, p); return ask(p, h) })
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(prompts[0], "keeps") || strings.Contains(prompts[1], "keeps") {
		t.Fatal(prompts)
	}
	if got := decrypt(out); !maps.Equal(got, map[string]string{"MYDNSHOST_API_USER": "old-user", "MYDNSHOST_API_KEY": "new-key", "GIT_TOKEN": "old-token", "EXTRA": "x"}) {
		t.Fatal("blank answers did not keep current values", got)
	}
}

func TestInstallCreds(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git unavailable")
	}
	nodes := newSecretNodes(t)
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	dir := t.TempDir()
	stacks := filepath.Join(dir, stacksName)
	os.MkdirAll(stacks, 0700)
	gitRun(t, stacks, "init", "-q")
	gitRun(t, stacks, "-c", "user.name=t", "-c", "user.email=t@t", "commit", "-q", "--allow-empty", "-m", "init")
	st := &store{dir: dir, cfg: internal.DefaultConfig()}
	st.state.Coordinators = []string{"srv-a", "srv-b"}
	if err := st.installCreds(context.Background(), stacks, base64.StdEncoding.EncodeToString([]byte("not sops"))); err == nil {
		t.Fatal("accepted a document without sops metadata")
	}
	if err := st.installCreds(context.Background(), stacks, base64.StdEncoding.EncodeToString(encryptTo(t, "x", nodes.recipient["srv-a"]))); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(filepath.Join(stacks, internal.DefaultCreds))
	if r, _ := sopsRecipients(raw); !slices.Equal(r, []string{nodes.recipient["srv-a"], nodes.recipient["srv-b"]}) {
		t.Fatal(r)
	}
	if !slices.Equal(nodes.rekeyed, []string{"srv-a"}) {
		t.Fatalf("rekeyed on %q", nodes.rekeyed)
	}
	if subjects := gitRun(t, stacks, "log", "--format=%s"); subjects != "Rekey secrets\nUpdate credentials\ninit" {
		t.Fatal(subjects)
	}
	if status := gitRun(t, stacks, "status", "--porcelain"); status != "" || st.commit != gitRun(t, stacks, "rev-parse", "HEAD") {
		t.Fatal("not committed", status)
	}
}
