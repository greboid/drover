package drover

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"slices"
	"strconv"
	"strings"

	"g5d.dev/drover/internal"
)

// controlCapability is the tailnet policy app capability that authorizes
// remote commands. Each value is a controlGrant.
const controlCapability = "g5d.dev/drover"

// tailscaleWhoIs is replaced in tests.
var tailscaleWhoIs = internal.LookupWhoIs

// controlGrant lists the commands a grant allows; "*" allows every command.
type controlGrant struct {
	Commands []string `json:"commands"`
}

// commandName names the command args run for grants: "stack apply" for
// "stack STACK apply", "cluster creds", or one word for an ungrouped command.
func commandName(args []string) string {
	rest, _ := stripWithoutPeer(args)
	c, err := parseCommand(rest)
	if err != nil {
		return ""
	}
	if c.group == "" {
		return c.verb
	}
	if isImport(c) {
		return "stack volume import"
	}
	if isRestore(c) {
		return "stack volume restore"
	}
	switch volumeFileVerb(c) {
	case "files", "download":
		return "node volume files"
	case "upload", "delete", "rename":
		return "node volume write"
	}
	if c.group == "stack" && c.verb == "job" && len(c.args) >= 2 && c.args[1] != "run" {
		return "stack job " + c.args[1]
	}
	return c.group + " " + c.verb
}

// authorize returns who sent a remote request and whether the tailnet policy
// grants them its command.
func authorize(ctx context.Context, ip string, args []string) (string, error) {
	w, err := tailscaleWhoIs(ctx, ip)
	if err != nil {
		return ip, err
	}
	who := callerName(w, ip)
	return who, checkGrant(w, who, args)
}

// callerName is the login behind w, or its node name for tagged nodes, with ip.
func callerName(w internal.WhoIs, ip string) string {
	who := w.UserProfile.LoginName
	// Tagged nodes share a placeholder login.
	if who == "" || who == "tagged-devices" {
		who = w.Node.Name
	}
	return fmt.Sprintf("%s (%s)", who, ip)
}

func checkGrant(w internal.WhoIs, who string, args []string) error {
	cmd := commandName(args)
	if granted(w, cmd, true) {
		return nil
	}
	return fmt.Errorf("%s is not granted %q by %s", who, cmd, controlCapability)
}

// granted reports whether a controlCapability grant in w lists cmd, or "*"
// when wildcard is set.
func granted(w internal.WhoIs, cmd string, wildcard bool) bool {
	for _, raw := range w.CapMap[controlCapability] {
		var g controlGrant
		if json.Unmarshal(raw, &g) != nil {
			continue
		}
		if wildcard && slices.Contains(g.Commands, "*") || cmd != "" && slices.Contains(g.Commands, cmd) {
			return true
		}
	}
	return false
}

func (d *daemon) handleRemote(c net.Conn, req request, dec *json.Decoder) {
	ip := remoteIP(c)
	who, err := authorize(d.ctx, ip, req.Args)
	if err != nil {
		slog.Warn("remote: denied", "err", err)
		json.NewEncoder(c).Encode(reply{Done: true, Error: err.Error()})
		if req.Upload {
			drainUpload(c)
		}
		return
	}
	slog.Info("remote", "client", who, "args", strings.Join(req.Args, " "))
	d.respond(c, req, dec)
}

// coordinators lists the addresses of online peers carrying tag, for a host
// that is not itself a coordinator.
func coordinators(ctx context.Context, tag string) ([]string, error) {
	s, err := internal.TailscaleState(ctx)
	if errors.Is(err, internal.ErrNoTailscale) {
		return nil, errors.New("no local daemon or state, and no running tailscaled to find a drover daemon")
	}
	if err != nil {
		return nil, err
	}
	addrs := internal.TaggedPeers(s, tag)
	if len(addrs) == 0 {
		return nil, fmt.Errorf("no online tailnet node carries %s", tag)
	}
	return addrs, nil
}

// forwardRemote sends args to the first coordinator that answers discovery.
// Every coordinator locks the others, so any of them can run the command.
func forwardRemote(ctx context.Context, addrs []string, port int, args []string, w io.Writer) error {
	if commandName(args) == "cluster creds" {
		return errors.New("creds needs the stacks checkout and an age key; run it on a node")
	}
	for _, a := range addrs {
		nc, err := dialIdentity(ctx, net.JoinHostPort(a, strconv.Itoa(port)))
		if err != nil {
			continue
		}
		defer nc.c.Close()
		if nc.id.Name == "" {
			continue
		}
		if err = exchange(nc.c, nc.r, args, w); err != nil {
			return fmt.Errorf("%s: %w", nc.id.Name, err)
		}
		return nil
	}
	return errors.New("no drover daemon answered on tailscale")
}
