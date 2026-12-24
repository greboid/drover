package drover

import (
	"cmp"
	"encoding/json"
	"fmt"
	"html"
	"html/template"
	"maps"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"g5d.dev/drover/internal"
)

type webData struct {
	status         statusReport
	nodeStatus     statusReport
	cluster        clusterReport
	detail         stackReport
	diagnostics    *diagnosticsReport
	diagnosticsErr error
	deployments    *deploymentsReport
	deploymentsErr error
	backups        backupsReport
	networks       *networksReport
	unmanaged      *unmanagedReport
	volumes        volumesReport
	// volumesErr is why a stack's page could not list volumes; it then shows only their names.
	volumesErr error
	keys       *keysReport
	files      *volumeFilesReport
	// summary is the overview's figures that are slow to gather.
	summary *clusterSummary
	// text is output that came as plain text rather than reports.
	text     string
	busy     *operation
	warnings []template.HTML
	updated  time.Time
	// brief is set when the slow parts of the page were left out.
	brief bool
	// err is the failure of the commands the page itself shows.
	err error
}

func (d *webData) apply(msgs []message, nodeStatus bool) {
	for _, msg := range msgs {
		var err error
		switch msg.Kind {
		case msgStatus:
			into := &d.status
			if nodeStatus {
				into = &d.nodeStatus
			}
			*into = statusReport{}
			err = json.Unmarshal(msg.Data, into)
		case msgCluster:
			d.cluster = clusterReport{}
			err = json.Unmarshal(msg.Data, &d.cluster)
		case msgStack:
			d.detail = stackReport{}
			err = json.Unmarshal(msg.Data, &d.detail)
		case msgDiagnostics:
			d.diagnostics = &diagnosticsReport{}
			err = json.Unmarshal(msg.Data, d.diagnostics)
		case msgDeployments:
			d.deployments = &deploymentsReport{}
			err = json.Unmarshal(msg.Data, d.deployments)
		case msgUnmanaged:
			d.unmanaged = &unmanagedReport{}
			err = json.Unmarshal(msg.Data, d.unmanaged)
			for _, n := range slices.Sorted(maps.Keys(d.unmanaged.Errors)) {
				d.addWarning(template.HTML(html.EscapeString(n + ": " + d.unmanaged.Errors[n])))
			}
		case msgNetworks:
			d.networks = &networksReport{}
			err = json.Unmarshal(msg.Data, d.networks)
			for _, n := range slices.Sorted(maps.Keys(d.networks.Errors)) {
				d.addWarning(template.HTML(html.EscapeString(n + ": " + d.networks.Errors[n])))
			}
		case msgBackups:
			d.backups = backupsReport{}
			err = json.Unmarshal(msg.Data, &d.backups)
		case msgBusy:
			d.busy = &operation{}
			err = json.Unmarshal(msg.Data, d.busy)
		case msgVolumes:
			d.volumes = volumesReport{}
			err = json.Unmarshal(msg.Data, &d.volumes)
			for _, n := range slices.Sorted(maps.Keys(d.volumes.Errors)) {
				d.addWarning(template.HTML(html.EscapeString(n + ": " + d.volumes.Errors[n])))
			}
		case msgKeys:
			d.keys = &keysReport{}
			err = json.Unmarshal(msg.Data, d.keys)
		case msgVolumeFiles:
			d.files = &volumeFilesReport{}
			err = json.Unmarshal(msg.Data, d.files)
		case msgText:
			d.text += msg.Text
		case msgWarn:
			d.addWarning(spansHTML(msg.Spans))
		}
		if err != nil {
			d.addWarning(template.HTML(html.EscapeString("unreadable reply: " + err.Error())))
		}
	}
}

func (d *webData) addWarning(w template.HTML) {
	if !slices.Contains(d.warnings, w) {
		d.warnings = append(d.warnings, w)
	}
}

// Tones classify a state for colour: ok, warn, bad or idle.
const (
	toneOK   = "ok"
	toneWarn = "warn"
	toneBad  = "bad"
	toneIdle = "idle"
)

var toneRank = map[string]int{toneOK: 0, toneIdle: 1, toneWarn: 2, toneBad: 3}

func worst(tones ...string) string {
	out := ""
	for _, t := range tones {
		if out == "" || toneRank[t] > toneRank[out] {
			out = t
		}
	}
	return cmp.Or(out, toneIdle)
}

func toneOf(state string) string {
	switch state {
	case "?":
		return toneWarn
	case "jobs":
		return toneOK
	}
	switch stateSpan(state).Style {
	case styleGood:
		return toneOK
	case styleWarn:
		return toneWarn
	case styleBad:
		return toneBad
	}
	return toneIdle
}

