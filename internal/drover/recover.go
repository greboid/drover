package drover

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"

	"g5d.dev/drover/internal"
)

const acceptDataLossFlag = "--accept-data-loss"

// nodeAlive returns why node may still be running its stacks, or "". It fails
// when this host is cut off, as every node then looks gone. Tests replace it.
var nodeAlive = func(node string) (string, error) {
	if localNode(node) {
		return "is this host", nil
	}
	ctx := context.Background()
	if nc, err := dialNode(ctx, node); err == nil {
		nc.c.Close()
		return "still answers", nil
	}
	s, err := internal.TailscaleState(ctx)
	if err == nil && s.Self != nil && !s.Self.Online {
		err = errors.New("this host is offline on tailscale")
	}
	if err != nil {
		return "", err
	}
	if onlineNode(s, node) {
		return "is online on tailscale though its daemon does not answer, so its containers may be running", nil
	}
	return "", nil
}

func onlineNode(s internal.TailscaleStatus, node string) bool {
	for _, n := range s.Peer {
		if n == nil || !n.Online {
			continue
		}
		label, _, _ := strings.Cut(n.DNSName, ".")
		if strings.EqualFold(n.HostName, node) || strings.EqualFold(label, node) {
			return true
		}
	}
	return false
}

// recoverCommand gives a singleton whose owner is gone to another node and
// starts it there with whatever volumes that node has.
func recoverCommand(args []string, db database, st *store, b backend) error {
	write := st.writer(db)
	flags := newFlags("recover")
	var opts runOptions
	opts.flags(flags, false)
	flags.BoolVar(&opts.dryRun, "dry-run", false, "run checks only")
	accept := flags.Bool("accept-data-loss", false, "start without the owner's data")
	place := flags.Bool("add-placement", false, "add the node to the stack's placement")
	documents := flags.Bool(strings.TrimPrefix(recoverDocuments, "--"), false, "")
	sealed := flags.String(strings.TrimPrefix(recoverInstall, "--"), "", "")
	pos, err := parseArgs(flags, args)
	if err != nil {
		return err
	}
	if len(pos) != 2 {
		return errors.New(usage)
	}
	name, to := pos[0], pos[1]
	s, err := singleton(db, name)
	if err != nil {
		return err
	}
	p, err := s.project()
	if err != nil {
		return err
	}
	from := s.Owner
	switch {
	case from == "":
		return fmt.Errorf("%s has no owner; use drover node %s adopt %s", name, to, name)
	case strings.EqualFold(from, to):
		return fmt.Errorf("%s already owns %s; use drover stack %s apply", to, name, name)
	case !slices.Contains(s.Meta.Placement.Nodes, to) && !*place:
		return fmt.Errorf("%s is not in the placement of %s; --add-placement adds it", to, name)
	case s.File == nil:
		return missingComposeFile(from)
	}
	why, err := nodeAlive(from)
	if err != nil {
		return fmt.Errorf("cannot tell whether owner %s is gone: %w", from, err)
	}
	if why != "" {
		use := "drover move " + name + " " + to
		if s.Move != nil {
			use = "drover resume or abort"
		}
		return fmt.Errorf("owner %s %s; use %s instead, or shut it down first", from, why, use)
	}
	if *documents {
		return st.printDocuments(s, to)
	}
	var placement *emergencyPlacement
	if *sealed != "" || !slices.Contains(s.Meta.Placement.Nodes, to) {
		if s, placement, err = planPlacement(s, to, *sealed); err != nil {
			return err
		}
	}
	if m := s.Move; m != nil {
		warnf(output, "dropping the interrupted move %s -> %s (%s)", m.From, m.To, m.Phase)
	}
	loses := len(p.ownVolumes()) > 0
	if err := b.checkRecover(s, to, opts.dryRun || loses && !*accept); err != nil {
		return err
	}
	if opts.dryRun {
		return nil
	}
	if loses && !*accept {
		return fmt.Errorf("%s would start with the volumes listed above, without the data on %s; add %s to proceed", name, from, acceptDataLossFlag)
	}
	if placement != nil {
		if s, err = st.place(context.Background(), name, s, placement, write); err != nil {
			return err
		}
		defer st.pushCommit()
	}
	step(output, name, "recovering ", nodeSpan(from), " -> ", nodeSpan(to))
	s.setOwner(to)
	s.Move, s.Pending, s.DrainedFrom, s.Held, s.Rename = nil, []string{to}, "", nil, nil
	s.Drain = slices.DeleteFunc(append(slices.Clone(s.Drain), from), func(h string) bool { return strings.EqualFold(h, to) })
	slices.Sort(s.Drain)
	s.Drain = slices.Compact(s.Drain)
	if err := write(s); err != nil {
		return err
	}
	if err := b.start(s, opts.wait); err != nil {
		return fmt.Errorf("%s now owns %s but it did not start; fix the cause, then run drover stack %s apply: %w", to, name, name, err)
	}
	if err := markStarted(&s, to, write); err != nil {
		return err
	}
	if len(s.vhosts()) > 0 {
		if err := b.dns(s, to, false); err != nil {
			return fmt.Errorf("%s runs on %s but DNS was not updated; run drover stack %s dns: %w", name, to, name, err)
		}
	}
	return nil
}

