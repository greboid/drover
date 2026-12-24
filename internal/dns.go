package internal

import (
	"context"
	"errors"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"

	api "github.com/mydnshost/mydnshost-go-api"
)

type DNSAPI interface {
	Domains(context.Context) (map[string]api.AccessLevel, error)
	Records(context.Context, string) (*api.RecordsResponse, error)
	ModifyRecords(context.Context, string, ...api.RecordOperation) (*api.ModifyRecordsResponse, error)
}

// DNSTarget is the RRCLONE content for a node; %s is the node name.
func DNSTarget(node string) (string, error) {
	t := os.Getenv("DROVER_DNS_RRCLONE")
	if t == "" {
		return "", errors.New("stack has vhosts; set DROVER_DNS_RRCLONE in the environment")
	}
	return fmt.Sprintf(t, node), nil
}

var rrclone = regexp.MustCompile(`^\(([^)]*)\)\s`)

func clonesAddress(content string) bool {
	m := rrclone.FindStringSubmatch(content)
	if m == nil {
		return false
	}
	for t := range strings.SplitSeq(m[1], ",") {
		if t = strings.TrimSpace(t); t == "A" || t == "AAAA" {
			return true
		}
	}
	return false
}

type DNSChange struct {
	Zone, Host string
	// From is the record content replaced or deleted.
	From   string
	Delete bool
	Op     api.RecordOperation
}

// PlanDNS reconciles each host to a single address RRCLONE with content want.
func PlanDNS(ctx context.Context, c DNSAPI, hosts []string, want string) ([]DNSChange, error) {
	domains, err := c.Domains(ctx)
	if err != nil {
		return nil, err
	}
	zones := map[string][]api.ExistingRecord{}
	var changes []DNSChange
	for _, host := range hosts {
		zone := ""
		for d := range domains {
			if (host == d || strings.HasSuffix(host, "."+d)) && len(d) > len(zone) {
				zone = d
			}
		}
		if zone == "" {
			return nil, fmt.Errorf("dns: no mydnshost domain for %s", host)
		}
		if l := domains[zone]; l != api.LevelOwner && l != api.LevelAdmin && l != api.LevelWrite {
			return nil, fmt.Errorf("dns: %s access to %s cannot edit records", l, zone)
		}
		if _, ok := zones[zone]; !ok {
			r, err := c.Records(ctx, zone)
			if err != nil {
				return nil, fmt.Errorf("dns: %s: %w", zone, err)
			}
			zones[zone] = r.Records
		}
		name := strings.TrimSuffix(strings.TrimSuffix(host, zone), ".")
		var clones []api.ExistingRecord
		for _, r := range zones[zone] {
			if r.Name != name {
				continue
			}
			switch {
			case r.Type == "A" || r.Type == "AAAA" || r.Type == "CNAME":
				return nil, fmt.Errorf("dns: %s has a %s record; replace it with an RRCLONE manually", host, r.Type)
			case r.Type == "RRCLONE" && clonesAddress(r.Content):
				clones = append(clones, r)
			}
		}
		enabled := false
		if len(clones) == 0 {
			changes = append(changes, DNSChange{zone, host, "", false, api.CreateRecord(api.Record{Name: name, Type: "RRCLONE", Content: want, TTL: 60})})
			continue
		}
		first := clones[0]
		if first.Content != want || first.Disabled != nil && *first.Disabled {
			changes = append(changes, DNSChange{zone, host, first.Content, false, api.ModifyRecord(first.Id, api.Record{Content: want, Disabled: &enabled})})
		}
		for _, r := range clones[1:] {
			changes = append(changes, DNSChange{zone, host, r.Content, true, api.DeleteRecord(r.Id)})
		}
	}
	return changes, nil
}

func NewDNSClient(user, key string) DNSAPI {
	return &api.Client{Authenticator: &api.ApiKeyAuthenticator{User: user, Key: key}}
}

// ApplyDNS sends changes, one request per zone in the order zones first appear.
func ApplyDNS(ctx context.Context, c DNSAPI, changes []DNSChange) error {
	byZone := map[string][]api.RecordOperation{}
	var order []string
	for _, ch := range changes {
		if !slices.Contains(order, ch.Zone) {
			order = append(order, ch.Zone)
		}
		byZone[ch.Zone] = append(byZone[ch.Zone], ch.Op)
	}
	for _, zone := range order {
		if _, err := c.ModifyRecords(ctx, zone, byZone[zone]...); err != nil {
			return fmt.Errorf("dns: %s: %w", zone, err)
		}
	}
	return nil
}
