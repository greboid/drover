package drover

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os/exec"
	"slices"
	"strings"
	"time"

	cageid "g5d.dev/runcage/identity"
	"github.com/docker/cli/cli/command"
	"github.com/moby/moby/client"
)

// keyTimeout bounds a runcage key command, which may unseal a TPM credential.
const keyTimeout = 2 * time.Minute

// runcageKey runs `runcage key ARGS...` with the runcage registered as
// Docker's runtime and returns its output. Tests replace it.
var runcageKey = func(n nodeCtx, args ...string) (string, error) {
	path, err := withDocker(n, "info", func(ctx context.Context, d *command.DockerCli) (string, error) {
		r, err := d.Client().Info(ctx, client.InfoOptions{})
		return r.Info.Runtimes["runcage"].Path, err
	})
	if err != nil {
		return "", err
	}
	if path == "" {
		return "", errors.New("docker has no runcage runtime with a path")
	}
	ctx, cancel := context.WithTimeout(n.ctx, keyTimeout)
	defer cancel()
	var out, stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, path, append([]string{"key"}, args...)...)
	cmd.Stdout, cmd.Stderr = &out, &stderr
	if err := cmd.Run(); err != nil {
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			return "", errors.New(msg)
		}
		return "", fmt.Errorf("runcage key %s: %w", args[0], err)
	}
	return out.String(), nil
}

