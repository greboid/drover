package drover

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestLogsCommand(t *testing.T) {
	t.Setenv("DROVER_LOCAL_NODE", "a")
	fakeDocker(t, func(w http.ResponseWriter, r *http.Request, path string) {
		switch path {
		case "/containers/json":
			q := r.URL.Query()
			if q.Get("all") != "1" || !strings.Contains(q.Get("filters"), "com.docker.compose.project=git") || !strings.Contains(q.Get("filters"), "com.docker.compose.service=backup") {
				replyError(w, http.StatusBadRequest, "unexpected filters "+q.Encode())
				return
			}
			replyJSON(w, []map[string]any{{"Id": "c1", "State": "exited"}, {"Id": "c2", "State": "exited"}})
		case "/containers/c1/json", "/containers/c2/json":
			id := strings.Split(path, "/")[2]
			replyJSON(w, map[string]any{"Id": id, "Name": "/git-backup-" + id, "Config": map[string]any{"Tty": id == "c2"}})
		case "/containers/c1/logs", "/containers/c2/logs":
			q := r.URL.Query()
			if q.Get("tail") != "5" || q.Get("timestamps") != "1" || q.Get("stdout") != "1" || q.Get("stderr") != "1" || q.Get("since") == "" {
				replyError(w, http.StatusBadRequest, "unexpected logs query "+q.Encode())
				return
			}
			if strings.Contains(path, "c1") {
				w.Write(rawStream("backed "))
				stderr := rawStream("up\n")
				stderr[0] = 2
				w.Write(stderr)
			} else {
				io.WriteString(w, "tty output")
			}
		default:
			unexpected(w, r)
		}
	})
	s := registered()
	s.Config = json.RawMessage(`{"name":"git","services":{"db":{"image":"test"}},"jobs":{"backup":{"image":"tool"}}}`)
	dir := t.TempDir()
	if err := (&store{dir: dir}).save(database{"git": s}); err != nil {
		t.Fatal(err)
	}
	d := newDaemon(dir, nil, nil)
	// Logs must still work while a deployment holds the daemon's lock.
	d.lock([]string{"stack", "git", "apply"}, "b", nil)
	defer d.unlock()
	c, server := net.Pipe()
	defer c.Close()
	go d.handle(server)
	var out bytes.Buffer
	if err := exchange(c, c, []string{"stack", "git", "logs", "backup", "--tail", "5", "--timestamps", "--since", "1h"}, &out); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"a/git-backup-c1 | backed up\n", "a/git-backup-c2 | tty output\n"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("missing %q in %q", want, out.String())
		}
	}
	for _, args := range [][]string{
		{"stack", "git", "logs", "unknown"},
		{"stack", "git", "logs", "backup", "--node", "b"},
		{"stack", "git", "logs", "--tail", "-1"},
	} {
		if err := d.run(args, "a", io.Discard); err == nil {
			t.Errorf("accepted %v", args)
		}
	}
}

func TestLogsFollowDisconnect(t *testing.T) {
	t.Setenv("DROVER_LOCAL_NODE", "a")
	started, stopped := make(chan struct{}), make(chan struct{})
	socket := fakeDocker(t, func(w http.ResponseWriter, r *http.Request, path string) {
		switch path {
		case "/containers/json":
			replyJSON(w, []map[string]any{{"Id": "c1"}})
		case "/containers/c1/json":
			replyJSON(w, map[string]any{"Id": "c1", "Name": "/git-db-1", "Config": map[string]any{"Tty": true}})
		case "/containers/c1/logs":
			w.WriteHeader(http.StatusOK)
			w.(http.Flusher).Flush()
			close(started)
			<-r.Context().Done()
			close(stopped)
		case "/events":
			w.WriteHeader(http.StatusOK)
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		default:
			unexpected(w, r)
		}
	})
	client, server := net.Pipe()
	defer client.Close()
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer server.Close()
		raw, _ := json.Marshal(logsParams{Project: "git", Follow: true, Tail: "0"})
		serveLogs(nodeCtx{ctx: t.Context(), docker: socket}, "a", server, json.NewEncoder(server), raw)
	}()
	var reply nodeReply
	if err := json.NewDecoder(client).Decode(&reply); err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("logs never started")
	}
	client.Close()
	for _, ch := range []chan struct{}{stopped, done} {
		select {
		case <-ch:
		case <-time.After(3 * time.Second):
			t.Fatal("disconnected log stream did not stop")
		}
	}
}

