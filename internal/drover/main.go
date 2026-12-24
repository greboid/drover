package drover

import (
	"context"
	"encoding/base64"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"golang.org/x/term"

	"g5d.dev/drover/internal"
)

type preflightOptions struct {
	skipVersion, dryRun bool
	// replace accepts volumes of the stack on the destination, which are
	// deleted before the move.
	replace bool
}

type backend interface {
	checkCompose(Stack, string) error
	installHostFiles(Stack, string) error
	preflight(Stack, string, preflightOptions) error
	checkRecover(s Stack, to string, dryRun bool) error
	removeOldVolumes(s Stack, to string) error
	presync(Stack) error
	stop(Stack, bool) error
	sync(Stack) error
	start(Stack, time.Duration) error
	images(Stack) (map[string]string, error)
	pull(Stack, map[string]string) error
	halt(Stack) error
	running(Stack) ([]string, error)
	downFormer(Stack, string) error
	renameVolumes(Stack, string) error
	service(s Stack, action string, services []string) error
	down(Stack, string) error
	dns(Stack, string, bool) error
	discard(Stack) error
	rollback(Stack) error
	postgresCheck(Stack, postgresParams) (postgresInfo, error)
	postgresCopy(Stack, postgresParams) (postgresCopied, error)
	postgresDiscard(s Stack, volume string) error
}
type database map[string]Stack

var errMovePending = errors.New("migration pending; use resume")

// allowKilled accepts containers that exited with SIGKILL during the stop phase.
// wait overrides how long the start phase waits for healthy services.
type runOptions struct {
	allowKilled bool
	wait        time.Duration
	dryRun      bool
}

func (o *runOptions) flags(f *flag.FlagSet, killed bool) {
	if killed {
		f.BoolVar(&o.allowKilled, "allow-killed", false, "accept containers that exited with SIGKILL when stopping")
	}
	f.DurationVar(&o.wait, "wait-timeout", defaultWait, "how long to wait for services to become healthy")
}

func newFlags(name string) *flag.FlagSet {
	f := flag.NewFlagSet(name, flag.ContinueOnError)
	f.SetOutput(io.Discard)
	return f
}

// parseArgs parses args into f, allowing flags before and after positional
// arguments, and returns the positional arguments.
func parseArgs(f *flag.FlagSet, args []string) ([]string, error) {
	var pos []string
	for {
		if err := f.Parse(args); err != nil {
			return nil, fmt.Errorf("%w\n\n%s", err, usage)
		}
		if f.NArg() == 0 {
			return pos, nil
		}
		pos = append(pos, f.Arg(0))
		args = f.Args()[1:]
	}
}

func parseFlags(f *flag.FlagSet, args []string) error {
	pos, err := parseArgs(f, args)
	if err == nil && len(pos) != 0 {
		err = errors.New(usage)
	}
	return err
}

func resume(s Stack, b backend, persist func(Stack) error, opts runOptions) error {
	if s.Move == nil {
		return errors.New("no pending migration")
	}
	p, _ := s.project()
	for {
		m := *s.Move
		step(output, p.Name, "move ", nodeSpan(m.From), " -> ", nodeSpan(m.To), ": "+m.Phase)
		switch m.Phase {
		case "presync":
			if e := b.presync(s); e != nil {
				return e
			}
			m.Phase = "stop"
		case "stop":
			if e := b.stop(s, opts.allowKilled); e != nil {
				return e
			}
			m.Phase = "copy"
		case "copy":
			if e := b.sync(s); e != nil {
				return e
			}
			// The owner and next action change in one durable write.
			s.setOwner(m.To)
			m.Phase = "start"
		case "start":
			if s.Owner != m.To {
				return errors.New("destination does not own this stack")
			}
			if hasNode(s.Held, s.Owner) {
				step(output, p.Name, "left stopped on ", nodeSpan(s.Owner), ", as it was")
			} else if e := b.start(s, opts.wait); e != nil {
				return e
			}
			if len(s.vhosts()) == 0 {
				s.Move = nil
				s.clearReturned()
				return persist(s)
			}
			m.Phase = "dns"
		case "dns":
			if e := b.dns(s, s.Owner, false); e != nil {
				return e
			}
			s.Move = nil
			s.clearReturned()
			return persist(s)
		case "abort":
			return errors.New("move is being aborted; use abort")
		default:
			return errors.New("unknown migration phase")
		}
		s.Move = &m
		if e := persist(s); e != nil {
			return e
		}
	}
}

