package drover

import (
	"context"
	"encoding/base64"
	"net/netip"
	"os"
	"path/filepath"
	"testing"
	"time"

	"codeberg.org/miekg/dns"
	"github.com/varlink/go/varlink"
)

func TestResolveHook(t *testing.T) {
	db := database{"agent": netStack("agent", agentConfig, "a"), "viewer": netStack("viewer", viewerConfig, "a")}
	r := newResolver(t.TempDir(), "a")
	r.state = func() (database, error) { return db, nil }
	r.addresses = func(string, addressParams) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("10.128.0.9")}, nil
	}

	old := hookSocket
	hookSocket = filepath.Join(t.TempDir(), "hook", "drover")
	t.Cleanup(func() { hookSocket = old })
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { r.serveHook(ctx); close(done) }()
	t.Cleanup(func() {
		cancel()
		<-done
		if _, err := os.Stat(hookSocket); !os.IsNotExist(err) {
			t.Errorf("socket left behind: %v", err)
		}
		if tmp, _ := filepath.Glob(filepath.Join(filepath.Dir(filepath.Dir(hookSocket)), ".drover-hook-*")); len(tmp) != 0 {
			t.Errorf("temporary directories left: %v", tmp)
		}
	})

	var conn *varlink.Connection
	for i := 0; ; i++ {
		if fi, err := os.Stat(hookSocket); err == nil && fi.Mode().Perm() != 0666 {
			t.Fatalf("socket appeared with mode %v", fi.Mode())
		}
		var err error
		if conn, err = varlink.NewConnection(t.Context(), "unix:"+hookSocket); err == nil {
			break
		}
		if i == 100 {
			t.Fatal(err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	defer conn.Close()
	if fi, err := os.Stat(hookSocket); err != nil || fi.Mode().Perm() != 0666 {
		t.Errorf("socket mode = %v, %v", fi, err)
	}

	recv, err := conn.Send(t.Context(), "io.systemd.Resolve.Hook.QueryFilter", nil, varlink.More)
	if err != nil {
		t.Fatal(err)
	}
	var filter struct{ FilterDomains []string }
	if flags, err := recv(t.Context(), &filter); err != nil || flags&varlink.Continues == 0 || len(filter.FilterDomains) != 1 || filter.FilterDomains[0] != "drover" {
		t.Errorf("filter = %+v, flags %d, %v", filter, flags, err)
	}

	// QueryFilter holds its connection, as resolved does.
	conn2, err := varlink.NewConnection(t.Context(), "unix:"+hookSocket)
	if err != nil {
		t.Fatal(err)
	}
	defer conn2.Close()
	ask := func(name string, types ...uint16) hookReply {
		var qs []map[string]any
		for _, ty := range types {
			qs = append(qs, map[string]any{"key": map[string]any{"class": 1, "type": ty, "name": name}})
		}
		var out hookReply
		if err := conn2.Call(t.Context(), "io.systemd.Resolve.Hook.ResolveRecord", map[string]any{"question": qs}, &out); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		return out
	}

	got := ask("agent.agent.drover", dns.TypeA, dns.TypeAAAA)
	if got.Rcode == nil || *got.Rcode != dns.RcodeSuccess || len(got.Answer) != 1 {
		t.Fatalf("agent = %+v", got)
	}
	raw, _ := base64.StdEncoding.DecodeString(got.Answer[0].Raw)
	m := dns.Msg{Data: make([]byte, dns.MsgPrefixSize+dns.MsgHeaderSize)}
	m.Data[dns.MsgPrefixSize+7] = 1 // answer count
	m.Data = append(m.Data, raw...)
	if err := m.Unpack(); err != nil || len(m.Answer) != 1 {
		t.Fatalf("answer = %v, %v", m.Answer, err)
	}
	if a, ok := m.Answer[0].(*dns.A); !ok || a.Addr.String() != "10.128.0.9" || a.Hdr.Name != "agent.agent.drover." || a.Hdr.TTL != dnsTTL {
		t.Errorf("answer = %v", m.Answer[0])
	}
	if got := ask("agent.agent.drover", dns.TypeAAAA); got.Rcode == nil || *got.Rcode != dns.RcodeSuccess || len(got.Answer) != 0 {
		t.Errorf("AAAA = %+v", got)
	}
	if got := ask("missing.agent.drover", dns.TypeA); got.Rcode == nil || *got.Rcode != dns.RcodeNameError {
		t.Errorf("missing = %+v", got)
	}
	if got := ask("example.com", dns.TypeA, dns.TypeAAAA); got.Rcode != nil || got.Answer != nil {
		t.Errorf("example.com = %+v, want passed through", got)
	}
}
