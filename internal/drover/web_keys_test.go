package drover

import (
	"encoding/json"
	"io"
	"strings"
	"testing"
)

func TestWebKeys(t *testing.T) {
	long := "age1pq" + strings.Repeat("x", 60)
	s, _ := testWeb(t, grantWhoIs("*"), nil)
	run := s.run
	report := keysReport{Node: "a", Actions: keyActions("a"), Keys: []keyRow{
		{Key: "age1old", Recorded: true, Retired: true},
		{Key: long, Credential: true, Actions: keyRowActions("a", long)},
	}}
	old := false
	s.run = func(args []string, client string, w io.Writer) error {
		if strings.Join(args, " ") == "node a key list" {
			raw, _ := json.Marshal(report)
			text := renderReport(raw, renderKeys)
			if old {
				io.WriteString(w, text)
			} else {
				emit(w, message{Kind: msgKeys, Data: raw, Text: text})
			}
			return nil
		}
		return run(args, client, w)
	}
	h := s.handler()
	if body := get(h, "/nodes/a").Body.String(); !strings.Contains(body, `<a href="/nodes/a/keys">Keys</a>`) {
		t.Errorf("node page lacks the keys link:\n%s", body)
	}
	body := get(h, "/nodes/a/keys").Body.String()
	for _, want := range []string{"<h1>a</h1>", `<a href="/nodes/a#daemon">Daemon</a>`, `<a href="/nodes/a/keys" aria-current="page">Keys</a>`, "data-confirm=\"Add a post-quantum key", "Reload keys", `title="` + long + `">` + shortKey(long) + "</td>",
		"Retired", "The credential and the loaded keys differ", `[&#34;node&#34;,&#34;a&#34;,&#34;key&#34;,&#34;remove&#34;,&#34;--force&#34;,&#34;` + long, `class="side-item active"`} {
		if !strings.Contains(body, want) {
			t.Errorf("keys page lacks %q:\n%s", want, body)
		}
	}
	if strings.Contains(body, "data-live") {
		t.Error("keys page refreshes live")
	}
	old = true
	if body := get(h, "/nodes/a/keys").Body.String(); !strings.Contains(body, `<pre class="terminal keys-text">`) || !strings.Contains(body, "age1old") {
		t.Errorf("text key list not shown:\n%s", body)
	}
}
