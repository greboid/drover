package drover

import (
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"

	"g5d.dev/drover/internal"
)

func stubAlive(t *testing.T, alive ...string) {
	t.Helper()
	previous := nodeAlive
	nodeAlive = func(n string) (string, error) {
		if slices.Contains(alive, n) {
			return "still answers", nil
		}
		return "", nil
	}
	t.Cleanup(func() { nodeAlive = previous })
}

// withData is a stack with a volume, so that recovering it loses data.
func withData() Stack {
	s := registered()
	s.Config = json.RawMessage(`{"name":"git","services":{"db":{"image":"test","labels":{"com.chameth.vhost":"git.example.com"},"volumes":[{"type":"volume","source":"data","target":"/data"}]}},"volumes":{"data":{"name":"git_data"}}}`)
	return s
}

func TestRecover(t *testing.T) {
	moving := func(from, to, owner, phase string) Stack {
		s := withData()
		s.Owner = owner
		s.Move = &Migration{From: from, To: to, ID: "x", Phase: phase}
		return s
	}
	accept := []string{"recover", "git", "b", acceptDataLossFlag}
	for _, tc := range []struct {
		name  string
		s     Stack
		args  []string
		alive string
		fail  string
		err   string
		calls []string
		owner string
		pend  bool
	}{
		{name: "recovers", s: withData(), args: accept, calls: []string{"recovercheck:b", "start:b", "dns:b"}, owner: "b"},
		{name: "needs acceptance", s: withData(), args: accept[:3], err: acceptDataLossFlag, calls: []string{"recoverdry:b"}, owner: "a"},
		{name: "no volumes", s: registered(), args: accept[:3], calls: []string{"recovercheck:b", "start:b"}, owner: "b"},
		{name: "dry run", s: withData(), args: append(slices.Clone(accept), "--dry-run"), calls: []string{"recoverdry:b"}, owner: "a"},
		{name: "owner alive", s: withData(), args: accept, alive: "a", err: "use drover move git b", owner: "a"},
		{name: "owner alive while moving", s: moving("a", "b", "a", "copy"), args: accept, alive: "a", err: "resume or abort", owner: "a"},
		{name: "check fails", s: withData(), args: accept, fail: "recovercheck:b", err: "disconnected", calls: []string{"recovercheck:b"}, owner: "a"},
		{name: "start fails", s: withData(), args: accept, fail: "start:b", err: "stack git apply", calls: []string{"recovercheck:b", "start:b"}, owner: "b", pend: true},
		{name: "dns fails", s: withData(), args: accept, fail: "dns:b", err: "stack git dns", calls: []string{"recovercheck:b", "start:b", "dns:b"}, owner: "b"},
		{name: "source died moving", s: moving("a", "b", "a", "copy"), args: accept, calls: []string{"recovercheck:b", "start:b", "dns:b"}, owner: "b"},
		{name: "already owner", s: withData(), args: []string{"recover", "git", "a"}, err: "already owns", owner: "a"},
		{name: "outside placement", s: withData(), args: []string{"recover", "git", "c"}, err: "placement", owner: "a"},
		{name: "global", s: each("a", "b"), args: accept, err: "global"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stubAlive(t, tc.alive)
			db := database{"git": tc.s}
			r := &recorder{fail: tc.fail}
			err := cli(tc.args, db, &store{dir: t.TempDir()}, r)
			if (err != nil) != (tc.err != "") || err != nil && !strings.Contains(err.Error(), tc.err) {
				t.Fatalf("err %v", err)
			}
			if !slices.Equal(r.calls, tc.calls) {
				t.Fatalf("calls %v", r.calls)
			}
			got := db["git"]
			if tc.owner == "" {
				return
			}
			if got.Owner != tc.owner || (len(got.Pending) > 0) != tc.pend {
				t.Fatalf("owner %s, pending %v", got.Owner, got.Pending)
			}
			if recovered := tc.owner == "b"; recovered != slices.Equal(got.Drain, []string{"a"}) || recovered && got.Move != nil {
				t.Fatalf("drain %v, move %v", got.Drain, got.Move)
			}
		})
	}

	// The destination of a move that had started died; its source still has the data.
	stubAlive(t)
	db := database{"git": moving("a", "b", "b", "start")}
	if err := cli([]string{"recover", "git", "a", acceptDataLossFlag}, db, &store{dir: t.TempDir()}, &recorder{}); err != nil {
		t.Fatal(err)
	}
	if s := db["git"]; s.Owner != "a" || s.Move != nil || !slices.Equal(s.Drain, []string{"b"}) {
		t.Fatalf("%+v", s)
	}
}

