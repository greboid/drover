package drover

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/coder/websocket"
	"github.com/google/shlex"
)

type webTerminalView struct {
	Stack, Service, Back, Session, Node string
	Nodes                               []string
}

func terminalHref(stack, service, node string) string {
	href := "/terminal/" + url.PathEscape(stack) + "/" + url.PathEscape(service)
	if node != "" {
		href += "?" + url.Values{"node": {node}}.Encode()
	}
	return href
}

func (s *web) terminalPage(w http.ResponseWriter, r *http.Request) {
	c := callerOf(r)
	stack, service, node := r.PathValue("stack"), r.PathValue("service"), r.URL.Query().Get("node")
	if err := s.allowed(c, []string{"stack", stack, "terminal", service}); err != nil {
		http.Error(w, err.Error(), http.StatusForbidden)
		return
	}
	v := webView{view: viewService, stack: stack, service: service, node: node}
	d, err := s.load(r.Context(), c.ip, v, nil, nil)
	if err != nil {
		http.Error(w, err.Error(), http.StatusForbidden)
		return
	}
	if d.err != nil {
		http.Error(w, d.err.Error(), http.StatusBadRequest)
		return
	}
	if _, ok := d.detail.service(service); !ok {
		http.Error(w, "unknown service", http.StatusNotFound)
		return
	}
	t := &webTerminalView{Stack: stack, Service: service, Back: v.path(), Session: terminalHref(stack, service, "") + "/session", Node: node}
	for _, state := range d.detail.States {
		if state.Node != "" {
			t.Nodes = append(t.Nodes, state.Node)
		}
	}
	if len(t.Nodes) == 0 {
		for _, container := range d.detail.Containers {
			if container.Service == service && container.Node != "" {
				t.Nodes = append(t.Nodes, container.Node)
			}
		}
	}
	slices.Sort(t.Nodes)
	t.Nodes = slices.Compact(t.Nodes)
	if t.Node == "" && len(t.Nodes) == 1 {
		t.Node = t.Nodes[0]
	}
	p := webPage{Title: stack + "/" + service + " terminal", View: "terminal", Back: v.path(), Side: s.side(d, v, c.login, 0), Terminal: t}
	out, err := renderTemplate("page", p)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	io.WriteString(w, out)
}

// terminalSession upgrades the authorized request to a WebSocket. Binary
// messages carry TTY bytes; text messages carry sizes or the final result.
func (s *web) terminalSession(w http.ResponseWriter, r *http.Request) {
	c := callerOf(r)
	stack, service := r.PathValue("stack"), r.PathValue("service")
	q := r.URL.Query()
	args := withNode([]string{"stack", stack, "terminal", service}, q.Get("node"))
	if err := s.allowed(c, args); err != nil {
		http.Error(w, err.Error(), http.StatusForbidden)
		return
	}
	if !serviceName.MatchString(service) {
		http.Error(w, "invalid service", http.StatusBadRequest)
		return
	}
	if user := strings.TrimSpace(q.Get("user")); user != "" {
		args = append(args, "--user", user)
	}
	if dir := strings.TrimSpace(q.Get("workdir")); dir != "" {
		args = append(args, "--workdir", dir)
	}
	if raw := strings.TrimSpace(q.Get("command")); raw != "" {
		cmd, err := shlex.Split(raw)
		if err != nil || len(cmd) == 0 {
			http.Error(w, "invalid command", http.StatusBadRequest)
			return
		}
		args = append(append(args, "--"), cmd...)
	}
	rows, e1 := strconv.ParseUint(q.Get("rows"), 10, 16)
	cols, e2 := strconv.ParseUint(q.Get("cols"), 10, 16)
	settings := terminalSettings{Rows: uint(rows), Cols: uint(cols), Term: "xterm-256color"}
	if e1 != nil || e2 != nil || !settings.valid() {
		http.Error(w, "invalid terminal size", http.StatusBadRequest)
		return
	}

	// Accept also enforces the browser's same-origin WebSocket policy.
	ws, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer ws.CloseNow()
	ws.SetReadLimit(64 << 10)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	input := make(chan terminalFrame, 16)
	go func() {
		defer cancel()
		for {
			kind, data, err := ws.Read(ctx)
			if err != nil {
				return
			}
			frame := terminalFrame{}
			if kind == websocket.MessageBinary {
				frame.Data = data
			} else {
				var size terminalSettings
				if err := json.Unmarshal(data, &size); err != nil || !size.valid() {
					return
				}
				frame.Resize = &size
			}
			select {
			case input <- frame:
			case <-ctx.Done():
				return
			}
		}
	}()
	out := writerFunc(func(p []byte) (int, error) {
		if err := ws.Write(ctx, websocket.MessageBinary, p); err != nil {
			cancel()
			return 0, err
		}
		return len(p), nil
	})
	slog.Info("web", "client", c.who, "args", args)
	err = s.run(args, c.who, &terminalClient{Writer: out, ctx: ctx, settings: settings, input: input})
	if ctx.Err() == nil {
		result := terminalFrame{Done: true}
		if err != nil {
			result.Error = err.Error()
		}
		data, _ := json.Marshal(result)
		if err := ws.Write(ctx, websocket.MessageText, data); err != nil {
			slog.Debug("terminal result", "err", err)
		}
		ws.Close(websocket.StatusNormalClosure, "")
	}
}

// Terminal pages require xterm's generated styles. Other dashboard pages keep
// the existing content security policy.
func webContentPolicy(r *http.Request) string {
	policy := "default-src 'self'; frame-ancestors 'none'"
	if strings.HasPrefix(r.URL.Path, "/terminal/") {
		policy += "; style-src 'self' 'unsafe-inline'; connect-src 'self'"
		// Some browsers distinguish the WebSocket scheme from the page origin.
		// Only interpolate a normal hostname or IP literal into the policy.
		if !strings.ContainsFunc(r.Host, func(c rune) bool {
			return !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.ContainsRune(".-:[]", c))
		}) {
			policy += " ws://" + r.Host + " wss://" + r.Host
		}
		return policy
	}
	return policy
}

func terminalHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Security-Policy", webContentPolicy(r))
		next.ServeHTTP(w, r)
	})
}
