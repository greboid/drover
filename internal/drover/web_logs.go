package drover

import (
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"net/url"
	"slices"
)

type webLogsView struct {
	Stack, Service, Node, Stream string
	Services, Nodes              []string
}

func logsHref(stack, service, node string) string {
	q := url.Values{}
	if service != "" {
		q.Set("service", service)
	}
	if node != "" {
		q.Set("node", node)
	}
	href := "/logs/" + url.PathEscape(stack)
	if len(q) > 0 {
		href += "?" + q.Encode()
	}
	return href
}

func (s *web) logsPage(w http.ResponseWriter, r *http.Request) {
	stack := r.PathValue("stack")
	c := callerOf(r)
	if err := s.allowed(c, []string{"stack", stack, "logs"}); err != nil {
		http.Error(w, err.Error(), http.StatusForbidden)
		return
	}
	v := webView{view: viewService, stack: stack, service: r.URL.Query().Get("service"), node: r.URL.Query().Get("node")}
	d, err := s.load(r.Context(), c.ip, v, nil, nil)
	if err != nil {
		http.Error(w, err.Error(), http.StatusForbidden)
		return
	}
	l := &webLogsView{Stack: stack, Service: v.service, Node: v.node, Stream: "/logs/" + url.PathEscape(stack) + "/stream"}
	for _, svc := range d.detail.Services {
		l.Services = append(l.Services, svc.Name)
	}
	l.Services = append(l.Services, d.detail.Jobs...)
	if l.Service != "" && !slices.Contains(l.Services, l.Service) {
		l.Services = append(l.Services, l.Service)
	}
	slices.Sort(l.Services)
	l.Services = slices.Compact(l.Services)
	for _, state := range d.detail.States {
		if state.Node != "" {
			l.Nodes = append(l.Nodes, state.Node)
		}
	}
	if l.Node != "" && !slices.Contains(l.Nodes, l.Node) {
		l.Nodes = append(l.Nodes, l.Node)
	}
	slices.Sort(l.Nodes)
	l.Nodes = slices.Compact(l.Nodes)
	backView := webView{view: viewStack, stack: stack, node: v.node}
	if _, ok := d.detail.service(v.service); ok {
		backView = v
	}
	back := backView.path()
	p := webPage{Title: stack + " logs", View: "logs", Back: back, Side: s.side(d, v, c.login, 0), Logs: l}
	out, err := renderTemplate("page", p)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	io.WriteString(w, out)
}

// logHTTPWriter flushes each chunk and tracks whether an error can still be
// returned as an HTTP error before any log data reaches the browser.
type logHTTPWriter struct {
	http.ResponseWriter
	started bool
}

func (w *logHTTPWriter) Write(p []byte) (int, error) {
	w.started = true
	n, err := w.ResponseWriter.Write(p)
	if err == nil {
		err = http.NewResponseController(w.ResponseWriter).Flush()
	}
	return n, err
}

func (s *web) logsStream(w http.ResponseWriter, r *http.Request) {
	c := callerOf(r)
	stack := r.PathValue("stack")
	q := r.URL.Query()
	args := []string{"stack", stack, "logs"}
	if svc := q.Get("service"); svc != "" {
		args = append(args, svc)
	}
	if node := q.Get("node"); node != "" {
		args = append(args, "--node="+node)
	}
	if tail := q.Get("tail"); tail != "" {
		if !validLogTail(tail) {
			http.Error(w, "tail must be a non-negative integer or all", http.StatusBadRequest)
			return
		}
		args = append(args, "--tail="+tail)
	}
	if since := q.Get("since"); since != "" {
		args = append(args, "--since="+since)
	}
	if q.Get("timestamps") == "on" {
		args = append(args, "--timestamps")
	}
	if q.Get("follow") == "on" && q.Get("download") == "" {
		args = append(args, "--follow")
	}
	if err := s.allowed(c, args); err != nil {
		http.Error(w, err.Error(), http.StatusForbidden)
		return
	}
	if svc := q.Get("service"); svc != "" && !serviceName.MatchString(svc) {
		http.Error(w, "invalid service or job", http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	if q.Get("download") != "" {
		w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": stack + ".log"}))
	}
	slog.Info("web", "client", c.who, "args", args)
	out := &logHTTPWriter{ResponseWriter: w}
	if err := s.run(args, c.who, logContextWriter{Writer: out, ctx: r.Context()}); err != nil && r.Context().Err() == nil {
		if !out.started {
			w.Header().Del("Content-Disposition")
			http.Error(w, err.Error(), http.StatusBadRequest)
		} else {
			fmt.Fprintf(out, "\nError: %v\n", err)
		}
	}
}