// The former owner is taken down once it returns, and a registration in the
// meantime keeps it listed.
func TestRecoveredOwnerReturns(t *testing.T) {
	s := registered()
	s.Owner, s.Drain = "b", []string{"a"}
	fresh := registered()
	fresh.Owner = "b"
	if got := drainNodes(s, fresh); !slices.Equal(got, []string{"a"}) {
		t.Fatalf("registration left %v", got)
	}
	db := database{"git": s}
	write := func(s Stack) error { db["git"] = s; return nil }
	offline := true
	inventory := func(h string) ([]string, error) {
		if h == "a" && offline {
			return nil, errors.New("unreachable")
		}
		return []string{"git"}, nil
	}
	run := func(fail string, want ...string) error {
		t.Helper()
		r := &recorder{fail: fail}
		err := reconcileRefresh(maps.Clone(db), db, nil, r, inventory, write, selection{})
		if !slices.Equal(r.calls, want) {
			t.Fatalf("calls %v, want %v", r.calls, want)
		}
		return err
	}
	if err := run(""); err != nil || len(db["git"].Drain) != 1 {
		t.Fatal("offline", err, db["git"].Drain)
	}
	offline = false
	if err := run("down:a", "down:a"); err == nil || len(db["git"].Drain) != 1 {
		t.Fatal("down failed", err, db["git"].Drain)
	}
	if err := run("", "down:a"); err != nil || len(db["git"].Drain) != 0 {
		t.Fatal("returned", err, db["git"].Drain)
	}
	// A node that owns the stack again is never taken down.
	s.Owner = "a"
	db["git"] = s
	inventory = func(h string) ([]string, error) {
		if h == "a" {
			return []string{"git"}, nil
		}
		return nil, nil
	}
	if err := run(""); err != nil || len(db["git"].Drain) != 0 {
		t.Fatal("moved back", err, db["git"].Drain)
	}
}

func TestCheckRecover(t *testing.T) {
	t.Setenv("DROVER_LOCAL_NODE", "b")
	s := withData()
	s.Move = &Migration{From: "a", To: "b", ID: "x", Phase: "copy"}
	labels := map[string]string{"com.docker.compose.project": "git", "com.docker.compose.volume": "data"}
	volumes, image := []string{}, imageID{Missing: true}
	var pulled []string
	for op, f := range map[string]func(json.RawMessage) (any, error){
		"node.uid":   func(json.RawMessage) (any, error) { return "0", nil },
		"compose.v2": func(json.RawMessage) (any, error) { return none{}, nil },
		"image.id":   func(json.RawMessage) (any, error) { return image, nil },
		"image.pull": func(raw json.RawMessage) (any, error) {
			var p pullParams
			err := json.Unmarshal(raw, &p)
			pulled = append(pulled, p.Ref)
			return none{}, err
		},
		"volume.list": func(json.RawMessage) (any, error) { return volumes, nil },
		"volume.size": func(json.RawMessage) (any, error) { return 2048, nil },
		"volume.inspect": func(json.RawMessage) (any, error) {
			return []volumeInfo{{Name: "git_data", Driver: "local", Mountpoint: "/v", Labels: labels}}, nil
		},
	} {
		previous := nodeOps[op]
		nodeOps[op] = func(_ nodeCtx, raw json.RawMessage) (any, error) { return f(raw) }
		t.Cleanup(func() { nodeOps[op] = previous })
	}
	check := func(dry bool, want string) {
		t.Helper()
		var out strings.Builder
		restore := redirect(&out)
		err := (remote{}).checkRecover(s, "b", dry)
		restore()
		if err != nil || !strings.Contains(out.String(), want) {
			t.Fatalf("%q, %v", out.String(), err)
		}
	}
	check(true, "would pull test for db")
	check(true, "git_data is missing")
	if len(pulled) != 0 {
		t.Fatal("dry run pulled", pulled)
	}
	check(false, "git_data is missing")
	if !slices.Equal(pulled, []string{"test"}) {
		t.Fatal(pulled)
	}
	// A cached image needs no registry.
	image, pulled = imageID{ID: "sha256:1"}, nil
	volumes = []string{"git_data"}
	check(false, "exists (2.0 MiB) and would be used; it is an older copy")
	labels[transactionLabel] = "x"
	check(false, "an incomplete copy")
	if len(pulled) != 0 {
		t.Fatal("pulled a cached image")
	}
}

func TestOnlineNode(t *testing.T) {
	s := internal.TailscaleStatus{Peer: map[string]*internal.TailscaleNode{
		"1": {HostName: "Srv-A", Online: true},
		"2": {HostName: "other", DNSName: "srv-b.example.ts.net.", Online: true},
		"3": {HostName: "srv-c"},
	}}
	for n, want := range map[string]bool{"srv-a": true, "srv-b": true, "srv-c": false, "srv-d": false} {
		if onlineNode(s, n) != want {
			t.Errorf("%s: %t", n, !want)
		}
	}
}

func TestRecoverActions(t *testing.T) {
	down := func(n string) string {
		if n == "a" {
			return "unreachable"
		}
		return ""
	}
	if got := labels(recoverActions("git", registered(), down)); !slices.Equal(got, []string{"recover on b"}) {
		t.Fatal(got)
	}
	if got := recoverActions("git", registered(), func(string) string { return "" }); got != nil {
		t.Fatal(labels(got))
	}
}

func TestRecoverWhileCutOff(t *testing.T) {
	previous := nodeAlive
	nodeAlive = func(string) (string, error) { return "", errors.New("offline") }
	t.Cleanup(func() { nodeAlive = previous })
	r := &recorder{}
	db := database{"git": withData()}
	err := cli([]string{"recover", "git", "b", acceptDataLossFlag}, db, &store{dir: t.TempDir()}, r)
	if err == nil || len(r.calls) != 0 || db["git"].Owner != "a" {
		t.Fatal(err, r.calls)
	}
}
