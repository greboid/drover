package drover

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/transport"
	"gopkg.in/yaml.v3"
)

func (s Stack) postgresParams(service, image, user string) (postgresParams, error) {
	p, err := s.project()
	if err != nil {
		return postgresParams{}, err
	}
	return postgresParams{Project: p.Name, File: s.File.Path, Hash: s.File.Hash, Files: s.checkedFiles(), Service: service, Image: image, User: user}, nil
}

func (remote) postgresCheck(s Stack, p postgresParams) (postgresInfo, error) {
	project, err := s.project()
	if err != nil {
		return postgresInfo{}, err
	}
	if _, err := call[none](s.Owner, "image.pull", pullParams{Ref: p.Image, Platform: project.Services[p.Service].Platform}); err != nil {
		return postgresInfo{}, fmt.Errorf("pull %s: %w", p.Image, err)
	}
	return call[postgresInfo](s.Owner, "postgres.check", p)
}

func (remote) postgresCopy(s Stack, p postgresParams) (postgresCopied, error) {
	return call[postgresCopied](s.Owner, "postgres.copy", p)
}

func (remote) postgresDiscard(s Stack, volume string) error {
	_, err := call[none](s.Owner, "volume.delete", nameParams{volume})
	return err
}

// upgradePostgres moves a service to an image with a later PostgreSQL. The
// data is copied into a new volume, and a commit of the image and volume
// switches the stack to it, so the old data is never changed.
func (st *store) upgradePostgres(ctx context.Context, name string, args []string, db database, stacks string, b backend) error {
	flags := newFlags("postgres-upgrade")
	var opts runOptions
	opts.flags(flags, false)
	flags.BoolVar(&opts.dryRun, "dry-run", false, "copy into a temporary server only")
	user := flags.String("user", "", "superuser of the database")
	pos, err := parseArgs(flags, args)
	if err != nil {
		return err
	}
	if len(pos) != 2 {
		return errors.New(usage)
	}
	service, image := pos[0], pos[1]
	s, err := singleton(db, name)
	if err != nil {
		return err
	}
	p, err := s.project()
	if err != nil {
		return err
	}
	svc, ok := p.Services[service]
	switch {
	case !ok:
		return fmt.Errorf("%s has no service %q", name, service)
	case svc.Image == image:
		return fmt.Errorf("%s already uses %s", service, image)
	case s.Move != nil:
		return errMovePending
	case s.Rename != nil:
		return errRenamePending
	case s.File == nil:
		return missingComposeFile(s.Owner)
	case !slices.Contains(s.Meta.Placement.Nodes, s.Owner):
		return fmt.Errorf("owner %s is outside the placement; move it first", s.Owner)
	case hasNode(s.Held, s.Owner):
		return fmt.Errorf("%s is stopped; start it first, as its data is read from the running server", name)
	}
	host := s.Owner
	if err := pullStacksWait(ctx, stacks); err != nil && !errors.Is(err, errNoCheckout) && !errors.Is(err, plumbing.ErrReferenceNotFound) {
		return fmt.Errorf("git pull: %w", err)
	}
	if err := st.checkStacks(stacks); err != nil {
		return err
	}
	path := s.File.Path
	if file, err := (stackParams{File: path, Hash: s.File.Hash, Files: s.checkedFiles()}).stale(); err != nil {
		return err
	} else if file != "" {
		return fmt.Errorf("%s differs from the registered revision; run drover refresh first", file)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}

	if !opts.dryRun && !localNode(host) {
		if vhost := servesStacks(p, service, stacks); vhost != "" {
			return fmt.Errorf("the stacks repository at %s is served by %s, which this stops; run this on %s", vhost, name, host)
		}
	}
	params, err := s.postgresParams(service, image, *user)
	if err != nil {
		return err
	}
	step(output, name, "checking "+service+" on ", nodeSpan(host))
	info, err := b.postgresCheck(s, params)
	if err != nil {
		return err
	}
	for _, w := range p.workloads() {
		if (w.kind != "service" || w.name != service) && slices.ContainsFunc(w.Volumes, func(m Mount) bool { return m.Type == "volume" && m.Source == info.Key }) {
			return fmt.Errorf("%s also uses volume %s", w, info.Key)
		}
	}
	edited, err := setPostgres(raw, service, svc.Image, image, info.Key, info.NewKey)
	if err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	if _, err = importEdited(path, edited, name); err != nil {
		return err
	}
	step(output, name, fmt.Sprintf("PostgreSQL %d to %d, %s in databases %s", info.Old, info.New, sizeText(info.SizeKB), strings.Join(info.Databases, ", ")))
	params.Key = info.NewKey
	params.Wait = int(max(cmp.Or(opts.wait, defaultWait), time.Second) / time.Second)
	if opts.dryRun {
		params.Rehearse = true
		step(output, name, "copying to a temporary server on ", nodeSpan(host), ", with the stack running")
		copied, err := b.postgresCopy(s, params)
		if err != nil {
			return err
		}
		reportCopied(name, copied)
		step(output, name, "dry run complete; the copy was deleted")
		return nil
	}

	// A refresh starts the stack as it was if this is interrupted.
	write := st.writer(db)
	if !slices.Contains(s.Pending, host) {
		s.Pending = append(slices.Clone(s.Pending), host)
		if err = write(s); err != nil {
			return err
		}
	}
	err = st.switchPostgres(ctx, name, s, params, raw, edited, info, stacks, b)
	if err != nil {
		step(output, name, "starting on ", nodeSpan(host), ", as it was")
		if e := b.start(s, opts.wait); e != nil {
			return errors.Join(err, fmt.Errorf("start %s on %s: %w; the next refresh retries it", name, host, e))
		}
		return errors.Join(err, markStarted(&s, host, write))
	}

	retry := func(err error) error {
		return fmt.Errorf("the upgrade is committed but not registered; the next refresh finishes it: %w", err)
	}
	next, _, err := importFile(path, host)
	if err != nil {
		return retry(err)
	}
	next.Owner, next.Drain, next.Pending, next.DrainedFrom, next.Maintenance = host, s.Drain, s.Pending, s.DrainedFrom, s.Maintenance
	if err = write(next); err != nil {
		return retry(err)
	}
	step(output, name, "starting on ", nodeSpan(host), " with "+image)
	// The repository may be served by this stack, so pushing waits until it runs.
	err = b.start(next, opts.wait)
	if err == nil {
		err = markStarted(&next, host, write)
	}
	if localNode(host) {
		st.pushCommit()
	}
	old := p.Name + "_" + info.Key
	if err != nil {
		return fmt.Errorf("%s did not start with %s; the old data is unchanged in volume %s, and reverting the commit to the stacks repository returns to it: %w", name, image, old, err)
	}
	step(output, name, "upgraded; volume "+old+" keeps the old data until removed with drover node "+host+" volume "+old+" remove")
	return nil
}

