package drover

import (
	"cmp"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/charmbracelet/x/ansi"
)

// nodeRef is a node name and why it cannot serve its stacks, if it cannot.
type nodeRef struct {
	Name   string
	Health string `json:",omitempty"`
}

func (n nodeRef) span() span {
	if n.Health != "" {
		return badSpan(n.Name + "(" + n.Health + ")")
	}
	return nodeSpan(n.Name)
}

func nodeRefSpans(nodes []nodeRef) []span {
	groups := make([][]span, len(nodes))
	for i, n := range nodes {
		groups[i] = []span{n.span()}
	}
	return joinSpans(groups, ",")
}

// nodeState is a stack's state on one node; Node is empty when only one node is relevant.
type nodeState struct {
	Node  string `json:",omitempty"`
	State string
}

// moveInfo is a stack's unfinished migration; Phase is the next step.
type moveInfo struct {
	From, To, Phase string
}

type work struct {
	Move    *moveInfo `json:",omitempty"`
	Pending []string  `json:",omitempty"`
	Drain   []string  `json:",omitempty"`
}

func workOf(s Stack) work {
	w := work{Pending: s.Pending, Drain: s.Drain}
	if m := s.Move; m != nil {
		w.Move = &moveInfo{m.From, m.To, m.Phase}
	}
	return w
}

type stackRow struct {
	Name, Mode, Git string
	Unregistered    bool `json:",omitempty"`
	Nodes           []nodeRef
	States          []nodeState
	Notes           [][]span `json:",omitempty"`
	work
	Actions []action `json:",omitempty"`
}

// statusReport is the overview of every stack, or of those involving a node.
// Actions apply to every stack covered.
type statusReport struct {
	Checkout string `json:",omitempty"`
	Stacks   []stackRow
	Usage    []nodeUsage `json:",omitempty"`
	Actions  []action    `json:",omitempty"`
}

type containerRow struct {
	Service, Node, State, Health, Image, Status string
	ID                                          string `json:",omitempty"`
}

type serviceInfo struct {
	Name      string
	Image     string
	Restart   string   `json:",omitempty"`
	DependsOn []string `json:",omitempty"`
	Mounts    []string `json:",omitempty"`
	Networks  []string `json:",omitempty"`
	Secrets   []string `json:",omitempty"`
	Hosts     []string `json:",omitempty"`
	Actions   []action `json:",omitempty"`
}

type dnsRecord struct {
	Host, Record string
	Problems     []string `json:",omitempty"`
}

type dnsReport struct {
	Hosts []string
	// Unmanaged is set for stacks whose DNS drover does not point.
	Unmanaged bool        `json:",omitempty"`
	Error     string      `json:",omitempty"`
	Records   []dnsRecord `json:",omitempty"`
}

type stackReport struct {
	Name          string
	Unregistered  bool `json:",omitempty"`
	Mode          string
	Placement     []nodeRef
	Owner         *nodeRef `json:",omitempty"`
	File          string   `json:",omitempty"`
	Git           string   `json:",omitempty"`
	ConfigError   string   `json:",omitempty"`
	States        []nodeState
	Notes         [][]span           `json:",omitempty"`
	Jobs          []string           `json:",omitempty"`
	Usage         []nodeUsage        `json:",omitempty"`
	ScheduledJobs []scheduledJobInfo `json:",omitempty"`
	Volumes       []string           `json:",omitempty"`
	// Differences are what an apply would change, on the nodes where it would.
	Differences []stackDifference `json:",omitempty"`
	Secrets     int               `json:",omitempty"`
	SecretNames []string          `json:",omitempty"`
	// SecretKeys is unset by daemons before it was added.
	SecretKeys []secretKeys `json:",omitempty"`
	Containers []containerRow
	Services   []serviceInfo `json:",omitempty"`
	DNS        *dnsReport    `json:",omitempty"`
	work
	Actions []action `json:",omitempty"`
}

type nodeInfo struct {
	Name  string
	Build string
	Ops   int
	// Local is the node that answered; Outdated a build other than its own.
	Local    bool     `json:",omitempty"`
	Outdated bool     `json:",omitempty"`
	Baseline bool     `json:",omitempty"`
	Missing  []string `json:",omitempty"`
	Dir      string   `json:",omitempty"`
	// Format is the newest state format the build supports; Uptime how
	// many seconds its daemon has run.
	Format int    `json:",omitempty"`
	Uptime int64  `json:",omitempty"`
	Marker string `json:",omitempty"`
	// Maintenance is whether the whole node is in maintenance.
	Maintenance bool     `json:",omitempty"`
	Actions     []action `json:",omitempty"`
}

