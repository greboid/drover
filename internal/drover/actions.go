package drover

import (
	"maps"
	"slices"
	"strconv"
	"strings"
)

// action is a command a client may offer for a stack, a node or the cluster,
// so clients need no knowledge of which commands apply.
type action struct {
	Key   string
	Label string
	Args  []string
	// Confirm, when set, is a question to ask before running a disruptive action.
	Confirm string `json:",omitempty"`
	// Preview, when set, runs the action's checks without changing anything.
	Preview []string `json:",omitempty"`
	// Input, when set, prompts for a value appended to Args.
	Input   string         `json:",omitempty"`
	Options []actionOption `json:",omitempty"`
}

// actionOption is a flag an action may be run with: a switch, or one taking
// a value when Value, a placeholder for it, is set.
type actionOption struct {
	Flag, Label string
	Value       string `json:",omitempty"`
}

var (
	waitOption    = actionOption{Flag: "--wait-timeout", Label: "Wait for healthy services for", Value: defaultWait.String()}
	killedOption  = actionOption{Flag: "--allow-killed", Label: "Accept containers killed with SIGKILL on stop"}
	versionOption = actionOption{Flag: "--skip-compose-version-check", Label: "Skip the Compose version check"}
	drainOptions  = []actionOption{
		{Flag: "--skip-pinned", Label: "Leave stacks that may not run elsewhere"},
		{Flag: "--replace-volumes", Label: "Delete old copies of their volumes on the destination"},
		killedOption, versionOption, waitOption,
	}
)

func act(key, label string, args ...string) action {
	return action{Key: key, Label: label, Args: args}
}

func (a action) confirm(q string) action { a.Confirm = q; return a }

func (a action) preview(args ...string) action { a.Preview = args; return a }

func (a action) input(prompt string) action { a.Input = prompt; return a }

func (a action) options(o ...actionOption) action { a.Options = o; return a }

