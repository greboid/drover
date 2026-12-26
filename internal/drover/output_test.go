package drover

import (
	"bytes"
	"encoding/json"
	"net"
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"
)

func TestTableAlignsStyledCells(t *testing.T) {
	var tb table
	tb.header("A", "STATE", "NOTE")
	tb.row(boldStyle.render("long-name"), stateSpan("running 1/1").render(), "")
	tb.row("x", stateSpan("exited").render(), "n")
	var b strings.Builder
	tb.write(&b)
	if !strings.Contains(b.String(), "\x1b[") {
		t.Fatalf("unstyled %q", b.String())
	}
	want := "A          STATE        NOTE\n" +
		"long-name  running 1/1\n" +
		"x          exited       n\n"
	if got := ansi.Strip(b.String()); got != want {
		t.Fatalf("got\n%q\nwant\n%q", got, want)
	}
}

func TestPlainWritersGetText(t *testing.T) {
	var buf bytes.Buffer
	warnf(&buf, "x %d", 1)
	step(&buf, "git", "starting on ", nodeSpan("a"))
	if buf.String() != "warning: x 1\ngit: starting on a\n" {
		t.Fatalf("%q", buf.String())
	}
}

func respondTo(t *testing.T, d *daemon, req request) []reply {
	server, client := net.Pipe()
	go func() {
		d.respond(server, req, json.NewDecoder(server))
		server.Close()
	}()
	var out []reply
	dec := json.NewDecoder(client)
	for {
		var r reply
		if err := dec.Decode(&r); err != nil {
			t.Fatal(err)
		}
		if r.Done {
			return out
		}
		out = append(out, r)
	}
}

func TestDaemonSendsMessagesOnlyWhenAsked(t *testing.T) {
	dir := t.TempDir()
	if err := (&store{dir: dir}).save(database{"git": registered()}); err != nil {
		t.Fatal(err)
	}
	d := newDaemon(dir, &recorder{}, nil)

	var text strings.Builder
	for _, r := range respondTo(t, d, request{Args: []string{"status"}}) {
		if r.Msg != nil {
			t.Fatalf("message sent to a text client: %+v", r.Msg)
		}
		text.WriteString(r.Out)
	}
	if text.String() != registeredStatus {
		t.Fatalf("text %q", text.String())
	}

	var c collector
	for _, r := range respondTo(t, d, request{Args: []string{"status"}, Structured: true}) {
		if r.Msg == nil {
			t.Fatalf("text sent to a structured client: %q", r.Out)
		}
		emit(&c, *r.Msg)
	}
	if len(c) != 1 || c[0].Kind != msgStatus {
		t.Fatalf("messages %+v", c)
	}
	var rep statusReport
	if err := json.Unmarshal(c[0].Data, &rep); err != nil || len(rep.Stacks) != 1 || rep.Stacks[0].Git != "removed" {
		t.Fatalf("report %+v: %v", rep, err)
	}
}

func TestRenderUnknownKind(t *testing.T) {
	for _, tc := range []struct {
		m    message
		want string
	}{
		{message{Kind: "future", Data: []byte(`{}`)}, `"future" output; update it`},
		{message{Kind: "future", Text: "fallback\n"}, "fallback\n"},
	} {
		if got := renderMessage(tc.m); !strings.Contains(got, tc.want) {
			t.Errorf("rendered %q, want %q", got, tc.want)
		}
	}
	if got := renderMessage(message{Kind: msgText}); got != "" {
		t.Errorf("empty text rendered %q", got)
	}
}
