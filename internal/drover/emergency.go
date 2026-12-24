package drover

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"

	cageid "g5d.dev/runcage/identity"
	"g5d.dev/runcage/sops"
	"gopkg.in/yaml.v3"
)

// Recovering a stack on a node outside its placement takes two steps, as
// only the client holds the backup key: recoverDocuments prints the stack's
// secrets documents and the node's keys, and recoverInstall carries the
// documents back re-encrypted.
const (
	backupKeyFlag    = "--backup-key"
	recoverDocuments = "--documents"
	recoverInstall   = "--install"

	documentLine  = "document "
	recipientLine = "recipient "
)

type recoveredDocument struct {
	Name string
	// Was is the hash of the document Content replaces.
	Was     string
	Content []byte
}

// backupKeyArg takes the backup key's file out of the args of recover.
func backupKeyArg(args []string) (rest []string, file string, err error) {
	for i := 0; i < len(args); i++ {
		name, value, joined := strings.Cut(args[i], "=")
		if name != backupKeyFlag && name != backupKeyFlag[1:] {
			rest = append(rest, args[i])
			continue
		}
		if !joined {
			if i++; i < len(args) {
				value = args[i]
			}
		}
		if value == "" {
			return nil, "", fmt.Errorf("%s needs the file holding the backup key", backupKeyFlag)
		}
		file = value
	}
	return rest, file, nil
}

// recoverWithBackup runs recover for a node that cannot decrypt the stack's
// secrets, re-encrypting them here with the backup key in file. query runs a
// command and writes its output to w.
func recoverWithBackup(args []string, file string, withoutPeer bool, stdout, stderr io.Writer, query func(args []string, w io.Writer) error) error {
	key, err := os.ReadFile(file)
	if err != nil {
		return err
	}
	ids, err := cageid.Parse(key)
	if err != nil {
		return fmt.Errorf("%s: %w", file, err)
	}
	command := func(extra string) []string {
		c := append(slices.Clone(args), extra)
		if withoutPeer {
			c = append(c, withoutPeerFlag)
		}
		return c
	}
	var reply bytes.Buffer
	if err := query(command(recoverDocuments), &reply); err != nil {
		return err
	}
	var keys []string
	var docs []recoveredDocument
	for line := range strings.Lines(reply.String()) {
		text := strings.TrimSpace(line)
		if r, ok := strings.CutPrefix(text, recipientLine); ok {
			keys = append(keys, r)
		} else if d, ok := strings.CutPrefix(text, documentLine); ok {
			name, body, _ := strings.Cut(d, " ")
			raw, err := base64.StdEncoding.DecodeString(body)
			if err != nil {
				return err
			}
			docs = append(docs, recoveredDocument{Name: name, Content: raw})
		} else if text != "" {
			fmt.Fprint(stderr, line)
		}
	}
	if len(docs) > 0 && len(keys) == 0 {
		return errors.New("no recipients returned for the node")
	}
	for i, d := range docs {
		have, err := sops.Recipients(d.Content)
		if err != nil {
			return fmt.Errorf("secret %s: %w", d.Name, err)
		}
		add := slices.DeleteFunc(slices.Clone(keys), func(k string) bool { return slices.Contains(have, k) })
		out, _, err := sops.Rekey(d.Content, ids, add, nil, sops.DefaultLimits)
		if err != nil {
			return fmt.Errorf("re-encrypt secret %s with %s: %w", d.Name, file, err)
		}
		docs[i].Was, docs[i].Content = sha256Hex(d.Content), append(bytes.TrimSpace(out), '\n')
	}
	raw, err := json.Marshal(docs)
	if err != nil {
		return err
	}
	return query(command(recoverInstall+"="+base64.StdEncoding.EncodeToString(raw)), stdout)
}