// abortMove returns an interrupted move to its source: it takes the stack down
// on the destination, starts it on the source and removes the volumes the move
// created. force carries on past failures on the destination.
func abortMove(s Stack, b backend, persist func(Stack) error, opts runOptions, force bool) error {
	if s.Move == nil {
		return errors.New("no pending migration")
	}
	m := *s.Move
	switch m.Phase {
	case "presync", "stop", "copy", "start", "abort":
	case "dns":
		return errors.New("the destination is running and only DNS is left; use resume")
	default:
		return errors.New("unknown migration phase")
	}
	p, _ := s.project()
	step(output, p.Name, "abort move ", nodeSpan(m.From), " -> ", nodeSpan(m.To))
	if m.Phase != "abort" {
		if s.Owner == m.To {
			if e := b.down(s, m.To); e != nil {
				if !force {
					return fmt.Errorf("down on %s: %w; use --force to continue without it", m.To, e)
				}
				warnf(output, "down on %s: %v", m.To, e)
			}
		}
		s.setOwner(m.From)
		m.Phase = "abort"
		s.Move = &m
		if e := persist(s); e != nil {
			return e
		}
	}
	source := s
	source.Move = nil
	if hasNode(s.Held, m.From) {
		step(output, p.Name, "left stopped on ", nodeSpan(m.From), ", as it was")
	} else if e := b.start(source, opts.wait); e != nil {
		return fmt.Errorf("start on %s: %w", m.From, e)
	}
	if e := b.discard(s); e != nil {
		if !force {
			return fmt.Errorf("remove volumes on %s: %w; use --force to leave them", m.To, e)
		}
		warnf(output, "volumes left on %s: %v", m.To, e)
	}
	s.Move = nil
	s.clearReturned()
	return persist(s)
}

// credsInstall carries ciphertext from the prompting client to the locked command.
const credsInstall = "--install"