func TestLogsFollowStarted(t *testing.T) {
	t.Setenv("DROVER_LOCAL_NODE", "a")
	start := make(chan string)
	socket := fakeDocker(t, func(w http.ResponseWriter, r *http.Request, path string) {
		q := r.URL.Query()
		switch path {
		case "/events":
			for _, want := range []string{`"start"`, `"container"`, "com.docker.compose.project=git", "com.docker.compose.service=db"} {
				if !strings.Contains(q.Get("filters"), want) {
					t.Errorf("events filters lack %s: %s", want, q.Get("filters"))
				}
			}
			w.Header().Set("Content-Type", "application/json")
			w.(http.Flusher).Flush()
			for {
				select {
				case id := <-start:
					json.NewEncoder(w).Encode(map[string]any{"Type": "container", "Action": "start", "Actor": map[string]any{"ID": id}})
					w.(http.Flusher).Flush()
				case <-r.Context().Done():
					return
				}
			}
		case "/containers/json":
			replyJSON(w, []map[string]any{{"Id": "c1"}})
		case "/containers/c1/json", "/containers/c2/json":
			id := strings.Split(path, "/")[2]
			replyJSON(w, map[string]any{"Id": id, "Name": "/git-db-" + id, "State": map[string]any{"FinishedAt": "2027-01-01T00:00:00.5Z"}, "Config": map[string]any{"Tty": true}})
		case "/containers/c1/logs", "/containers/c2/logs":
			io.WriteString(w, "tail="+q.Get("tail")+" since="+q.Get("since")+"\n")
		default:
			unexpected(w, r)
		}
	})
	ctx, cancel := context.WithCancel(t.Context())
	out, in := io.Pipe()
	done := make(chan error, 1)
	go func() {
		err := nodeLogs(nodeCtx{ctx: ctx, docker: socket}, "a", logsParams{Project: "git", Service: "db", Follow: true, Tail: "5"}, in)
		in.Close()
		done <- err
	}()
	lines := bufio.NewReader(out)
	for _, step := range []struct{ start, want string }{
		{"", "a/git-db-c1 | tail=5 since=\n"},
		{"c2", "a/git-db-c2 | tail= since=\n"},
		{"c1", "a/git-db-c1 | tail= since=1798761600.500000000\n"},
	} {
		if step.start != "" {
			start <- step.start
		}
		if got, err := lines.ReadString('\n'); err != nil || got != step.want {
			t.Fatalf("got %q, %v, want %q", got, err, step.want)
		}
	}
	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("cancelled follow did not stop")
	}
}

func TestWebLogs(t *testing.T) {
	s, _ := testWeb(t, grantWhoIs("*"), nil)
	original := s.run
	var args []string
	s.run = func(a []string, client string, w io.Writer) error {
		if !isLogs(a) {
			return original(a, client, w)
		}
		args = a
		_, err := io.WriteString(w, "a/git-app | <hello>\n")
		return err
	}
	h := s.handler()
	for _, path := range []string{"/stacks/web", "/stacks/web/app"} {
		if page := get(h, path); page.Code != http.StatusOK || !strings.Contains(page.Body.String(), "/logs/web") {
			t.Errorf("no Logs link on %s", path)
		}
	}
	page := get(h, "/logs/web?service=backup&node=a")
	for _, want := range []string{`id="logs-form"`, `value="backup" selected`, `value="a" selected`, `/logs/web/stream`, `/static/logs.js`} {
		if !strings.Contains(page.Body.String(), want) {
			t.Errorf("logs page missing %q", want)
		}
	}
	response := get(h, "/logs/web/stream?service=backup&node=a&tail=10&since=1h&timestamps=on&follow=on")
	if response.Code != http.StatusOK || response.Body.String() != "a/git-app | <hello>\n" || !slices.Equal(args, []string{"stack", "web", "logs", "backup", "--node=a", "--tail=10", "--since=1h", "--timestamps", "--follow"}) {
		t.Fatalf("response %d %q, args %v", response.Code, response.Body.String(), args)
	}
	response = get(h, "/logs/web/stream?download=1&follow=on")
	if response.Header().Get("Content-Disposition") == "" || slices.Contains(args, "--follow") {
		t.Fatal("download should be an attachment without following")
	}
	denied, _ := testWeb(t, grantWhoIs("stack status"), nil)
	if get(denied.handler(), "/logs/web/stream").Code != http.StatusForbidden {
		t.Fatal("logs allowed by status grant")
	}
	if get(denied.handler(), "/logs/web").Code != http.StatusForbidden {
		t.Fatal("logs page allowed by status grant")
	}
}

func TestLogsExchangeCancellation(t *testing.T) {
	c, server := net.Pipe()
	defer c.Close()
	defer server.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() {
		var req request
		json.NewDecoder(server).Decode(&req)
		cancel()
	}()
	if err := exchange(c, c, []string{"stack", "git", "logs", "--follow"}, logContextWriter{Writer: io.Discard, ctx: ctx}); err == nil {
		t.Fatal("canceled exchange returned success")
	}
}

func TestLogsAcrossNodes(t *testing.T) {
	t.Setenv("DROVER_LOCAL_NODE", "a")
	socket := fakeDocker(t, func(w http.ResponseWriter, r *http.Request, path string) {
		switch path {
		case "/containers/json":
			replyJSON(w, []map[string]any{{"Id": "c1"}})
		case "/containers/c1/json":
			replyJSON(w, map[string]any{"Id": "c1", "Name": "/git-db-1"})
		case "/containers/c1/logs":
			w.Write(rawStream("ready\n"))
		default:
			unexpected(w, r)
		}
	})
	startNode(t, "b", t.TempDir(), func(d *daemon) { d.docker = socket })
	s := registered()
	s.Meta.Placement.Mode = modeEach
	s.Owner = ""
	var out bytes.Buffer
	if err := logsCommand(cliCommand{target: "git"}, database{"git": s}, &out); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"a/git-db-1 | ready\n", "b/git-db-1 | ready\n"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("missing %q in %q", want, out.String())
		}
	}
}