// printDocuments prints what recoverWithBackup needs to re-encrypt s's secrets to node.
func (st *store) printDocuments(s Stack, node string) error {
	keys, err := st.nodeRecipients([]string{node})
	if err != nil {
		return err
	}
	for _, k := range keys {
		fmt.Fprintln(output, recipientLine+k)
	}
	for _, f := range s.Secrets {
		raw, err := os.ReadFile(f.Path)
		if err != nil {
			return err
		}
		if !blankSecrets(raw) {
			fmt.Fprintln(output, documentLine+f.Name+" "+base64.StdEncoding.EncodeToString(raw))
		}
	}
	return nil
}

// emergencyPlacement is the change to the stacks checkout that lets a node run a
// stack: its place in the stack's placement, and secrets it can decrypt.
type emergencyPlacement struct {
	node    string
	compose []byte
	secrets map[string][]byte
}

// planPlacement checks the change and returns s as it will be registered. The
// checkout is not changed yet.
func planPlacement(s Stack, node, sealed string) (Stack, *emergencyPlacement, error) {
	if !localNode(node) {
		// Other checkouts cannot get the commit while the repository is down.
		return s, nil, fmt.Errorf("run this on %s, as it changes the stacks checkout there", node)
	}
	if hash, err := stackHash(s.File.Path); err != nil {
		return s, nil, err
	} else if hash != s.File.Hash {
		return s, nil, fmt.Errorf("%s differs from the registered revision; commit or revert it, and refresh", s.File.Path)
	}
	e := &emergencyPlacement{node: node, secrets: map[string][]byte{}}
	if !slices.Contains(s.Meta.Placement.Nodes, node) {
		raw, err := os.ReadFile(s.File.Path)
		if err != nil {
			return s, nil, err
		}
		if e.compose, err = addPlacementNode(raw, node); err != nil {
			return s, nil, fmt.Errorf("%s: %w", s.File.Path, err)
		}
		s.Meta.Placement.Nodes = append(slices.Clone(s.Meta.Placement.Nodes), node)
	}
	var docs []recoveredDocument
	if sealed != "" {
		raw, err := base64.StdEncoding.DecodeString(sealed)
		if err == nil {
			err = json.Unmarshal(raw, &docs)
		}
		if err != nil {
			return s, nil, err
		}
	}
	s.Secrets = slices.Clone(s.Secrets)
	for i, f := range s.Secrets {
		current, err := os.ReadFile(f.Path)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return s, nil, err
		}
		if blankSecrets(current) {
			continue
		}
		s.Secrets[i].Content = current
		d := slices.IndexFunc(docs, func(d recoveredDocument) bool { return d.Name == f.Name })
		if d < 0 {
			if _, err := call[string](node, "secrets.check.v2", secretParams{Content: current}); err != nil {
				return s, nil, fmt.Errorf("%s cannot decrypt secret %s; give the backup key with %s FILE: %w", node, f.Name, backupKeyFlag, err)
			}
			continue
		}
		next := docs[d].Content
		if err := checkReencrypted(current, next, docs[d].Was); err != nil {
			return s, nil, fmt.Errorf("secret %s: %w", f.Name, err)
		}
		if !bytes.Equal(current, next) {
			s.Secrets[i].Content, e.secrets[f.Path] = next, next
		}
	}
	return s, e, nil
}

// checkReencrypted checks that next is current for more recipients, as far as
// that can be told without decrypting current.
func checkReencrypted(current, next []byte, was string) error {
	if sha256Hex(current) != was {
		return errors.New("the document changed meanwhile; run the command again")
	}
	have, err := sopsRecipients(current)
	if err != nil {
		return err
	}
	got, err := sopsRecipients(next)
	if err != nil {
		return err
	}
	for _, r := range have {
		if !slices.Contains(got, r) {
			return fmt.Errorf("the new document leaves out recipient %s", r)
		}
	}
	oldKeys, err := documentKeys(current)
	if err != nil {
		return err
	}
	newKeys, err := documentKeys(next)
	if err != nil {
		return err
	}
	if !slices.Equal(oldKeys, newKeys) {
		return errors.New("the new document holds other keys")
	}
	return nil
}

