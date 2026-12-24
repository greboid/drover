package drover

import (
	"net"
	"net/netip"
	"testing"

	"golang.zx2c4.com/wireguard/wgctrl/wgtypes"

	"g5d.dev/drover/internal"
)

func TestMeshAddr(t *testing.T) {
	p := netip.MustParsePrefix("10.64.0.0/10")
	for ts, want := range map[string]string{
		"100.64.0.1":      "10.64.0.1",
		"100.101.102.103": "10.101.102.103",
		"100.127.255.254": "10.127.255.254",
	} {
		got, err := meshAddr(p, netip.MustParseAddr(ts))
		if err != nil || got.String() != want {
			t.Errorf("meshAddr(%s) = %s, %v; want %s", ts, got, err, want)
		}
	}
	if _, err := meshAddr(p, netip.MustParseAddr("fd7a:115c:a1e0::1")); err == nil {
		t.Error("IPv6 tailscale address accepted")
	}
	if _, err := meshAddr(netip.MustParsePrefix("10.64.0.0/16"), netip.MustParseAddr("100.64.0.1")); err == nil {
		t.Error("prefix narrower than /10 accepted")
	}
}

func TestWireguardPrefix(t *testing.T) {
	for _, n := range []string{"10.64.0.0/16", "10.64.0.1/10", "fd00::/8", "x"} {
		if _, err := (internal.WireguardConfig{Network: n}).Prefix(); err == nil {
			t.Errorf("%s accepted", n)
		}
	}
}

func TestWireguardKeyPersists(t *testing.T) {
	dir := t.TempDir()
	a, err := wireguardKey(dir)
	if err != nil {
		t.Fatal(err)
	}
	b, err := wireguardKey(dir)
	if err != nil || a != b {
		t.Fatalf("second load = %v, %v", b, err)
	}
}

func TestPeerChanges(t *testing.T) {
	ips := func(cidrs ...string) []net.IPNet {
		var out []net.IPNet
		for _, c := range cidrs {
			out = append(out, *prefixNet(netip.MustParsePrefix(c)))
		}
		return out
	}
	addr := func(s string) *net.UDPAddr { return net.UDPAddrFromAddrPort(netip.MustParseAddrPort(s)) }
	entry := func(key byte, endpoint string, cidrs ...string) meshEntry {
		return meshEntry{pc: wgtypes.PeerConfig{PublicKey: wgtypes.Key{key}, Endpoint: addr(endpoint), ReplaceAllowedIPs: true, AllowedIPs: ips(cidrs...)}}
	}
	have := []wgtypes.Peer{
		{PublicKey: wgtypes.Key{1}, Endpoint: addr("[::ffff:100.64.0.1]:51820"), AllowedIPs: ips("10.128.1.0/24", "10.64.0.1/32")},
		{PublicKey: wgtypes.Key{2}, Endpoint: addr("100.64.0.2:51820"), AllowedIPs: ips("10.64.0.2/32")},
	}
	same := map[string]meshEntry{"a": entry(1, "100.64.0.1:51820", "10.64.0.1/32", "10.128.1.0/24"), "b": entry(2, "100.64.0.2:51820", "10.64.0.2/32")}
	if got := peerChanges(have, same); len(got) != 0 {
		t.Errorf("unchanged peers: %+v", got)
	}
	for name, e := range map[string]meshEntry{
		"endpoint":    entry(2, "100.64.0.9:51820", "10.64.0.2/32"),
		"allowed IPs": entry(2, "100.64.0.2:51820", "10.64.0.2/32", "10.128.2.0/24"),
	} {
		got := peerChanges(have, map[string]meshEntry{"a": same["a"], "b": e})
		if len(got) != 1 || got[0].PublicKey != e.pc.PublicKey || got[0].Remove || !got[0].ReplaceAllowedIPs {
			t.Errorf("%s: %+v", name, got)
		}
	}
	// A new key replaces the peer, and a forgotten node is removed.
	got := peerChanges(have, map[string]meshEntry{"b": entry(3, "100.64.0.2:51820", "10.64.0.2/32")})
	if len(got) != 3 || !got[0].Remove || !got[1].Remove || got[2].Remove || got[2].PublicKey != (wgtypes.Key{3}) {
		t.Errorf("replaced: %+v", got)
	}
}