type nodesReport struct {
	Nodes []nodeInfo
}

type clusterReport struct {
	Checkout     string `json:",omitempty"`
	Coordinators []nodeRef
	Nodes        []nodeInfo
	// Diverged lists the state copies when the last lock found them diverged.
	Diverged []stateCopy `json:",omitempty"`
	Format   *formatInfo `json:",omitempty"`
	Actions  []action    `json:",omitempty"`
}

func clusterHeader(r clusterReport) []string {
	var out []string
	if r.Checkout != "" {
		out = append(out, dimStyle.render(r.Checkout))
	}
	out = append(out, boldStyle.render("members:")+" "+renderSpans(nodeRefSpans(r.Coordinators)))
	if r.Format != nil {
		out = append(out, boldStyle.render("state format:")+" "+r.Format.String())
	}
	if len(r.Diverged) > 0 {
		out = append(out, badStyle.render("state diverged: "+joinCopies(r.Diverged)+"; pick the copy to keep"))
	}
	return out
}

func (r stackRow) stateSpans() []span {
	groups := make([][]span, len(r.States))
	for i, s := range r.States {
		if s.Node != "" {
			groups[i] = append(groups[i], dimSpan(s.Node+":"))
		}
		groups[i] = append(groups[i], stateSpan(s.State))
	}
	return joinSpans(groups, " ")
}

func renderStatus(b *strings.Builder, r statusReport) {
	if r.Checkout != "" {
		b.WriteString(dimStyle.render(r.Checkout) + "\n")
	}
	renderUsage(b, r.Usage)
	t := stacksTable(r.Stacks)
	t.write(b)
}

func stacksTable(rows []stackRow) *table {
	var t table
	t.header("STACK", "MODE", "NODES", "GIT", "STATE", "NOTES")
	for _, s := range rows {
		t.row(boldStyle.render(s.Name), s.Mode, renderSpans(nodeRefSpans(s.Nodes)), stateSpan(s.Git).render(), renderSpans(s.stateSpans()), renderSpans(joinSpans(s.Notes, "; ")))
	}
	return &t
}

func renderStack(b *strings.Builder, r stackReport) {
	renderStackInfo(b, r)
	b.WriteString("\n")
	containersTable(r.Containers).write(b)
	renderDifferences(b, r.Differences)
	renderUsage(b, r.Usage)
	if r.DNS != nil {
		renderDNS(b, *r.DNS)
	}
}

func renderStackInfo(b *strings.Builder, r stackReport) { stackInfoTable(r).write(b) }

func stackInfoTable(r stackReport) *table {
	var t table
	kv := func(k string, v ...any) { t.row(boldStyle.render(k), renderSpans(spans(v...))) }
	kv("stack", boldSpan(r.Name))
	if r.Unregistered {
		kv("registration", warnSpan("unregistered"))
	}
	kv("mode", r.Mode)
	kv("placement", nodeRefSpans(r.Placement))
	if r.Owner != nil {
		kv("owner", r.Owner.span())
	}
	if r.File != "" {
		kv("file", r.File)
	}
	if r.Git != "" {
		kv("git", stateSpan(r.Git))
	}
	if r.ConfigError != "" {
		kv("config", stateSpan("invalid"), ": "+r.ConfigError)
	}
	for _, s := range r.States {
		kv("state", nodeSpan(s.Node), ": ", stateSpan(s.State))
	}
	for _, n := range r.Notes {
		kv("note", n)
	}
	if len(r.Jobs) > 0 {
		kv("jobs", strings.Join(r.Jobs, ", "))
		for _, j := range r.ScheduledJobs {
			summary := j.ScheduleState() + ", next " + j.Next() + ", last success " + j.Success()
			if len(j.Runs) > 0 {
				summary += ", last run " + j.Runs[0].State + " (" + j.Runs[0].Duration() + ")"
			}
			if j.Error != "" {
				summary += ": " + j.Error
			}
			kv(j.Name+" on "+j.Node, summary)
		}
	}
	if len(r.Volumes) > 0 {
		kv("volumes", strings.Join(r.Volumes, ", "))
	}
	switch names := encryptSecretNames(r); {
	case len(r.SecretKeys) > 0:
		for i, f := range r.SecretKeys {
			k := ""
			if i == 0 {
				k = "secrets"
			}
			kv(k, boldSpan(f.Name), ": ", cmp.Or(strings.Join(f.Keys, ", "), "no keys"))
		}
	case len(names) > 0:
		kv("secrets", strings.Join(names, ", "))
	case r.Secrets > 0:
		kv("secrets", fmt.Sprintf("%d file(s)", r.Secrets))
	}
	return &t
}

