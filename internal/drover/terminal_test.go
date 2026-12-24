package drover

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func TestTerminalAcrossNodes(t *testing.T) {
	t.Setenv("DROVER_LOCAL_NODE", "a")
	resized := make(chan struct{})
	inputRead := make(chan string, 1)
	socket := fakeDocker(t, func(w http.ResponseWriter, r *http.Request, path string) {
		switch path {
		case "/containers/json":
			filters := r.URL.Query().Get("filters")
			if !strings.Contains(filters, "com.docker.compose.project=git") || !strings.Contains(filters, "com.docker.compose.service=db") || !strings.Contains(filters, "running") {
				replyError(w, http.StatusBadRequest, "wrong filters")
				return
			}
			replyJSON(w, []map[string]any{{"Id": "c1"}})
		case "/containers/c1/exec":
			var p struct {
				Tty, AttachStdin, AttachStdout, AttachStderr bool
				User, WorkingDir                             string
				Cmd, Env                                     []string
				ConsoleSize                                  []uint
			}
			if err := json.NewDecoder(r.Body).Decode(&p); err != nil || !p.Tty || !p.AttachStdin || !p.AttachStdout || !p.AttachStderr || p.User != "app" || p.WorkingDir != "/data" || !slices.Equal(p.Cmd, []string{"/bin/sh"}) || !slices.Equal(p.Env, []string{"TERM=xterm-256color"}) || !slices.Equal(p.ConsoleSize, []uint{24, 80}) {
				t.Errorf("exec settings %+v: %v", p, err)
			}
			replyJSON(w, map[string]string{"Id": "e1"})
		case "/exec/e1/start":
			var p struct {
				Tty         bool
				ConsoleSize []uint
			}
			if err := json.NewDecoder(r.Body).Decode(&p); err != nil || !p.Tty || !slices.Equal(p.ConsoleSize, []uint{24, 80}) {
				t.Errorf("attach %+v: %v", p, err)
			}
			conn, rw, err := w.(http.Hijacker).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			defer conn.Close()
			conn.SetDeadline(time.Now().Add(5 * time.Second))
			rw.WriteString("HTTP/1.1 101 UPGRADED\r\nContent-Type: application/vnd.docker.raw-stream\r\nConnection: Upgrade\r\nUpgrade: tcp\r\n\r\n$ ")
			rw.Flush()
			buf := make([]byte, 5)
			if _, err := io.ReadFull(rw, buf); err != nil {
				t.Error(err)
				return
			}
			inputRead <- string(buf)
			select {
			case <-resized:
			case <-time.After(5 * time.Second):
				t.Error("resize missing")
				return
			}
			rw.WriteString("\x1b[32mready\x1b[0m\r\n")
			rw.Flush()
			conn.(*net.UnixConn).CloseWrite()
			io.Copy(io.Discard, conn)
		case "/exec/e1/resize":
			if r.URL.Query().Get("h") != "40" || r.URL.Query().Get("w") != "120" {
				t.Errorf("resize %s", r.URL.RawQuery)
			}
			close(resized)
			w.WriteHeader(http.StatusOK)
		case "/exec/e1/json":
			replyJSON(w, map[string]any{"ID": "e1", "ExitCode": 7})
		default:
			unexpected(w, r)
		}
	})
	startNode(t, "b", t.TempDir(), func(d *daemon) { d.docker = socket })
	s := registered()
	s.Meta.Placement.Mode = modeEach
	s.Owner = ""
	dir := t.TempDir()
	if err := (&store{dir: dir}).save(database{"git": s}); err != nil {
		t.Fatal(err)
	}
	d := newDaemon(dir, nil, nil)
	d.lock([]string{"stack", "git", "apply"}, "a", nil)
	defer d.unlock()
	c, server := net.Pipe()
	defer c.Close()
	go d.handle(server)
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	input := make(chan terminalFrame, 2)
	input <- terminalFrame{Resize: &terminalSettings{Rows: 40, Cols: 120}}
	input <- terminalFrame{Data: []byte("hi\r\x03\x04")}
	var output bytes.Buffer
	session := &terminalClient{Writer: &output, ctx: ctx, settings: terminalSettings{Rows: 24, Cols: 80, Term: "xterm-256color"}, input: input}
	args := []string{"stack", "git", "terminal", "db", "--node", "b", "--user", "app", "--workdir", "/data"}
	err := exchange(c, c, args, session)
	if err == nil || !strings.Contains(err.Error(), "exited with code 7") {
		t.Fatalf("terminal error %v", err)
	}
	if output.String() != "$ \x1b[32mready\x1b[0m\r\n" {
		t.Fatalf("terminal output %q", output.String())
	}
	select {
	case got := <-inputRead:
		if got != "hi\r\x03\x04" {
			t.Errorf("input %q", got)
		}
	default:
		t.Fatal("no terminal input")
	}
	if err := d.runTerminal([]string{"stack", "git", "terminal", "db"}, session); err == nil || !strings.Contains(err.Error(), "choose one with --node") {
		t.Fatalf("ambiguous terminal %v", err)
	}
}