const usage = `Usage: drover COMMAND [ARGS]

  status                          Show stacks with git and container state
  web [--listen ADDR]             Serve the web dashboard on this host
  refresh                         Pull the stacks repository, re-register stacks
                                  and reconcile containers
  apply [--wait-timeout DURATION] Start every stack where it runs
  update [--wait-timeout DURATION]
                                  Pull images and recreate every stack's containers
  check [PATH]                    Check Compose files as registering them would,
                                  without a daemon; PATH defaults to .
  move STACK NODE                 Migrate STACK and its volumes to NODE
      [--dry-run]                   Run preflight checks only
      [--skip-compose-version-check]
      [--allow-killed]              Accept containers killed with SIGKILL on stop
      [--wait-timeout DURATION]
  resume [STACK]                  Continue an interrupted move, or every one
      [--allow-killed] [--wait-timeout DURATION]
  abort STACK                     Return an interrupted move to its source
      [--force]                     Continue past failures on the destination
      [--wait-timeout DURATION]
  recover STACK NODE              Give STACK, whose owner is gone, to NODE and
                                  start it with the volumes NODE has
      [--dry-run]                   Run checks and list those volumes only
      [--accept-data-loss]          Proceed without the owner's data
      [--add-placement]             Add NODE to STACK's placement; run on NODE
      [--backup-key FILE]           Re-encrypt its secrets to NODE with the backup
                                    key, which stays on this machine
      [--wait-timeout DURATION]

Stacks:
  stack                           Same as status
  stack STACK [status] [--brief]  Show STACK's services, volumes and DNS; --brief
                                  leaves out pending changes, resource usage and
                                  scheduled jobs
  stack STACK refresh             Pull and re-register, reconciling only STACK
  stack STACK apply               Start STACK on its owner, or every placement node
      [--node NODE]                 Each/global stacks: only apply on NODE
      [--wait-timeout DURATION]
  stack STACK update [--wait-timeout DURATION]
                                  Pull images and recreate containers
  stack STACK start [--wait-timeout DURATION]
  stack STACK stop                Stop STACK until it is started
  stack STACK maintenance on|off [--node NODE]
                                  Suspend automatic deployments, scheduled jobs
                                  and notifications for STACK, or end that
  stack STACK rename NAME [--dry-run]
                                  Name STACK's project NAME in its Compose file,
                                  commit and push it, and rename its volumes
  stack STACK restart [--node NODE]
                                  Restart STACK's containers without recreating them
  stack STACK service SERVICE start|stop|restart [--node NODE]
                                  Act on the existing containers of SERVICE
  stack STACK rollback [--node NODE] [--wait-timeout DURATION]
                                  Swap in the images the last update replaced
                                  and recreate containers
  stack STACK job JOB run [--node NODE]
                                  Run JOB now and wait for it to finish
  stack STACK job JOB status [--node NODE]
                                  Show schedule and retained execution history
  stack STACK job JOB pause|resume|cancel [--node NODE]
                                  Manage a scheduled job on one node
  stack STACK logs [SERVICE|JOB] [--node NODE] [--tail N|all] [--since TIME] [--timestamps] [--follow]
                                  Read or follow container logs
  stack STACK diagnostics [SERVICE|JOB] [--node NODE]
                                  Inspect container state and healthcheck results
  stack STACK history [--node NODE]
                                  Show recorded deployments with their trigger,
                                  image digests and health
  stack STACK exec SERVICE [--node NODE] [--user USER] [--workdir DIR] -- COMMAND...
                                  Run COMMAND in SERVICE's running container
  stack STACK terminal SERVICE [--node NODE] [--user USER] [--workdir DIR] [-- COMMAND...]
                                  Open an interactive terminal
  stack STACK cp [--node NODE] [--archive] SERVICE:PATH DEST|-
  stack STACK cp [--node NODE] [--archive] SRC|- SERVICE:PATH
                                  Copy files out of or into SERVICE's container;
                                  - is a tar on stdout or stdin
  stack STACK volume VOLUME export [--node NODE] [--live]
                                  Write VOLUME as a tar to stdout
  stack STACK volume VOLUME import [--node NODE] [--strip-components N]
      [--wait-timeout DURATION]     Replace VOLUME's data with a tar from stdin,
                                    stopping STACK while it is swapped in
  stack STACK volume VOLUME restore SNAPSHOT|latest [--node NODE] [--path PATH]
      [--strip-components N]        Replace VOLUME's data with a restic snapshot,
      [--wait-timeout DURATION]     stopping STACK while it is swapped in
  stack STACK networks [--node NODE] [--brief]
                                  Show STACK's networks, containers and ports,
                                  and check that nodes reach them
  stack STACK backups             List restic snapshots of STACK's volumes
  stack STACK postgres-upgrade SERVICE IMAGE [--dry-run] [--user USER]
      [--wait-timeout DURATION]     Copy SERVICE's databases into a new volume for
                                    a later PostgreSQL and switch STACK to it
  stack STACK dns [--dry-run]     Point STACK's DNS records at its owner
  stack STACK encrypt KEY [--secret NAME]
                                  Read a value for KEY and set it in STACK's
                                  secrets file, then commit and push it

Nodes:
  node                            List discovered daemons and their builds
  node NODE [status] [--brief]    Show stacks that run on NODE; --brief leaves
                                  out resource usage
  node NODE refresh               Pull and re-register, reconciling only NODE
  node NODE reset-checkout [--dry-run]
                                  Make NODE's stacks checkout match git, saving
                                  local edits and commits in it, then refresh
  node NODE apply|update|start [--wait-timeout DURATION]
  node NODE stop                  Act on every stack that runs on NODE
  node NODE maintenance on|off    Suspend automatic deployments, scheduled jobs
                                  and notifications on NODE, or end that
  node NODE dns [--dry-run]       Point DNS records of stacks NODE owns at it
  node NODE drain [--to NODE]     Move every singleton off NODE, one at a time,
                                  after checking them all
  node NODE undrain               Return the stacks a drain moved off NODE
      [--dry-run]                   Run the checks only
      [--skip-pinned]               Leave stacks whose placement allows no other
                                    node
      [--replace-volumes]           Delete their volumes already on the
                                    destination, such as those left by a move
      [--skip-compose-version-check] [--allow-killed] [--wait-timeout DURATION]
  node NODE adopt STACK           Register STACK with NODE as owner and start it
  node NODE volume NAME clear|remove|chmod MODE|chown UID[:GID]
                                  Empty, remove, or recursively change the mode
                                  or owner of volume NAME on NODE
  node NODE volume NAME files [PATH]
                                  List a directory of volume NAME on NODE, or
                                  show a file's details and any text in it
  node NODE volume NAME download PATH
                                  Write a file, or a directory as a tar, to
                                  stdout
  node NODE volume NAME upload PATH [--owner UID[:GID]] [--mode MODE]
                                  Write stdin to a file in volume NAME on NODE
      [--replace]                   Replace an existing file
  node NODE volume NAME delete PATH
                                  Delete a file in volume NAME on NODE
      [--recursive]                 Delete a directory and everything in it
  node NODE volume NAME rename PATH NEW
                                  Rename or move a file or directory; NEW is a
                                  path, or relative to PATH's directory
  node NODE network NAME remove   Remove unused network NAME from NODE
  node NODE key list [--full]     Show NODE's age keys: in its credential, loaded
                                  by runcage, and recorded by drover
  node NODE key add [--x25519] [--with-key KEY] [--restart]
                                  Add a new key to NODE's credential
  node NODE key remove KEY [--with-key KEY] [--restart] [--force]
                                  Remove KEY, refused while secrets need it
  node NODE key reload            Restart docker.service so runcage loads the
                                  credential; every container restarts

Volumes:
  volumes [--brief]               List every volume on every node with its stack
                                  and the containers using it; --brief leaves
                                  out sizes and Docker storage usage

Networks:
  networks [--node NODE] [--brief]
                                  List every network with its containers and
                                  published ports, and check connectivity
                                  between nodes; --brief leaves out the checks

Containers:
  unmanaged [--node NODE]         List containers outside the registered stacks,
                                  such as those of Forgejo runner jobs

Backups:
  backups                         List every snapshot in the restic repository
  backups SNAPSHOT [PATH]         List the files at PATH in SNAPSHOT

Cluster:
  cluster status                  Show members, checkout and daemons
  cluster creds                   Set the stored DNS, git, notify and restic
                                  credentials
  cluster backup-key              Generate a new backup age key, print its
                                  identity and add it to every secrets file
  cluster encrypt --nodes NODE,...
      [--output FILE] [INPUT]       Encrypt a plaintext secrets document to
                                    the nodes' keys and the backup key
  cluster forget NODE             Remove a decommissioned member
  cluster pick-state NODE         Resolve diverged state by keeping NODE's copy
  cluster dns [--dry-run]         Point every stack's DNS records at its owner

  daemon                          Run the daemon
  plugin                          Run the Docker network plugin
  live-probe UNIT PID             Check that service process PID is serving

Commands that change state accept --without-peer to run without unreachable
members.`