// restartDocker queues a restart of docker.service, so runcage loads the credential.
// It does not wait: drover.service requires docker.service, so the restart stops drover too.
// Tests replace it.
var restartDocker = func(n nodeCtx) error {
	ctx, cancel := context.WithTimeout(n.ctx, time.Minute)
	defer cancel()
	out, err := exec.CommandContext(ctx, "systemctl", "restart", "--no-block", "docker.service").CombinedOutput()
	if err != nil {
		return fmt.Errorf("restart docker.service: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// nodeKeys are the keys of a node's credential and those runcage has loaded.
type nodeKeys struct {
	Credential, Loaded []string
	LoadError          string `json:",omitempty"`
}

func opIdentityKeys(n nodeCtx, _ none) (nodeKeys, error) {
	out, err := runcageKey(n, "list")
	if err != nil {
		return nodeKeys{}, err
	}
	k := nodeKeys{Credential: strings.Fields(out)}
	if ids, err := n.identities(); err != nil {
		k.LoadError = err.Error()
	} else {
		k.Loaded = cageid.Recipients(ids)
	}
	return k, nil
}

type keyParams struct {
	Recipient, WithKey string
	X25519             bool
}

func keyArgs(p keyParams) []string {
	var args []string
	if p.WithKey != "" {
		args = append(args, "--with-key", p.WithKey)
	}
	if p.X25519 {
		args = append(args, "--x25519")
	}
	return args
}

func opIdentityKeyAdd(n nodeCtx, p keyParams) (string, error) {
	out, err := runcageKey(n, append([]string{"add"}, keyArgs(p)...)...)
	if err != nil {
		return "", err
	}
	fields := strings.Fields(out)
	if len(fields) != 1 {
		return "", fmt.Errorf("runcage key add printed %d fields, not a recipient", len(fields))
	}
	return fields[0], nil
}

func opIdentityKeyRemove(n nodeCtx, p keyParams) (none, error) {
	if !strings.HasPrefix(p.Recipient, "age1") || strings.ContainsAny(p.Recipient, " \t\n") {
		return none{}, fmt.Errorf("invalid recipient %q", p.Recipient)
	}
	_, err := runcageKey(n, append(append([]string{"remove"}, keyArgs(p)...), p.Recipient)...)
	return none{}, err
}

func opDockerRestart(n nodeCtx, _ none) (none, error) { return none{}, restartDocker(n) }

// shortKey abbreviates a recipient, as post-quantum ones run to thousands of characters.
func shortKey(r string) string {
	if len(r) <= 40 {
		return r
	}
	return r[:20] + "…" + r[len(r)-12:]
}

// matchKey finds the one key in keys that is, starts or ends with arg.
func matchKey(keys []string, arg string) (string, error) {
	if slices.Contains(keys, arg) {
		return arg, nil
	}
	var found []string
	for _, k := range keys {
		if len(arg) >= 8 && (strings.HasPrefix(k, arg) || strings.HasSuffix(k, arg)) {
			found = append(found, k)
		}
	}
	switch len(found) {
	case 1:
		return found[0], nil
	case 0:
		return "", fmt.Errorf("no key matches %q; give the key, or at least 8 characters of its start or end", arg)
	}
	return "", fmt.Errorf("%q matches %d keys; give more of it", arg, len(found))
}

// keysReport is node key list: each key of a node's credential, those
// runcage loaded, and those drover recorded for it.
type keysReport struct {
	Node      string
	Keys      []keyRow
	LoadError string `json:",omitempty"`
	// Full prints whole keys rather than abbreviations.
	Full    bool     `json:",omitempty"`
	Actions []action `json:",omitempty"`
}

type keyRow struct {
	Key                                   string
	Credential, Loaded, Recorded, Retired bool     `json:",omitempty"`
	Actions                               []action `json:",omitempty"`
}

func keyListCommand(node string, args []string, st stateFile, w io.Writer) error {
	flags := newFlags("key list")
	full := flags.Bool("full", false, "print whole keys")
	if err := parseFlags(flags, args); err != nil {
		return err
	}
	k, err := call[nodeKeys](node, "identity.keys", nil)
	if err != nil {
		return err
	}
	var recorded []string
	for n, keys := range st.NodeKeys {
		if strings.EqualFold(n, node) {
			recorded = keys
		}
	}
	all := slices.Concat(k.Credential, k.Loaded, recorded)
	slices.Sort(all)
	all = slices.Compact(all)
	r := keysReport{Node: node, LoadError: k.LoadError, Full: *full, Actions: keyActions(node)}
	for _, key := range all {
		row := keyRow{Key: key, Credential: slices.Contains(k.Credential, key), Loaded: slices.Contains(k.Loaded, key),
			Recorded: slices.Contains(recorded, key), Retired: slices.Contains(st.Retired, key)}
		if row.Credential {
			row.Actions = keyRowActions(node, key)
		}
		r.Keys = append(r.Keys, row)
	}
	raw, err := json.Marshal(r)
	if err != nil {
		return err
	}
	// Text is what clients without the keys report print.
	emit(w, message{Kind: msgKeys, Data: raw, Text: renderReport(raw, renderKeys)})
	return nil
}

func keyOptions(verb string) []actionOption {
	return []actionOption{
		{Flag: "--with-key", Label: "systemd-creds key to seal the credential with", Value: "auto"},
		{Flag: "--restart", Label: "Restart docker.service afterwards so runcage " + map[string]string{"add": "loads", "remove": "drops"}[verb] + " the key; every container restarts"},
	}
}

func keyActions(node string) []action {
	cmd := func(extra ...string) []string { return append([]string{"node", node, "key"}, extra...) }
	return []action{
		act("add", "add key", cmd("add")...).confirm("Add a post-quantum key to " + node + "'s credential? It is used once docker.service restarts.").options(keyOptions("add")...),
		act("add-x25519", "add X25519 key", cmd("add", "--x25519")...).confirm("Add an X25519 key to " + node + "'s credential? It is used once docker.service restarts.").options(keyOptions("add")...),
		act("reload", "reload keys", cmd("reload")...).confirm("Restart docker.service on " + node + " so runcage loads its credential? Every container on " + node + " restarts."),
	}
}

func keyRowActions(node, key string) []action {
	cmd := func(extra ...string) []string { return append([]string{"node", node, "key", "remove"}, extra...) }
	short := shortKey(key)
	return []action{
		act("remove", "remove", cmd(key)...).confirm("Remove " + short + " from " + node + "'s credential? It is refused while secrets need it.").options(keyOptions("remove")...),
		act("remove-force", "remove even if secrets need it", cmd("--force", key)...).confirm("Remove " + short + " from " + node + "'s credential even if secrets are not yet encrypted to another of its keys? Stacks may fail to read their secrets.").options(keyOptions("remove")...),
	}
}

func renderKeys(b *strings.Builder, r keysReport) {
	keysTable(r).write(b)
	if r.LoadError != "" {
		b.WriteString(warnStyle.bold().render("warning:") + " loaded keys: " + r.LoadError + "\n")
	}
}

func keysTable(r keysReport) *table {
	var t table
	t.header("KEY", "CREDENTIAL", "LOADED", "RECORDED")
	yes := func(v bool) string {
		if v {
			return goodSpan("yes").render()
		}
		return dimSpan("no").render()
	}
	for _, k := range r.Keys {
		shown := shortKey(k.Key)
		if r.Full {
			shown = k.Key
		}
		recorded := yes(k.Recorded)
		if k.Retired {
			recorded = warnSpan("retired").render()
		}
		t.row(shown, yes(k.Credential), yes(k.Loaded), recorded)
	}
	return &t
}

// uncovered lists the secrets files of stacks placed on node that none of keep can decrypt.
func uncovered(st stateFile, node string, keep []string) []string {
	var out []string
	for _, name := range slices.Sorted(maps.Keys(st.Stacks)) {
		s := st.Stacks[name]
		if !slices.ContainsFunc(s.Meta.Placement.Nodes, func(n string) bool { return strings.EqualFold(n, node) }) {
			continue
		}
		for _, f := range s.Secrets {
			if blankSecrets(f.Content) {
				continue
			}
			have, err := sopsRecipients(f.Content)
			if err != nil || !slices.ContainsFunc(keep, func(r string) bool { return slices.Contains(have, r) }) {
				out = append(out, name+": "+f.Path)
			}
		}
	}
	return out
}

func keyCommand(node string, args []string, st stateFile) error {
	if len(args) == 0 {
		return errors.New(usage)
	}
	verb := args[0]
	flags := newFlags("key " + verb)
	var p keyParams
	restart := verb == "reload"
	force := false
	switch verb {
	case "add":
		flags.StringVar(&p.WithKey, "with-key", "auto", "systemd-creds key to seal with")
		flags.BoolVar(&p.X25519, "x25519", false, "add an X25519 identity instead of a post-quantum hybrid one")
		flags.BoolVar(&restart, "restart", false, "restart docker.service so runcage loads the key")
	case "remove":
		flags.StringVar(&p.WithKey, "with-key", "auto", "systemd-creds key to seal with")
		flags.BoolVar(&restart, "restart", false, "restart docker.service so runcage drops the key")
		flags.BoolVar(&force, "force", false, "remove a key that secrets still need")
	case "reload":
	default:
		return fmt.Errorf("unknown key action %q; use list, add, remove or reload", verb)
	}
	pos, err := parseArgs(flags, args[1:])
	if err != nil {
		return err
	}
	if len(pos) != map[string]int{"add": 0, "remove": 1, "reload": 0}[verb] {
		return errors.New(usage)
	}
	switch verb {
	case "add":
		r, err := call[string](node, "identity.key-add", p)
		if err != nil {
			return err
		}
		step(output, node, "added key ", shortKey(r))
	case "remove":
		k, err := call[nodeKeys](node, "identity.keys", nil)
		if err != nil {
			return err
		}
		if p.Recipient, err = matchKey(k.Credential, pos[0]); err != nil {
			return err
		}
		keep := slices.DeleteFunc(slices.Clone(k.Credential), func(r string) bool { return r == p.Recipient })
		if missing := uncovered(st, node, keep); len(missing) > 0 && !force {
			return fmt.Errorf("secrets not yet encrypted to another key of %s: %s; reload after adding a key and wait for the rekey, or use --force", node, strings.Join(missing, ", "))
		}
		if _, err = call[none](node, "identity.key-remove", p); err != nil {
			return err
		}
		step(output, node, "removed key ", shortKey(p.Recipient))
	}
	if !restart {
		step(output, node, "restart docker.service to load the credential: drover node "+node+" key reload")
		return nil
	}
	if _, err := call[none](node, "docker.restart", nil); err != nil {
		return err
	}
	step(output, node, "docker.service restarting, drover on "+node+" restarts with it; drover rekeys secrets within a minute")
	return nil
}
