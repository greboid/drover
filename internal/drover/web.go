package drover

import (
	"bytes"
	"cmp"
	"context"
	"embed"
	"encoding/json"
	"html"
	"html/template"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/csmith/middleware"

	"g5d.dev/drover/internal"
)

//go:embed web
var webFiles embed.FS

var webTemplates = template.Must(template.New("").Funcs(template.FuncMap{"dict": dict, "logsHref": logsHref, "terminalHref": terminalHref}).ParseFS(webFiles, "web/*.html"))

// dict builds a map from key-value pairs, to pass several values to a template.
func dict(kv ...any) map[string]any {
	m := map[string]any{}
	for i := 0; i+1 < len(kv); i += 2 {
		m[kv[i].(string)] = kv[i+1]
	}
	return m
}

const webJobLimit = 50

const webRefresh = 10 * time.Second

// web serves the dashboard over HTTP, running commands as the daemon does for
// remote clients.
type web struct {
	name    string
	run     func(args []string, client string, w io.Writer) error
	whois   func(context.Context, string) (internal.WhoIs, error)
	refresh time.Duration
	// local serves this host only; the daemon each command is forwarded to checks its grants.
	local bool
	// creds seals credentials for cluster creds; nil when they cannot be read here.
	creds func(map[string]string) ([]byte, error)

	mu     sync.Mutex
	jobs   []*webJob
	nextID int
	// changed is closed and replaced when a job finishes.
	changed chan struct{}
}

func newWeb(d *daemon) *web {
	return &web{
		name:    d.name,
		run:     d.run,
		whois:   func(ctx context.Context, ip string) (internal.WhoIs, error) { return tailscaleWhoIs(ctx, ip) },
		refresh: webRefresh,
		changed: make(chan struct{}),
		creds:   webCreds(func() (internal.Config, error) { return d.cfg, nil }, d.dir),
	}
}

// serveWeb serves the web UI on each tailscale address, retrying until tailscale is up.
func serveWeb(ctx context.Context, h http.Handler, port int) {
	for {
		ls, err := listenTailscale(ctx, port)
		if err == nil {
			slog.Info("web", "addrs", listenAddrs(ls))
			var srvs []*http.Server
			for _, l := range ls {
				srv := &http.Server{Handler: h, ReadHeaderTimeout: 10 * time.Second, BaseContext: func(net.Listener) context.Context { return ctx }}
				srvs = append(srvs, srv)
				go srv.Serve(l)
			}
			<-ctx.Done()
			for _, srv := range srvs {
				srv.Close()
			}
			return
		}
		slog.Error("web", "err", err, "retry", time.Minute)
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Minute):
		}
	}
}

type webCallerKey struct{}

type webCaller struct {
	ip    string
	who   string
	login string
	w     internal.WhoIs
}

func callerOf(r *http.Request) webCaller {
	c, _ := r.Context().Value(webCallerKey{}).(webCaller)
	return c
}

func (s *web) identify(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ip, _, err := net.SplitHostPort(r.RemoteAddr)
		if err != nil {
			ip = r.RemoteAddr
		}
		c, err := s.caller(r.Context(), ip)
		if err != nil {
			slog.Warn("web: denied", "client", ip, "err", err)
			http.Error(w, "unknown tailnet caller", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), webCallerKey{}, c)))
	})
}

func (s *web) caller(ctx context.Context, ip string) (webCaller, error) {
	if s.local {
		return webCaller{ip: ip, who: localName(), login: "local"}, nil
	}
	w, err := s.whois(ctx, ip)
	if err != nil {
		return webCaller{}, err
	}
	who := callerName(w, ip)
	login, _, _ := strings.Cut(who, " (")
	return webCaller{ip: ip, who: who, login: login, w: w}, nil
}

func (s *web) allowed(c webCaller, args []string) error {
	if s.local {
		return nil
	}
	return checkGrant(c.w, c.who, args)
}

func isEventStream(r *http.Request) bool {
	return strings.Contains(r.Header.Get("Accept"), "text/event-stream")
}

func isDownload(r *http.Request) bool {
	return r.Method == http.MethodGet && (strings.HasPrefix(r.URL.Path, "/export/") || strings.HasPrefix(r.URL.Path, "/copy/") || strings.HasPrefix(r.URL.Path, "/files/") && (strings.HasSuffix(r.URL.Path, "/download") || strings.HasSuffix(r.URL.Path, "/view")) || strings.HasPrefix(r.URL.Path, "/logs/") && strings.HasSuffix(r.URL.Path, "/stream"))
}