// cliCommand is a parsed command line: group is "", "stack", "node" or
// "cluster", and target the stack or node a stack or node command names.
type cliCommand struct {
	group, target, verb string
	args                []string
}

func parseCommand(args []string) (cliCommand, error) {
	if len(args) == 0 {
		return cliCommand{}, errors.New(usage)
	}
	switch g := args[0]; g {
	case "stack", "node":
		c := cliCommand{group: g, verb: "list"}
		if len(args) == 1 {
			return c, nil
		}
		c.target, c.verb, c.args = args[1], "status", args[2:]
		if strings.HasPrefix(c.target, "-") {
			return cliCommand{}, errors.New(usage)
		}
		if len(c.args) > 0 && !strings.HasPrefix(c.args[0], "-") {
			c.verb, c.args = c.args[0], c.args[1:]
		}
		return c, nil
	case "cluster":
		if len(args) < 2 {
			return cliCommand{}, errors.New(usage)
		}
		return cliCommand{group: g, verb: args[1], args: args[2:]}, nil
	}
	return cliCommand{verb: args[0], args: args[1:]}, nil
}

// briefFlag leaves out the parts of a report that are slow to gather.
const briefFlag = "--brief"

func (c cliCommand) acceptsBrief() bool {
	return c.group == "" && c.verb == "volumes" || (c.group == "stack" || c.group == "node") && c.verb == "status" || c.group != "node" && c.verb == "networks"
}

