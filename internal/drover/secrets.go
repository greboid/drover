package drover

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"g5d.dev/runcage/sops"
	"gopkg.in/yaml.v3"

	"g5d.dev/drover/internal"
)

// runtime is the OCI runtime that decrypts a service's secret document.
const runtime = "runcage"

// sopsDir holds the encrypted document inside a runcage container.
const sopsDir = "/run/sops"

const annotationPrefix = "g5d.dev/runcage/"

var (
	annotations = []string{annotationPrefix + "keys", annotationPrefix + "owner"}
	// secretName is runcage's rule for keys that become files.
	secretName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	ownerID    = regexp.MustCompile(`^[0-9]+:[0-9]+$`)
)

// SecretFile is the sops-encrypted file of one Compose secret, cached at
// registration.
type SecretFile struct {
	Name    string
	Path    string
	Content []byte
}

// checkSecrets accepts file secrets in the stacks checkout, each mounted as
// the single document of a runcage service.
func (p *Project) checkSecrets() error {
	stacks := checkoutDir()
	for k, v := range p.Secrets {
		if v.External || v.Environment != "" || v.Content != "" || v.File == "" {
			return fmt.Errorf("secret %s must be a file", k)
		}
		if rel, err := filepath.Rel(stacks, v.File); err != nil || !filepath.IsAbs(v.File) || !filepath.IsLocal(rel) {
			return fmt.Errorf("secret %s: file must be in the stacks checkout %s", k, stacks)
		}
	}
	for _, w := range p.workloads() {
		v := w.Service
		if v.Provider != nil {
			return fmt.Errorf("provider %s is not supported", w)
		}
		for name, value := range v.Annotations {
			if !strings.HasPrefix(name, annotationPrefix) {
				continue
			}
			if !slices.Contains(annotations, name) {
				return fmt.Errorf("%s: unsupported annotation %s", w, name)
			}
			if name == annotationPrefix+"owner" && !ownerID.MatchString(value) {
				return fmt.Errorf("%s: %s must be numeric uid:gid", w, name)
			}
		}
		if len(v.Secrets) == 0 {
			continue
		}
		if v.Runtime != runtime {
			return fmt.Errorf("%s: secrets need runtime: %s", w, runtime)
		}
		if len(v.Secrets) > 1 {
			return fmt.Errorf("%s: only one secret document is supported", w)
		}
		sec := v.Secrets[0]
		if _, ok := p.Secrets[sec.Source]; !ok {
			return fmt.Errorf("%s: undeclared secret %s", w, sec.Source)
		}
		if path.Dir(path.Clean(sec.Target)) != sopsDir {
			return fmt.Errorf("%s: secret target must be directly under %s", w, sopsDir)
		}
	}
	return nil
}

// selectedKeys returns the keys a service writes, or nil for all.
func (v Service) selectedKeys() []string {
	var keys []string
	for k := range strings.SplitSeq(v.Annotations[annotationPrefix+"keys"], ",") {
		if k = strings.TrimSpace(k); k != "" {
			keys = append(keys, k)
		}
	}
	return keys
}

// documentKeys returns the secret names of an encrypted document, which sops
// stores in plaintext.
func documentKeys(raw []byte) ([]string, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal(raw, &doc); err != nil || len(doc.Content) != 1 || doc.Content[0].Kind != yaml.MappingNode {
		return nil, errors.New("not a sops-encrypted YAML file")
	}
	var keys []string
	m := doc.Content[0]
	for i := 0; i+1 < len(m.Content); i += 2 {
		if k := m.Content[i].Value; k != "sops" {
			keys = append(keys, k)
		}
	}
	return keys, nil
}

// blankSecrets reports whether a secrets document is missing or empty, as
// before its first key is set.
func blankSecrets(raw []byte) bool {
	return len(bytes.TrimSpace(raw)) == 0
}

// checkKeys refuses selected keys that cannot be file names, and with present
// set, those missing from have.
func checkKeys(p Project, secret string, have []string, present bool) error {
	for _, w := range p.workloads() {
		svc := w.Service
		if len(svc.Secrets) == 0 || svc.Secrets[0].Source != secret {
			continue
		}
		keys := svc.selectedKeys()
		if keys == nil {
			keys = have
		}
		for _, key := range keys {
			if present && !slices.Contains(have, key) {
				return fmt.Errorf("%s: key %s is not in the document; add it with drover stack %s encrypt %s", w, key, p.Name, key)
			}
			if !secretName.MatchString(key) {
				return fmt.Errorf("%s: key %q cannot be a secret file name; rename it or leave it out with %skeys", w, key, annotationPrefix)
			}
		}
	}
	return nil
}