func (s *web) handler() http.Handler {
	static, _ := fs.Sub(webFiles, "web")
	if webAssets != "" {
		static = os.DirFS(webAssets)
	}
	mux := http.NewServeMux()
	mux.Handle("GET /static/", http.StripPrefix("/static/", http.FileServerFS(static)))
	mux.HandleFunc("GET /{$}", s.view(func(*http.Request) webView { return webView{view: viewOverview} }))
	mux.HandleFunc("GET /stacks", s.view(func(*http.Request) webView { return webView{view: viewStacks} }))
	mux.Handle("GET /nodes", http.RedirectHandler("/", http.StatusSeeOther))
	mux.HandleFunc("GET /volumes", s.view(func(*http.Request) webView { return webView{view: viewVolumes} }))
	mux.HandleFunc("GET /unmanaged", s.view(func(*http.Request) webView { return webView{view: viewUnmanaged} }))
	mux.HandleFunc("GET /networks", s.view(func(*http.Request) webView { return webView{view: viewNetworks} }))
	mux.HandleFunc("GET /networks/{stack}", s.view(func(r *http.Request) webView {
		return webView{view: viewNetworks, stack: r.PathValue("stack")}
	}))
	mux.HandleFunc("GET /backups", s.view(func(*http.Request) webView { return webView{view: viewBackups} }))
	mux.HandleFunc("GET /backups/{stack}", s.view(func(r *http.Request) webView {
		return webView{view: viewBackups, stack: r.PathValue("stack")}
	}))
	mux.HandleFunc("GET /nodes/{node}", s.view(func(r *http.Request) webView {
		return webView{view: viewNode, node: r.PathValue("node")}
	}))
	mux.HandleFunc("GET /nodes/{node}/keys", s.view(func(r *http.Request) webView {
		return webView{view: viewKeys, node: r.PathValue("node")}
	}))
	mux.HandleFunc("GET /stacks/{stack}", s.view(func(r *http.Request) webView {
		return webView{view: viewStack, stack: r.PathValue("stack"), node: r.URL.Query().Get("node")}
	}))
	mux.HandleFunc("GET /stacks/{stack}/{service}", s.view(func(r *http.Request) webView {
		return webView{view: viewService, stack: r.PathValue("stack"), service: r.PathValue("service"), node: r.URL.Query().Get("node"), diagnostics: true}
	}))
	mux.HandleFunc("GET /logs/{stack}", s.logsPage)
	mux.HandleFunc("GET /logs/{stack}/stream", s.logsStream)
	mux.HandleFunc("GET /jobs/{id}", s.jobPage)
	mux.HandleFunc("GET /jobs/{id}/file", s.jobFile)
	mux.HandleFunc("GET /cluster", s.view(func(*http.Request) webView { return webView{view: viewCluster} }))
	mux.HandleFunc("POST /cluster/creds", s.setCreds)
	mux.HandleFunc("POST /cluster/backup-key", s.newBackupKey)
	mux.HandleFunc("POST /cluster/encrypt", s.encryptDocument)
	mux.HandleFunc("POST /run", s.runAction)
	mux.HandleFunc("GET /export/{stack}/{key}", s.exportVolume)
	mux.HandleFunc("POST /import/{stack}/{key}", s.importVolume)
	mux.HandleFunc("GET /copy/{stack}/{service}", s.copyOut)
	mux.HandleFunc("POST /copy/{stack}/{service}", s.copyIn)
	mux.HandleFunc("GET /files/{node}/{volume}", s.view(func(r *http.Request) webView {
		return webView{view: viewFiles, node: r.PathValue("node"), volume: r.PathValue("volume"), file: volumeFilePath(r.URL.Query().Get("path"))}
	}))
	mux.HandleFunc("GET /files/{node}/{volume}/download", s.downloadVolumeFile)
	mux.HandleFunc("GET /files/{node}/{volume}/view", s.viewVolumeFile)
	mux.HandleFunc("POST /files/{node}/{volume}", s.uploadVolumeFile)
	mux.HandleFunc("POST /exec/{stack}/{service}", s.execService)
	mux.HandleFunc("GET /terminal/{stack}/{service}", s.terminalPage)
	mux.HandleFunc("GET /terminal/{stack}/{service}/session", s.terminalSession)
	mux.HandleFunc("POST /encrypt/{stack}", s.encryptSecret)
	return middleware.Chain(middleware.WithMiddleware(
		s.identify,
		middleware.CrossOriginProtection(),
		terminalHeaders,
		middleware.Headers(
			middleware.WithHeader("X-Content-Type-Options", "nosniff"),
			middleware.WithHeader("Referrer-Policy", "same-origin"),
		),
		middleware.Compress(middleware.WithCompressionCheck(func(r *http.Request) bool {
			return !isEventStream(r) && !isDownload(r) && !strings.EqualFold(r.Header.Get("Upgrade"), "websocket")
		})),
		middleware.Recover(middleware.WithPanicLogger(func(r *http.Request, err any) {
			if err == http.ErrAbortHandler {
				panic(err)
			}
			slog.Error("web: panic", "path", r.URL.Path, "err", err)
		})),
	))(mux)
}

