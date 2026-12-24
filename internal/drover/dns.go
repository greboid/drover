package drover

import (
	"context"
	"errors"
	"strconv"
	"time"

	"g5d.dev/drover/internal"
)

var newDNSClient = func(cfg internal.Config) (internal.DNSAPI, error) {
	c, err := credentials(cfg, stateDir(), "MYDNSHOST_API_USER", "MYDNSHOST_API_KEY")
	if err != nil {
		return nil, err
	}
	user, key := c["MYDNSHOST_API_USER"], c["MYDNSHOST_API_KEY"]
	if user == "" || key == "" {
		return nil, errors.New("stack has vhosts; set MYDNSHOST_API_USER and MYDNSHOST_API_KEY in the environment or the credentials file")
	}
	return internal.NewDNSClient(user, key), nil
}

func pointDNS(cfg internal.Config, s Stack, node string, dryRun bool) error {
	hosts := s.vhosts()
	if len(hosts) == 0 {
		return nil
	}
	want, err := internal.DNSTarget(node)
	if err != nil {
		return err
	}
	c, err := newDNSClient(cfg)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	changes, err := internal.PlanDNS(ctx, c, hosts, want)
	if err != nil {
		return err
	}
	for _, ch := range changes {
		if ch.Delete {
			step(output, "dns "+ch.Host, badSpan("delete"), " "+strconv.Quote(ch.From))
		} else {
			step(output, "dns "+ch.Host, strconv.Quote(ch.From)+" -> ", goodSpan(strconv.Quote(want)))
		}
	}
	if dryRun {
		return nil
	}
	return internal.ApplyDNS(ctx, c, changes)
}