func sopsRecipients(raw []byte) ([]string, error) {
	return sops.Recipients(raw)
}

func readSecrets(p Project) ([]SecretFile, error) {
	var files []SecretFile
	for _, k := range slices.Sorted(maps.Keys(p.Secrets)) {
		path := p.Secrets[k].File
		raw, err := os.ReadFile(path)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
		var have []string
		if blankSecrets(raw) {
			raw = nil
		} else if _, err = sopsRecipients(raw); err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		} else if have, err = documentKeys(raw); err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		// Missing keys are refused at start, so stack encrypt can add them.
		if err = checkKeys(p, k, have, false); err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		files = append(files, SecretFile{Name: k, Path: path, Content: raw})
	}
	return files, nil
}

// secretsReady refuses a stack whose secrets document has no keys yet.
func (s Stack) secretsReady(p Project) error {
	for _, f := range s.Secrets {
		if blankSecrets(f.Content) {
			return fmt.Errorf("secret %s has no keys yet; add one with drover stack %s encrypt KEY", f.Name, p.Name)
		}
		have, err := documentKeys(f.Content)
		if err != nil {
			return fmt.Errorf("%s: %w", f.Path, err)
		}
		if err := checkKeys(p, f.Name, have, true); err != nil {
			return fmt.Errorf("%s: %w", f.Path, err)
		}
	}
	return nil
}

func (s Stack) verifySecrets(host string, p Project) error {
	if err := s.secretsReady(p); err != nil {
		return err
	}
	for _, f := range s.Secrets {
		out, err := call[string](host, "secrets.check.v2", secretParams{Content: f.Content})
		if err == nil && out != "valid" {
			err = fmt.Errorf("unexpected output %q", out)
		}
		if err != nil {
			return fmt.Errorf("%s cannot decrypt secret %s: %w", host, f.Name, err)
		}
	}
	return nil
}

func verifyRuntime(host string, p Project) error {
	var want []string
	for _, svc := range p.workloads() {
		if svc.Runtime != "" && !slices.Contains(want, svc.Runtime) {
			want = append(want, svc.Runtime)
		}
	}
	if len(want) == 0 {
		return nil
	}
	have, err := call[[]string](host, "docker.runtimes", nil)
	if err != nil {
		return fmt.Errorf("list runtimes on %s: %w", host, err)
	}
	for _, r := range want {
		if !slices.Contains(have, r) {
			return fmt.Errorf("runtime %s is not registered with Docker on %s", r, host)
		}
	}
	return nil
}

type checkoutSecret struct {
	name  string
	path  string
	nodes []string
	// all marks a secret of a global stack, for every member.
	all bool
}

func (st *store) secretNodes(sec checkoutSecret) []string {
	if !sec.all {
		return sec.nodes
	}
	return st.members()
}

func checkoutSecrets(stacks string) ([]checkoutSecret, error) {
	files, _, err := composeFiles(stacks)
	if err != nil {
		return nil, err
	}
	var out []checkoutSecret
	for _, file := range files {
		secrets, err := composeSecrets(stacks, file)
		if err != nil {
			continue
		}
		for _, sec := range secrets {
			if !slices.ContainsFunc(out, func(c checkoutSecret) bool { return c.path == sec.path }) {
				out = append(out, sec)
			}
		}
	}
	return out, nil
}

// composeSecrets lists the file secrets of a managed Compose file that lie in
// the checkout, sorted by name. Secret files are relative to the Compose file.
func composeSecrets(stacks, file string) ([]checkoutSecret, error) {
	meta, raw, err := readMeta(file)
	if err != nil {
		return nil, err
	}
	var doc struct {
		Secrets map[string]struct{ File string }
	}
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return nil, err
	}
	var out []checkoutSecret
	for _, k := range slices.Sorted(maps.Keys(doc.Secrets)) {
		f := doc.Secrets[k].File
		if f == "" {
			continue
		}
		if !filepath.IsAbs(f) {
			f = filepath.Join(filepath.Dir(file), f)
		}
		f = filepath.Clean(f)
		if rel, err := filepath.Rel(stacks, f); err != nil || !filepath.IsLocal(rel) {
			continue
		}
		out = append(out, checkoutSecret{name: k, path: f, nodes: meta.Placement.Nodes, all: meta.allNodes()})
	}
	return out, nil
}