type webViewKind int

const (
	viewOverview webViewKind = iota
	viewStacks
	viewNodes
	viewStack
	viewOutput
	viewNode
	viewService
	viewVolumes
	viewKeys
	viewCluster
	viewBackups
	viewNetworks
	viewUnmanaged
	viewFiles
)

// webView names the page to show; node on a stack page is the node it was opened from.
type webView struct {
	view                 webViewKind
	stack, node, service string
	// volume and file name what a files page shows.
	volume, file string
	diagnostics  bool
}

func (v webView) path() string {
	switch v.view {
	case viewStacks:
		return "/stacks"
	case viewNodes:
		return "/nodes"
	case viewVolumes:
		return "/volumes"
	case viewNode:
		return "/nodes/" + url.PathEscape(v.node)
	case viewKeys:
		return "/nodes/" + url.PathEscape(v.node) + "/keys"
	case viewFiles:
		p := "/files/" + url.PathEscape(v.node) + "/" + url.PathEscape(v.volume)
		if v.file != "" && v.file != "/" {
			p += "?path=" + url.QueryEscape(v.file)
		}
		return p
	case viewCluster:
		return "/cluster"
	case viewUnmanaged:
		return "/unmanaged"
	case viewNetworks:
		if v.stack != "" {
			return "/networks/" + url.PathEscape(v.stack)
		}
		return "/networks"
	case viewBackups:
		if v.stack != "" {
			return "/backups/" + url.PathEscape(v.stack)
		}
		return "/backups"
	case viewStack, viewService:
		p := "/stacks/" + url.PathEscape(v.stack)
		if v.view == viewService {
			p += "/" + url.PathEscape(v.service)
		}
		if v.node != "" {
			p += "?node=" + url.QueryEscape(v.node)
		}
		return p
	}
	return "/"
}

type webJobView struct {
	ID      int
	Href    string
	Command string
	Label   string
	Subject string
	Tone    string
	Status  string
	Detail  string
	Done    bool
	Lines   template.HTML
	Sent    int
	// File names a file the job made to download, and Once that it can be
	// downloaded only once.
	File string
	Once bool
}

// webPage is everything a page template shows; View selects the main pane.
type webPage struct {
	View    string
	Title   string
	Crumbs  []webCrumb
	Back    string
	Updated string
	Live    bool
	// Loading is set when the slow sections are still to come over the live stream.
	Loading  bool
	Latest   *webJobView
	Busy     string
	Err      string
	Warnings []template.HTML
	Side     webSide

	Diverged string
	Overview *webOverview
	Summary  *webSummary
	Stacks   []webStack
	Problems []webProblem
	Stack    *webStackDetail
	StackNav *webStackNav
	// OfStack is the stack a networks or backups page is limited to.
	OfStack      string
	Service      *webServiceDetail
	Node         *webNode
	Volumes      []webVolumeGroup
	Files        *webFilesView
	Keys         *webKeys
	Cluster      *webCluster
	Job          *webJobView
	Logs         *webLogsView
	CanLogs      bool
	LogsNode     string
	Terminal     *webTerminalView
	CanTerminal  bool
	Usage        []nodeUsage
	UsageService string
	Disk         []diskUsage
	Backups      []webBackup
	Networks     *networksReport
	Unmanaged    *unmanagedReport
}

