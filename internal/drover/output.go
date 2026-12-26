package drover

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/charmbracelet/x/ansi"
	"golang.org/x/term"
)

// span is a run of message text with a semantic style the client renders.
type span struct {
	Text  string
	Style string `json:",omitempty"`
}

const (
	styleBold = "bold"
	styleDim  = "dim"
	styleNode = "node"
	styleGood = "good"
	styleWarn = "warn"
	styleBad  = "bad"
)

func boldSpan(s string) span { return span{s, styleBold} }
func dimSpan(s string) span  { return span{s, styleDim} }
func nodeSpan(s string) span { return span{s, styleNode} }
func goodSpan(s string) span { return span{s, styleGood} }
func warnSpan(s string) span { return span{s, styleWarn} }
func badSpan(s string) span  { return span{s, styleBad} }

// stateSpan styles a container, stack, git or DNS state by the severity of its first word.
func stateSpan(s string) span {
	word, _, _ := strings.Cut(s, " ")
	switch word {
	case "running", "current", "ok", "healthy", "completed":
		return goodSpan(s)
	case "starting", "restarting", "created", "partial", "changed", "new", "unmanaged", "disabled", "unregistered":
		return warnSpan(s)
	case "exited", "dead", "missing", "unhealthy", "down", "stopped", "invalid", "removed", "error", "no":
		return badSpan(s)
	case "done", "-", "?":
		return dimSpan(s)
	}
	return span{Text: s}
}

// spans converts strings, spans and span slices to spans; other values are formatted with %v.
func spans(parts ...any) []span {
	var out []span
	for _, p := range parts {
		switch v := p.(type) {
		case span:
			out = append(out, v)
		case []span:
			out = append(out, v...)
		case string:
			out = append(out, span{Text: v})
		default:
			out = append(out, span{Text: fmt.Sprint(v)})
		}
	}
	return out
}

func joinSpans(groups [][]span, sep string) []span {
	var out []span
	for i, g := range groups {
		if i > 0 {
			out = append(out, span{Text: sep})
		}
		out = append(out, g...)
	}
	return out
}

type message struct {
	Kind    string
	Subject string          `json:",omitempty"`
	Spans   []span          `json:",omitempty"`
	Text    string          `json:",omitempty"`
	Data    json.RawMessage `json:",omitempty"`
}

const (
	msgText        = "text"
	msgLine        = "line"
	msgStep        = "step"
	msgWarn        = "warn"
	msgStatus      = "status"
	msgStack       = "stack"
	msgNodes       = "nodes"
	msgCluster     = "cluster"
	msgBusy        = "busy"
	msgVolumes     = "volumes"
	msgKeys        = "keys"
	msgDiagnostics = "diagnostics"
	msgDeployments = "deployments"
	msgBackups     = "backups"
	msgUnmanaged   = "unmanaged"
	msgNetworks    = "networks"
	msgSnapshot    = "snapshot"
	msgVolumeFiles = "volume-files"
)

// sink receives messages instead of rendered text.
type sink interface{ send(message) }

func emit(w io.Writer, m message) {
	if s, ok := w.(sink); ok {
		s.send(m)
		return
	}
	render(w, m)
}

func say(w io.Writer, parts ...any) { emit(w, message{Kind: msgLine, Spans: spans(parts...)}) }

func step(w io.Writer, subject string, parts ...any) {
	emit(w, message{Kind: msgStep, Subject: subject, Spans: spans(parts...)})
}

func stepf(w io.Writer, subject, format string, args ...any) {
	step(w, subject, fmt.Sprintf(format, args...))
}

func warn(w io.Writer, parts ...any) { emit(w, message{Kind: msgWarn, Spans: spans(parts...)}) }

func warnf(w io.Writer, format string, args ...any) { warn(w, fmt.Sprintf(format, args...)) }

type collector []message

func (c *collector) Write(p []byte) (int, error) {
	*c = append(*c, message{Kind: msgText, Text: string(p)})
	return len(p), nil
}

func (c *collector) send(m message) { *c = append(*c, m) }

func report(w io.Writer, kind string, v any) {
	raw, err := json.Marshal(v)
	if err != nil {
		warnf(w, "%s report: %v", kind, err)
		return
	}
	emit(w, message{Kind: kind, Data: raw})
}

type textStyle string

const (
	boldStyle textStyle = "1"
	dimStyle  textStyle = "2"
	nodeStyle textStyle = "36"
	goodStyle textStyle = "32"
	warnStyle textStyle = "33"
	badStyle  textStyle = "31"
)