func capitalize(s string) string {
	r, n := utf8.DecodeRuneInString(s)
	if n == 0 {
		return s
	}
	return string(unicode.ToUpper(r)) + s[n:]
}

var stateWords = map[string]string{
	"?":       "Unknown",
	"-":       "Not deployed",
	"jobs":    "Jobs only",
	"partial": "Partly running",
	"invalid": "Invalid config",
}

// humanState turns a CLI state such as "running 3/3" into a label.
func humanState(s string) string {
	word, rest, _ := strings.Cut(s, " ")
	label := cmp.Or(stateWords[word], capitalize(word))
	if rest != "" {
		label += " " + rest
	}
	return label
}

var gitWords = map[string]string{
	"current":   "Up to date",
	"changed":   "Changed since last apply",
	"new":       "Not registered",
	"removed":   "Removed from checkout",
	"unmanaged": "Not managed by drover",
	"no file":   "No compose file",
	"error":     "Compose file unreadable",
}

var modeWords = map[string]string{"singleton": "Single node", "each": "Each listed node", "global": "Every member"}

func spansHTML(sp []span) template.HTML {
	var b strings.Builder
	for i, s := range sp {
		text := strings.ReplaceAll(s.Text, "->", " → ")
		if i == 0 {
			text = capitalize(text)
		}
		text = html.EscapeString(text)
		switch s.Style {
		case styleBold:
			b.WriteString("<strong>" + text + "</strong>")
		case styleDim:
			b.WriteString(`<span class="muted">` + text + "</span>")
		case styleNode:
			b.WriteString(`<span class="t-node">` + text + "</span>")
		case styleGood:
			b.WriteString(`<span class="t-ok">` + text + "</span>")
		case styleWarn:
			b.WriteString(`<span class="t-warn">` + text + "</span>")
		case styleBad:
			b.WriteString(`<span class="t-bad">` + text + "</span>")
		default:
			b.WriteString(text)
		}
	}
	return template.HTML(b.String())
}

type webChip struct {
	Label, Href, Tone, Title string
}

func nodeHref(n string) string { return webView{view: viewNode, node: n}.path() }

func nodeChip(r nodeRef) webChip {
	c := webChip{Label: r.Name, Href: nodeHref(r.Name), Tone: toneOK}
	if r.Health != "" {
		c.Tone, c.Title = toneBad, r.Health
	}
	return c
}

func nodeChips(rs []nodeRef) []webChip {
	out := make([]webChip, len(rs))
	for i, r := range rs {
		out[i] = nodeChip(r)
	}
	return out
}

type webAction struct {
	Subject string
	Label   string
	Display string
	Args    string
	Preview string
	// Options is the JSON of the flags the dialog offers.
	Options string
	Confirm string
	Input   string
	Hint    string
	// OneNode limits an action offered for every node to one of them.
	OneNode bool
	// Danger marks an action that stops something or discards data.
	Danger bool
}

var dangerousActions = []string{"abort", "clear", "delete", "forget", "pick-state", "recover", "remove", "remove-force", "reset-checkout", "restore", "stop"}

// webActions splits a subject's actions into buttons and a menu.
type webActions struct {
	Subject string
	Key     string
	Buttons []webAction
	More    []webAction
	// Pages are where else to go, offered before the actions.
	Pages []webLink
	// Links are downloads offered after the actions.
	Links []webLink
	// Import, when set, offers to replace a volume's data with a tar.
	Import *webImport
}

type webImport struct {
	Href, Node, Volume, Stack string
}

type webLink struct {
	Display, Href, Title string
}

func newActions(key, subject string, actions []action, primary ...string) *webActions {
	if len(actions) == 0 {
		return nil
	}
	m := &webActions{Subject: subject, Key: key}
	for _, a := range actions {
		wa := webAction{Subject: subject, Label: a.Label, Display: capitalize(a.Label), Confirm: a.Confirm, Input: a.Input, Hint: actionHint(a), Danger: slices.Contains(dangerousActions, a.Key),
			OneNode: a.Key != "job" && a.Key != "restore" && slices.Contains(a.Args, "--node")}
		raw, _ := json.Marshal(a.Args)
		wa.Args = string(raw)
		if len(a.Options) > 0 {
			raw, _ := json.Marshal(a.Options)
			wa.Options = string(raw)
		}
		if a.Preview != nil {
			raw, _ := json.Marshal(a.Preview)
			wa.Preview = string(raw)
		}
		if len(m.Buttons) < 2 && slices.Contains(primary, a.Key) && !slices.Contains(a.Args, "--node") {
			m.Buttons = append(m.Buttons, wa)
			continue
		}
		m.More = append(m.More, wa)
	}
	return m
}