func ansiHTML(s string) template.HTML {
	var b strings.Builder
	var bold, faint, reverse bool
	fg := ""
	text := func(t string) {
		if t == "" {
			return
		}
		var cls []string
		if bold {
			cls = append(cls, "b")
		}
		if faint {
			cls = append(cls, "f")
		}
		if reverse {
			cls = append(cls, "rev")
		}
		if fg != "" {
			cls = append(cls, "c-"+fg)
		}
		if len(cls) == 0 {
			b.WriteString(html.EscapeString(t))
			return
		}
		b.WriteString(`<span class="` + strings.Join(cls, " ") + `">` + html.EscapeString(t) + "</span>")
	}
	colours := []string{"black", "red", "green", "yellow", "blue", "magenta", "cyan", "white"}
	for s != "" {
		i := strings.IndexByte(s, 0x1b)
		if i < 0 {
			text(s)
			break
		}
		text(s[:i])
		s = s[i+1:]
		if s == "" || s[0] != '[' {
			continue
		}
		j := 1
		for j < len(s) && (s[j] < 0x40 || s[j] > 0x7e) {
			j++
		}
		if j == len(s) {
			break
		}
		params, final := s[1:j], s[j]
		s = s[j+1:]
		if final != 'm' {
			continue
		}
		codes := strings.Split(params, ";")
		for k := 0; k < len(codes); k++ {
			n, _ := strconv.Atoi(codes[k])
			switch {
			case n == 0:
				bold, faint, reverse, fg = false, false, false, ""
			case n == 1:
				bold = true
			case n == 2:
				faint = true
			case n == 7:
				reverse = true
			case n == 22:
				bold, faint = false, false
			case n == 27:
				reverse = false
			case n >= 30 && n <= 37:
				fg = colours[n-30]
			case n >= 90 && n <= 97:
				fg = colours[n-90]
			case n == 39:
				fg = ""
			case n == 38 || n == 48:
				// Extended colours are not used by drover; skip their arguments.
				if k+1 < len(codes) && codes[k+1] == "5" {
					k += 2
				} else if k+1 < len(codes) && codes[k+1] == "2" {
					k += 4
				}
			}
		}
	}
	return template.HTML(b.String())
}

// load runs the commands page v needs, checking each against the caller's grants.
// Failures of the sidebar's commands are only reported on the pages built from them.
// Without prev it leaves out what is slow to gather. With it, a stack's page is
// passed to partial with prev's volumes before their sizes are gathered.
func (s *web) load(ctx context.Context, ip string, v webView, prev *webData, partial func(*webData)) (*webData, error) {
	c, err := s.caller(ctx, ip)
	if err != nil {
		return nil, err
	}
	d := &webData{brief: prev == nil}
	fetch := func(args []string, nodeStatus bool) error {
		if err := s.allowed(c, args); err != nil {
			return err
		}
		var col collector
		err := s.run(args, s.name, &col)
		d.apply(col, nodeStatus)
		return err
	}
	detailed := func(args []string, nodeStatus bool) error {
		if !d.brief {
			return fetch(args, nodeStatus)
		}
		err := fetch(append(slices.Clone(args), briefFlag), nodeStatus)
		// A daemon from before the flag answers with its usage.
		if err != nil && strings.Contains(err.Error(), "Usage: drover ") {
			err = fetch(args, nodeStatus)
		}
		return err
	}
	statusErr := fetch([]string{"status"}, false)
	clusterErr := fetch([]string{"cluster", "status"}, false)
	switch v.view {
	case viewStacks:
		d.err = cmp.Or(statusErr, clusterErr)
	case viewOverview:
		if d.err = cmp.Or(statusErr, clusterErr); d.err == nil && !d.brief {
			s.summarise(c, d, prev, partial)
		}
	case viewNode:
		d.err = cmp.Or(clusterErr, detailed([]string{"node", v.node, "status"}, true))
	case viewStack, viewService:
		d.err = detailed([]string{"stack", v.stack}, false)
		if v.view == viewStack && d.err == nil {
			// Its warnings may concern nodes the stack does not use.
			warnings := slices.Clone(d.warnings)
			if prev != nil && prev.err == nil {
				d.volumes, d.volumesErr, d.updated = prev.volumes, prev.volumesErr, time.Now()
				d.deployments, d.deploymentsErr = prev.deployments, prev.deploymentsErr
				partial(d)
			}
			d.volumesErr = detailed([]string{"volumes"}, false)
			if args := historyArgs(v.stack); !d.brief && !d.detail.Unregistered && s.allowed(c, args) == nil {
				d.deploymentsErr = fetch(args, false)
			}
			d.warnings = warnings
		}
		if v.diagnostics && !d.brief && d.err == nil && !d.detail.Unregistered {
			args := diagnosticsArgs(v.stack, v.service, v.node)
			if s.allowed(c, args) == nil {
				d.diagnosticsErr = fetch(args, false)
			}
		}
	case viewVolumes:
		d.err = detailed([]string{"volumes"}, false)
	case viewUnmanaged:
		d.err = fetch([]string{"unmanaged"}, false)
	case viewNetworks:
		d.err = detailed(networksArgs(v.stack), false)
	case viewBackups:
		if !d.brief {
			d.err = fetch(backupsArgs(v.stack), false)
		}
	case viewFiles:
		d.err = fetch(volumeFilesArgs(v.node, v.volume, v.file), false)
	case viewKeys:
		d.err = fetch([]string{"node", v.node, "key", "list"}, false)
	}
	if v.stack != "" && (v.view == viewNetworks || v.view == viewBackups) {
		// Only for the stack's tabs, so it is gathered once and may fail.
		if prev != nil {
			d.detail = prev.detail
		} else {
			warnings := slices.Clone(d.warnings)
			if detailed([]string{"stack", v.stack}, false) != nil {
				d.detail = stackReport{}
			}
			d.warnings = warnings
		}
	}
	d.updated = time.Now()
	return d, nil
}

