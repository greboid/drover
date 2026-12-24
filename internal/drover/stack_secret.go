package drover

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"

	"filippo.io/age"
	"g5d.dev/runcage/sops"
	"github.com/go-git/go-git/v5/plumbing"
	"golang.org/x/term"
	"gopkg.in/yaml.v3"
)

// secretRecipients and secretInstall are the two steps of stack encrypt the
// client sends to the locked command; only ciphertext leaves the client.
const (
	secretRecipients = "--recipients"
	secretInstall    = "--install"
)

// stackEncrypt reads the value of a key on the client, encrypts it to the
// stack's node keys and sends the ciphertext to be added to the stack's
// secrets document. query runs a command and writes its output to w.
func stackEncrypt(stack string, args []string, withoutPeer bool, value func(key string) (string, error), stdout, stderr io.Writer, query func(args []string, w io.Writer) error) error {
	flags := newFlags("encrypt")
	secret := flags.String("secret", "", "Compose secret to add the key to")
	pos, err := parseArgs(flags, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return errors.New(usage)
	}
	key := pos[0]
	if !secretName.MatchString(key) {
		return fmt.Errorf("key %q must match %s", key, secretName)
	}
	command := func(extra ...string) []string {
		c := []string{"stack", stack, "encrypt"}
		if *secret != "" {
			c = append(c, "--secret", *secret)
		}
		c = append(c, extra...)
		if withoutPeer {
			c = append(c, withoutPeerFlag)
		}
		return c
	}
	var keys bytes.Buffer
	if err := query(command(secretRecipients), &keys); err != nil {
		return err
	}
	recipients := parseRecipients(keys.String(), stderr)
	if len(recipients) == 0 {
		return errors.New("no recipients returned for the stack")
	}
	v, err := value(key)
	if err != nil {
		return err
	}
	if v == "" {
		return errors.New("empty value")
	}
	sealed, err := sealValue(v, recipients)
	if err != nil {
		return err
	}
	return query(command(secretInstall, sealed, key), stdout)
}

// sealValue encrypts v to recipients as comma-separated base64 age files.
// age refuses to mix post-quantum and X25519 recipients in one file, so each
// kind gets its own; the X25519 file comes first for nodes that read only one.
func sealValue(v string, recipients []string) (string, error) {
	var classic, hybrid []age.Recipient
	for _, s := range recipients {
		r, err := sops.ParseRecipient(s)
		if err != nil {
			return "", err
		}
		if _, ok := r.(*age.HybridRecipient); ok {
			hybrid = append(hybrid, r)
		} else {
			classic = append(classic, r)
		}
	}
	var out []string
	for _, group := range [][]age.Recipient{classic, hybrid} {
		if len(group) == 0 {
			continue
		}
		var sealed bytes.Buffer
		w, err := age.Encrypt(&sealed, group...)
		if err != nil {
			return "", err
		}
		if _, err = io.WriteString(w, v); err != nil {
			return "", err
		}
		if err = w.Close(); err != nil {
			return "", err
		}
		out = append(out, base64.StdEncoding.EncodeToString(sealed.Bytes()))
	}
	return strings.Join(out, ","), nil
}

// terminalValue prompts for a value without echo on a terminal, and otherwise
// reads all of in, dropping one trailing newline.
func terminalValue(in *os.File, w io.Writer) func(string) (string, error) {
	return func(key string) (string, error) {
		if term.IsTerminal(int(in.Fd())) {
			fmt.Fprintf(w, "%s: ", key)
			b, err := term.ReadPassword(int(in.Fd()))
			fmt.Fprintln(w)
			return string(b), err
		}
		b, err := io.ReadAll(io.LimitReader(in, int64(sops.DefaultLimits.MaxValueSize)+1))
		if err != nil {
			return "", err
		}
		s := strings.TrimSuffix(string(b), "\n")
		return strings.TrimSuffix(s, "\r"), nil
	}
}