// servesStacks returns the vhost of a service other than except that the
// stacks repository's origin is reached at, or "".
func servesStacks(p Project, except, stacks string) string {
	origin, err := gitOrigin(stacks)
	if err != nil {
		return ""
	}
	ep, err := transport.NewEndpoint(origin)
	if err != nil {
		return ""
	}
	for name, svc := range p.Services {
		if name == except {
			continue
		}
		for h := range strings.FieldsSeq(svc.Labels[vhostLabel()]) {
			if strings.EqualFold(h, ep.Host) {
				return h
			}
		}
	}
	return ""
}

func reportCopied(name string, c postgresCopied) {
	step(output, name, fmt.Sprintf("copied %d databases, %d tables, %d rows", c.Databases, c.Tables, c.Rows))
	for _, w := range c.Warnings {
		warnf(output, "%s: %s", name, w)
	}
}

// switchPostgres stops the stack's other services, copies the data and
// commits the edited file. After an error the file is as it was and the stack
// has to be started again.
func (st *store) switchPostgres(ctx context.Context, name string, s Stack, params postgresParams, raw, edited []byte, info postgresInfo, stacks string, b backend) (err error) {
	host, path := s.Owner, s.File.Path
	running, err := b.running(s)
	if err != nil {
		return err
	}
	if others := slices.DeleteFunc(running, func(v string) bool { return v == params.Service }); len(others) > 0 {
		step(output, name, "stopping "+strings.Join(others, ", ")+" on ", nodeSpan(host))
		if err = b.service(s, "stop", others); err != nil {
			return err
		}
	}
	if !localNode(host) {
		// The node gets the commit from the repository, which this stack may serve.
		if err := pullStacksWait(ctx, stacks); err != nil && !errors.Is(err, errNoCheckout) && !errors.Is(err, plumbing.ErrReferenceNotFound) {
			return fmt.Errorf("the stacks repository cannot be reached with %s stopped; run this on %s: %w", name, host, err)
		}
	}
	step(output, name, "copying "+params.Service+" to "+params.Image+" on ", nodeSpan(host))
	copied, err := b.postgresCopy(s, params)
	if err != nil {
		return err
	}
	reportCopied(name, copied)
	volume := params.Project + "_" + info.NewKey
	defer func() {
		if err != nil {
			if e := b.postgresDiscard(s, volume); e != nil {
				warnf(output, "volume %s left on %s: %v", volume, host, e)
			}
		}
	}()
	if current, err := os.ReadFile(path); err != nil {
		return err
	} else if !bytes.Equal(current, raw) {
		return fmt.Errorf("%s changed during the copy; run this again", path)
	}
	if err = replaceFile(path, edited); err != nil {
		return err
	}
	if err = commitFiles(ctx, stacks, fmt.Sprintf("Upgrade %s %s to PostgreSQL %d", name, params.Service, info.New), []string{path}); err != nil {
		return errors.Join(fmt.Errorf("commit %s: %w", path, err), replaceFile(path, raw))
	}
	if localNode(host) {
		return nil
	}
	say(output, "pushing the stacks repository")
	unpushed, err := pushStacks(ctx, st.cfg, st.dir, stacks)
	if err == nil && !unpushed {
		return nil
	}
	err = fmt.Errorf("%s cannot get the commit, as it was not pushed: %w", host, cmp.Or(err, errors.New("no GIT_TOKEN")))
	if e := replaceFile(path, raw); e != nil {
		return errors.Join(err, e)
	}
	return errors.Join(err, commitFiles(ctx, stacks, fmt.Sprintf("Return %s %s to PostgreSQL %d", name, params.Service, info.Old), []string{path}))
}

