package drover

import (
	"strings"
	"testing"
)

func TestActionHints(t *testing.T) {
	singleton, each := placed("web", "a", "a", "b"), each("a", "b")
	moving := placed("web", "a", "a", "b")
	moving.Move = &Migration{From: "a", To: "b", Phase: "copy"}
	all := map[string][]action{
		"stack":   append(stackActions("web", singleton, true), stackActions("web", each, true)...),
		"moving":  stackActions("web", moving, true),
		"node on": nodeActions("a", false), "node off": nodeActions("a", true),
		"cluster": clusterActions(),
	}
	for on, actions := range all {
		if len(actions) == 0 {
			t.Errorf("no %s actions", on)
		}
		for _, a := range actions {
			if a.Key != "job" && actionHint(a) == "" {
				t.Errorf("%s: %q has no hint", on, a.Label)
			}
		}
	}
	for _, tc := range []struct {
		a    action
		want string
	}{
		{act("stop", "stop", "stack", "web", "service", "app", "stop"), ""},
		{act("maintenance", "end", "node", "a", "maintenance", "off"), actionHints["node maintenance off"]},
		{act("resume", "resume", "resume"), actionHints["cluster resume"]},
		{act("resume", "resume", "resume", "web"), actionHints["stack resume"]},
		{act("chmod", "chmod -R", "node", "a", "volume", "v", "chmod"), actionHints["volume chmod"]},
	} {
		if got := actionHint(tc.a); got != tc.want {
			t.Errorf("%v: got %q, want %q", tc.a.Args, got, tc.want)
		}
	}
}

func TestMenuGroups(t *testing.T) {
	m := newActions("web", "web", stackActions("web", each("a", "b"), true), "apply")
	names := func(as []webAction) string {
		var out []string
		for _, a := range as {
			out = append(out, a.Label)
		}
		return strings.Join(out, ",")
	}
	if got := names(m.Risky()); got != "stop" {
		t.Errorf("risky: %s", got)
	}
	if got := names(m.PerNode()); got != "apply on a,apply on b,restart on a,restart on b,roll back images on a,roll back images on b" {
		t.Errorf("per node: %s", got)
	}
	if n := m.NodeCount(); n != 2 {
		t.Errorf("%d nodes, want 2", n)
	}
	if n := len(m.Safe()) + len(m.Risky()) + len(m.PerNode()); n != len(m.More) {
		t.Errorf("groups hold %d of %d actions", n, len(m.More))
	}
}

func TestSharedServiceMenu(t *testing.T) {
	restart := []action{act("restart", "restart", "stack", "web", "service", "app", "restart")}
	r := stackReport{Name: "web", Services: []serviceInfo{{Name: "app", Actions: restart}},
		Containers: []containerRow{{Service: "app", Node: "a", State: "running"}, {Service: "app", Node: "b", State: "running"}}}
	for n, want := range map[int]string{1: `title="Actions for web/app"`, 2: "app actions…</button>"} {
		r := r
		r.Containers = r.Containers[:n]
		out, err := renderTemplate("stack", webPage{Stack: stackDetailOf(r, "")})
		if err != nil {
			t.Fatal(err)
		}
		if strings.Count(out, "data-menu") != 1 || !strings.Contains(out, want) {
			t.Errorf("%d containers: want one menu with %q:\n%s", n, want, out)
		}
	}
}