type webNodeState struct {
	Node, Href, Label, Tone string
}

type webStack struct {
	Name, Href, Tone, State, StateTone string
	Mode, Git, GitTone                 string
	Unregistered                       bool
	Nodes                              []webChip
	States                             []webNodeState
	Notes                              []template.HTML
	Actions                            *webActions
	// Usage is what the stack uses on the node whose page lists it.
	Usage *stackUsage
}

func stackStates(states []nodeState) (string, string, []webNodeState) {
	if len(states) == 1 {
		return humanState(states[0].State), toneOf(states[0].State), nil
	}
	var per []webNodeState
	var tones []string
	ok := 0
	for _, s := range states {
		t := toneOf(s.State)
		tones = append(tones, t)
		if t == toneOK {
			ok++
		}
		per = append(per, webNodeState{Node: s.Node, Href: nodeHref(s.Node), Label: humanState(s.State), Tone: t})
	}
	switch {
	case len(states) == 0:
		return "No state", toneIdle, nil
	case ok == len(states):
		return fmt.Sprintf("Running on %d nodes", ok), toneOK, per
	}
	return fmt.Sprintf("Running on %d of %d nodes", ok, len(states)), worst(tones...), per
}

func stackOf(r stackRow, href string) webStack {
	s := webStack{Name: r.Name, Href: href, Mode: cmp.Or(modeWords[r.Mode], r.Mode), Git: cmp.Or(gitWords[r.Git], capitalize(r.Git)), GitTone: toneOf(r.Git),
		Unregistered: r.Unregistered, Nodes: nodeChips(r.Nodes)}
	if r.Unregistered {
		s.Git, s.GitTone = "", toneIdle
	}
	s.State, s.StateTone, s.States = stackStates(r.States)
	tones := []string{s.StateTone}
	if s.GitTone == toneWarn || s.GitTone == toneBad {
		tones = append(tones, s.GitTone)
	}
	for _, n := range r.Notes {
		s.Notes = append(s.Notes, spansHTML(n))
		tones = append(tones, toneWarn)
	}
	s.Tone = worst(tones...)
	s.Actions = newActions(r.Name, r.Name, r.Actions, "resume", "apply", "adopt")
	return s
}

type webContainer struct {
	Node, NodeHref, State, Tone, Health, HealthTone, Status, ID, Image string
	Usage                                                              *containerUsage
}

func addUsage(cs []webContainer, service string, usage []nodeUsage) {
	for i := range cs {
		c := &cs[i]
		for _, n := range usage {
			if c.Node != "" && !strings.EqualFold(n.Node, c.Node) {
				continue
			}
			for _, u := range n.Containers {
				if u.Service == service && (c.ID == "" || u.ID == "" || c.ID == u.ID) {
					c.Usage = &u
					break
				}
			}
		}
	}
}

type webService struct {
	Name, Href, Tone, Image string
	Containers              []webContainer
	Schedules               []webScheduledJob
	Actions                 *webActions
}

func containerOf(c containerRow) webContainer {
	out := webContainer{Node: c.Node, State: humanState(c.State), Tone: toneOf(c.State), Status: c.Status, ID: c.ID, Image: c.Image}
	if c.Node != "" {
		out.NodeHref = nodeHref(c.Node)
	}
	if c.Health != "" && c.Health != "-" {
		out.Health, out.HealthTone = capitalize(c.Health), toneOf(c.Health)
	}
	return out
}

type webDNSRecord struct {
	Host, Record, Problem string
}

type webDNS struct {
	Hosts     []string
	Unmanaged bool
	Error     string
	Records   []webDNSRecord
}

type webScheduledJob struct {
	scheduledJobInfo
	Actions *webActions
}

type webStackDetail struct {
	webStack
	ConfigError string
	Differences []stackDifference
	Owner       *webChip
	File        string
	Jobs        []webService

	BackupsHref        string
	NetworksHref       string
	Deployments        *deploymentsReport
	DeploymentsErr     string
	DeploymentsLoading bool
	Volumes            []webVolumeGroup
	Secrets            int
	// SecretFiles lists each file secret, with its keys when the daemon reports them.
	SecretFiles []secretKeys
	// SecretNames are the file secrets to choose between when encrypting;
	// AskSecret asks for one by name when an older daemon did not list them.
	SecretNames []string
	AskSecret   bool
	EncryptHref string
	Services    []webService
	DNS         *webDNS
}

