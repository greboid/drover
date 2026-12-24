package drover

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os/exec"
	"strings"

	"github.com/google/nftables"
	"github.com/google/nftables/binaryutil"
	"github.com/google/nftables/expr"
	"golang.org/x/sys/unix"
)

const (
	firewallTable = "drover"
	// dockerUserChain is where Docker's iptables FORWARD chain lets other rules accept.
	dockerUserChain = "DOCKER-USER"
	// tailscaled marks its own packets with tailscaleBypassMark under tailscaleMarkMask.
	tailscaleBypassMark = 0x80000
	tailscaleMarkMask   = 0xff0000
)

func matchPrefix(offset uint32, p netip.Prefix) []expr.Any {
	return []expr.Any{
		&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseNetworkHeader, Offset: offset, Len: 4},
		&expr.Bitwise{SourceRegister: 1, DestRegister: 1, Len: 4, Mask: net.CIDRMask(p.Bits(), 32), Xor: make([]byte, 4)},
		&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: p.Addr().AsSlice()},
	}
}

// IPv4 header offsets of the source and destination addresses.
const (
	saddrOffset = 12
	daddrOffset = 16
)

// syncFirewall forwards traffic from or to the container range r only
// between two addresses of one network subnet, and drops tailscaled's own
// packets leaving through the mesh interface iface, so tailscale does not
// use the mesh it carries as a path.
func syncFirewall(iface string, r netip.Prefix, subnets []netip.Prefix) error {
	c, err := nftables.New()
	if err != nil {
		return err
	}
	t := c.AddTable(&nftables.Table{Family: nftables.TableFamilyIPv4, Name: firewallTable})
	c.FlushTable(t)
	accept := nftables.ChainPolicyAccept
	ch := c.AddChain(&nftables.Chain{
		Name:     "forward",
		Table:    t,
		Type:     nftables.ChainTypeFilter,
		Hooknum:  nftables.ChainHookForward,
		Priority: new(*nftables.ChainPriorityFilter - 1),
		Policy:   &accept,
	})
	for _, s := range subnets {
		e := append(matchPrefix(saddrOffset, s), matchPrefix(daddrOffset, s)...)
		c.AddRule(&nftables.Rule{Table: t, Chain: ch, Exprs: append(e, &expr.Verdict{Kind: expr.VerdictAccept})})
	}
	for _, off := range []uint32{saddrOffset, daddrOffset} {
		c.AddRule(&nftables.Rule{Table: t, Chain: ch, Exprs: append(matchPrefix(off, r), &expr.Verdict{Kind: expr.VerdictDrop})})
	}
	out := c.AddChain(&nftables.Chain{
		Name:     "output",
		Table:    t,
		Type:     nftables.ChainTypeFilter,
		Hooknum:  nftables.ChainHookOutput,
		Priority: nftables.ChainPriorityFilter,
		Policy:   &accept,
	})
	c.AddRule(&nftables.Rule{Table: t, Chain: out, Exprs: matchTailscaleOut(iface)})
	if err = c.Flush(); err != nil {
		return fmt.Errorf("nftables: %w", err)
	}
	return dockerUser("-C", "-I", r)
}

func matchTailscaleOut(iface string) []expr.Any {
	return []expr.Any{
		&expr.Meta{Key: expr.MetaKeyOIFNAME, Register: 1},
		&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: ifname(iface)},
		&expr.Meta{Key: expr.MetaKeyMARK, Register: 1},
		&expr.Bitwise{SourceRegister: 1, DestRegister: 1, Len: 4, Mask: binaryutil.NativeEndian.PutUint32(tailscaleMarkMask), Xor: make([]byte, 4)},
		&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: binaryutil.NativeEndian.PutUint32(tailscaleBypassMark)},
		&expr.Verdict{Kind: expr.VerdictDrop},
	}
}

// ifname pads an interface name to the IFNAMSIZ bytes nftables compares.
func ifname(n string) []byte {
	b := make([]byte, unix.IFNAMSIZ)
	copy(b, n)
	return b
}

func removeFirewall(r netip.Prefix) error {
	c, err := nftables.New()
	if err != nil {
		return err
	}
	c.DelTable(&nftables.Table{Family: nftables.TableFamilyIPv4, Name: firewallTable})
	err = c.Flush()
	if errors.Is(err, unix.ENOENT) {
		err = nil
	}
	if err != nil {
		err = fmt.Errorf("nftables: %w", err)
	}
	return errors.Join(err, dockerUser("-C", "-D", r))
}

// dockerUser applies op to the rule accepting traffic within r, the first
// time check reports it present or absent as op needs. Docker's iptables
// FORWARD policy drops it otherwise; the drover table has already dropped
// traffic between networks. Without iptables or the chain there is nothing to do.
func dockerUser(check, op string, r netip.Prefix) error {
	bin, err := exec.LookPath("iptables")
	if err != nil {
		return nil
	}
	rule := []string{dockerUserChain, "-s", r.String(), "-d", r.String(), "-j", "ACCEPT"}
	if exec.Command(bin, "-w", "-n", "-L", dockerUserChain).Run() != nil {
		return nil
	}
	present := exec.Command(bin, append([]string{"-w", check}, rule...)...).Run() == nil
	if present == (op == "-I") {
		return nil
	}
	if out, err := exec.Command(bin, append([]string{"-w", op}, rule...)...).CombinedOutput(); err != nil {
		return fmt.Errorf("iptables %s %s: %v: %s", op, dockerUserChain, err, strings.TrimSpace(string(out)))
	}
	return nil
}