func (c cliCommand) readOnly() bool {
	switch c.group {
	case "":
		return c.verb == "status" || c.verb == "volumes" || c.verb == "networks" || c.verb == "unmanaged" || c.verb == "backups"
	case "stack":
		return c.verb == "list" || c.verb == "status" || c.verb == "diagnostics" || c.verb == "history" || c.verb == "networks" || c.verb == "backups" || c.verb == "job" && len(c.args) >= 2 && c.args[1] == "status"
	case "node":
		return c.verb == "list" || c.verb == "status"
	}
	return c.verb == "status"
}

func cli(args []string, db database, st *store, b backend) error {
	c, err := parseCommand(args)
	if err != nil {
		return err
	}
	write := st.writer(db)
	stacks := filepath.Join(st.dir, stacksName)
	ctx := context.Background()
	switch c.group {
	case "stack":
		return stackCommand(c, db, st, b)
	case "node":
		switch c.verb {
		case "refresh":
			if err := parseFlags(newFlags(c.verb), c.args); err != nil {
				return err
			}
			return st.pullRefresh(ctx, db, stacks, b, selection{node: c.target})
		case "apply", "update", "start", "stop", "dns":
			own := func(name, host string) bool { return hasNode(db[name].Maintenance, host) }
			return runNodeCommand(c.verb, c.args, selection{node: c.target, skip: own}, db, write, b)
		case "maintenance":
			return st.maintenanceCommand(ctx, c, db, stacks, b)
		case "drain", "undrain":
			return drainCommand(c.target, c.verb == "undrain", c.args, db, write, b)
		case "reset-checkout":
			return resetCheckoutCommand(ctx, c.target, c.args, db, st, b)
		case "adopt":
			return adoptCommand(c.target, c.args, db, st, b)
		case "volume":
			return volumeCommandOnNode(c.target, c.args, db)
		case "network":
			return networkCommandOnNode(c.target, c.args, db)
		case "key":
			return keyCommand(c.target, c.args, st.state)
		}
	case "cluster":
		switch {
		case c.verb == "creds" && len(c.args) == 2 && c.args[0] == credsInstall:
			return st.installCreds(ctx, stacks, c.args[1])
		case c.verb == "backup-key" && len(c.args) == 2 && c.args[0] == backupInstall:
			return st.installBackupKey(ctx, stacks, c.args[1])
		case c.verb == "dns":
			return runNodeCommand(c.verb, c.args, selection{}, db, write, b)
		}
	default:
		switch c.verb {
		case recipientsCommand:
			keys, err := st.nodeRecipients(c.args)
			if err != nil {
				return err
			}
			for _, k := range keys {
				fmt.Fprintln(output, k)
			}
			return nil
		case "refresh":
			if err := parseFlags(newFlags(c.verb), c.args); err != nil {
				return err
			}
			return st.pullRefresh(ctx, db, stacks, b, selection{})
		case "apply", "update":
			return runNodeCommand(c.verb, c.args, selection{skip: st.maintained}, db, write, b)
		case "move":
			return moveCommand(c.args, db, write, b)
		case "resume":
			return resumeCommand(c.args, db, write, b)
		case "abort":
			return abortCommand(c.args, db, write, b)
		case "recover":
			return recoverCommand(c.args, db, st, b)
		}
	}
	return errors.New(usage)
}

func (st *store) pullRefresh(ctx context.Context, db database, stacks string, b backend, sel selection) error {
	if err := pullStacksWait(ctx, stacks); err != nil && !errors.Is(err, errNoCheckout) {
		return fmt.Errorf("git pull: %w", err)
	}
	if err := st.refresh(ctx, db, stacks, b, hostProjects, sel); err != nil {
		return err
	}
	if _, ok := db[sel.stack]; sel.stack != "" && !ok {
		return fmt.Errorf("unregistered stack %q", sel.stack)
	}
	return nil
}