// recipientsFor returns the keys of nodes. Each node is asked for its
// current keys once per store; an unreachable node keeps its recorded keys.
// It reports whether the recorded keys changed.
func (st *store) recipientsFor(nodes []string, failures *[]error) ([]string, bool) {
	var keys []string
	changed := false
	for _, node := range nodes {
		err, checked := st.keysChecked[node]
		if !checked {
			var c bool
			c, err = st.checkNodeKeys(node)
			changed = changed || c
			if st.keysChecked == nil {
				st.keysChecked = map[string]error{}
			}
			st.keysChecked[node] = err
		}
		recorded := st.state.NodeKeys[node]
		if err != nil && len(recorded) == 0 {
			*failures = append(*failures, err)
		}
		for _, r := range recorded {
			if !slices.Contains(keys, r) {
				keys = append(keys, r)
			}
		}
	}
	return keys, changed
}

// checkNodeKeys records the keys node holds. Keys it no longer holds are
// retired unless another node holds them; retired keys are never added back.
func (st *store) checkNodeKeys(node string) (bool, error) {
	out, err := call[string](node, "secrets.recipient.v2", nil)
	if err != nil {
		return false, fmt.Errorf("read age recipients of %s: %w", node, err)
	}
	held := strings.Fields(out)
	if len(held) == 0 {
		return false, fmt.Errorf("%s: the age identity holds no keys", node)
	}
	var current []string
	for _, r := range held {
		if !strings.HasPrefix(r, "age1") {
			return false, fmt.Errorf("%s: unexpected age recipient %q", node, r)
		}
		if !slices.Contains(st.state.Retired, r) && !slices.Contains(current, r) {
			current = append(current, r)
		}
	}
	if len(current) == 0 {
		return false, fmt.Errorf("%s: every key of the age identity is retired", node)
	}
	recorded := st.state.NodeKeys[node]
	if slices.Equal(recorded, current) {
		return false, nil
	}
	nodeKeys := maps.Clone(st.state.NodeKeys)
	if nodeKeys == nil {
		nodeKeys = map[string][]string{}
	}
	nodeKeys[node] = current
	retired := slices.Clone(st.state.Retired)
	for _, r := range recorded {
		if slices.Contains(held, r) || slices.Contains(retired, r) || heldElsewhere(nodeKeys, node, r) {
			continue
		}
		retired = append(retired, r)
	}
	st.state.NodeKeys, st.state.Retired = nodeKeys, retired
	return true, nil
}

func heldElsewhere(nodeKeys map[string][]string, node, r string) bool {
	for n, keys := range nodeKeys {
		if n != node && slices.Contains(keys, r) {
			return true
		}
	}
	return false
}

// migrateNodeKeys moves node keys recorded before format 5 into NodeKeys.
func (s *stateFile) migrateNodeKeys() {
	for k, r := range s.Recipients {
		node, ok := strings.CutSuffix(k, ":identity")
		if !ok || node == "" {
			continue
		}
		if s.NodeKeys == nil {
			s.NodeKeys = map[string][]string{}
		}
		if !slices.Contains(s.NodeKeys[node], r) {
			s.NodeKeys[node] = append(s.NodeKeys[node], r)
		}
		delete(s.Recipients, k)
	}
}