// side builds the sidebar; active names the stack or node page shown.
func (s *web) side(d *webData, v webView, login string, job int) webSide {
	ofStack := v.stack != "" && (v.view == viewNetworks || v.view == viewBackups)
	sd := webSide{Jobs: s.recent(login, 6, job), Overview: v.view == viewOverview && job == 0, StacksPage: (v.view == viewStacks || v.view == viewStack || v.view == viewService || ofStack) && job == 0, Volumes: (v.view == viewVolumes || v.view == viewFiles) && job == 0, Backups: v.view == viewBackups && !ofStack && job == 0, Networks: v.view == viewNetworks && !ofStack && job == 0, Unmanaged: v.view == viewUnmanaged && job == 0, ClusterPage: v.view == viewCluster && job == 0}
	for _, r := range d.status.Stacks {
		st := stackOf(r, "")
		sd.Stacks = append(sd.Stacks, webSideItem{Label: r.Name, Href: webView{view: viewStack, stack: r.Name}.path(), Tone: st.Tone, Title: st.State, Note: st.problem(), Sections: !r.Unregistered,
			Active: job == 0 && (v.view == viewStack || v.view == viewService || ofStack) && v.stack == r.Name})
	}
	for _, st := range sd.Stacks {
		if st.Note != "" {
			sd.Attention = append(sd.Attention, st)
		}
	}
	for _, n := range nodesOf(d.cluster) {
		sd.Nodes = append(sd.Nodes, webSideItem{Label: n.Name, Href: n.Href, Tone: n.Tone, Note: n.problem(), Active: job == 0 && (v.view == viewNode || v.view == viewKeys) && strings.EqualFold(v.node, n.Name)})
	}
	sd.Cluster = newActions("cluster", "Cluster", d.cluster.Actions)
	sd.PeerDown = slices.ContainsFunc(d.cluster.Coordinators, func(n nodeRef) bool { return n.Health != "" })
	return sd
}