func stackDetailOf(r stackReport, node string) *webStackDetail {
	row := stackRow{Name: r.Name, Mode: r.Mode, Git: r.Git, Unregistered: r.Unregistered, Nodes: r.Placement, States: r.States, Notes: r.Notes}
	d := &webStackDetail{webStack: stackOf(row, ""), ConfigError: r.ConfigError, Differences: r.Differences, File: r.File, Secrets: r.Secrets}
	if r.ConfigError != "" {
		d.Tone = toneBad
	}
	jobActions := map[string][]action{}
	var stackActions []action
	for _, a := range r.Actions {
		// Job actions are offered on the job's row rather than the stack's menu.
		if a.Key == "job" && len(a.Args) > 3 {
			jobActions[a.Args[3]] = append(jobActions[a.Args[3]], a)
			continue
		}
		// The page has a section or link for these.
		switch a.Key {
		case "backups":
			d.BackupsHref = webView{view: viewBackups, stack: r.Name}.path()
			continue
		case "networks":
			d.NetworksHref = webView{view: viewNetworks, stack: r.Name}.path()
			continue
		}
		stackActions = append(stackActions, a)
	}
	d.Actions = newActions("stack:"+r.Name, r.Name, stackActions, "resume", "apply", "restart")
	if r.Secrets > 0 && !r.Unregistered {
		d.EncryptHref = "/encrypt/" + url.PathEscape(r.Name)
		switch names := encryptSecretNames(r); {
		case len(names) > 1:
			d.SecretNames = names
		case len(names) == 0 && r.Secrets > 1:
			d.AskSecret = true
		}
	}
	d.SecretFiles = r.SecretKeys
	if len(d.SecretFiles) == 0 {
		for _, n := range encryptSecretNames(r) {
			d.SecretFiles = append(d.SecretFiles, secretKeys{Name: n})
		}
	}
	if r.Owner != nil {
		c := nodeChip(*r.Owner)
		d.Owner = &c
	}
	for _, j := range r.Jobs {
		a := newActions("job:"+r.Name+"/"+j, r.Name+"/"+j, jobActions[j], "job")
		if a != nil {
			for _, list := range [][]webAction{a.Buttons, a.More} {
				for k := range list {
					if strings.HasPrefix(list[k].Label, "run job ") {
						list[k].Display = "Run" + strings.TrimPrefix(list[k].Label, "run job "+j)
					}
				}
			}
		}
		d.Jobs = append(d.Jobs, webService{Name: j, Actions: a})
	}
	for _, j := range r.ScheduledJobs {
		i := slices.IndexFunc(d.Jobs, func(s webService) bool { return s.Name == j.Name })
		if i < 0 {
			d.Jobs = append(d.Jobs, webService{Name: j.Name})
			i = len(d.Jobs) - 1
		}
		d.Jobs[i].Schedules = append(d.Jobs[i].Schedules, webScheduledJob{scheduledJobInfo: j, Actions: newActions("schedule:"+r.Name+"/"+j.Name+"/"+j.Node, r.Name+"/"+j.Name, j.Actions)})
	}
	for _, c := range r.Containers {
		wc := containerOf(c)
		if i := slices.IndexFunc(d.Jobs, func(s webService) bool { return s.Name == c.Service }); i >= 0 {
			d.Jobs[i].Containers = append(d.Jobs[i].Containers, wc)
			continue
		}
		i := slices.IndexFunc(d.Services, func(s webService) bool { return s.Name == c.Service })
		if i < 0 {
			href := webView{view: viewService, stack: r.Name, service: c.Service, node: node}.path()
			info, _ := r.service(c.Service)
			d.Services = append(d.Services, webService{Name: c.Service, Href: href, Image: c.Image,
				Actions: newActions("service:"+r.Name+"/"+c.Service, r.Name+"/"+c.Service, info.Actions, "restart")})
			i = len(d.Services) - 1
		}
		d.Services[i].Containers = append(d.Services[i].Containers, wc)
		d.Services[i].Tone = worst(d.Services[i].Tone, wc.Tone, cmp.Or(wc.HealthTone, toneOK))
	}
	if dns := r.DNS; dns != nil {
		d.DNS = &webDNS{Hosts: dns.Hosts, Unmanaged: dns.Unmanaged, Error: dns.Error}
		for _, rec := range dns.Records {
			d.DNS.Records = append(d.DNS.Records, webDNSRecord{Host: rec.Host, Record: rec.Record, Problem: strings.Join(rec.Problems, "; ")})
		}
	}
	return d
}