// rekeyStacks encrypts stack secrets to their placement nodes and the credentials
// file to every coordinator, adds the backup key, removes retired keys, then
// commits and pushes. It reports whether commits remain unpushed.
func (st *store) rekeyStacks(ctx context.Context, stacks string) ([]string, bool, error) {
	secrets, err := checkoutSecrets(stacks)
	if err != nil {
		return nil, false, err
	}
	if creds, ok, err := st.credsSecret(stacks); err != nil {
		return nil, false, err
	} else if ok {
		secrets = append(secrets, creds)
	}
	var failures []error
	var rewritten []string
	recorded := false
	for _, sec := range secrets {
		want, fetched := st.recipientsFor(st.secretNodes(sec), &failures)
		if b := st.state.Recipients[backupRecipient]; b != "" {
			want = append(want, b)
		}
		recorded = recorded || fetched
		raw, err := os.ReadFile(sec.path)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			failures = append(failures, err)
			continue
		}
		// stack encrypt writes the first key to the current recipients.
		if blankSecrets(raw) {
			continue
		}
		have, err := sopsRecipients(raw)
		if err != nil {
			failures = append(failures, fmt.Errorf("%s: %w", sec.path, err))
			continue
		}
		var add, remove []string
		for _, r := range want {
			if !slices.Contains(have, r) && !slices.Contains(add, r) {
				add = append(add, r)
			}
		}
		for _, r := range have {
			if slices.Contains(st.state.Retired, r) {
				remove = append(remove, r)
			}
		}
		if len(add) == 0 && len(remove) == 0 {
			continue
		}
		out, err := st.rekey(sec, raw, have, add, remove)
		if err != nil {
			failures = append(failures, fmt.Errorf("rekey %s: %w", sec.path, err))
			continue
		}
		if err = replaceFile(sec.path, []byte(out+"\n")); err != nil {
			failures = append(failures, err)
			continue
		}
		rewritten = append(rewritten, sec.path)
	}
	if recorded {
		if err := st.save(st.state.Stacks); err != nil {
			failures = append(failures, err)
		}
	}
	if len(rewritten) > 0 {
		if err := commitFiles(ctx, stacks, "Rekey secrets", rewritten); err != nil {
			failures = append(failures, err)
		}
	}
	pending, err := pushStacks(ctx, st.cfg, st.dir, stacks)
	if err != nil {
		failures = append(failures, fmt.Errorf("push stacks: %w", err))
	}
	// Committing or merging moves HEAD.
	if err := st.checkStacks(stacks); err != nil {
		failures = append(failures, err)
	}
	return rewritten, pending, errors.Join(failures...)
}

// rekey re-encrypts the file on a node whose key can decrypt it,
// preferring this host.
func (st *store) rekey(sec checkoutSecret, raw []byte, have, add, remove []string) (string, error) {
	return callDecrypter(st.decrypters(st.secretNodes(sec), have), "secrets.rekey.v2", rekeyParams{Add: add, Remove: remove, Content: raw})
}

func (st *store) decrypters(nodes, have []string) []string {
	var candidates []string
	for _, node := range nodes {
		switch {
		case !slices.ContainsFunc(st.state.NodeKeys[node], func(r string) bool { return slices.Contains(have, r) }):
		case localNode(node):
			candidates = slices.Insert(candidates, 0, node)
		default:
			candidates = append(candidates, node)
		}
	}
	return candidates
}

func callDecrypter(candidates []string, op string, params any) (string, error) {
	if len(candidates) == 0 {
		return "", errors.New("no placement node can decrypt it")
	}
	var failures []error
	for _, node := range candidates {
		out, err := call[string](node, op, params)
		if err == nil {
			return out, nil
		}
		failures = append(failures, fmt.Errorf("%s: %w", node, err))
	}
	return "", errors.Join(failures...)
}

// staleSecrets reports whether a cached secret file lacks a known node key
// or the backup key, or still holds a retired one.
func (s stateFile) staleSecrets() bool {
	for _, stack := range s.Stacks {
		for _, f := range stack.Secrets {
			have, err := sopsRecipients(f.Content)
			if err != nil {
				continue
			}
			for _, node := range stack.Meta.Placement.Nodes {
				for _, r := range s.NodeKeys[node] {
					if !slices.Contains(have, r) {
						return true
					}
				}
			}
			if r := s.Recipients[backupRecipient]; r != "" && !slices.Contains(have, r) {
				return true
			}
			if slices.ContainsFunc(have, func(r string) bool { return slices.Contains(s.Retired, r) }) {
				return true
			}
		}
	}
	return false
}

func replaceFile(path string, raw []byte) error {
	if current, err := os.ReadFile(path); err == nil && bytes.Equal(current, raw) {
		return nil
	}
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	return internal.WriteAtomic(path, raw, info.Mode().Perm())
}

func rekeyWarning(changed []string, pending bool) string {
	var parts []string
	if len(changed) > 0 {
		parts = append(parts, "re-encrypted secrets: "+strings.Join(changed, ", "))
	}
	if pending {
		parts = append(parts, "the stacks repository has unpushed commits; set GIT_TOKEN or push it")
	}
	return strings.Join(parts, "; ")
}
