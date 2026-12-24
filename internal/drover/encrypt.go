package drover

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"

	"g5d.dev/runcage/sops"
)

// recipientsCommand is the locked command encrypt uses to look up keys, so
// the plaintext never leaves the client.
const recipientsCommand = "recipients"

// nodeRecipients returns the age keys of nodes and the backup key, recording
// keys fetched from the nodes.
func (st *store) nodeRecipients(nodes []string) ([]string, error) {
	var failures []error
	keys, fetched := st.recipientsFor(nodes, &failures)
	if fetched {
		if err := st.save(st.state.Stacks); err != nil {
			failures = append(failures, err)
		}
	}
	if err := errors.Join(failures...); err != nil {
		return nil, err
	}
	for _, n := range nodes {
		if len(st.state.NodeKeys[n]) == 0 {
			return nil, fmt.Errorf("%s has no usable age key", n)
		}
	}
	if b := st.state.Recipients[backupRecipient]; b != "" {
		keys = append(keys, b)
	}
	return keys, nil
}

// encrypt encrypts a plaintext secrets document to nodes and the backup key.
// query runs the recipients command and writes its output to w; lines other
// than keys, such as warnings, are passed to stderr.
func encrypt(args []string, withoutPeer bool, stdin io.Reader, stdout, stderr io.Writer, query func(args []string, w io.Writer) error) error {
	flags := newFlags("encrypt")
	nodeList := flags.String("nodes", "", "comma-separated nodes to encrypt to")
	out := flags.String("output", "", "file to create instead of writing to stdout")
	if err := flags.Parse(args); err != nil {
		return fmt.Errorf("%w\n\n%s", err, usage)
	}
	var nodes []string
	for n := range strings.SplitSeq(*nodeList, ",") {
		if n = strings.TrimSpace(n); n != "" && !slices.Contains(nodes, n) {
			nodes = append(nodes, n)
		}
	}
	if len(nodes) == 0 || flags.NArg() > 1 {
		return errors.New(usage)
	}
	var plaintext []byte
	var err error
	if input := flags.Arg(0); input == "" || input == "-" {
		plaintext, err = io.ReadAll(stdin)
	} else {
		plaintext, err = os.ReadFile(input)
	}
	if err != nil {
		return err
	}

	q := append([]string{recipientsCommand}, nodes...)
	if withoutPeer {
		q = append(q, withoutPeerFlag)
	}
	var keys bytes.Buffer
	if err = query(q, &keys); err != nil {
		return err
	}
	recipients := parseRecipients(keys.String(), stderr)
	if len(recipients) < len(nodes) {
		return fmt.Errorf("expected at least %d recipients, got %d", len(nodes), len(recipients))
	}

	doc, err := sops.Encrypt(plaintext, recipients, sops.DefaultLimits)
	if err != nil {
		return err
	}
	if names, err := documentKeys(doc); err == nil {
		for _, n := range names {
			if !secretName.MatchString(n) {
				warnf(stderr, "key %q cannot be a runcage secret file; select other keys with %skeys", n, annotationPrefix)
			}
		}
	}
	if *out == "" {
		_, err = stdout.Write(doc)
		return err
	}
	f, err := os.OpenFile(*out, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0644)
	if err != nil {
		return err
	}
	if _, err = f.Write(doc); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

func parseRecipients(reply string, stderr io.Writer) []string {
	var recipients []string
	for line := range strings.Lines(reply) {
		r := strings.TrimSpace(line)
		if _, err := sops.ParseRecipient(r); err == nil {
			recipients = append(recipients, r)
		} else if r != "" {
			fmt.Fprint(stderr, line)
		}
	}
	return recipients
}