func stackCommand(c cliCommand, db database, st *store, b backend) error {
	write := st.writer(db)
	stacks := filepath.Join(st.dir, stacksName)
	switch c.verb {
	case "refresh":
		if err := parseFlags(newFlags(c.verb), c.args); err != nil {
			return err
		}
		return st.pullRefresh(context.Background(), db, stacks, b, selection{stack: c.target})
	case "apply", "update", "start", "stop", "restart", "rollback", "dns":
		return runNodeCommand(c.verb, c.args, selection{stack: c.target}, db, write, b)
	case "service":
		return serviceAction(c.target, c.args, db, write, b)
	case "volume":
		if isImport(c) {
			return importCommand(c, db, write, b)
		}
		if isRestore(c) {
			return restoreCommand(context.Background(), c, db, st, b)
		}
	case "rename":
		return st.renameStack(context.Background(), c.target, c.args, db, stacks, b)
	case "postgres-upgrade":
		return st.upgradePostgres(context.Background(), c.target, c.args, db, stacks, b)
	case "maintenance":
		return st.maintenanceCommand(context.Background(), c, db, stacks, b)
	case "encrypt":
		return st.stackSecret(context.Background(), c.target, c.args, db, stacks)
	}
	return errors.New(usage)
}

func adoptCommand(node string, args []string, db database, st *store, b backend) error {
	pos, err := parseArgs(newFlags("adopt"), args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return errors.New(usage)
	}
	name := pos[0]
	stacks := filepath.Join(st.dir, stacksName)
	file, found, err := findStack(stacks, name)
	if err != nil {
		return err
	}
	if found.multi() {
		return errors.New("each and global stacks have no owner; use refresh")
	}
	if err = st.checkStacks(stacks); err != nil {
		return err
	}
	if err = registerPath(file, node, db, st, hostProjects); err != nil {
		return err
	}
	s := db[name]
	fmt.Fprintln(output, summary(name, s))
	if s.Move != nil {
		return errMovePending
	}
	if err = release(&s, s.Owner, st.writer(db)); err != nil {
		return err
	}
	if err = b.start(s, defaultWait); err != nil {
		return err
	}
	return markStarted(&s, s.Owner, st.writer(db))
}

func singleton(db database, name string) (Stack, error) {
	s, ok := db[name]
	if !ok {
		return s, fmt.Errorf("unregistered stack %q", name)
	}
	if _, err := s.project(); err != nil {
		return s, err
	}
	if s.multi() {
		return s, errors.New("each and global stacks run on every placement node; use apply")
	}
	return s, nil
}

func moveCommand(args []string, db database, write func(Stack) error, b backend) error {
	flags := newFlags("move")
	var opts runOptions
	var pre preflightOptions
	opts.flags(flags, true)
	flags.BoolVar(&pre.dryRun, "dry-run", false, "run preflight only")
	flags.BoolVar(&pre.skipVersion, "skip-compose-version-check", false, "skip the Compose version comparison")
	pos, err := parseArgs(flags, args)
	if err != nil {
		return err
	}
	if len(pos) != 2 {
		return errors.New(usage)
	}
	s, err := singleton(db, pos[0])
	if err != nil {
		return err
	}
	if s.Move != nil {
		return errMovePending
	}
	s.DrainedFrom = ""
	return migrate(s, pos[1], b, write, opts, pre)
}

func resumeCommand(args []string, db database, write func(Stack) error, b backend) error {
	flags := newFlags("resume")
	var opts runOptions
	opts.flags(flags, true)
	pos, err := parseArgs(flags, args)
	if err != nil {
		return err
	}
	switch len(pos) {
	case 0:
	case 1:
		s, err := singleton(db, pos[0])
		if err != nil {
			return err
		}
		return resume(s, b, write, opts)
	default:
		return errors.New(usage)
	}
	var errs []error
	found := false
	for _, n := range slices.Sorted(maps.Keys(db)) {
		if db[n].Move == nil {
			continue
		}
		found = true
		step(output, n, "resuming move to ", nodeSpan(db[n].Move.To))
		if err := resume(db[n], b, write, opts); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", n, err))
		}
	}
	if !found {
		return errors.New("no pending migration")
	}
	return errors.Join(errs...)
}