func TestTerminalDisconnect(t *testing.T) {
	t.Setenv("DROVER_LOCAL_NODE", "a")
	attached, closed := make(chan struct{}), make(chan struct{})
	fakeDocker(t, func(w http.ResponseWriter, r *http.Request, path string) {
		switch path {
		case "/containers/json":
			replyJSON(w, []map[string]any{{"Id": "c1"}})
		case "/containers/c1/exec":
			replyJSON(w, map[string]string{"Id": "e1"})
		case "/exec/e1/start":
			conn, rw, err := w.(http.Hijacker).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			defer conn.Close()
			rw.WriteString("HTTP/1.1 101 UPGRADED\r\nContent-Type: application/vnd.docker.raw-stream\r\nConnection: Upgrade\r\nUpgrade: tcp\r\n\r\n")
			rw.Flush()
			close(attached)
			io.Copy(io.Discard, conn)
			close(closed)
		default:
			unexpected(w, r)
		}
	})
	dir := t.TempDir()
	if err := (&store{dir: dir}).save(database{"git": registered()}); err != nil {
		t.Fatal(err)
	}
	d := newDaemon(dir, nil, nil)
	c, server := net.Pipe()
	defer c.Close()
	go d.handle(server)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- exchange(c, c, []string{"stack", "git", "terminal", "db"}, &terminalClient{Writer: io.Discard, ctx: ctx, settings: terminalSettings{Rows: 24, Cols: 80}, input: make(chan terminalFrame)})
	}()
	select {
	case <-attached:
	case <-time.After(5 * time.Second):
		t.Fatal("terminal didn't attach")
	}
	cancel()
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("Docker attach remained open")
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("client remained open")
	}
}

func TestWebTerminal(t *testing.T) {
	s, _ := testWeb(t, grantWhoIs("*"), nil)
	original := s.run
	s.run = func(args []string, client string, w io.Writer) error {
		if !isTerminal(args) {
			return original(args, client, w)
		}
		session, ok := w.(*terminalClient)
		if !ok || session.settings.Rows != 24 || session.settings.Cols != 80 || !slices.Equal(args, []string{"stack", "web", "terminal", "app", "--node", "a", "--user", "root", "--", "sh", "-l"}) {
			return fmt.Errorf("unexpected terminal args %v", args)
		}
		for i := range 2 {
			select {
			case frame := <-session.input:
				if i == 0 && string(frame.Data) != "test\r" {
					return fmt.Errorf("unexpected input %q", frame.Data)
				}
				if i == 1 && (frame.Resize == nil || frame.Resize.Rows != 40 || frame.Resize.Cols != 120) {
					return fmt.Errorf("unexpected resize %+v", frame)
				}
			case <-session.ctx.Done():
				return session.ctx.Err()
			}
		}
		_, err := w.Write([]byte("\x1b[32mhello\x1b[0m\r\n"))
		return err
	}
	h := s.handler()
	page := get(h, "/terminal/web/app")
	if page.Code != 200 || !strings.Contains(page.Body.String(), `id="terminal-screen"`) || !strings.Contains(page.Body.String(), `/static/vendor/xterm/xterm.js`) || !strings.Contains(page.Header().Get("Content-Security-Policy"), "style-src 'self' 'unsafe-inline'") {
		t.Fatalf("terminal page: %d %s", page.Code, page.Body.String())
	}
	if page := get(h, "/stacks/web/app"); !strings.Contains(page.Body.String(), `href="/terminal/web/app"`) || strings.Contains(page.Header().Get("Content-Security-Policy"), "unsafe-inline") {
		t.Fatal("missing terminal link or overbroad policy")
	}
	server := httptest.NewServer(h)
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	url := strings.Replace(server.URL, "http://", "ws://", 1) + "/terminal/web/app/session?node=a&user=root&command=sh+-l&rows=24&cols=80"
	for _, origin := range []string{"https://other.example", server.URL} {
		ws, resp, err := websocket.Dial(ctx, url, &websocket.DialOptions{HTTPHeader: http.Header{"Origin": {origin}}})
		if origin != server.URL {
			if err == nil || resp == nil || resp.StatusCode != http.StatusForbidden {
				t.Fatalf("cross-origin terminal: %v", err)
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		defer ws.CloseNow()
		if err := ws.Write(ctx, websocket.MessageBinary, []byte("test\r")); err != nil {
			t.Fatal(err)
		}
		if err := ws.Write(ctx, websocket.MessageText, []byte(`{"Rows":40,"Cols":120}`)); err != nil {
			t.Fatal(err)
		}
		kind, data, err := ws.Read(ctx)
		if err != nil || kind != websocket.MessageBinary || string(data) != "\x1b[32mhello\x1b[0m\r\n" {
			t.Fatalf("terminal output %d %q %v", kind, data, err)
		}
		kind, data, err = ws.Read(ctx)
		if err != nil || kind != websocket.MessageText || string(data) != `{"Done":true}` {
			t.Fatalf("result %d %q %v", kind, data, err)
		}
		ws.Close(websocket.StatusNormalClosure, "")
	}
	denied, _ := testWeb(t, grantWhoIs("stack status", "stack exec"), nil)
	for _, path := range []string{"/terminal/web/app", "/terminal/web/app/session?rows=24&cols=80"} {
		if get(denied.handler(), path).Code != http.StatusForbidden {
			t.Fatalf("terminal allowed without grant: %s", path)
		}
	}
}
