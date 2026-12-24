package drover

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/netip"
	"slices"
	"time"

	"github.com/compose-spec/compose-go/v2/types"
	"github.com/docker/cli/cli/command"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"

	"github.com/containerd/errdefs"
)

const overlayInterval = 30 * time.Second

// ensureNetworks creates the drover networks names on the node's Docker,
// so Compose finds them already there. A network left with another subnet is
// recreated while no container uses it.
func ensureNetworks(n nodeCtx, names []string) error {
	if len(names) == 0 {
		return nil
	}
	st, err := readState(n.dir)
	if err != nil {
		return err
	}
	plan, err := newAddressPlan(st, meshConfig)
	if err != nil {
		return err
	}
	_, err = withDocker(n, "network create", func(ctx context.Context, d *command.DockerCli) (none, error) {
		for _, name := range names {
			want, ok := plan.subnet(name)
			if !ok {
				return none{}, fmt.Errorf("drover network %s has no addresses; register a stack that declares it", name)
			}
			r, err := d.Client().NetworkInspect(ctx, name, client.NetworkInspectOptions{})
			if err == nil {
				nw := r.Network
				if nw.Driver != networkDriver {
					return none{}, fmt.Errorf("network %s exists with driver %s, not %s", name, nw.Driver, networkDriver)
				}
				if len(nw.IPAM.Config) == 1 && nw.IPAM.Config[0].Subnet == want {
					continue
				}
				if len(nw.Containers) > 0 {
					return none{}, fmt.Errorf("network %s does not have subnet %s; remove its containers so drover can recreate it", name, want)
				}
				if _, err = d.Client().NetworkRemove(ctx, nw.ID, client.NetworkRemoveOptions{}); err != nil {
					return none{}, fmt.Errorf("remove network %s: %w", name, err)
				}
			} else if !errdefs.IsNotFound(err) {
				return none{}, err
			}
			opts := map[string]string{networkOption: name}
			_, err = d.Client().NetworkCreate(ctx, name, client.NetworkCreateOptions{
				Driver:  networkDriver,
				IPAM:    &network.IPAM{Driver: networkDriver, Options: opts},
				Options: opts,
				Labels:  opts,
			})
			if errdefs.IsConflict(err) {
				continue
			}
			if err != nil {
				return none{}, fmt.Errorf("create network %s: %w", name, err)
			}
			slog.Info("created network", "name", name, "subnet", want)
		}
		return none{}, nil
	})
	return err
}

type namesParams struct{ Names []string }

func opNetworkEnsure(n nodeCtx, p namesParams) (none, error) {
	return none{}, ensureNetworks(n, p.Names)
}

// pruneNetworks removes the networks drover created that no stack declares
// and no container uses.
func pruneNetworks(n nodeCtx, declared []string) error {
	_, err := withDocker(n, "network prune", func(ctx context.Context, d *command.DockerCli) (none, error) {
		r, err := d.Client().NetworkList(ctx, client.NetworkListOptions{Filters: make(client.Filters).Add("label", networkOption)})
		if err != nil {
			return none{}, err
		}
		for _, nw := range r.Items {
			if nw.Driver != networkDriver || slices.Contains(declared, nw.Name) {
				continue
			}
			i, err := d.Client().NetworkInspect(ctx, nw.ID, client.NetworkInspectOptions{})
			if err != nil || len(i.Network.Containers) > 0 {
				continue
			}
			if _, err = d.Client().NetworkRemove(ctx, nw.ID, client.NetworkRemoveOptions{}); err != nil {
				return none{}, fmt.Errorf("remove network %s: %w", nw.Name, err)
			}
			slog.Info("removed network", "name", nw.Name)
		}
		return none{}, nil
	})
	return err
}

func projectDroverNetworks(project *types.Project) []string {
	var out []string
	for _, nw := range project.Networks {
		if nw.Driver == networkDriver {
			out = append(out, nw.Name)
		}
	}
	slices.Sort(out)
	return out
}

// Mark Drover networks external so Compose leaves their lifecycle to Drover.
func prepareNetworks(project *types.Project) {
	for k, nw := range project.Networks {
		if nw.Driver == networkDriver {
			nw.External = true
			project.Networks[k] = nw
		}
	}
}

// overlay keeps this node's side of the drover networks: the mesh, routes,
// firewall, Docker networks and resolver.
type overlay struct {
	d    *daemon
	mesh *mesh
	dns  *resolver
	// containers is the range last given a firewall, for removal.
	containers netip.Prefix
}

func newOverlay(d *daemon) *overlay {
	return &overlay{d: d, mesh: newMesh(d.cfg.Wireguard, d.dir), dns: newResolver(d.dir, d.name)}
}

// run reconciles every overlayInterval and on each kick.
func (o *overlay) run(ctx context.Context, kick <-chan struct{}) {
	t := time.NewTicker(overlayInterval)
	defer t.Stop()
	defer o.dns.stop()
	go o.dns.serveHook(ctx)
	for {
		o.reconcile(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-kick:
		}
	}
}

func (o *overlay) reconcile(ctx context.Context) {
	st, err := readState(o.d.dir)
	if err != nil {
		o.d.notify.report("mesh", err)
		return
	}
	plan, err := newAddressPlan(st, o.d.cfg.Wireguard)
	if err != nil {
		o.d.notify.report("mesh", err)
		return
	}
	if len(st.Networks) == 0 {
		o.dns.stop()
		errs := []error{removeFirewall(cmp.Or(o.containers, plan.containers))}
		o.containers = netip.Prefix{}
		errs = append(errs, removeInterface(o.mesh.cfg.Interface), pruneNetworks(localCtx(), nil))
		o.d.notify.report("mesh", errors.Join(errs...))
		o.d.notify.report("networks", nil)
		return
	}
	local := stackNetworks(st.Stacks, o.d.name)
	var gws []netip.Prefix
	var gwAddrs []netip.Addr
	var errs []error
	for _, name := range local {
		b, err := plan.block(name, o.d.name)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		// tailscale exempts interface subnets from its exit node, but not a /32
		gws = append(gws, netip.PrefixFrom(blockGateway(b), networkBits))
		gwAddrs = append(gwAddrs, blockGateway(b))
	}
	merr := o.mesh.sync(ctx, o.d.name, st.Coordinators, plan.blocks, gws)
	if interfaceExists(o.mesh.cfg.Interface) {
		merr = errors.Join(merr, ensureRoute(o.mesh.cfg.Interface, plan.containers))
	}
	if merr != nil {
		slog.Error("mesh", "err", merr)
	}
	o.d.notify.report("mesh", merr)
	var subnets []netip.Prefix
	for _, name := range slices.Sorted(maps.Keys(st.Networks)) {
		s, _ := plan.subnet(name)
		subnets = append(subnets, s)
	}
	if o.containers.IsValid() && o.containers != plan.containers {
		errs = append(errs, removeFirewall(o.containers))
	}
	o.containers = plan.containers
	errs = append(errs, syncFirewall(o.mesh.cfg.Interface, plan.containers, subnets))
	errs = append(errs, ensureNetworks(localCtx(), local), pruneNetworks(localCtx(), stackNetworks(st.Stacks, "")))
	errs = append(errs, o.dns.listen(gwAddrs))
	nerr := errors.Join(errs...)
	if nerr != nil {
		slog.Error("networks", "err", nerr)
	}
	o.d.notify.report("networks", nerr)
}