func abortCommand(args []string, db database, write func(Stack) error, b backend) error {
	flags := newFlags("abort")
	var opts runOptions
	opts.flags(flags, false)
	force := flags.Bool("force", false, "continue past failures on the destination")
	pos, err := parseArgs(flags, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return errors.New(usage)
	}
	s, err := singleton(db, pos[0])
	if err != nil {
		return err
	}
	return abortMove(s, b, write, opts, *force)
}

// checkMove checks that s can move to to. Unless it is a dry run it also
// pulls images and creates networks there.
func checkMove(s Stack, to string, b backend, pre preflightOptions) error {
	if s.Owner == to || !slices.Contains(s.Meta.Placement.Nodes, to) {
		return errors.New("current owner or ineligible destination")
	}
	if s.File == nil {
		return missingComposeFile(s.Owner)
	}
	if s.Rename != nil {
		return errRenamePending
	}
	if e := b.preflight(s, to, pre); e != nil {
		return e
	}
	if len(s.vhosts()) > 0 {
		if e := b.dns(s, to, true); e != nil {
			return e
		}
	}
	return b.checkCompose(s, to)
}

func migrate(s Stack, to string, b backend, write func(Stack) error, opts runOptions, pre preflightOptions) error {
	if e := checkMove(s, to, b, pre); e != nil {
		return e
	}
	if !pre.dryRun && len(s.Meta.State.HostFiles) > 0 {
		if e := b.installHostFiles(s, to); e != nil {
			return e
		}
	}
	if pre.dryRun {
		p, _ := s.project()
		step(output, p.Name, "dry run complete for ", nodeSpan(s.Owner), " -> ", nodeSpan(to))
		return nil
	}
	if pre.replace {
		if e := b.removeOldVolumes(s, to); e != nil {
			return e
		}
	}
	s.Move = &Migration{From: s.Owner, To: to, ID: newID(), Phase: "presync"}
	if hasNode(s.Held, s.Owner) {
		// Nothing runs, so there is no downtime for a live copy to shorten.
		s.Move.Phase = "stop"
	}
	if e := write(s); e != nil {
		return e
	}
	return resume(s, b, write, opts)
}

func deployOn(b backend, s Stack, host string, wait time.Duration) error {
	if err := b.start(s.on(host), wait); err != nil {
		return fmt.Errorf("start on %s: %w", host, err)
	}
	return nil
}

// output receives command output; the daemon redirects it to the requesting client.
var output io.Writer = os.Stdout

func stateDir() string {
	if dir := os.Getenv("DROVER_STATE_DIR"); dir != "" {
		return dir
	}
	return "/var/drover"
}