func (s *web) page(d *webData, v webView, c webCaller) webPage {
	mainErr := d.err
	p := webPage{Live: true, Loading: d.brief && mainErr == nil, Updated: d.updated.Format(time.TimeOnly), Warnings: d.warnings, Latest: s.latest(c.login), Side: s.side(d, v, c.login, 0)}
	if mainErr != nil {
		p.Err = mainErr.Error()
	}
	if d.busy != nil {
		p.Busy = busyText(*d.busy)
	}
	if len(d.cluster.Diverged) > 0 {
		p.Diverged = "State copies have diverged: " + joinCopies(d.cluster.Diverged) + ". Pick the copy to keep from the cluster actions."
	}
	stacks := func(rows []stackRow, node string) []webStack {
		var out []webStack
		for _, r := range rows {
			out = append(out, stackOf(r, webView{view: viewStack, stack: r.Name, node: node}.path()))
		}
		return out
	}
	ofStack := func() {
		p.OfStack, p.Title = v.stack, v.stack+" "+p.View
		p.Crumbs, p.Back = []webCrumb{{"Stacks", "/stacks"}}, webView{view: viewStack, stack: v.stack}.path()
		if d.detail.Name != "" {
			p.StackNav = stackNavOf(stackDetailOf(d.detail, ""), v)
		}
	}
	switch v.view {
	case viewStacks:
		p.View, p.Title, p.Back = "stacks", "Stacks", "/"
		p.Overview = overviewOf(d)
	case viewOverview:
		p.View, p.Title = "overview", "Overview"
		p.Overview = overviewOf(d)
		p.Summary = summaryOf(d)
	case viewNode:
		p.View, p.Title, p.Back = "node", v.node, "/"
		n := webNode{Name: v.node, Tone: toneBad, Member: "Not discovered"}
		if i := slices.IndexFunc(nodesOf(d.cluster), func(n webNode) bool { return strings.EqualFold(n.Name, v.node) }); i >= 0 {
			n = nodesOf(d.cluster)[i]
		}
		n.Actions = newActions("node:"+v.node, v.node, d.nodeStatus.Actions, "apply")
		p.Node = &n
		p.Usage = d.nodeStatus.Usage
		p.Stacks = stacks(d.nodeStatus.Stacks, v.node)
		for _, u := range p.Usage {
			for _, t := range u.Totals() {
				if i := slices.IndexFunc(p.Stacks, func(st webStack) bool { return st.Name == t.Name }); i >= 0 && t.Unavailable < t.Containers {
					p.Stacks[i].Usage = &t
				}
			}
		}
		for _, st := range p.Stacks {
			if text := st.problem(); text != "" {
				p.Problems = append(p.Problems, webProblem{Name: st.Name, Href: st.Href, Tone: st.Tone, Text: capitalize(text), Notes: st.Notes})
			}
		}
	case viewStack, viewService:
		p.Usage = d.detail.Usage
		if v.view == viewService {
			p.UsageService = v.service
		}
		p.CanLogs = mainErr == nil && !d.detail.Unregistered && s.allowed(c, []string{"stack", v.stack, "logs"}) == nil
		p.LogsNode = v.node
		p.Back = "/stacks"
		if v.node != "" {
			n := webView{view: viewNode, node: v.node}
			p.Crumbs, p.Back = []webCrumb{{v.node, n.path()}}, n.path()
		} else {
			p.Crumbs = []webCrumb{{"Stacks", "/stacks"}}
		}
		sv := webView{view: viewStack, stack: v.stack, node: v.node}
		if v.view == viewService {
			p.Crumbs = append(p.Crumbs, webCrumb{v.stack, sv.path()})
		}
		if v.view == viewService {
			p.View, p.Title, p.Back = "service", v.service, sv.path()
			p.Service = serviceDetailOf(d.detail, v.service, v.node)
			addUsage(p.Service.Containers, v.service, p.Usage)
			p.Service.Diagnostics = d.diagnostics
			p.Service.DiagnosticsErr = diagnosticUnavailable(d.diagnosticsErr)
			p.Service.DiagnosticsLoading = p.Loading && v.diagnostics && !d.detail.Unregistered && s.allowed(c, diagnosticsArgs(v.stack, v.service, v.node)) == nil
			p.CanTerminal = mainErr == nil && !d.detail.Unregistered && p.Service.Info.Name != "" && s.allowed(c, []string{"stack", v.stack, "terminal", v.service}) == nil
			break
		}
		p.View, p.Title = "stack", v.stack
		if mainErr == nil {
			p.Stack = stackDetailOf(d.detail, v.node)
			p.StackNav = stackNavOf(p.Stack, v)
			addServicePages(p.Stack.Services)
			p.CanTerminal = !d.detail.Unregistered && s.allowed(c, []string{"stack", v.stack, "terminal", "service"}) == nil
			for _, svc := range p.Stack.Services {
				addUsage(svc.Containers, svc.Name, p.Usage)
			}
			p.Stack.Volumes = stackVolumesOf(d.detail, d.volumes, d.volumesErr)
			p.Stack.Deployments = d.deployments
			p.Stack.DeploymentsErr = diagnosticUnavailable(d.deploymentsErr)
			p.Stack.DeploymentsLoading = d.deployments == nil && d.deploymentsErr == nil && !d.detail.Unregistered && s.allowed(c, historyArgs(v.stack)) == nil
		}
	case viewVolumes:
		p.View, p.Title = "volumes", "Volumes"
		p.Volumes = volumeGroupsOf(d.volumes.Volumes)
		p.Disk = d.volumes.Disk
	case viewUnmanaged:
		p.View, p.Title = "unmanaged", "Unmanaged containers"
		p.Unmanaged = d.unmanaged
	case viewNetworks:
		p.View, p.Title = "networks", "Networks"
		if v.stack != "" {
			ofStack()
		}
		p.Networks = d.networks
	case viewBackups:
		p.View, p.Title = "backups", "Backups"
		if v.stack != "" {
			ofStack()
		}
		p.Backups = backupsOf(d.backups)
	case viewCluster:
		p.View, p.Title, p.Back = "cluster", "Cluster", "/"
		p.Cluster = clusterOf(d)
		p.Overview = overviewOf(d)
	case viewFiles:
		// A live update would discard the scroll position and a chosen file.
		p.View, p.Title, p.Live, p.Loading = "files", v.volume+" files", false, false
		volumes := webView{view: viewVolumes}.path()
		p.Crumbs, p.Back = []webCrumb{{"Volumes", volumes}}, volumes
		if v.file != "/" {
			up := v
			up.file = path.Dir(v.file)
			p.Back = up.path()
		}
		if mainErr == nil && d.files != nil {
			p.Files = filesOf(*d.files, v, s.allowed(c, []string{"node", v.node, "volume", v.volume, "upload", "/"}) == nil)
		}
	case viewKeys:
		n := webView{view: viewNode, node: v.node}.path()
		// Listing keys may unseal the node's credential, so the page is not refreshed live.
		p.View, p.Title, p.Back, p.Live = "keys", v.node+" keys", n, false
		p.Crumbs = []webCrumb{{v.node, n}}
		if mainErr == nil {
			p.Keys = keysOf(d, v.node)
		}
	}
	return p
}

