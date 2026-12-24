package drover

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"slices"
	"strings"
	"testing"

	"g5d.dev/drover/internal"
)

func grant(t *testing.T, login string, values ...string) {
	previous := tailscaleWhoIs
	tailscaleWhoIs = func(context.Context, string) (internal.WhoIs, error) {
		var w internal.WhoIs
		w.UserProfile.LoginName = login
		w.Node.Name = "laptop"
		if values != nil {
			w.CapMap = map[string][]json.RawMessage{}
			for _, v := range values {
				w.CapMap[controlCapability] = append(w.CapMap[controlCapability], json.RawMessage(v))
			}
		}
		return w, nil
	}
	t.Cleanup(func() { tailscaleWhoIs = previous })
}

func TestAuthorize(t *testing.T) {
	cases := []struct {
		values []string
		args   []string
		ok     bool
	}{
		{nil, []string{"status"}, false},
		{[]string{`{"commands":["*"]}`}, []string{"move", "git"}, true},
		{[]string{`{"commands":["status"]}`}, []string{"status"}, true},
		{[]string{`{"commands":["status"]}`}, []string{"stack", "git", "apply"}, false},
		{[]string{`{"commands":["status"]}`, `{"commands":["stack apply"]}`}, []string{"--without-peer", "stack", "git", "apply"}, true},
		{[]string{`"apply"`, `{"commands":["stack apply"]}`}, []string{"stack", "git", "apply"}, true},
		{[]string{`{"commands":["apply"]}`}, []string{"stack", "git", "apply"}, false},
		{[]string{`{"commands":["stack apply"]}`}, []string{"stack", "git", "stop"}, false},
		{[]string{`{"commands":["node status"]}`}, []string{"node", "a"}, true},
		{[]string{`{"commands":["node"]}`}, []string{"node", "a", "stop"}, false},
		{[]string{`{"commands":["node"]}`}, []string{"node"}, false},
		{[]string{`{"commands":["status"]}`}, nil, false},
	}
	for _, c := range cases {
		grant(t, "me@example", c.values...)
		who, err := authorize(t.Context(), "100.64.0.1", c.args)
		if (err == nil) != c.ok {
			t.Errorf("%v %v: %v", c.values, c.args, err)
		}
		if who != "me@example (100.64.0.1)" {
			t.Errorf("who %q", who)
		}
	}
	grant(t, "tagged-devices", `{"commands":["*"]}`)
	if who, _ := authorize(t.Context(), "100.64.0.1", []string{"status"}); who != "laptop (100.64.0.1)" {
		t.Errorf("tagged who %q", who)
	}
}

func TestForwardRemote(t *testing.T) {
	dir := shortTempDir(t)
	if err := (&store{dir: dir}).save(database{"git": registered()}); err != nil {
		t.Fatal(err)
	}
	r := &recorder{}
	d := newDaemon(dir, r, nil)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	go serveIdentity(l, dir, d)
	_, port, _ := net.SplitHostPort(l.Addr().String())
	var p int
	json.Unmarshal([]byte(port), &p)
	// An unreachable first address is skipped.
	addrs := []string{"127.0.0.2", "127.0.0.1"}
	dead, err := net.Listen("tcp", "127.0.0.2:0")
	if err == nil {
		dead.Close()
	}

	grant(t, "me@example", `{"commands":["status"]}`)
	var buf bytes.Buffer
	if err := forwardRemote(t.Context(), addrs, p, []string{"status"}, &buf); err != nil || buf.String() != registeredStatus {
		t.Fatalf("status %q: %v", buf.String(), err)
	}
	if err := forwardRemote(t.Context(), addrs, p, []string{"stack", "git", "apply"}, &buf); err == nil || !strings.Contains(err.Error(), "not granted") || len(r.calls) != 0 {
		t.Fatalf("apply ran without a grant: %v %v", r.calls, err)
	}
	grant(t, "me@example", `{"commands":["*"]}`)
	if err := forwardRemote(t.Context(), addrs, p, []string{"stack", "git", "apply"}, &buf); err != nil || !slices.Equal(r.calls, []string{"start:a"}) {
		t.Fatalf("apply %v: %v", r.calls, err)
	}
	if err := forwardRemote(t.Context(), addrs, p, []string{"cluster", "creds"}, &buf); err == nil || !strings.Contains(err.Error(), "run it on a node") {
		t.Fatalf("creds forwarded: %v", err)
	}
	// Discovery-only clients still get the identity.
	if id, err := identify(t.Context(), l.Addr().String()); err != nil || id.Dir != dir {
		t.Fatalf("%+v %v", id, err)
	}
	if err := forwardRemote(t.Context(), []string{"127.0.0.2"}, p, []string{"status"}, &buf); err == nil {
		t.Fatal("expected no coordinator")
	}
}
