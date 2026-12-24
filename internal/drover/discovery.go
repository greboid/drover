package drover

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"g5d.dev/drover/internal"
)

const (
	discoveryTimeout = 2 * time.Second
)

type identity struct {
	Name string
	Dir  string
	// Build and Ops are absent from the first build with node operations.
	Build string   `json:",omitempty"`
	Ops   []string `json:",omitempty"`
	// Format is the newest state format the build supports.
	Format int `json:",omitempty"`
	// Uptime is how many seconds the daemon has run.
	Uptime int64 `json:",omitempty"`
}

var discoverPeers = discoverTailscale

// discoverTailscale returns the names of online tagged tailnet nodes whose
// daemon answers with the same state directory. A host without the
// running tailscaled has no peers to discover.
func discoverTailscale(ctx context.Context, dir string, disc internal.DiscoveryConfig) ([]string, error) {
	found, err := probeTailscale(ctx, disc)
	var names []string
	for _, p := range found {
		if p.id.Dir != dir || localNode(p.id.Name) {
			continue
		}
		setNodeAddr(p.id.Name, p.addr)
		names = append(names, p.id.Name)
	}
	slices.Sort(names)
	return slices.Compact(names), err
}

type probed struct {
	id   identity
	addr string
}

// probeTailscale identifies the daemon on each online tagged peer, sorted by
// name. A host without a running tailscaled finds none.
func probeTailscale(ctx context.Context, disc internal.DiscoveryConfig) ([]probed, error) {
	s, err := internal.TailscaleState(ctx)
	if errors.Is(err, internal.ErrNoTailscale) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return probePeers(ctx, s, disc), nil
}

func probePeers(ctx context.Context, s internal.TailscaleStatus, disc internal.DiscoveryConfig) []probed {
	var (
		mu    sync.Mutex
		found []probed
		wg    sync.WaitGroup
	)
	for _, addr := range internal.TaggedPeers(s, disc.Tag) {
		wg.Go(func() {
			hostPort := net.JoinHostPort(addr, strconv.Itoa(disc.Port))
			id, err := identify(ctx, hostPort)
			if err != nil || id.Name == "" || strings.ContainsAny(id.Name, " \t\n/") {
				return
			}
			mu.Lock()
			found = append(found, probed{id, hostPort})
			mu.Unlock()
		})
	}
	wg.Wait()
	slices.SortFunc(found, func(a, b probed) int { return strings.Compare(a.id.Name, b.id.Name) })
	return found
}

func identify(ctx context.Context, addr string) (identity, error) {
	nc, err := dialIdentity(ctx, addr)
	if err != nil {
		return identity{}, err
	}
	nc.c.Close()
	return nc.id, nil
}

// announce answers discovery and remote requests on each of this host's
// tailscale addresses, retrying until tailscale is up.
func announce(ctx context.Context, d *daemon) {
	for {
		ls, err := listenTailscale(ctx, d.cfg.Discovery.Port)
		if err == nil {
			d.notify.report("discovery", nil)
			slog.Info("discoverable", "addrs", listenAddrs(ls))
			for _, l := range ls {
				go serveIdentity(l, d.dir, d)
			}
			<-ctx.Done()
			for _, l := range ls {
				l.Close()
			}
			return
		}
		slog.Error("discovery", "err", err, "retry", time.Minute)
		if ctx.Err() == nil {
			d.notify.report("discovery", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Minute):
		}
	}
}

func listenTailscale(ctx context.Context, port int) ([]net.Listener, error) {
	s, err := internal.TailscaleState(ctx)
	if err != nil {
		return nil, err
	}
	if s.Self == nil || len(s.Self.TailscaleIPs) == 0 {
		return nil, errors.New("tailscale has no addresses")
	}
	var ls []net.Listener
	for _, ip := range s.Self.TailscaleIPs {
		l, err := net.Listen("tcp", net.JoinHostPort(ip, strconv.Itoa(port)))
		if err != nil {
			for _, l := range ls {
				l.Close()
			}
			return nil, err
		}
		ls = append(ls, l)
	}
	return ls, nil
}

func listenAddrs(ls []net.Listener) string {
	addrs := make([]string, len(ls))
	for i, l := range ls {
		addrs[i] = l.Addr().String()
	}
	return strings.Join(addrs, ", ")
}

// serveIdentity answers each connection with this host's identity. A client
// may then send a CLI request or a node operation, which d runs if the
// tailnet policy allows it.
func serveIdentity(l net.Listener, dir string, d *daemon) {
	for {
		c, err := l.Accept()
		if err != nil {
			return
		}
		go func() {
			defer c.Close()
			c.SetDeadline(time.Now().Add(discoveryTimeout))
			name := localName()
			if d != nil {
				name = d.name
			}
			if json.NewEncoder(c).Encode(identity{Name: name, Dir: dir, Build: buildVersion, Ops: advertisedOps(), Format: supportedFormat, Uptime: int64(uptime().Seconds())}) != nil || d == nil {
				return
			}
			// Discovery clients disconnect after reading the identity.
			var req request
			dec := json.NewDecoder(c)
			if dec.Decode(&req) != nil {
				return
			}
			c.SetDeadline(time.Time{})
			if req.Node != nil {
				d.handleNode(c, dec, *req.Node)
			} else {
				d.handleRemote(c, req, dec)
			}
		}()
	}
}