type webServiceDetail struct {
	Name, Stack, StackHref, Tone string
	Info                         serviceInfo
	DependsOn                    []webChip
	Containers                   []webContainer
	Diagnostics                  *diagnosticsReport
	DiagnosticsErr               string
	DiagnosticsLoading           bool
	Actions                      *webActions
	// CopyHref is where files are downloaded from and uploaded to, and
	// ExecHref where commands are run; Nodes are the nodes to choose
	// between when there are several.
	CopyHref string
	ExecHref string
	Nodes    []string
	Node     string
}

func serviceDetailOf(r stackReport, svc, node string) *webServiceDetail {
	d := &webServiceDetail{Name: svc, Stack: r.Name, StackHref: webView{view: viewStack, stack: r.Name, node: node}.path()}
	d.Info, _ = r.service(svc)
	tones := []string{}
	for _, c := range r.Containers {
		if c.Service == svc {
			wc := containerOf(c)
			d.Containers = append(d.Containers, wc)
			tones = append(tones, wc.Tone, cmp.Or(wc.HealthTone, toneOK))
			if c.Node != "" && !slices.Contains(d.Nodes, c.Node) && (node == "" || strings.EqualFold(c.Node, node)) {
				d.Nodes = append(d.Nodes, c.Node)
			}
		}
	}
	d.Tone = worst(tones...)
	for _, dep := range d.Info.DependsOn {
		d.DependsOn = append(d.DependsOn, webChip{Label: dep, Href: webView{view: viewService, stack: r.Name, service: dep, node: node}.path()})
	}
	d.Actions = newActions("service:"+r.Name+"/"+svc, r.Name+"/"+svc, d.Info.Actions, "restart")
	if len(d.Nodes) > 0 {
		d.CopyHref = "/copy/" + url.PathEscape(r.Name) + "/" + url.PathEscape(svc)
		d.ExecHref = "/exec/" + url.PathEscape(r.Name) + "/" + url.PathEscape(svc)
		if len(d.Nodes) == 1 {
			d.Node, d.Nodes = d.Nodes[0], nil
		}
	}
	return d
}

type webNode struct {
	Name, Href, Tone, Build, Role, Member, Dir string
	// Than names the answering daemon and its build, which Outdated compares against.
	Than                                  string
	Ops                                   int
	Local, Outdated, Baseline, Discovered bool
	Missing                               []string
	Actions                               *webActions
}

// nodesOf lists every running daemon and every member without one.
func nodesOf(r clusterReport) []webNode {
	var out []webNode
	member := func(name string) (nodeRef, bool) {
		i := slices.IndexFunc(r.Coordinators, func(c nodeRef) bool { return strings.EqualFold(c.Name, name) })
		if i < 0 {
			return nodeRef{}, false
		}
		return r.Coordinators[i], true
	}
	than := ""
	for _, n := range r.Nodes {
		if n.Local {
			than = n.Name + "'s " + n.Build
		}
	}
	for _, n := range r.Nodes {
		w := webNode{Than: than, Name: n.Name, Href: nodeHref(n.Name), Build: n.Build, Role: n.Marker, Dir: n.Dir, Ops: n.Ops, Local: n.Local, Outdated: n.Outdated,
			Baseline: n.Baseline, Discovered: true, Missing: n.Missing, Tone: toneOK}
		switch c, ok := member(n.Name); {
		case !ok:
			w.Member, w.Tone = "Not yet a member; joins on the next refresh", toneWarn
		case c.Health != "":
			w.Member, w.Tone = capitalize(c.Health), toneBad
		}
		if w.Tone == toneOK && (n.Maintenance || n.Outdated || len(n.Missing) > 0 || n.Dir != "") {
			w.Tone = toneWarn
		}
		w.Actions = newActions("node:"+n.Name, n.Name, n.Actions, "apply")
		out = append(out, w)
	}
	for _, c := range r.Coordinators {
		if !slices.ContainsFunc(r.Nodes, func(n nodeInfo) bool { return strings.EqualFold(n.Name, c.Name) }) {
			out = append(out, webNode{Name: c.Name, Href: nodeHref(c.Name), Tone: toneBad, Member: capitalize(cmp.Or(c.Health, "no daemon running"))})
		}
	}
	slices.SortFunc(out, func(a, b webNode) int { return strings.Compare(a.Name, b.Name) })
	return out
}

type webVolume struct {
	Name, Stack, StackHref, Key, State, Tone, Users, Size string
	// FilesHref is empty for a volume whose files drover cannot reach.
	FilesHref string
	Actions   *webActions
}

type webVolumeGroup struct {
	Node, NodeHref string
	Volumes        []webVolume
}

var volumeTones = map[string]string{volumeCurrent: toneOK, volumeLeftover: toneWarn, volumeOrphan: toneWarn, volumeMoving: toneWarn, volumeUnmanaged: toneIdle}

