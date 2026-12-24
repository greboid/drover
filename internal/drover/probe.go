package drover

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"sync"
	"time"

	"golang.org/x/net/icmp"
	"golang.org/x/net/ipv4"
)

const (
	probeAttempts = 3
	probeWait     = 700 * time.Millisecond
	maxProbes     = 1 << 14
)

// probeTarget is an address to ping from a source address of the node.
type probeTarget struct{ Source, Addr netip.Addr }

type probeParams struct{ Targets []probeTarget }

type probeResult struct {
	RTT   time.Duration
	Error string `json:",omitempty"`
}

func opNetworkProbe(n nodeCtx, p probeParams) ([]probeResult, error) {
	if len(p.Targets) > maxProbes {
		return nil, fmt.Errorf("%d probes; at most %d are allowed", len(p.Targets), maxProbes)
	}
	bySource := map[netip.Addr][]int{}
	for i, t := range p.Targets {
		if !t.Source.Is4() || !t.Addr.Is4() {
			return nil, errors.New("probes need IPv4 addresses")
		}
		bySource[t.Source] = append(bySource[t.Source], i)
	}
	out := make([]probeResult, len(p.Targets))
	var wg sync.WaitGroup
	for source, idx := range bySource {
		wg.Go(func() {
			addrs := make([]netip.Addr, len(idx))
			for i, j := range idx {
				addrs[i] = p.Targets[j].Addr
			}
			for i, r := range ping(n.ctx, source, addrs) {
				out[idx[i]] = r
			}
		})
	}
	wg.Wait()
	return out, nil
}

// ping sends each address up to probeAttempts echo requests from source.
func ping(ctx context.Context, source netip.Addr, addrs []netip.Addr) []probeResult {
	out := make([]probeResult, len(addrs))
	fail := func(err error) []probeResult {
		for i := range out {
			out[i].Error = err.Error()
		}
		return out
	}
	raw := true
	conn, err := icmp.ListenPacket("ip4:icmp", source.String())
	if errors.Is(err, os.ErrPermission) {
		raw = false
		conn, err = icmp.ListenPacket("udp4", source.String())
	}
	if err != nil {
		return fail(err)
	}
	defer conn.Close()
	defer context.AfterFunc(ctx, func() { conn.Close() })()

	// A raw socket receives every echo reply the host does, and an
	// unprivileged one has its ID replaced, so a token identifies ours.
	token := make([]byte, 8)
	rand.Read(token)
	sent := make([][probeAttempts]time.Time, len(addrs))
	done := make([]bool, len(addrs))
	left := len(addrs)
	buf := make([]byte, 1500)
	for attempt := range probeAttempts {
		for i, a := range addrs {
			if done[i] {
				continue
			}
			msg := icmp.Message{Type: ipv4.ICMPTypeEcho, Body: &icmp.Echo{ID: os.Getpid() & 0xffff, Seq: i, Data: append(bytes.Clone(token), byte(attempt))}}
			b, err := msg.Marshal(nil)
			if err != nil {
				return fail(err)
			}
			var to net.Addr = &net.IPAddr{IP: a.AsSlice()}
			if !raw {
				to = &net.UDPAddr{IP: a.AsSlice()}
			}
			sent[i][attempt] = time.Now()
			if _, err = conn.WriteTo(b, to); err != nil {
				if op, ok := errors.AsType[*net.OpError](err); ok {
					err = op.Err
				}
				out[i].Error = err.Error()
			} else {
				out[i].Error = ""
			}
		}
		conn.SetReadDeadline(time.Now().Add(probeWait))
		for left > 0 {
			n, _, err := conn.ReadFrom(buf)
			if err != nil {
				if ctx.Err() != nil {
					return fail(ctx.Err())
				}
				break
			}
			now := time.Now()
			m, err := icmp.ParseMessage(ipv4.ICMPTypeEcho.Protocol(), buf[:n])
			if err != nil || m.Type != ipv4.ICMPTypeEchoReply {
				continue
			}
			e, ok := m.Body.(*icmp.Echo)
			if !ok || len(e.Data) != len(token)+1 || !bytes.HasPrefix(e.Data, token) || e.Seq >= len(addrs) || done[e.Seq] || int(e.Data[len(token)]) > attempt {
				continue
			}
			done[e.Seq] = true
			left--
			out[e.Seq] = probeResult{RTT: now.Sub(sent[e.Seq][e.Data[len(token)]])}
		}
	}
	for i := range out {
		if !done[i] {
			out[i].Error = cmp.Or(out[i].Error, "no reply")
		}
	}
	return out
}