// Execute runs the drover command line in args, excluding the program name.
func Execute(args []string) (err error) {
	if len(args) == 0 {
		return errors.New(usage)
	}
	if slices.Contains([]string{"help", "-h", "-help", "--help"}, args[0]) {
		fmt.Println(usage)
		return nil
	}
	dir := stateDir()
	if isTerminal(args) {
		return terminalCLI(args, dir, os.Stdin, os.Stdout)
	}
	switch args[0] {
	case "daemon":
		return runDaemon(args[1:], dir)
	case "plugin":
		return runPlugin(args[1:], dir)
	case "check":
		return checkCommand(args[1:], os.Stdout)
	case "live-probe":
		return liveProbe(args[1:])
	case "web":
		return runWebLocal(args[1:], dir)
	}
	// Only the identity goes to stdout, so it can be redirected to a file.
	var w io.Writer = os.Stdout
	rest, withoutPeer := stripWithoutPeer(args)
	if slices.Equal(rest, []string{"cluster", "backup-key"}) {
		recipient, identity, err := newBackupIdentity(time.Now())
		if err != nil {
			return err
		}
		if _, err = os.Stdout.Write(identity); err != nil {
			return err
		}
		args = []string{"cluster", "backup-key", backupInstall, recipient}
		if withoutPeer {
			args = append(args, withoutPeerFlag)
		}
		w, output = os.Stderr, os.Stderr
		defer func() {
			if err != nil {
				err = fmt.Errorf("%w\nthe printed backup key may not be in use; run cluster backup-key again once this is fixed", err)
			}
		}()
	}
	if c, err := parseCommand(rest); err == nil && c.group == "stack" && c.verb == "cp" {
		sent, cw, finish, err := copyArgs(c, rest)
		if err != nil {
			return err
		}
		output = os.Stderr
		return finish(dispatch(sent, dir, cw))
	}
	if c, err := parseCommand(rest); err == nil && c.group == "stack" && c.verb == "volume" && !isRestore(c) {
		if isImport(c) {
			if term.IsTerminal(int(os.Stdin.Fd())) {
				return errors.New("redirect a tar to stdin")
			}
			output = os.Stderr
			return dispatch(args, dir, uploadClient{Writer: os.Stderr, up: os.Stdin})
		}
		if term.IsTerminal(int(os.Stdout.Fd())) {
			return errors.New("refusing to write a tar to a terminal; redirect stdout to a file")
		}
		w, output = splitWriter{Writer: os.Stderr, out: os.Stdout}, os.Stderr
	}
	if c, err := parseCommand(rest); err == nil {
		switch volumeFileVerb(c) {
		case "upload":
			if term.IsTerminal(int(os.Stdin.Fd())) {
				return errors.New("redirect a file to stdin")
			}
			output = os.Stderr
			return dispatch(args, dir, uploadClient{Writer: os.Stderr, up: os.Stdin})
		case "download":
			if term.IsTerminal(int(os.Stdout.Fd())) {
				return errors.New("refusing to write a download to a terminal; redirect stdout to a file")
			}
			w, output = splitWriter{Writer: os.Stderr, out: os.Stdout}, os.Stderr
		}
	}
	if rest[0] == "recover" {
		sent, key, err := backupKeyArg(rest)
		if err != nil {
			return err
		}
		if key != "" {
			return recoverWithBackup(sent, key, withoutPeer, os.Stdout, os.Stderr, func(args []string, w io.Writer) error {
				defer redirect(w)()
				return dispatch(args, dir, w)
			})
		}
	}
	if c, err := parseCommand(rest); err == nil && c.group == "stack" && c.verb == "encrypt" {
		return stackEncrypt(c.target, c.args, withoutPeer, terminalValue(os.Stdin, os.Stderr), os.Stdout, os.Stderr, func(args []string, w io.Writer) error {
			defer redirect(w)()
			return dispatch(args, dir, w)
		})
	}
	if len(rest) > 1 && rest[0] == "cluster" && rest[1] == "encrypt" {
		return encrypt(rest[2:], withoutPeer, os.Stdin, os.Stdout, os.Stderr, func(args []string, w io.Writer) error {
			defer redirect(w)()
			return dispatch(args, dir, w)
		})
	}
	return dispatch(args, dir, w)
}

// dispatch sends args to the local daemon, or to a remote coordinator when
// none listens here.
func dispatch(args []string, dir string, w io.Writer) error {
	c, err := dialLocal(filepath.Join(dir, socketName))
	if errors.Is(err, errNoDaemon) {
		cfg, err := internal.LoadConfig(dir)
		if err != nil {
			return err
		}
		ctx := commandContext(w)
		addrs, err := coordinators(ctx, cfg.Discovery.Tag)
		if err != nil {
			return err
		}
		return forwardRemote(ctx, addrs, cfg.Discovery.Port, args, w)
	}
	if err != nil {
		return err
	}
	defer c.Close()
	// Prompting happens here because the daemon has no terminal; only ciphertext is forwarded.
	if rest, withoutPeer := stripWithoutPeer(args); slices.Equal(rest, []string{"cluster", "creds"}) {
		cfg, err := internal.LoadConfig(dir)
		if err != nil {
			return err
		}
		raw, err := promptCreds(cfg, dir, terminalAsk(os.Stdin, os.Stderr))
		if err != nil {
			return err
		}
		args = []string{"cluster", "creds", credsInstall, base64.StdEncoding.EncodeToString(raw)}
		if withoutPeer {
			args = append(args, withoutPeerFlag)
		}
	}
	return exchange(c, c, args, w)
}