func volumeGroupsOf(rows []volumeRow) []webVolumeGroup {
	var out []webVolumeGroup
	for _, v := range rows {
		i := slices.IndexFunc(out, func(g webVolumeGroup) bool { return g.Node == v.Node })
		if i < 0 {
			out = append(out, webVolumeGroup{Node: v.Node, NodeHref: nodeHref(v.Node)})
			i = len(out) - 1
		}
		w := webVolume{Name: v.Name, Stack: v.Stack, Key: v.Key, State: capitalize(v.State), Tone: cmp.Or(volumeTones[v.State], toneIdle), Users: userNames(v.Users), Size: v.Size()}
		if v.Driver == "" || v.Driver == "local" {
			w.FilesHref = webView{view: viewFiles, node: v.Node, volume: v.Name}.path()
		}
		if v.Stack != "" {
			w.StackHref = webView{view: viewStack, stack: v.Stack}.path()
		}
		w.Actions = newActions("volume:"+v.Node+"/"+v.Name, v.Name+" on "+v.Node, v.Actions)
		if v.Stack != "" && v.Key != "" && v.State == volumeCurrent {
			if w.Actions == nil {
				w.Actions = &webActions{Subject: v.Name + " on " + v.Node, Key: "volume:" + v.Node + "/" + v.Name}
			}
			q := url.Values{"node": {v.Node}}
			l := webLink{Display: "Export", Title: "Download the volume as a tar"}
			if (volumeListing{Users: v.Users}).running() {
				q.Set("live", "1")
				l = webLink{Display: "Export live", Title: "Download the volume as a tar while running containers use it"}
			}
			l.Href = "/export/" + url.PathEscape(v.Stack) + "/" + url.PathEscape(v.Key) + "?" + q.Encode()
			w.Actions.Links = append(w.Actions.Links, l)
			w.Actions.Import = &webImport{Href: "/import/" + url.PathEscape(v.Stack) + "/" + url.PathEscape(v.Key), Node: v.Node, Volume: v.Name, Stack: v.Stack}
		}
		if w.Actions != nil && w.FilesHref != "" {
			w.Actions.Pages = []webLink{{Display: "Browse files", Href: w.FilesHref, Title: "View, download, upload and delete files in the volume"}}
		}
		out[i].Volumes = append(out[i].Volumes, w)
	}
	return out
}

type webFilesView struct {
	Volume, Node, NodeHref string
	Path                   string
	// Parts link to the volume's root and each directory down to Path.
	Parts []webCrumb
	Dir   bool
	Entry webFileRow
	Files []webFileRow
	More  bool
	Text  *string
	Cut   bool
	// Media is image, video or audio when the browser can show the file.
	Media, MediaHref string
	UploadHref       string
	DownloadHref     string
	CanUpload        bool
	Actions          *webActions
}

type webFileRow struct {
	Name, Href, DownloadHref, Type, Target string
	Mode, Owner, Size, Time                string
	Actions                                *webActions
}

// filesOf builds the page of r; write offers changes to the files.
func filesOf(r volumeFilesReport, v webView, write bool) *webFilesView {
	at := func(p string) string {
		return webView{view: viewFiles, node: v.node, volume: v.volume, file: p}.path()
	}
	download := func(p string) string {
		return "/files/" + url.PathEscape(v.node) + "/" + url.PathEscape(v.volume) + "/download?path=" + url.QueryEscape(p)
	}
	row := func(f internal.VolumeFile, p string) webFileRow {
		w := webFileRow{Name: f.Name, Type: f.Type, Target: f.Target, Mode: f.Mode.String(), Owner: fmt.Sprintf("%d:%d", f.UID, f.GID), Size: "—", Time: f.Mtime.Local().Format(time.DateTime), Href: at(p)}
		if f.Type == "file" {
			w.Size = diskSizeText(f.Size)
		}
		if f.Type == "file" || f.Type == "dir" {
			w.DownloadHref = download(p)
		}
		if write && p != "/" {
			w.Actions = newActions("file:"+p, p, volumeFileActions(v.node, v.volume, p, f.Type))
		}
		return w
	}
	out := &webFilesView{Volume: v.volume, Node: v.node, NodeHref: nodeHref(v.node), Path: r.Path, Dir: r.Entry.Type == "dir", Entry: row(r.Entry, r.Path), More: r.More, Text: r.Text, Cut: r.Cut,
		UploadHref: "/files/" + url.PathEscape(v.node) + "/" + url.PathEscape(v.volume)}
	out.DownloadHref = out.Entry.DownloadHref
	if t := mediaType(r.Path); r.Entry.Type == "file" && r.Entry.Size > 0 && (r.Text == nil || t == svgType) {
		out.Media, _, _ = strings.Cut(t, "/")
		out.MediaHref = out.UploadHref + "/view?path=" + url.QueryEscape(r.Path)
	}
	out.CanUpload = write && out.Dir
	if out.Actions = out.Entry.Actions; r.Link && out.Actions != nil {
		out.Actions = newActions("file:"+r.Path, r.Path, volumeFileActions(v.node, v.volume, r.Path, "symlink"))
	}
	out.Parts = []webCrumb{{v.volume, at("/")}}
	dir := "/"
	for part := range strings.SplitSeq(strings.Trim(r.Path, "/"), "/") {
		if part != "" {
			dir = path.Join(dir, part)
			out.Parts = append(out.Parts, webCrumb{part, at(dir)})
		}
	}
	for _, f := range r.Files {
		out.Files = append(out.Files, row(f, path.Join(r.Path, f.Name)))
	}
	return out
}

