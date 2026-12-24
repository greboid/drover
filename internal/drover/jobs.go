package drover

import (
	"errors"
	"fmt"
	"io"
	"strings"
)

// unlockedCommands change no state, so run without the cluster lock and do
// not wait for other commands; they may run for a long time.
var unlockedCommands = map[string]func(cliCommand, database, io.Writer) error{
	"job":    jobCommand,
	"exec":   execCommand,
	"logs":   logsCommand,
	"volume": volumeCommand,
	"cp":     copyCommand,
}

// unlockedCommand runs a command that takes no lock but is not read-only,
// writing to w. It reports whether args named one.
func unlockedCommand(args []string, dir string, w io.Writer) (bool, error) {
	args, _ = stripWithoutPeer(args)
	c, err := parseCommand(args)
	if err == nil && c.group == "node" && c.verb == "key" && len(c.args) > 0 && c.args[0] == "list" {
		st, err := readState(dir)
		if err != nil {
			return true, err
		}
		return true, keyListCommand(c.target, c.args[1:], st, w)
	}
	if v := volumeFileVerb(c); err == nil && (v == "files" || v == "download") {
		return true, readVolumeCommand(c, w)
	}
	if err != nil || c.group != "stack" || isImport(c) || isRestore(c) {
		return false, nil
	}
	run, ok := unlockedCommands[c.verb]
	if !ok {
		return false, nil
	}
	db, err := loadDB(dir)
	if err != nil {
		return true, err
	}
	return true, run(c, db, w)
}

func jobCommand(c cliCommand, db database, w io.Writer) error {
	if len(c.args) < 2 || strings.HasPrefix(c.args[0], "-") {
		return errors.New(usage)
	}
	job, verb := c.args[0], c.args[1]
	if verb != "run" && verb != "pause" && verb != "resume" && verb != "cancel" && verb != "status" {
		return errors.New(usage)
	}
	flags := newFlags("job")
	node := flags.String("node", "", "each and global stacks: target this node")
	if err := parseFlags(flags, c.args[2:]); err != nil {
		return err
	}
	s, p, err := stackProject(db, c.target)
	if err != nil {
		return err
	}
	if _, ok := p.Jobs[job]; !ok {
		return fmt.Errorf("%s has no job %q", c.target, job)
	}
	if verb == "run" && (s.File == nil || s.File.Hash == "") {
		return missingComposeFile(s.Owner)
	}
	hosts, err := stackHosts(c.target, s, *node)
	if err != nil {
		return err
	}
	if verb != "run" {
		if t := p.Jobs[job].Triggers; t == nil || len(t.Schedule) == 0 {
			return fmt.Errorf("%s is not a scheduled job", job)
		}
		if verb == "status" {
			var errs []error
			for _, h := range hosts {
				rows, err := call[[]scheduledJobInfo](h, "job.status", jobStatusParams{[]string{p.Name + "." + job}})
				if err != nil {
					errs = append(errs, err)
					continue
				}
				for _, j := range rows {
					say(w, h+" "+job+": "+j.ScheduleState()+", next "+j.Next()+", last success "+j.Success())
					if j.Error != "" {
						warn(w, j.Error)
					}
					for _, r := range j.Runs {
						say(w, r.ID+" "+r.State+" created "+jobTime(r.CreatedAtNano)+" started "+r.Started()+" finished "+r.Finished()+" duration "+r.Duration())
						if r.Error != "" {
							warn(w, r.Error)
						}
					}
					if j.MoreRuns {
						say(w, fmt.Sprintf("Showing latest %d runs", jobHistoryLimit))
					}
				}
			}
			return errors.Join(errs...)
		}
		if len(hosts) != 1 {
			return fmt.Errorf("select a node with --node")
		}
		r, err := call[jobControlResult](hosts[0], "job.control", jobControlParams{Name: p.Name + "." + job, Verb: verb})
		if err == nil {
			if verb == "cancel" && r.RunID == "" {
				step(w, c.target, "no active run of "+job+" on ", nodeSpan(hosts[0]))
			} else {
				step(w, c.target, verb+" job "+job+" on ", nodeSpan(hosts[0]))
			}
		}
		return err
	}
	var errs []error
	for _, h := range hosts {
		step(w, c.target, "running job "+job+" on ", nodeSpan(h))
		r, err := call[jobResult](h, "job.run", jobParams{Project: p.Name, File: s.File.Path, Hash: s.File.Hash, Job: job})
		if err != nil {
			errs = append(errs, err)
			continue
		}
		writeOutput(w, r.Output)
		switch {
		case r.Error != "":
			errs = append(errs, fmt.Errorf("job %s on %s: %s", job, h, r.Error))
		case r.ExitCode != 0:
			errs = append(errs, fmt.Errorf("job %s on %s exited with code %d", job, h, r.ExitCode))
		}
	}
	return errors.Join(errs...)
}