// pushCommit publishes a commit made to the checkout. The repository may be on the
// lost node, so a failure is only reported; a later refresh pushes it.
func (st *store) pushCommit() {
	say(output, "pushing the stacks repository")
	pending, err := pushStacks(context.Background(), st.cfg, st.dir, filepath.Join(st.dir, stacksName))
	if err != nil || pending {
		warnf(output, "the stacks repository has an unpushed commit, which a later refresh pushes: %v", cmp.Or(err, errors.New("no GIT_TOKEN")))
	}
}

// checkRecover checks that to can run s without its owner, and lists the
// volumes it would start with. Missing images are pulled unless dryRun.
func (remote) checkRecover(s Stack, to string, dryRun bool) error {
	p, err := s.project()
	if err != nil {
		return err
	}
	if err = checkHost(to, s); err != nil {
		return err
	}
	if err = checkDestination(s, p, to, dryRun); err != nil {
		return err
	}
	_, files, err := s.hostBinds()
	if err != nil {
		return err
	}
	for _, path := range files {
		if err = requireKind(to, path, "file"); err != nil {
			return fmt.Errorf("expected host file %s on %s: %w", path, to, err)
		}
	}
	for _, w := range p.workloads() {
		if err = checkDevices(to, w.Service); err != nil {
			return err
		}
		// A cached image is used as it is, as its registry may be gone too.
		id, err := imageIDOn(to, w.name, w.Image)
		if err != nil {
			return err
		}
		switch {
		case id != "":
		case dryRun:
			stepf(output, to, "would pull %s for %s", w.Image, w.name)
		default:
			if _, err = call[none](to, "image.pull", pullParams{Ref: w.Image, Platform: w.Platform}); err != nil {
				return fmt.Errorf("pull %s for %s: %w", w.Image, w.name, err)
			}
		}
	}
	names, err := call[[]string](to, "volume.list", nil)
	if err != nil {
		return err
	}
	own := p.ownVolumes()
	for _, k := range slices.Sorted(maps.Keys(own)) {
		name := own[k].Name
		if !slices.Contains(names, name) {
			stepf(output, to, "volume %s is missing and would start empty", name)
			continue
		}
		v, err := inspectVolume(to, name, p.Name, k)
		if err != nil {
			return err
		}
		kb, err := call[int64](to, "volume.size", nameParams{name})
		if err != nil {
			return err
		}
		what := "an older copy"
		if m := s.Move; m != nil && m.To == to && v.Labels[transactionLabel] == m.ID {
			what = "an incomplete copy from the interrupted move"
		}
		stepf(output, to, "volume %s exists (%s) and would be used; it is %s", name, sizeText(kb), what)
	}
	return nil
}

func sizeText(kb int64) string {
	switch {
	case kb >= 1<<20:
		return fmt.Sprintf("%.1f GiB", float64(kb)/(1<<20))
	case kb >= 1<<10:
		return fmt.Sprintf("%.1f MiB", float64(kb)/(1<<10))
	}
	return fmt.Sprintf("%d KiB", kb)
}