// place makes the change, commits it on this node and registers the result.
// owner, moves and pending work of s are kept.
func (st *store) place(ctx context.Context, name string, s Stack, e *emergencyPlacement, write func(Stack) error) (Stack, error) {
	stacks := filepath.Join(st.dir, stacksName)
	var changed []string
	put := func(path string, raw []byte) error {
		changed = append(changed, path)
		return replaceFile(path, raw)
	}
	if e.compose != nil {
		if err := put(s.File.Path, e.compose); err != nil {
			return s, err
		}
	}
	for _, f := range s.Secrets {
		if raw, ok := e.secrets[f.Path]; ok {
			if err := put(f.Path, raw); err != nil {
				return s, err
			}
		}
	}
	if len(changed) == 0 {
		return s, nil
	}
	if err := commitFiles(ctx, stacks, fmt.Sprintf("Allow %s on %s", name, e.node), changed); err != nil {
		return s, fmt.Errorf("commit %s: %w", strings.Join(changed, ", "), err)
	}
	if err := st.checkStacks(stacks); err != nil {
		return s, err
	}
	next, _, err := importFile(s.File.Path, e.node)
	if err != nil {
		return s, err
	}
	st.placeOnMembers(&next)
	next.Owner, next.Move, next.Drain, next.Pending, next.DrainedFrom, next.Held, next.Maintenance, next.Rename = s.Owner, s.Move, s.Drain, s.Pending, s.DrainedFrom, s.Held, s.Maintenance, s.Rename
	step(output, name, "committed its placement on ", nodeSpan(e.node), " to "+stacks)
	return next, write(next)
}

// addPlacementNode adds node to x-drover's placement nodes in a Compose file,
// leaving the rest of the file as it is.
func addPlacementNode(raw []byte, node string) ([]byte, error) {
	manual := fmt.Errorf("cannot add %s to x-drover placement.nodes; edit and commit the file", node)
	var doc struct {
		Meta struct {
			Placement struct{ Nodes yaml.Node }
		} `yaml:"x-drover"`
	}
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return nil, err
	}
	seq := doc.Meta.Placement.Nodes
	if seq.Kind != yaml.SequenceNode || len(seq.Content) == 0 {
		return nil, manual
	}
	last := seq.Content[len(seq.Content)-1]
	lines := bytes.SplitAfter(raw, []byte("\n"))
	if last.Kind != yaml.ScalarNode || last.Line < 1 || last.Line > len(lines) {
		return nil, manual
	}
	line := lines[last.Line-1]
	start, size := last.Column-1, len(last.Value)
	if last.Style&(yaml.SingleQuotedStyle|yaml.DoubleQuotedStyle) != 0 {
		size += 2
	}
	if start+size > len(line) {
		return nil, manual
	}
	var edited []byte
	if seq.Style&yaml.FlowStyle != 0 {
		edited = slices.Concat(line[:start+size], []byte(", "+node), line[start+size:])
	} else {
		edited = slices.Concat(bytes.TrimRight(line, "\r\n"), []byte("\n"), line[:start], []byte(node+"\n"))
	}
	lines[last.Line-1] = edited
	out := bytes.Join(lines, nil)
	if !onlyAddsNode(raw, out, node) {
		return nil, manual
	}
	return out, nil
}

// onlyAddsNode reports whether next is old with node appended to the placement.
func onlyAddsNode(old, next []byte, node string) bool {
	split := func(raw []byte) (map[string]any, []any) {
		var doc map[string]any
		if yaml.Unmarshal(raw, &doc) != nil {
			return nil, nil
		}
		meta, _ := doc["x-drover"].(map[string]any)
		placement, _ := meta["placement"].(map[string]any)
		nodes, _ := placement["nodes"].([]any)
		delete(placement, "nodes")
		return doc, nodes
	}
	a, before := split(old)
	b, after := split(next)
	return a != nil && reflect.DeepEqual(a, b) && reflect.DeepEqual(append(slices.Clone(before), node), after)
}