// stackSecret runs the locked side of stack encrypt: it prints the node keys
// of the stack's secret, or adds an encrypted value to the secret's document,
// then commits and pushes it.
func (st *store) stackSecret(ctx context.Context, name string, args []string, db database, stacks string) error {
	flags := newFlags("encrypt")
	secret := flags.String("secret", "", "")
	recipients := flags.Bool(strings.TrimPrefix(secretRecipients, "--"), false, "")
	install := flags.String(strings.TrimPrefix(secretInstall, "--"), "", "")
	pos, err := parseArgs(flags, args)
	if err != nil {
		return err
	}
	if *recipients == (*install != "") || *recipients && len(pos) != 0 || *install != "" && len(pos) != 1 {
		return errors.New("stack encrypt must be run from the drover CLI\n\n" + usage)
	}
	s, ok := db[name]
	if !ok {
		return fmt.Errorf("unregistered stack %q", name)
	}
	if s.File == nil {
		return missingComposeFile(s.Owner)
	}
	if *recipients {
		sec, err := stackSecretFile(stacks, s.File.Path, *secret)
		if err != nil {
			return err
		}
		keys, err := st.nodeRecipients(st.secretNodes(sec))
		if err != nil {
			return err
		}
		for _, k := range keys {
			fmt.Fprintln(output, k)
		}
		return nil
	}
	key := pos[0]
	if !secretName.MatchString(key) {
		return fmt.Errorf("key %q must match %s", key, secretName)
	}
	var sealed [][]byte
	for part := range strings.SplitSeq(*install, ",") {
		b, err := base64.StdEncoding.DecodeString(part)
		if err != nil {
			return err
		}
		sealed = append(sealed, b)
	}
	// Pulling first avoids conflicts; pushStacks still merges if it fails.
	if err := pullStacksWait(ctx, stacks); err != nil && !errors.Is(err, errNoCheckout) && !errors.Is(err, plumbing.ErrReferenceNotFound) {
		warnf(output, "git pull: %v", err)
	}
	if err := st.checkStacks(stacks); err != nil {
		return err
	}
	sec, err := stackSecretFile(stacks, s.File.Path, *secret)
	if err != nil {
		return err
	}
	params := setParams{Key: key, Value: sealed[0], Values: sealed}
	var candidates []string
	exists := true
	params.Content, err = os.ReadFile(sec.path)
	switch {
	case errors.Is(err, fs.ErrNotExist) || err == nil && blankSecrets(params.Content):
		exists = err == nil
		params.Content = nil
		if params.Recipients, err = st.nodeRecipients(st.secretNodes(sec)); err != nil {
			return err
		}
		candidates = st.decrypters(st.secretNodes(sec), params.Recipients)
	case err != nil:
		return err
	default:
		have, err := sopsRecipients(params.Content)
		if err != nil {
			return fmt.Errorf("%s: %w", sec.path, err)
		}
		candidates = st.decrypters(st.secretNodes(sec), have)
	}
	doc, err := callDecrypter(candidates, "secrets.set", params)
	if err != nil {
		return fmt.Errorf("set %s in %s: %w", key, sec.path, err)
	}
	raw := []byte(doc + "\n")
	if exists {
		err = replaceFile(sec.path, raw)
	} else if err = os.MkdirAll(filepath.Dir(sec.path), 0755); err == nil {
		err = os.WriteFile(sec.path, raw, 0644)
	}
	if err != nil {
		return err
	}
	if err := commitFiles(ctx, stacks, fmt.Sprintf("Set %s secret %s", name, key), []string{sec.path}); err != nil {
		return err
	}
	fmt.Fprintf(output, "set %s in %s\n", key, sec.path)
	changed, pending, err := st.rekeyStacks(ctx, stacks)
	if msg := rekeyWarning(changed, pending); msg != "" {
		warnf(output, "%s", msg)
	}
	return err
}

// stackSecretFile returns the named file secret of the Compose file, or its
// only one when name is empty.
func stackSecretFile(stacks, file, name string) (checkoutSecret, error) {
	secrets, err := composeSecrets(stacks, file)
	if err != nil {
		return checkoutSecret{}, err
	}
	if name != "" {
		i := slices.IndexFunc(secrets, func(s checkoutSecret) bool { return s.name == name })
		if i < 0 {
			return checkoutSecret{}, fmt.Errorf("no file secret %s in the stacks checkout for %s", name, file)
		}
		return secrets[i], nil
	}
	switch len(secrets) {
	case 0:
		return checkoutSecret{}, fmt.Errorf("%s declares no file secret in the stacks checkout", file)
	case 1:
		return secrets[0], nil
	}
	var names []string
	for _, s := range secrets {
		names = append(names, s.name)
	}
	return checkoutSecret{}, fmt.Errorf("choose a secret with --secret: %s", strings.Join(names, ", "))
}

type setParams struct {
	// Content is the current document; when empty a new one is encrypted to Recipients.
	Content    []byte
	Recipients []string
	Key        string
	// Value is age-encrypted to the host.
	Value []byte
	// Values holds Value encrypted separately to each kind of key; builds
	// before post-quantum keys read only Value.
	Values [][]byte `json:",omitempty"`
}

// opSecretsSet returns the document with Key set to the decrypted Value,
// re-encrypted to the same recipients.
func opSecretsSet(n nodeCtx, p setParams) (string, error) {
	if len(p.Content) > sops.MaxDocumentSize {
		return "", fmt.Errorf("document exceeds the %d byte limit", sops.MaxDocumentSize)
	}
	ids, err := n.identities()
	if err != nil {
		return "", sopsError("set", err)
	}
	sealed := p.Values
	if len(sealed) == 0 {
		sealed = [][]byte{p.Value}
	}
	var r io.Reader
	for _, v := range sealed {
		if r, err = age.Decrypt(bytes.NewReader(v), ids...); err == nil {
			break
		}
	}
	if err != nil {
		return "", sopsError("set", fmt.Errorf("decrypt value: %w", err))
	}
	value, err := io.ReadAll(io.LimitReader(r, int64(sops.DefaultLimits.MaxValueSize)+1))
	if err != nil {
		return "", sopsError("set", fmt.Errorf("decrypt value: %w", err))
	}
	if !utf8.Valid(value) {
		return "", sopsError("set", errors.New("value is not UTF-8"))
	}
	var secrets []sops.Secret
	recipients := p.Recipients
	if len(p.Content) > 0 {
		if secrets, err = sops.Decrypt(p.Content, ids, sops.DefaultLimits); err != nil {
			return "", sopsError("set", err)
		}
		if recipients, err = sops.Recipients(p.Content); err != nil {
			return "", sopsError("set", err)
		}
	}
	if i := slices.IndexFunc(secrets, func(s sops.Secret) bool { return s.Name == p.Key }); i >= 0 {
		secrets[i].Value = string(value)
	} else {
		secrets = append(secrets, sops.Secret{Name: p.Key, Value: string(value)})
	}
	body := &yaml.Node{Kind: yaml.MappingNode}
	for _, s := range secrets {
		body.Content = append(body.Content,
			&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: s.Name},
			&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: s.Value})
	}
	plain, err := yaml.Marshal(body)
	if err != nil {
		return "", err
	}
	out, err := sops.Encrypt(plain, recipients, sops.DefaultLimits)
	if err != nil {
		return "", sopsError("set", err)
	}
	return strings.TrimSpace(string(out)), nil
}