func (t textStyle) bold() textStyle { return "1;" + t }

func (t textStyle) render(s string) string {
	if t == "" || s == "" {
		return s
	}
	return "\x1b[" + string(t) + "m" + s + "\x1b[m"
}

func styleOf(name string) textStyle {
	switch name {
	case styleBold:
		return boldStyle
	case styleDim:
		return dimStyle
	case styleNode:
		return nodeStyle
	case styleGood:
		return goodStyle
	case styleWarn:
		return warnStyle
	case styleBad:
		return badStyle
	}
	return ""
}

func (s span) render() string {
	return styleOf(s.Style).render(s.Text)
}

func renderSpans(ss []span) string {
	var b strings.Builder
	for _, s := range ss {
		b.WriteString(s.render())
	}
	return b.String()
}

// render writes m to w, styled when w is a terminal.
func render(w io.Writer, m message) {
	text := renderMessage(m)
	if !styled(w) {
		text = ansi.Strip(text)
	}
	io.WriteString(w, text)
}

func styled(w io.Writer) bool {
	f, ok := w.(*os.File)
	return ok && os.Getenv("NO_COLOR") == "" && os.Getenv("TERM") != "dumb" && term.IsTerminal(int(f.Fd()))
}

// renderMessage formats m; unknown kinds, from a newer daemon, render their text
// or else a warning.
func renderMessage(m message) string {
	switch m.Kind {
	case msgLine:
		return renderSpans(m.Spans) + "\n"
	case msgStep:
		return boldStyle.render(m.Subject+":") + " " + renderSpans(m.Spans) + "\n"
	case msgWarn:
		return warnStyle.bold().render("warning:") + " " + renderSpans(m.Spans) + "\n"
	case msgStatus:
		return renderReport(m.Data, renderStatus)
	case msgStack:
		return renderReport(m.Data, renderStack)
	case msgNodes:
		return renderReport(m.Data, renderNodes)
	case msgCluster:
		return renderReport(m.Data, renderCluster)
	case msgBusy:
		return renderReport(m.Data, renderBusy)
	case msgVolumes:
		return renderReport(m.Data, renderVolumes)
	case msgKeys:
		return renderReport(m.Data, renderKeys)
	case msgDiagnostics:
		return renderReport(m.Data, renderDiagnostics)
	case msgDeployments:
		return renderReport(m.Data, renderDeployments)
	case msgBackups:
		return renderReport(m.Data, renderBackups)
	case msgUnmanaged:
		return renderReport(m.Data, renderUnmanaged)
	case msgNetworks:
		return renderReport(m.Data, renderNetworks)
	case msgSnapshot:
		return renderReport(m.Data, renderSnapshot)
	case msgVolumeFiles:
		return renderReport(m.Data, renderVolumeFiles)
	}
	if m.Kind != msgText && m.Text == "" {
		return renderMessage(message{Kind: msgWarn, Spans: spans(fmt.Sprintf("this drover (%s) cannot show the daemon's %q output; update it", buildVersion, m.Kind))})
	}
	return m.Text
}

func renderReport[T any](raw json.RawMessage, f func(*strings.Builder, T)) string {
	var v T
	var b strings.Builder
	if err := json.Unmarshal(raw, &v); err != nil {
		return renderMessage(message{Kind: msgWarn, Spans: spans("unreadable report: " + err.Error())})
	}
	f(&b, v)
	return b.String()
}

type table struct{ rows [][]string }

func (t *table) header(cols ...string) {
	row := make([]string, len(cols))
	for i, c := range cols {
		row[i] = boldStyle.render(c)
	}
	t.rows = append(t.rows, row)
}

func (t *table) row(cells ...string) { t.rows = append(t.rows, cells) }

// write pads every cell but a row's last to its column width plus two.
func (t *table) write(b *strings.Builder) {
	var widths []int
	for _, cells := range t.rows {
		for i, c := range cells[:max(len(cells)-1, 0)] {
			if i == len(widths) {
				widths = append(widths, 0)
			}
			widths[i] = max(widths[i], ansi.StringWidth(c))
		}
	}
	for _, cells := range t.rows {
		last := len(cells) - 1
		for last > 0 && cells[last] == "" {
			last--
		}
		for i, c := range cells[:last+1] {
			b.WriteString(c)
			if i < last {
				b.WriteString(strings.Repeat(" ", widths[i]-ansi.StringWidth(c)+2))
			}
		}
		b.WriteString("\n")
	}
}