func stackActions(name string, s Stack, valid bool) []action {
	cmd := func(verb string, extra ...string) []string {
		return append([]string{"stack", name, verb}, extra...)
	}
	out := []action{act("refresh", "refresh", cmd("refresh")...)}
	if len(s.Maintenance) > 0 {
		out = append(out, act("maintenance", "end maintenance", cmd("maintenance", "off")...))
	}
	if s.Rename != nil {
		return out
	}
	if s.Move != nil {
		if s.Move.Phase != "abort" {
			out = append(out, act("resume", "resume move to "+s.Move.To, "resume", name).options(killedOption, waitOption))
		}
		if s.Move.Phase != "dns" {
			out = append(out, act("abort", "abort move to "+s.Move.To, "abort", name).
				confirm("Abort the move of "+name+" to "+s.Move.To+"? It starts again on "+s.Move.From+" and the volumes copied to "+s.Move.To+" are removed.").
				options(actionOption{Flag: "--force", Label: "Continue past failures on " + s.Move.To}, waitOption))
		}
		return out
	}
	if !valid {
		return out
	}
	if slices.ContainsFunc(s.targets(), func(h string) bool { return !hasNode(s.Maintenance, h) }) {
		out = append(out, act("maintenance", "start maintenance", cmd("maintenance", "on")...))
	}
	var jobs, nodeJobs []action
	if p, err := s.project(); err == nil {
		for _, j := range slices.Sorted(maps.Keys(p.Jobs)) {
			jobs = append(jobs, act("job", "run job "+j, cmd("job", j, "run")...).confirm("Run job "+j+" of "+name+" now?"))
			if s.multi() {
				for _, n := range s.Meta.Placement.Nodes {
					nodeJobs = append(nodeJobs, act("job", "run job "+j+" on "+n, cmd("job", j, "run", "--node", n)...).confirm("Run job "+j+" of "+name+" on "+n+" now?"))
				}
			}
		}
	}
	rollback := act("rollback", "roll back images", cmd("rollback")...).confirm("Swap in the images " + name + "'s last update replaced and recreate its containers?").options(waitOption)
	rename := act("rename", "rename", cmd("rename")...).input("New name for " + name).
		confirm("Rename " + name + "? The new name is committed to the stacks repository, and the stack stops while its volumes are renamed.")
	stop := act("stop", "stop", cmd("stop")...).confirm("Stop " + name + " on " + strings.Join(s.targets(), ", ") + "? It stays stopped until it is started.")
	restart := act("restart", "restart", cmd("restart")...).confirm("Restart " + name + "'s containers on " + strings.Join(s.targets(), ", ") + "?")
	if s.multi() {
		out = append(out,
			act("apply", "apply", cmd("apply")...).options(waitOption),
			act("update", "update", cmd("update")...).confirm("Pull images and recreate "+name+"'s containers?").options(waitOption),
			act("start", "start", cmd("start")...).options(waitOption),
			restart,
			rollback,
			stop)
		out = append(out, jobs...)
		for _, n := range s.Meta.Placement.Nodes {
			out = append(out, act("apply", "apply on "+n, cmd("apply", "--node", n)...).options(waitOption))
		}
		for _, n := range s.Meta.Placement.Nodes {
			out = append(out, act("restart", "restart on "+n, cmd("restart", "--node", n)...).confirm("Restart "+name+"'s containers on "+n+"?"))
		}
		for _, n := range s.Meta.Placement.Nodes {
			out = append(out, act("rollback", "roll back images on "+n, cmd("rollback", "--node", n)...).
				confirm("Swap in the images "+name+"'s last update replaced on "+n+" and recreate its containers there?").options(waitOption))
		}
		return append(append(out, nodeJobs...), rename)
	}
	if s.Owner == "" {
		return out
	}
	if slices.Contains(s.Meta.Placement.Nodes, s.Owner) {
		out = append(out,
			act("apply", "apply", cmd("apply")...).options(waitOption),
			act("update", "update", cmd("update")...).confirm("Pull images and recreate "+name+"'s containers?").options(waitOption),
			act("start", "start", cmd("start")...).options(waitOption),
			restart,
			rollback)
	}
	out = append(out, stop)
	if slices.Contains(s.Meta.Placement.Nodes, s.Owner) {
		out = append(out, jobs...)
	}
	if len(s.vhosts()) > 0 {
		out = append(out, act("dns", "point DNS at "+s.Owner, cmd("dns")...).preview(cmd("dns", "--dry-run")...))
	}
	for _, n := range s.Meta.Placement.Nodes {
		if n != s.Owner {
			out = append(out, act("move", "move to "+n, "move", name, n).
				confirm("Move "+name+" and its volumes from "+s.Owner+" to "+n+"? It stops while its data is copied.").
				preview("move", name, n, "--dry-run").
				options(killedOption, versionOption, waitOption))
		}
	}
	if slices.Contains(s.Meta.Placement.Nodes, s.Owner) {
		out = append(out, rename)
	}
	return out
}

// recoverActions offers the other nodes of a singleton whose owner is down.
func recoverActions(name string, s Stack, health func(string) string) []action {
	if s.multi() || s.Owner == "" || health(s.Owner) == "" {
		return nil
	}
	var out []action
	for _, n := range s.Meta.Placement.Nodes {
		if !strings.EqualFold(n, s.Owner) && health(n) == "" {
			out = append(out, act("recover", "recover on "+n, "recover", name, n, acceptDataLossFlag).
				confirm("Start "+name+" on "+n+" without the data on "+s.Owner+"? It uses the volumes "+n+" has, which may be old or missing; run the checks to list them.").
				preview("recover", name, n, "--dry-run").
				options(waitOption))
		}
	}
	return out
}

func serviceActions(name string, s Stack, svc string) []action {
	targets := s.targets()
	if s.Move != nil || len(targets) == 0 || !s.multi() && !slices.Contains(s.Meta.Placement.Nodes, s.Owner) {
		return nil
	}
	cmd := func(verb string, extra ...string) []string {
		return append([]string{"stack", name, "service", svc, verb}, extra...)
	}
	on := strings.Join(targets, ", ")
	out := []action{
		act("restart", "restart", cmd("restart")...).confirm("Restart " + svc + " of " + name + " on " + on + "?"),
		act("start", "start", cmd("start")...),
		act("stop", "stop", cmd("stop")...).confirm("Stop " + svc + " of " + name + " on " + on + "?"),
	}
	if s.multi() && len(targets) > 1 {
		for _, n := range targets {
			out = append(out, act("restart", "restart on "+n, cmd("restart", "--node", n)...).confirm("Restart "+svc+" of "+name+" on "+n+"?"))
		}
		for _, n := range targets {
			out = append(out, act("start", "start on "+n, cmd("start", "--node", n)...))
		}
		for _, n := range targets {
			out = append(out, act("stop", "stop on "+n, cmd("stop", "--node", n)...).confirm("Stop "+svc+" of "+name+" on "+n+"?"))
		}
	}
	return out
}