// webAssets, when set, is a directory the templates and static files are read
// from on every request instead of the embedded copies, for developing the UI.
var webAssets string

func renderTemplate(name string, data any) (string, error) {
	t := webTemplates
	if webAssets != "" {
		var err error
		if t, err = template.New("").Funcs(template.FuncMap{"dict": dict, "logsHref": logsHref, "terminalHref": terminalHref}).ParseFS(os.DirFS(webAssets), "*.html"); err != nil {
			return "", err
		}
	}
	var b bytes.Buffer
	err := t.ExecuteTemplate(&b, name, data)
	return b.String(), err
}

func (s *web) view(parse func(*http.Request) webView) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		v := parse(r)
		c := callerOf(r)
		// The stream reads this too, for the volumes to show until it has their sizes.
		d, err := s.load(r.Context(), c.ip, v, nil, nil)
		if err != nil {
			http.Error(w, err.Error(), http.StatusForbidden)
			return
		}
		if !isEventStream(r) {
			out, err := renderTemplate("page", s.page(d, v, c))
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			io.WriteString(w, out)
			return
		}
		startEvents(w)
		send := func(d *webData) error {
			out, err := renderTemplate("live", s.page(d, v, c))
			if err != nil {
				return err
			}
			return sendEvent(w, "live", "", out)
		}
		t := time.NewTicker(s.refresh)
		defer t.Stop()
		for {
			s.mu.Lock()
			changed := s.changed
			s.mu.Unlock()
			if d, err = s.load(r.Context(), c.ip, v, d, func(d *webData) { send(d) }); err != nil {
				return
			}
			if send(d) != nil {
				return
			}
			select {
			case <-r.Context().Done():
				return
			case <-t.C:
			case <-changed:
			}
		}
	}
}

func startEvents(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	http.NewResponseController(w).Flush()
}

func sendEvent(w http.ResponseWriter, event, id, data string) error {
	var b strings.Builder
	b.WriteString("event: " + event + "\n")
	if id != "" {
		b.WriteString("id: " + id + "\n")
	}
	for line := range strings.SplitSeq(data, "\n") {
		b.WriteString("data: " + line + "\n")
	}
	b.WriteString("\n")
	if _, err := io.WriteString(w, b.String()); err != nil {
		return err
	}
	return http.NewResponseController(w).Flush()
}

// webJob is an action started from the web UI; it runs to completion on the
// daemon whether or not anyone watches.
type webJob struct {
	id      int
	login   string
	label   string
	subject string
	args    []string
	up      io.Reader
	started time.Time
	// file is for the caller to download from the job's page.
	file webFile

	mu       sync.Mutex
	chunks   []template.HTML
	done     bool
	err      error
	finished time.Time
	// wake is closed and replaced when output arrives or the job ends.
	wake chan struct{}
}

func (j *webJob) upload() io.Reader { return j.up }

func (j *webJob) Write(p []byte) (int, error) {
	j.send(message{Kind: msgText, Text: string(p)})
	return len(p), nil
}

func (j *webJob) send(m message) {
	out := ansiHTML(renderMessage(m))
	j.mu.Lock()
	defer j.mu.Unlock()
	j.chunks = append(j.chunks, out)
	close(j.wake)
	j.wake = make(chan struct{})
}

func (j *webJob) finish(err error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.done, j.err, j.finished = true, err, time.Now()
	close(j.wake)
	j.wake = make(chan struct{})
}

// view renders the job with its output from chunk from on.
func (j *webJob) view(from int) *webJobView {
	j.mu.Lock()
	defer j.mu.Unlock()
	status, detail := "Running", "since "+j.started.Format(time.TimeOnly)
	if j.done {
		took := j.finished.Sub(j.started).Truncate(time.Millisecond)
		status, detail = "Succeeded", "in "+took.String()
		if j.err != nil {
			status, detail = "Failed", "after "+took.String()+": "+j.err.Error()
		}
	}
	var b strings.Builder
	for _, c := range j.chunks[min(from, len(j.chunks)):] {
		b.WriteString(string(c))
	}
	return &webJobView{
		ID:      j.id,
		Href:    "/jobs/" + strconv.Itoa(j.id),
		Command: "drover " + strings.Join(j.args, " "),
		Label:   capitalize(j.label),
		Subject: j.subject,
		Tone:    jobTone(j),
		Status:  status,
		Detail:  detail,
		Done:    j.done,
		Lines:   template.HTML(b.String()),
		Sent:    len(j.chunks),
		File:    j.file.name,
		Once:    j.file.once,
	}
}

