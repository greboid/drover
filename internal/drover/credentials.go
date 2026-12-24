package drover

import (
	"bufio"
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

	cageid "g5d.dev/runcage/identity"
	"g5d.dev/runcage/sops"
	"golang.org/x/term"
	"gopkg.in/yaml.v3"

	"g5d.dev/drover/internal"
)

// credentials returns the named values from the environment, else from the
// credentials file, which is decrypted only when a value is missing.
func credentials(cfg internal.Config, dir string, names ...string) (map[string]string, error) {
	out := map[string]string{}
	var missing []string
	for _, n := range names {
		if v := os.Getenv(n); v != "" {
			out[n] = v
		} else {
			missing = append(missing, n)
		}
	}
	if len(missing) == 0 {
		return out, nil
	}
	values, err := readCreds(cfg, dir)
	if err != nil {
		return nil, err
	}
	for _, n := range missing {
		if v := values[n]; v != "" {
			out[n] = v
		}
	}
	return out, nil
}

func credsFile(cfg internal.Config, stacks string) (string, bool, error) {
	if cfg.Credentials.File == "" {
		return "", false, nil
	}
	file := filepath.Join(stacks, cfg.Credentials.File)
	_, err := os.Stat(file)
	if errors.Is(err, fs.ErrNotExist) {
		return file, false, nil
	}
	return file, err == nil, err
}

// readCreds decrypts the credentials file in dir's stacks checkout; a
// missing file has no values.
func readCreds(cfg internal.Config, dir string) (map[string]string, error) {
	file, ok, err := credsFile(cfg, filepath.Join(dir, stacksName))
	if err != nil || !ok {
		return map[string]string{}, err
	}
	raw, err := os.ReadFile(file)
	var secrets []sops.Secret
	if err == nil {
		secrets, err = decryptDocument(localCtx(), raw)
	}
	if err != nil {
		return nil, fmt.Errorf("decrypt %s: %w", file, err)
	}
	values := make(map[string]string, len(secrets))
	for _, s := range secrets {
		values[s.Name] = s.Value
	}
	return values, nil
}

var credNames = []struct {
	name   string
	hidden bool
}{{"MYDNSHOST_API_USER", false}, {"MYDNSHOST_API_KEY", true}, {"GIT_TOKEN", true}, {"NOTIFY_KEY", true}, {"NOTIFY_SECRET", true}, {resticURLName, true}, {resticPasswordName, true}}

// promptCreds asks for each credential and returns the file encrypted to
// this host's key. A blank answer keeps the current value.
func promptCreds(cfg internal.Config, dir string, ask func(prompt string, hidden bool) (string, error)) ([]byte, error) {
	values, err := readCreds(cfg, dir)
	if err != nil {
		return nil, fmt.Errorf("%w; run creds on a host whose key it is encrypted to", err)
	}
	for _, c := range credNames {
		prompt := c.name
		if values[c.name] != "" {
			prompt += " (blank keeps the current value)"
		}
		v, err := ask(prompt+": ", c.hidden)
		if err != nil {
			return nil, err
		}
		if v != "" {
			values[c.name] = v
		}
	}
	if len(values) == 0 {
		return nil, errors.New("no credentials given")
	}
	plain, err := yaml.Marshal(values)
	if err != nil {
		return nil, err
	}
	ids, err := localCtx().identities()
	if err != nil {
		return nil, err
	}
	out, err := sops.Encrypt(plain, cageid.Recipients(ids), sops.DefaultLimits)
	if err != nil {
		return nil, fmt.Errorf("encrypt credentials: %w", err)
	}
	return append(bytes.TrimSpace(out), '\n'), nil
}

// terminalAsk reads answers from in, without echo for hidden values on a terminal.
func terminalAsk(in *os.File, w io.Writer) func(string, bool) (string, error) {
	r := bufio.NewReader(in)
	return func(prompt string, hidden bool) (string, error) {
		fmt.Fprint(w, prompt)
		if hidden && term.IsTerminal(int(in.Fd())) {
			b, err := term.ReadPassword(int(in.Fd()))
			fmt.Fprintln(w)
			return strings.TrimSpace(string(b)), err
		}
		line, err := r.ReadString('\n')
		if err != nil && (err != io.EOF || line == "") {
			return "", fmt.Errorf("read %s: %w", strings.TrimSuffix(prompt, ": "), err)
		}
		return strings.TrimSpace(line), nil
	}
}

// installCreds writes an encrypted credentials file to the checkout, commits
// it, then rekeys it to every coordinator and pushes.
func (st *store) installCreds(ctx context.Context, stacks, encoded string) error {
	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return err
	}
	if _, err := sopsRecipients(raw); err != nil {
		return fmt.Errorf("credentials: %w", err)
	}
	if err := st.checkStacks(stacks); err != nil {
		return err
	}
	file, ok, err := credsFile(st.cfg, stacks)
	if err != nil {
		return err
	}
	if ok {
		err = replaceFile(file, raw)
	} else if err = os.MkdirAll(filepath.Dir(file), 0755); err == nil {
		err = os.WriteFile(file, raw, 0644)
	}
	if err != nil {
		return err
	}
	if err := commitFiles(ctx, stacks, "Update credentials", []string{file}); err != nil {
		return err
	}
	fmt.Fprintf(output, "wrote %s\n", file)
	changed, pending, err := st.rekeyStacks(ctx, stacks)
	if msg := rekeyWarning(changed, pending); msg != "" {
		warnf(output, "%s", msg)
	}
	return err
}

func (st *store) credsSecret(stacks string) (checkoutSecret, bool, error) {
	path, ok, err := credsFile(st.cfg, stacks)
	if err != nil || !ok {
		return checkoutSecret{}, false, err
	}
	nodes := slices.Clone(st.state.Coordinators)
	if !slices.ContainsFunc(nodes, localNode) {
		nodes = append(nodes, localName())
	}
	return checkoutSecret{path: path, nodes: nodes}, true, nil
}