func unregisteredActions(u unregistered) []action {
	if u.meta.multi() {
		return []action{act("refresh", "refresh all stacks", "refresh")}
	}
	var out []action
	for _, n := range u.meta.Placement.Nodes {
		out = append(out, act("adopt", "adopt on "+n, "node", n, "adopt", u.name))
	}
	return out
}

func nodeActions(node string, maintenance bool) []action {
	cmd := func(verb string, extra ...string) []string {
		return append([]string{"node", node, verb}, extra...)
	}
	toggle := act("maintenance", "start maintenance", cmd("maintenance", "on")...)
	if maintenance {
		toggle = act("maintenance", "end maintenance", cmd("maintenance", "off")...)
	}
	return []action{
		act("refresh", "refresh", cmd("refresh")...),
		toggle,
		act("reset-checkout", "reset checkout to git", cmd("reset-checkout")...).
			confirm("Discard local edits and unpushed commits in the stacks checkout on " + node + "? They are saved in a git ref there, and its stacks are refreshed.").
			preview(cmd("reset-checkout", "--dry-run")...),
		act("apply", "apply", cmd("apply")...).options(waitOption),
		act("update", "update", cmd("update")...).confirm("Pull images and recreate the containers of every stack on " + node + "?").options(waitOption),
		act("start", "start", cmd("start")...).options(waitOption),
		act("stop", "stop", cmd("stop")...).confirm("Stop every stack on " + node + "? They stay stopped until they are started."),
		act("dns", "point DNS at "+node, cmd("dns")...).preview(cmd("dns", "--dry-run")...),
		act("drain", "drain", cmd("drain")...).
			confirm("Move every singleton and its volumes off " + node + ", one at a time? Each stops while its data is copied.").
			preview(cmd("drain", "--dry-run")...).
			options(append([]actionOption{{Flag: "--to", Label: "Move them to", Value: "any allowed node"}}, drainOptions...)...),
		act("undrain", "return drained stacks", cmd("undrain")...).
			confirm("Move the stacks a drain moved off " + node + " back to it, one at a time? Each stops while its data is copied.").
			preview(cmd("undrain", "--dry-run")...).
			options(drainOptions...),
	}
}

func clusterActions() []action {
	return []action{
		act("refresh", "refresh", "refresh"),
		act("apply", "apply", "apply").confirm("Start every stack where it runs?").options(waitOption),
		act("update", "update", "update").confirm("Pull images and recreate every stack's containers?").options(waitOption),
		act("resume", "resume moves", "resume").options(killedOption, waitOption),
		act("dns", "point DNS at owners", "cluster", "dns").preview("cluster", "dns", "--dry-run"),
	}
}

// forgetActions offers to forget each member with no daemon running, as
// cluster forget refuses the others.
func forgetActions(members []string, running []nodeInfo) []action {
	var out []action
	for _, m := range members {
		if !slices.ContainsFunc(running, func(n nodeInfo) bool { return strings.EqualFold(n.Name, m) }) {
			out = append(out, act("forget", "forget "+m, "cluster", "forget", m).
				confirm("Forget "+m+"? Its keys are retired from secrets."))
		}
	}
	return out
}

func pickStateActions(copies []stateCopy) []action {
	var out []action
	for _, c := range copies {
		out = append(out, act("pick-state", "keep "+c.Node+"'s state (version "+strconv.FormatInt(c.Version, 10)+")", "cluster", "pick-state", c.Node).
			confirm("Keep "+c.Node+"'s copy of the state? Every other copy is backed up and replaced."))
	}
	return out
}
