package drover

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"g5d.dev/drover/internal"
)

func reportMsg(t *testing.T, kind string, v any) message {
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return message{Kind: kind, Data: raw}
}

func TestAnsiHTML(t *testing.T) {
	for in, want := range map[string]string{
		"plain <b>":                                  "plain &lt;b&gt;",
		nodeStyle.render("a"):                        `<span class="c-cyan">a</span>`,
		nodeStyle.bold().render("a") + " b":          `<span class="b c-cyan">a</span> b`,
		dimStyle.render("x") + boldStyle.render("y"): `<span class="f">x</span><span class="b">y</span>`,
		"\x1b[38;5;200mz\x1b[0m\x1b[2K":              "z",
	} {
		if got := string(ansiHTML(in)); got != want {
			t.Errorf("%q: got %q, want %q", in, got, want)
		}
	}
}

func grantWhoIs(commands ...string) internal.WhoIs {
	var w internal.WhoIs
	w.UserProfile.LoginName = "alice@example"
	raw, _ := json.Marshal(controlGrant{Commands: commands})
	w.CapMap = map[string][]json.RawMessage{controlCapability: {raw}}
	return w
}

func testWeb(t *testing.T, whois internal.WhoIs, whoisErr error) (*web, *[][]string) {
	t.Helper()
	var ran [][]string
	var mu sync.Mutex
	size := int64(4096)
	usage := []nodeUsage{{Node: "a", Containers: []containerUsage{{Name: "web-app-1", Project: "web", Service: "app", CPU: 12.5, Memory: 1024}}}}
	job := scheduledJobInfo{Name: "backup", Node: "a", State: "idle", Paused: true, Actions: []action{jobControlAction("web", "backup", "a", "resume")}, Runs: []engineRun{{ID: "test", State: "succeeded", StartedAtNano: 1000000000, FinishedAtNano: 2000000000}}}
	replies := map[string]message{
		"status": reportMsg(t, msgStatus, statusReport{
			Stacks:  []stackRow{{Name: "web", Mode: "singleton", Git: "current", Nodes: []nodeRef{{Name: "a"}}, States: []nodeState{{State: "running 1/1"}}, Actions: []action{act("stop", "stop", "stack", "web", "stop").confirm("Stop web?")}}},
			Actions: []action{act("refresh", "refresh", "refresh")},
		}),
		"cluster status": reportMsg(t, msgCluster, clusterReport{Coordinators: []nodeRef{{Name: "a"}, {Name: "b", Health: "unreachable"}}, Nodes: []nodeInfo{{Name: "a", Build: "v1", Local: true}},
			Actions: []action{act("refresh", "refresh", "refresh")}}),
		"node a status": reportMsg(t, msgStatus, statusReport{Stacks: []stackRow{{Name: "web", Mode: "singleton", Git: "changed", States: []nodeState{{State: "running 1/1"}}}},
			Actions: nodeActions("a", false), Usage: usage}),
		"volumes": reportMsg(t, msgVolumes, volumesReport{Disk: []diskUsage{{Node: "a", VolumeSizes: map[string]int64{"web_data": size}, Images: []diskImage{{Name: "test-image", Bytes: 8192}}, Categories: []diskCategory{{Name: "Volumes", Bytes: size}}}}, Volumes: []volumeRow{{Node: "a", Name: "web_data", Stack: "web", Key: "data", State: volumeLeftover, Bytes: &size,
			Actions: []action{act("chmod", "chmod -R", "node", "a", "volume", "web_data", "chmod").input("Mode").confirm("Change it?")}}}}),
		"stack web": reportMsg(t, msgStack, stackReport{Name: "web", Mode: "singleton", Jobs: []string{"backup"}, Volumes: []string{"cache", "data"}, ScheduledJobs: []scheduledJobInfo{job}, Usage: usage,
			Actions: []action{act("job", "run job backup", "stack", "web", "job", "backup", "run").confirm("Run job backup of web now?"),
				act("job", "run job backup on a", "stack", "web", "job", "backup", "run", "--node", "a").confirm("Run job backup of web on a now?")},
			Containers: []containerRow{{Service: "app", Node: "a", State: "running"}},
			Services: []serviceInfo{{Name: "app", Image: "img:1", Actions: []action{
				act("restart", "restart", "stack", "web", "service", "app", "restart").confirm("Restart app?"),
				act("stop", "stop", "stack", "web", "service", "app", "stop").confirm("Stop app?")}}}}),
	}
	replies["stack web history"] = reportMsg(t, msgDeployments, deploymentsReport{Stack: "web", Errors: map[string]string{"b": "offline"}, Deployments: []deployment{{Node: "a", Time: time.Unix(1, 0), Trigger: triggerAdze,
		Commit: &stackCommit{Hash: "0123456789", Subject: "<b>bump</b>"}, Changes: []imageChange{{Service: "app", Image: "img:1", Previous: "sha256:old", Current: "sha256:new", State: "healthy"}}}}})
	backup := func(id, host, volume string, at int64) backupRow {
		return backupRow{ID: id + "0000", Time: time.Unix(at, 0), Host: host, Volume: volume, Stack: "web", Key: "data", Paths: []string{"/data"},
			Actions: []action{act("restore", "restore on a", restoreArgs("web", "data", "a", id+"0000")...).confirm("Replace it?")}}
	}
	replies["backups"] = reportMsg(t, msgBackups, backupsReport{Snapshots: []backupRow{backup("aaaa1111", "a", "web_data", 3), backup("bbbb2222", "a", "web_data", 2), backup("cccc3333", "b", "web_data", 1)}})
	replies["stack web backups"] = reportMsg(t, msgBackups, backupsReport{Stack: "web", Snapshots: []backupRow{backup("aaaa1111", "a", "web_data", 3), backup("bbbb2222", "a", "web_data", 2)}})
	networks := func(stack string) message {
		addr := netip.MustParseAddr("10.128.0.2")
		return reportMsg(t, msgNetworks, networksReport{Stack: stack,
			Networks: []networkRow{{Node: "a", Name: "mon", Driver: "drover", State: networkCurrent, Stacks: []string{"web"}, Containers: []networkMember{{Name: "web-app-1", State: "running", Stack: "web", Service: "app", Addrs: []netip.Addr{addr}}}},
				{Node: "b", Name: "gone_default", Driver: "bridge", State: networkOrphan, Actions: networkActions(networkRow{Node: "b", Name: "gone_default", State: networkOrphan})}},
			Ports:    []portRow{{Node: "a", Container: "web-app-1", Stack: "web", Service: "app", Addrs: []netip.Addr{netip.IPv4Unspecified()}, Public: 8080, Private: 80, Proto: "tcp"}},
			Mesh:     []meshRow{{Node: "a", Peer: "b", Check: &probeResult{RTT: 1500 * time.Microsecond}}},
			Reach:    []reachRow{{From: "b", To: "a", Network: "mon", Container: "web-app-1", Addr: addr, Check: &probeResult{Error: "no reply"}}},
			Problems: []networkProblem{{Node: "b", Text: "the <mesh> is down"}},
		})
	}
	replies["unmanaged"] = reportMsg(t, msgUnmanaged, unmanagedReport{Containers: []unmanagedRow{{Node: "b", Name: "web-app-1", Kind: unmanagedLeftover, Origin: "stack web, <old>", Stack: "web", State: "running", Image: "nginx"}}, Errors: map[string]string{"c": "offline"}})
	replies["networks"], replies["stack web networks"] = networks(""), networks("web")
	full := []string{"node a status", "volumes", "stack web", "networks", "stack web networks"}
	for _, args := range full {
		var r map[string]any
		if err := json.Unmarshal(replies[args].Data, &r); err != nil {
			t.Fatal(err)
		}
		for _, slow := range []string{"Usage", "ScheduledJobs", "Disk"} {
			delete(r, slow)
		}
		for _, k := range []string{"Mesh", "Reach"} {
			rows, _ := r[k].([]any)
			for _, row := range rows {
				delete(row.(map[string]any), "Check")
			}
		}
		if rows, ok := r["Volumes"].([]any); ok && args == "volumes" {
			for _, row := range rows {
				delete(row.(map[string]any), "Bytes")
			}
		}
		replies[args+" "+briefFlag] = reportMsg(t, replies[args].Kind, r)
	}
	s := &web{
		name:    "a",
		refresh: time.Hour,
		changed: make(chan struct{}),
		whois: func(context.Context, string) (internal.WhoIs, error) {
			return whois, whoisErr
		},
		run: func(args []string, client string, w io.Writer) error {
			mu.Lock()
			ran = append(ran, args)
			mu.Unlock()
			if m, ok := replies[strings.Join(args, " ")]; ok {
				emit(w, m)
				return nil
			}
			say(w, "ran ", boldSpan(strings.Join(args, " ")))
			if args[len(args)-1] == "fail" {
				return errors.New("boom")
			}
			return nil
		},
	}
	return s, &ran
}