// setPostgres changes the image of service and renames the volume it keeps
// its data in, leaving the rest of the file as it is.
func setPostgres(raw []byte, service, image, newImage, key, newKey string) ([]byte, error) {
	manual := func(what string) error {
		return fmt.Errorf("cannot change %s; write it plainly in the file first", what)
	}
	var doc yaml.Node
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return nil, err
	}
	if len(doc.Content) != 1 {
		return nil, manual("the file")
	}
	root := doc.Content[0]
	svc := yamlValue(yamlValue(root, "services"), service)
	imageNode := yamlValue(svc, "image")
	if imageNode == nil || imageNode.Value != image {
		return nil, manual("the image of " + service)
	}
	declared := yamlKey(yamlValue(root, "volumes"), key)
	switch {
	case declared == nil:
		return nil, manual("volume " + key)
	case yamlKey(yamlValue(root, "volumes"), newKey) != nil:
		return nil, fmt.Errorf("volume %s is already declared", newKey)
	}
	edits := []yamlEdit{{imageNode, image, newImage}, {declared, key, newKey}}
	mounts := yamlValue(svc, "volumes")
	if mounts == nil || mounts.Kind != yaml.SequenceNode {
		return nil, manual("the volumes of " + service)
	}
	for _, m := range mounts.Content {
		if source := yamlValue(m, "source"); source != nil && source.Value == key {
			edits = append(edits, yamlEdit{source, key, newKey})
		} else if m.Kind == yaml.ScalarNode && strings.HasPrefix(m.Value, key+":") {
			edits = append(edits, yamlEdit{m, key, newKey})
		}
	}
	if len(edits) != 3 {
		return nil, manual("the volumes of " + service)
	}
	out, ok := editYAML(raw, edits)
	if !ok {
		return nil, manual("the image or volumes of " + service)
	}

	// Apply the same changes to the parsed file, to be sure of the result.
	var before, after map[string]any
	if yaml.Unmarshal(raw, &before) != nil || yaml.Unmarshal(out, &after) != nil {
		return nil, manual("the file")
	}
	services, _ := before["services"].(map[string]any)
	want, _ := services[service].(map[string]any)
	list, _ := want["volumes"].([]any)
	volumes, _ := before["volumes"].(map[string]any)
	if want == nil || volumes == nil {
		return nil, manual("the file")
	}
	want["image"] = newImage
	for i, v := range list {
		switch v := v.(type) {
		case string:
			if rest, ok := strings.CutPrefix(v, key+":"); ok {
				list[i] = newKey + ":" + rest
			}
		case map[string]any:
			if v["source"] == key {
				v["source"] = newKey
			}
		}
	}
	volumes[newKey] = volumes[key]
	delete(volumes, key)
	if !reflect.DeepEqual(before, after) {
		return nil, manual("the image or volumes of " + service)
	}
	return out, nil
}

func yamlKey(m *yaml.Node, key string) *yaml.Node {
	if m == nil || m.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			return m.Content[i]
		}
	}
	return nil
}

func yamlValue(m *yaml.Node, key string) *yaml.Node {
	k := yamlKey(m, key)
	if k == nil {
		return nil
	}
	return m.Content[slices.Index(m.Content, k)+1]
}

// yamlEdit replaces old, which node's value starts with, by text.
type yamlEdit struct {
	node      *yaml.Node
	old, text string
}

// editYAML applies edits to raw, which must hold each value as it reads.
func editYAML(raw []byte, edits []yamlEdit) ([]byte, bool) {
	edits = slices.Clone(edits)
	// From the end, so that an edit does not move those still to do.
	slices.SortFunc(edits, func(a, b yamlEdit) int {
		return cmp.Or(cmp.Compare(b.node.Line, a.node.Line), cmp.Compare(b.node.Column, a.node.Column))
	})
	lines := bytes.SplitAfter(raw, []byte("\n"))
	for _, e := range edits {
		if e.node.Kind != yaml.ScalarNode || e.node.Line < 1 || e.node.Line > len(lines) {
			return nil, false
		}
		line, at := lines[e.node.Line-1], e.node.Column-1
		if e.node.Style&(yaml.SingleQuotedStyle|yaml.DoubleQuotedStyle) != 0 {
			at++
		}
		if at < 0 || at > len(line) || !bytes.HasPrefix(line[at:], []byte(e.old)) {
			return nil, false
		}
		lines[e.node.Line-1] = slices.Concat(line[:at], []byte(e.text), line[at+len(e.old):])
	}
	return bytes.Join(lines, nil), true
}