type webBackup struct {
	backupRow
	StackHref string
	// Older counts earlier snapshots of the same volume left out.
	Older   int
	Actions *webActions
}

// backupsOf lists a stack's snapshots, or for every stack the newest of each
// volume on each host.
func backupsOf(r backupsReport) []webBackup {
	var out []webBackup
	newest := map[[2]string]int{}
	for _, s := range r.Snapshots {
		// Snapshots without a volume are told apart by their paths.
		key := [2]string{s.Host, cmp.Or(s.Volume, "\x00"+strings.Join(s.Paths, "\x00"))}
		if i, ok := newest[key]; ok && r.Stack == "" {
			out[i].Older++
			continue
		}
		newest[key] = len(out)
		w := webBackup{backupRow: s, Actions: newActions("backup:"+s.ID, cmp.Or(s.Volume, s.Short()), s.Actions)}
		if s.Stack != "" {
			w.StackHref = webView{view: viewBackups, stack: s.Stack}.path()
		}
		out = append(out, w)
	}
	return out
}

// stackVolumesOf lists the stack's volumes on every node, then those it
// declares that are on none of the nodes it runs on.
func stackVolumesOf(r stackReport, vols volumesReport, err error) []webVolumeGroup {
	var rows []volumeRow
	found := map[string]bool{}
	for _, v := range vols.Volumes {
		if v.Stack != r.Name {
			continue
		}
		rows = append(rows, v)
		if v.State == volumeCurrent || v.State == volumeMoving {
			found[v.Key] = true
		}
	}
	out := volumeGroupsOf(rows)
	// Volumes are only matched to registered stacks with a valid config.
	state := "Not created"
	if err != nil || r.Unregistered || r.ConfigError != "" || slices.ContainsFunc(r.States, func(s nodeState) bool { return vols.Errors[s.Node] != "" }) {
		state = "Unknown"
	}
	var missing []webVolume
	for _, name := range r.Volumes {
		if key, _, _ := strings.Cut(name, " "); !found[key] {
			missing = append(missing, webVolume{Name: name, State: state, Tone: toneIdle})
		}
	}
	if len(missing) > 0 {
		out = append(out, webVolumeGroup{Volumes: missing})
	}
	return out
}

type webSideItem struct {
	Label, Href, Tone, Title, Note string
	Active                         bool
	// Sections is set for a registered stack, whose sections can be searched for.
	Sections bool
}

type webJobLink struct {
	Href, Label, Subject, Tone, When string
	Active                           bool
}

type webSide struct {
	// Stacks are listed in the jump dialog, and those in Attention in the sidebar.
	Stacks      []webSideItem
	Attention   []webSideItem
	Nodes       []webSideItem
	Jobs        []webJobLink
	Cluster     *webActions
	Overview    bool
	StacksPage  bool
	Volumes     bool
	Backups     bool
	Networks    bool
	Unmanaged   bool
	ClusterPage bool
	// PeerDown is set while a member is unreachable, so actions offer --without-peer.
	PeerDown bool
}

type webProblem struct {
	Name, Href, Tone, Text string
	Notes                  []template.HTML
}

type webOverview struct {
	Stacks, StacksOK, Nodes, NodesUp int
	Problems                         []webProblem
	Rows                             []webStack
	NodeRows                         []webNode
	Checkout                         string
	Builds                           string
	Format                           string
	Actions                          *webActions
}

