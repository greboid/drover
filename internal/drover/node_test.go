package drover

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"

	"strings"
	"testing"

	"g5d.dev/drover/internal"
)

// tagNodes makes whois report every caller as a tagged drover node.
func tagNodes(t *testing.T) {
	t.Helper()
	previous := tailscaleWhoIs
	tailscaleWhoIs = func(context.Context, string) (internal.WhoIs, error) {
		var w internal.WhoIs
		w.Node.Name = "peer"
		w.Node.Tags = []string{"tag:drover"}
		w.CapMap = map[string][]json.RawMessage{controlCapability: {json.RawMessage(`{"commands":["node"]}`)}}
		return w, nil
	}
	t.Cleanup(func() { tailscaleWhoIs = previous })
}

// startNode serves node operations as name on a loopback port until stop or
// the end of the test. env is added to the node's commands.
func startNode(t *testing.T, name, dir string, configure func(*daemon), env ...string) (stop func()) {
	t.Helper()
	tagNodes(t)
	d := newDaemon(dir, remote{}, nil)
	d.ctx = t.Context()
	d.name = name
	d.cfg.Discovery = internal.DiscoveryConfig{Tag: "tag:drover"}
	d.env = env
	if configure != nil {
		configure(d)
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	setNodeAddr(name, l.Addr().String())
	go serveIdentity(l, dir, d)
	stop = func() {
		l.Close()
		forgetNodeAddr(name)
	}
	t.Cleanup(stop)
	return stop
}

func TestNodeCall(t *testing.T) {
	t.Setenv("DROVER_LOCAL_NODE", "coordinator")
	dir := t.TempDir()
	file := filepath.Join(dir, "f")
	if err := os.WriteFile(file, []byte("x"), 0640); err != nil {
		t.Fatal(err)
	}
	startNode(t, "n1", dir, nil)
	if kind, err := call[string]("n1", "path.kind", pathParams{dir}); err != nil || kind != "dir" {
		t.Fatal(kind, err)
	}
	f, err := call[fileContent]("n1", "file.read", pathParams{file})
	if err != nil || string(f.Content) != "x" || f.Mode != "640" {
		t.Fatal(f, err)
	}
	if _, err := call[none]("n1", "no.such", nil); err == nil || !strings.Contains(err.Error(), "does not support no.such") {
		t.Fatal(err)
	}
	if _, err := call[none]("n2", "sync", nil); err == nil || !strings.Contains(err.Error(), "no drover daemon answers as n2") {
		t.Fatal(err)
	}
	// An address that answers as another node is rejected.
	addr, _ := nodeAddr("n1")
	setNodeAddr("n2", addr)
	if _, err := call[none]("n2", "sync", nil); err == nil || !strings.Contains(err.Error(), "answers as n1") {
		t.Fatal(err)
	}
	forgetNodeAddr("n2")

	previous := tailscaleWhoIs
	tailscaleWhoIs = func(context.Context, string) (internal.WhoIs, error) {
		var w internal.WhoIs
		w.Node.Name = "laptop"
		w.Node.Tags = []string{"tag:server"}
		return w, nil
	}
	defer func() { tailscaleWhoIs = previous }()
	if _, err := call[string]("n1", "path.kind", pathParams{dir}); err == nil || !strings.Contains(err.Error(), "does not carry tag:drover") {
		t.Fatal(err)
	}
	// The tag alone, or a wildcard command grant, does not allow node operations.
	for _, grant := range []string{"", `{"commands":["*"]}`} {
		tailscaleWhoIs = func(context.Context, string) (internal.WhoIs, error) {
			var w internal.WhoIs
			w.Node.Name = "tagged"
			w.Node.Tags = []string{"tag:drover"}
			if grant != "" {
				w.CapMap = map[string][]json.RawMessage{controlCapability: {json.RawMessage(grant)}}
			}
			return w, nil
		}
		if _, err := call[string]("n1", "path.kind", pathParams{dir}); err == nil || !strings.Contains(err.Error(), `is not granted "node"`) {
			t.Fatalf("grant %q: %v", grant, err)
		}
	}
}

func TestNodePeerLock(t *testing.T) {
	t.Setenv("DROVER_LOCAL_NODE", "coordinator")
	dir := t.TempDir()
	stop := startNode(t, "n1", dir, nil)
	p, err := lockNodePeer("n1")
	if err != nil {
		t.Fatal(err)
	}
	if raw, err := p.read(); err != nil || raw != nil {
		t.Fatal(raw, err)
	}
	if err := p.write([]byte(`{"Stacks":{}}`)); err != nil {
		t.Fatal(err)
	}
	if raw, err := p.read(); err != nil || string(raw) != `{"Stacks":{}}` {
		t.Fatal(string(raw), err)
	}
	if err := p.backup("state.json.1.bak"); err != nil {
		t.Fatal(err)
	}
	if err := p.backup("../escape"); err == nil {
		t.Fatal("accepted a backup outside the state directory")
	}
	if _, err := os.Stat(filepath.Join(dir, "state.json.1.bak")); err != nil {
		t.Fatal(err)
	}
	if _, err := lockNodePeer("n1"); !errors.Is(err, errPeerBusy) {
		t.Fatalf("second lock: %v", err)
	}
	if err := p.alive(); err != nil {
		t.Fatal(err)
	}
	p.release()
	q, err := lockNodePeer("n1")
	if err != nil {
		t.Fatal("lock not released", err)
	}
	// Losing the connection loses the lock.
	stop()
	q.nc.c.Close()
	if err := q.alive(); err == nil || !strings.Contains(err.Error(), "lost cluster lock") {
		t.Fatal(err)
	}
	if err := q.write(nil); err == nil {
		t.Fatal("wrote without the lock")
	}
}