// showJob sends the caller to j's page, or its address to a script that shows
// the output in place.
func showJob(w http.ResponseWriter, r *http.Request, j *webJob) {
	href := "/jobs/" + strconv.Itoa(j.id)
	if strings.Contains(r.Header.Get("Accept"), "application/json") {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]string{"href": href, "command": "drover " + strings.Join(j.args, " ")})
		return
	}
	http.Redirect(w, r, href, http.StatusSeeOther)
}

func (s *web) latest(login string) *webJobView {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, j := range slices.Backward(s.jobs) {
		if j.login == login {
			return j.view(1 << 30)
		}
	}
	return nil
}

func (s *web) job(id int, login string) *webJob {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, j := range s.jobs {
		if j.id == id && j.login == login {
			return j
		}
	}
	return nil
}

func (s *web) start(c webCaller, label, subject string, args []string) *webJob {
	return s.startWith(c, label, subject, args, nil, func(j *webJob) error { return s.run(args, c.who, j) })
}

// startWith starts a job that runs run, whose commands may read up; args
// is the command line the job shows.
func (s *web) startWith(c webCaller, label, subject string, args []string, up io.Reader, run func(*webJob) error) *webJob {
	s.mu.Lock()
	s.nextID++
	j := &webJob{id: s.nextID, login: c.login, label: label, subject: subject, args: args, up: up, started: time.Now(), wake: make(chan struct{})}
	s.jobs = append(s.jobs, j)
	for len(s.jobs) > webJobLimit {
		i := slices.IndexFunc(s.jobs, func(j *webJob) bool { j.mu.Lock(); defer j.mu.Unlock(); return j.done })
		if i < 0 {
			break
		}
		s.jobs = slices.Delete(s.jobs, i, i+1)
	}
	s.mu.Unlock()
	slog.Info("web", "client", c.who, "args", strings.Join(args, " "))
	go func() {
		j.finish(run(j))
		s.mu.Lock()
		close(s.changed)
		s.changed = make(chan struct{})
		s.mu.Unlock()
	}()
	return j
}

// webOption is a flag the action dialog adds, as --name or --name=value.
var webOption = regexp.MustCompile(`^--[a-z][a-z0-9-]*(=\S+)?$`)

func (s *web) runAction(w http.ResponseWriter, r *http.Request) {
	c := callerOf(r)
	var args []string
	if err := json.Unmarshal([]byte(r.PostFormValue("args")), &args); err != nil || len(args) == 0 {
		http.Error(w, "invalid action", http.StatusBadRequest)
		return
	}
	if v := r.PostFormValue("value"); v != "" {
		args = append(args, v)
	}
	for _, o := range r.PostForm["opt"] {
		if !webOption.MatchString(o) {
			http.Error(w, "invalid option "+strconv.Quote(o), http.StatusBadRequest)
			return
		}
		args = append(args, o)
	}
	if err := s.allowed(c, args); err != nil {
		slog.Warn("web: denied", "err", err)
		http.Error(w, err.Error(), http.StatusForbidden)
		return
	}
	label := r.PostFormValue("label")
	if label == "" {
		label = strings.Join(args, " ")
	}
	j := s.start(c, label, r.PostFormValue("subject"), args)
	showJob(w, r, j)
}

func (s *web) jobPage(w http.ResponseWriter, r *http.Request) {
	c := callerOf(r)
	id, _ := strconv.Atoi(r.PathValue("id"))
	j := s.job(id, c.login)
	if j == nil {
		http.NotFound(w, r)
		return
	}
	if !isEventStream(r) {
		jv := j.view(0)
		p := webPage{View: "job", Back: "/", Title: jv.Label, Job: jv, Latest: jv}
		if d, err := s.load(r.Context(), c.ip, webView{view: viewOutput}, nil, nil); err == nil {
			p.Side = s.side(d, webView{view: viewOutput}, c.login, j.id)
			if d.busy != nil {
				p.Busy = busyText(*d.busy)
			}
		}
		out, err := renderTemplate("page", p)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		io.WriteString(w, out)
		return
	}
	from, _ := strconv.Atoi(r.URL.Query().Get("from"))
	if id := r.Header.Get("Last-Event-ID"); id != "" {
		from, _ = strconv.Atoi(id)
	}
	startEvents(w)
	for {
		j.mu.Lock()
		wake := j.wake
		j.mu.Unlock()
		v := j.view(from)
		if v.Lines != "" {
			if sendEvent(w, "output", strconv.Itoa(v.Sent), string(v.Lines)) != nil {
				return
			}
			from = v.Sent
		}
		if v.Done {
			sendEvent(w, "done", strconv.Itoa(v.Sent), v.Status+" "+v.Detail)
			return
		}
		select {
		case <-r.Context().Done():
			return
		case <-wake:
		}
	}
}