// problem is a short description of what is wrong with s, or "" when nothing is.
func (s webStack) problem() string {
	if s.Tone != toneWarn && s.Tone != toneBad {
		return ""
	}
	ok := 0
	for _, st := range s.States {
		if st.Tone == toneOK {
			ok++
		}
	}
	switch {
	case len(s.States) > 0 && ok < len(s.States):
		return fmt.Sprintf("%d of %d nodes", ok, len(s.States))
	case len(s.States) == 0 && s.StateTone != toneOK:
		return strings.ToLower(s.State)
	case s.GitTone == toneWarn || s.GitTone == toneBad:
		return strings.ToLower(s.Git)
	case len(s.Notes) > 0:
		return "see notes"
	}
	return strings.ToLower(s.State)
}

func (n webNode) problem() string {
	switch {
	case n.Tone == toneOK:
		return ""
	case n.Member != "":
		return strings.ToLower(n.Member)
	case n.Outdated:
		return "build " + n.Build + " differs from " + n.Than
	case len(n.Missing) > 0:
		return "missing " + strings.Join(n.Missing, ", ")
	}
	return "state dir differs"
}

func overviewOf(d *webData) *webOverview {
	o := &webOverview{Checkout: strings.TrimPrefix(d.status.Checkout, "checkout "), Actions: newActions("cluster", "Cluster", d.cluster.Actions)}
	if f := d.cluster.Format; f != nil {
		o.Format = f.String()
	}
	for _, r := range d.status.Stacks {
		st := stackOf(r, webView{view: viewStack, stack: r.Name}.path())
		o.Rows = append(o.Rows, st)
		o.Stacks++
		if st.Tone == toneOK {
			o.StacksOK++
		}
		if text := st.problem(); text != "" {
			o.Problems = append(o.Problems, webProblem{Name: st.Name, Href: st.Href, Tone: st.Tone, Text: capitalize(text), Notes: st.Notes})
		}
	}
	builds := map[string]bool{}
	for _, n := range nodesOf(d.cluster) {
		o.NodeRows = append(o.NodeRows, n)
		o.Nodes++
		if n.Tone != toneBad {
			o.NodesUp++
		}
		if n.Build != "" {
			builds[n.Build] = true
		}
		if text := n.problem(); text != "" {
			o.Problems = append(o.Problems, webProblem{Name: n.Name, Href: n.Href, Tone: n.Tone, Text: capitalize(text)})
		}
	}
	slices.SortStableFunc(o.Problems, func(a, b webProblem) int { return toneRank[b.Tone] - toneRank[a.Tone] })
	switch keys := slices.Sorted(maps.Keys(builds)); len(keys) {
	case 0:
	case 1:
		o.Builds = keys[0] + " on every node"
	default:
		o.Builds = "Mixed: " + strings.Join(keys, ", ")
	}
	return o
}

type webCrumb struct {
	Label string
	Href  string
}

func busyText(op operation) string {
	return "drover " + strings.Join(op.Args, " ") + " is running for " + op.Client + " since " + op.Started.Format(time.TimeOnly) + ". Actions are paused until it finishes."
}

func jobTone(j *webJob) string {
	switch {
	case !j.done:
		return "run"
	case j.err != nil:
		return toneBad
	}
	return toneOK
}

func (s *web) recent(login string, n int, active int) []webJobLink {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []webJobLink
	for _, j := range slices.Backward(s.jobs) {
		if j.login != login {
			continue
		}
		j.mu.Lock()
		out = append(out, webJobLink{Href: "/jobs/" + strconv.Itoa(j.id), Label: capitalize(j.label), Subject: j.subject, Tone: jobTone(j), When: j.started.Format("15:04"), Active: j.id == active})
		j.mu.Unlock()
		if len(out) == n {
			break
		}
	}
	return out
}

type webKeys struct {
	Node    string
	Keys    []webKey
	Actions *webActions
	// Reload is set when the credential and the loaded keys differ.
	Reload    bool
	LoadError string
	// Text is the key list of a daemon that does not report keys.
	Text template.HTML
}

type webKey struct {
	Key, Short                            string
	Credential, Loaded, Recorded, Retired bool
	Actions                               *webActions
}

func keysOf(d *webData, node string) *webKeys {
	if d.keys == nil {
		return &webKeys{Node: node, Text: ansiHTML(d.text)}
	}
	r := d.keys
	k := &webKeys{Node: node, LoadError: r.LoadError, Actions: newActions("keys:"+node, node+" keys", r.Actions, "add")}
	for _, row := range r.Keys {
		short := shortKey(row.Key)
		k.Keys = append(k.Keys, webKey{Key: row.Key, Short: short, Credential: row.Credential, Loaded: row.Loaded, Recorded: row.Recorded, Retired: row.Retired,
			Actions: newActions("key:"+node+"/"+row.Key, short+" on "+node, row.Actions)})
		if row.Credential != row.Loaded {
			k.Reload = true
		}
	}
	return k
}