func containersTable(rows []containerRow) *table {
	var t table
	t.header("SERVICE", "NODE", "STATE", "HEALTH", "IMAGE", "STATUS")
	for _, c := range rows {
		t.row(boldStyle.render(c.Service), nodeOrDash(c.Node), stateSpan(c.State).render(), stateSpan(cmp.Or(c.Health, "-")).render(), dimStyle.render(cmp.Or(c.Image, "-")), cmp.Or(c.Status, "-"))
	}
	return &t
}

func (r stackReport) service(svc string) (serviceInfo, bool) {
	i := slices.IndexFunc(r.Services, func(s serviceInfo) bool { return s.Name == svc })
	if i < 0 {
		return serviceInfo{}, false
	}
	return r.Services[i], true
}

func renderDNS(b *strings.Builder, d dnsReport) {
	b.WriteString("\n")
	label := boldStyle.render("dns:") + " " + strings.Join(d.Hosts, ", ")
	switch {
	case d.Unmanaged:
		b.WriteString(label + " " + dimStyle.render("(not managed for each and global stacks)") + "\n")
		return
	case d.Error != "":
		b.WriteString(label + "\n")
		b.WriteString(renderMessage(message{Kind: msgWarn, Spans: spans("dns: " + d.Error)}))
		return
	}
	dnsTable(d).write(b)
}

func dnsTable(d dnsReport) *table {
	var t table
	t.header("HOST", "RECORD", "STATE")
	for _, r := range d.Records {
		state := stateSpan("ok")
		if len(r.Problems) > 0 {
			state = badSpan(strings.Join(r.Problems, "; "))
		}
		t.row(boldStyle.render(r.Host), r.Record, state.render())
	}
	return &t
}

func renderNodes(b *strings.Builder, r nodesReport) {
	t := nodesTable(r.Nodes)
	t.write(b)
}

func nodesTable(nodes []nodeInfo) *table {
	var t table
	t.header("NODE", "BUILD", "OPS", "NOTES")
	for _, n := range nodes {
		name := nodeStyle.render(n.Name)
		if n.Local {
			name = nodeStyle.bold().render(n.Name)
		}
		build := n.Build
		if n.Outdated {
			build = warnStyle.render(build)
		}
		var notes []span
		add := func(s span) {
			if len(notes) > 0 {
				notes = append(notes, span{Text: " "})
			}
			notes = append(notes, s)
		}
		if n.Maintenance {
			add(warnSpan("maintenance"))
		}
		if n.Baseline {
			add(dimSpan("baseline"))
		}
		if len(n.Missing) > 0 {
			add(warnSpan("missing=" + strings.Join(n.Missing, ",")))
		}
		if n.Dir != "" {
			add(span{Text: "dir=" + n.Dir})
		}
		if n.Marker != "" {
			add(dimSpan(n.Marker))
		}
		t.row(name, build, fmt.Sprint(n.Ops), renderSpans(notes))
	}
	return &t
}

func renderCluster(b *strings.Builder, r clusterReport) {
	for _, l := range clusterHeader(r) {
		b.WriteString(l + "\n")
	}
	if len(r.Nodes) > 0 {
		renderNodes(b, nodesReport{r.Nodes})
	}
}

func nodeOrDash(n string) string {
	if n == "" {
		return dimStyle.render("-")
	}
	return nodeStyle.render(n)
}

// operation is a state change holding the daemon's lock.
type operation struct {
	Args []string
	// Client is the host that asked for it, or "daemon" for its own work.
	Client  string
	Started time.Time
}

func renderBusy(b *strings.Builder, op operation) {
	b.WriteString(warnStyle.render("busy:") + " " + strings.Join(op.Args, " ") + dimStyle.render(" for "+op.Client+" since "+op.Started.Format(time.TimeOnly)) + "\n")
}

// busy reports op; Text lets clients that predate the message print it.
func busy(w io.Writer, op operation) {
	m := message{Kind: msgBusy}
	m.Data, _ = json.Marshal(op)
	var b strings.Builder
	renderBusy(&b, op)
	m.Text = ansi.Strip(b.String())
	emit(w, m)
}