func waitWebJob(j *webJob) error {
	for {
		j.mu.Lock()
		done, err := j.done, j.err
		j.mu.Unlock()
		if done {
			return err
		}
		time.Sleep(time.Millisecond)
	}
}

func get(h http.Handler, path string, header ...string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodGet, path, nil)
	for i := 0; i+1 < len(header); i += 2 {
		r.Header.Set(header[i], header[i+1])
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

// liveRecorder ends its request after a number of live events.
type liveRecorder struct {
	*httptest.ResponseRecorder
	left   int
	cancel func()
}

func (l *liveRecorder) Write(p []byte) (int, error) {
	if strings.HasPrefix(string(p), "event: live\n") {
		if l.left--; l.left == 0 {
			l.cancel()
		}
	}
	return l.ResponseRecorder.Write(p)
}

func liveEvents(t *testing.T, h http.Handler, path string, n int) []string {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	r := httptest.NewRequest(http.MethodGet, path, nil).WithContext(ctx)
	r.Header.Set("Accept", "text/event-stream")
	w := &liveRecorder{httptest.NewRecorder(), n, cancel}
	h.ServeHTTP(w, r)
	events := strings.Split(w.Body.String(), "event: live\n")[1:]
	if len(events) != n {
		t.Fatalf("%s: %d live events, want %d", path, len(events), n)
	}
	return events
}

func TestWebSlowSections(t *testing.T) {
	s, ran := testWeb(t, grantWhoIs("*"), nil)
	h := s.handler()
	for path, tc := range map[string]struct {
		events int
		slow   []string
	}{
		"/stacks/web":     {2, []string{"12.5%", `<table data-table="usage-containers-a">`, `<td data-sort="1024">1KiB / 0B</td>`, "succeeded", "Resume job backup on a", "4KiB", "adze", "sha256:old -&gt; sha256:new", "0123456</span> &lt;b&gt;bump", "b: offline"}},
		"/stacks/web/app": {1, []string{"12.5%"}},
		"/nodes/a":        {1, []string{"12.5%", `<table data-table="usage-stacks-a">`, `<td data-sort="12.5">12.5%</td>`}},
		"/volumes":        {1, []string{"Largest volumes", "test-image"}},
	} {
		*ran = nil
		body := get(h, path).Body.String()
		if !strings.Contains(body, "Loading…") {
			t.Errorf("%s has no loading sections", path)
		}
		for _, args := range *ran {
			if c, err := parseCommand(args); err != nil || c.acceptsBrief() && !slices.Contains(args, briefFlag) || c.verb == "diagnostics" || c.verb == "history" {
				t.Errorf("%s waited for %v", path, args)
			}
		}
		events := liveEvents(t, h, path, tc.events)
		last := events[len(events)-1]
		if strings.Contains(last, "Loading…") {
			t.Errorf("%s is still loading after the live update", path)
		}
		for _, want := range tc.slow {
			if strings.Contains(body, want) {
				t.Errorf("%s waited for %q", path, want)
			}
			if !strings.Contains(last, want) {
				t.Errorf("%s live update lacks %q:\n%s", path, want, last)
			}
		}
		if path == "/stacks/web" && (!strings.Contains(events[0], "12.5%") || !strings.Contains(events[0], "web_data")) {
			t.Errorf("first live update lacks usage or volumes:\n%s", events[0])
		}
	}
}

func TestWebBriefUnsupported(t *testing.T) {
	s, _ := testWeb(t, grantWhoIs("*"), nil)
	run := s.run
	s.run = func(args []string, client string, w io.Writer) error {
		if slices.Contains(args, briefFlag) {
			return errors.New("b: " + usage)
		}
		return run(args, client, w)
	}
	if body := get(s.handler(), "/stacks/web").Body.String(); !strings.Contains(body, "12.5%") || strings.Count(body, "Loading…") != 1 {
		// Only the deployment history, a separate command, is left to load.
		t.Errorf("no fallback to the full report:\n%s", body)
	}
}

func post(h http.Handler, form url.Values, site string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, "/run", strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.Header.Set("Sec-Fetch-Site", site)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func TestWebPages(t *testing.T) {
	s, _ := testWeb(t, grantWhoIs("*"), nil)
	h := s.handler()
	for path, wants := range map[string][]string{
		"/stacks": {"<h1>Stacks</h1>", "1 stacks, 1 running normally", `<a href="/stacks" class="side-item active">`, `<table data-table="stacks">`, `<td class="name"><a href="/stacks/web">web</a></td>`},
		"/": {"<h1>Overview</h1>", "All running normally", "1 not up", "Loading…", `<a href="/" class="side-item active">`, `<table data-table="nodes">`, `<button type="button" class="btn" data-menu aria-haspopup="dialog">Cluster actions…</button>`, "data-live",
			`<a href="/nodes/b">b</a></td><td class="t-bad">Unreachable</td>`, `<span class="note t-bad">unreachable</span>`},
		"/stacks/web": {`href="/stacks/web/app"`, "<h1>web</h1>", `class="side-item active"`, `data-kind="Stack"`, `data-tab="jobs" hidden`,
			`data-confirm="Restart app?"`, `data-key="service:web/app"`, `<button type="submit">Restart</button>`, `<button type="submit" class="danger">Stop</button>`, `data-confirm="Stop app?"`,
			"<h2>backup</h2>", "<h2>Resource usage</h2>", "No retained run containers", `<a href="/stacks/web/app#command"`, `href="/terminal/web/app?node=a"`, `<a href="#services" data-tab-link="services" aria-current="page">Services`, `data-label="Run"`, `data-key="job:web/backup:more"`, `>Run on a</button>`,
			"<h2>Volumes</h2>", `<td class="name">cache</td>`, "Not created", `<td class="mono muted"><a href="/files/a/web_data" title="Browse files">web_data</a></td>`, "Leftover", `data-confirm="Change it?"`},
		"/stacks/web/app?node=a": {"img:1", `<nav class="crumbs"><a href="/nodes/a">a</a><span>/</span><a href="/stacks/web?node=a">web</a><span>/</span></nav>`, `href="/stacks/web?node=a" id="back"`},
		"/nodes/a":               {`[&#34;node&#34;,&#34;a&#34;,&#34;reset-checkout&#34;]`, `[&#34;node&#34;,&#34;a&#34;,&#34;reset-checkout&#34;,&#34;--dry-run&#34;]`, "Reset checkout to git", "<h1>a</h1>", `data-tab-link="stacks" aria-current="page">Stacks <span class="count">1</span>`, "<h2>Needs attention</h2>", "Changed since last apply", `<button type="submit" class="btn primary">Apply</button>`},
		"/unmanaged":             {"web-app-1", `<a href="/stacks/web">stack web, &lt;old&gt;</a>`, "nginx", "c: offline", `<a href="/unmanaged" class="side-item active">`},
		"/networks":              {"mon", `data-confirm="Remove network gone_default on b?"`, "0.0.0.0:8080", "80/tcp", "the &lt;mesh&gt; is down", "10.128.0.2", `<span class="t-idle">—</span>`, "Loading…"},
		"/networks/web":          {`href="/stacks/web" id="back"`, "never", "<h1>web</h1>", `<a href="/stacks/web#jobs">Jobs <span class="count">1</span></a>`, `<a href="/networks/web" aria-current="page">Networks</a>`},
		"/backups":               {"Loading…", `<a href="/backups" class="side-item active">`},
		"/volumes":               {"web_data", "Docker storage", "Leftover", `data-input="Mode"`, `data-confirm="Change it?"`},
	} {
		w := get(h, path)
		body := w.Body.String()
		if w.Code != http.StatusOK {
			t.Errorf("%s: %d %s", path, w.Code, body)
			continue
		}
		for _, want := range wants {
			if !strings.Contains(body, want) {
				t.Errorf("%s lacks %q:\n%s", path, want, body)
			}
		}
	}
	if w := get(h, "/static/app.js"); w.Code != http.StatusOK || w.Header().Get("Content-Security-Policy") == "" {
		t.Errorf("static: %d %v", w.Code, w.Header())
	}
}

func TestWebLoadedPages(t *testing.T) {
	s, _ := testWeb(t, grantWhoIs("*"), nil)
	for path, want := range map[string]struct{ has, lacks []string }{
		"/backups":     {[]string{"aaaa1111", "cccc3333", "1 older", `href=\"/backups/web\"`, "Replace it?"}, []string{"bbbb2222", "Loading"}},
		"/networks":    {[]string{"1.5ms", "no reply", "0 of 1 checks", "web-app-1"}, []string{"Loading"}},
		"/backups/web": {[]string{"aaaa1111", "bbbb2222", `href=\"/stacks/web\"`}, []string{"older</div>", "Loading"}},
	} {
		events := liveEvents(t, s.handler(), path, 1)
		// Compared without the escaping of the event's encoding.
		body := strings.NewReplacer(`\u003c`, "<", `\u003e`, ">").Replace(events[0])
		for _, w := range want.has {
			if !strings.Contains(body, w) && !strings.Contains(body, strings.ReplaceAll(w, `\"`, `"`)) {
				t.Errorf("%s lacks %q:\n%s", path, w, body)
			}
		}
		for _, w := range want.lacks {
			if strings.Contains(body, w) {
				t.Errorf("%s has %q", path, w)
			}
		}
	}
}

func TestStackVolumes(t *testing.T) {
	r := stackReport{Name: "web", Volumes: []string{"cache", "data", "media (external shared)"}, States: []nodeState{{Node: "a"}}}
	vols := volumesReport{Volumes: []volumeRow{
		{Node: "a", Name: "web_data", Stack: "web", Key: "data", State: volumeCurrent},
		{Node: "a", Name: "db_data", Stack: "db", Key: "data", State: volumeCurrent},
		{Node: "a", Name: "shared", Stack: "web", Key: "media", State: volumeCurrent},
		{Node: "b", Name: "web_cache", Stack: "web", Key: "cache", State: volumeLeftover},
	}, Errors: map[string]string{"c": "unreachable"}}
	list := func(r stackReport, vols volumesReport, err error) string {
		var out []string
		for _, g := range stackVolumesOf(r, vols, err) {
			for _, v := range g.Volumes {
				out = append(out, g.Node+":"+v.Name+":"+v.State)
			}
		}
		return strings.Join(out, ",")
	}
	if got, want := list(r, vols, nil), "a:web_data:Current,a:shared:Current,b:web_cache:Leftover,:cache:Not created"; got != want {
		t.Errorf("got %s, want %s", got, want)
	}
	unknown := ":cache:Unknown,:data:Unknown,:media (external shared):Unknown"
	if got := list(r, volumesReport{}, errors.New("denied")); got != unknown {
		t.Errorf("denied: got %s", got)
	}
	if got := list(r, volumesReport{Errors: map[string]string{"a": "unreachable"}}, nil); got != unknown {
		t.Errorf("unreachable: got %s", got)
	}
}

func TestWebDenied(t *testing.T) {
	s, ran := testWeb(t, grantWhoIs("stack status"), nil)
	h := s.handler()
	if body := get(h, "/").Body.String(); !strings.Contains(body, `is not granted &#34;status&#34;`) {
		t.Errorf("status was not denied:\n%s", body)
	}
	if w := post(h, url.Values{"args": {`["stack","web","stop"]`}}, "same-origin"); w.Code != http.StatusForbidden {
		t.Errorf("stop: %d", w.Code)
	}
	if len(*ran) != 0 {
		t.Errorf("ran %v", *ran)
	}
	s, _ = testWeb(t, internal.WhoIs{}, errors.New("not a tailnet address"))
	if w := get(s.handler(), "/"); w.Code != http.StatusForbidden {
		t.Errorf("unknown caller: %d", w.Code)
	}
}

func TestWebRun(t *testing.T) {
	s, ran := testWeb(t, grantWhoIs("*"), nil)
	h := s.handler()
	form := url.Values{"args": {`["node","a","volume","v","chmod"]`}, "value": {"fail"}, "label": {"chmod"}, "subject": {"v on a"}}
	if w := post(h, form, "cross-site"); w.Code != http.StatusForbidden {
		t.Errorf("cross-site post: %d", w.Code)
	}
	w := post(h, form, "same-origin")
	if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/jobs/1" {
		t.Fatalf("run: %d %v", w.Code, w.Header())
	}
	r := httptest.NewRequest(http.MethodPost, "/run", strings.NewReader(url.Values{"args": {`["stack","web","stop"]`}}.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.Header.Set("Sec-Fetch-Site", "same-origin")
	r.Header.Set("Accept", "application/json")
	inline := httptest.NewRecorder()
	waitWebJob(s.job(1, "alice@example"))
	h.ServeHTTP(inline, r)
	if want := `{"command":"drover stack web stop","href":"/jobs/2"}`; inline.Code != http.StatusOK || strings.TrimSpace(inline.Body.String()) != want {
		t.Errorf("inline run: %d %s", inline.Code, inline.Body.String())
	}
	if got := strings.Join((*ran)[0], " "); got != "node a volume v chmod fail" {
		t.Errorf("ran %q", got)
	}
	body := get(h, "/jobs/1").Body.String()
	for _, want := range []string{"$ drover node a volume v chmod fail", `ran <span class="b">node a volume v chmod fail</span>`, "Chmod <span class=\"muted\">v on a</span>", "Failed", "boom", `class="side-item active"`} {
		if !strings.Contains(body, want) {
			t.Errorf("job page lacks %q:\n%s", want, body)
		}
	}
	events := get(h, "/jobs/1?from=0", "Accept", "text/event-stream").Body.String()
	if !strings.Contains(events, "event: output\nid: 1\ndata: ran ") || !strings.Contains(events, "event: done\n") {
		t.Errorf("events:\n%s", events)
	}
	if events := get(h, "/jobs/1", "Accept", "text/event-stream", "Last-Event-ID", "1").Body.String(); strings.Contains(events, "event: output") {
		t.Errorf("resumed stream repeats output:\n%s", events)
	}
	s.whois = func(context.Context, string) (internal.WhoIs, error) {
		w := grantWhoIs("*")
		w.UserProfile.LoginName = "bob@example"
		return w, nil
	}
	if w := get(h, "/jobs/1"); w.Code != http.StatusNotFound {
		t.Errorf("another caller's job: %d", w.Code)
	}
}

func TestWebBusy(t *testing.T) {
	s, _ := testWeb(t, grantWhoIs("*"), nil)
	run := s.run
	s.run = func(args []string, client string, w io.Writer) error {
		busy(w, operation{Args: []string{"stack", "web", "apply"}, Client: "b", Started: time.Now()})
		return run(args, client, w)
	}
	body := get(s.handler(), "/stacks").Body.String()
	for _, want := range []string{`<div class="app busy"`, "drover stack web apply is running for b", "Actions are paused", `href="/stacks/web"`, "Running 1/1"} {
		if !strings.Contains(body, want) {
			t.Errorf("busy page lacks %q:\n%s", want, body)
		}
	}
}

func TestWebLocal(t *testing.T) {
	s, ran := testWeb(t, internal.WhoIs{}, errors.New("not a tailnet address"))
	s.local = true
	h := s.handler()
	if w := get(h, "/"); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "<h1>Overview</h1>") {
		t.Fatalf("local overview: %d", w.Code)
	}
	if w := post(h, url.Values{"args": {`["stack","web","stop"]`}}, "same-origin"); w.Code != http.StatusSeeOther {
		t.Errorf("local action: %d", w.Code)
	}
	waitWebJob(s.job(1, "local"))
	if !slices.ContainsFunc(*ran, func(a []string) bool { return slices.Equal(a, []string{"stack", "web", "stop"}) }) {
		t.Errorf("stop did not run: %v", *ran)
	}
	webAssets = "web"
	defer func() { webAssets = "" }()
	if w := get(h, "/"); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "<h1>Overview</h1>") {
		t.Errorf("overview from assets dir: %d", w.Code)
	}
}
