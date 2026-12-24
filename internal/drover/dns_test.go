package drover

import (
	"context"
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"

	api "github.com/mydnshost/mydnshost-go-api"

	"g5d.dev/drover/internal"
)

type fakeDNS struct {
	domains map[string]api.AccessLevel
	records map[string][]api.ExistingRecord
	applied map[string][]string
}

func (f *fakeDNS) Domains(context.Context) (map[string]api.AccessLevel, error) { return f.domains, nil }
func (f *fakeDNS) Records(_ context.Context, d string) (*api.RecordsResponse, error) {
	return &api.RecordsResponse{Records: f.records[d]}, nil
}
func (f *fakeDNS) ModifyRecords(_ context.Context, d string, ops ...api.RecordOperation) (*api.ModifyRecordsResponse, error) {
	for _, op := range ops {
		f.applied[d] = append(f.applied[d], string(op))
	}
	return &api.ModifyRecordsResponse{}, nil
}

func rec(id int, name, typ, content string) api.ExistingRecord {
	return api.ExistingRecord{Id: id, Name: name, Type: typ, Content: content}
}

func newFakeDNS(t *testing.T) *fakeDNS {
	t.Setenv("DROVER_DNS_RRCLONE", "(A,AAAA) $%s.dns.test")
	f := &fakeDNS{
		domains: map[string]api.AccessLevel{"example.com": api.LevelOwner, "sub.example.com": api.LevelWrite, "ro.org": api.LevelRead},
		records: map[string][]api.ExistingRecord{
			"example.com": {
				rec(1, "", "RRCLONE", "(A,AAAA) $a.dns.test"),
				rec(2, "", "RRCLONE", "(NS) $ns.dns.test"),
				rec(3, "www", "RRCLONE", "(A,AAAA) $b.dns.test"),
				rec(4, "dup", "RRCLONE", "(A) $a.dns.test"),
				rec(5, "dup", "RRCLONE", "(AAAA) $a.dns.test"),
				rec(6, "mail", "A", "192.0.2.1"),
			},
		},
		applied: map[string][]string{},
	}
	newDNSClient = func(internal.Config) (internal.DNSAPI, error) { return f, nil }
	t.Cleanup(func() { newDNSClient = func(internal.Config) (internal.DNSAPI, error) { return nil, os.ErrInvalid } })
	return f
}

func vhostStack(hosts ...string) Stack {
	s := registered()
	s.Config = json.RawMessage(`{"name":"git","services":{"db":{"image":"test","labels":{"com.chameth.vhost":"` + strings.Join(hosts, " ") + `"}}}}`)
	return s
}

func TestPlanDNS(t *testing.T) {
	f := newFakeDNS(t)
	if err := pointDNS(internal.Config{}, vhostStack("example.com", "www.example.com", "dup.example.com", "new.sub.example.com"), "b", false); err != nil {
		t.Fatal(err)
	}
	want := map[string][]string{
		"example.com": {
			`{"content":"(A,AAAA) $b.dns.test","disabled":false,"id":4}`,
			`{"id":5,"delete":true}`,
			`{"content":"(A,AAAA) $b.dns.test","disabled":false,"id":1}`,
		},
		"sub.example.com": {`{"name":"new","type":"RRCLONE","content":"(A,AAAA) $b.dns.test","ttl":60}`},
	}
	for d, ops := range want {
		if !slices.Equal(f.applied[d], ops) {
			t.Fatalf("%s: %v", d, f.applied[d])
		}
	}
	for _, bad := range []string{"mail.example.com", "x.ro.org", "x.other.net"} {
		if pointDNS(internal.Config{}, vhostStack(bad), "b", false) == nil {
			t.Fatal("expected refusal for", bad)
		}
	}
	f.applied = map[string][]string{}
	if err := pointDNS(internal.Config{}, vhostStack("www.example.com"), "a", true); err != nil || len(f.applied) != 0 {
		t.Fatal("dry run modified records", err)
	}
	t.Setenv("DROVER_DNS_RRCLONE", "")
	if err := pointDNS(internal.Config{}, vhostStack("www.example.com"), "a", false); err == nil || !strings.Contains(err.Error(), "DROVER_DNS_RRCLONE") || len(f.applied) != 0 {
		t.Fatal("missing target accepted", err)
	}
}

func TestMoveRepointsDNS(t *testing.T) {
	dir := t.TempDir()
	db := database{"git": vhostStack("www.example.com")}
	r := &recorder{fail: "dns:b"}
	if cli([]string{"move", "git", "b"}, db, &store{dir: dir}, r) == nil {
		t.Fatal("expected DNS failure")
	}
	recovered, err := loadDB(dir)
	if err != nil {
		t.Fatal(err)
	}
	if m := recovered["git"].Move; m == nil || m.Phase != "dns" || recovered["git"].Owner != "b" {
		t.Fatalf("DNS phase not journaled: %+v", m)
	}
	r = &recorder{}
	if cli([]string{"stack", "git", "dns"}, recovered, &store{dir: dir}, r) == nil {
		t.Fatal("dns ran during pending move")
	}
	if err = cli([]string{"resume", "git"}, recovered, &store{dir: dir}, r); err != nil || !slices.Equal(r.calls, []string{"dns:b"}) || recovered["git"].Move != nil {
		t.Fatal(r.calls, err)
	}
	r = &recorder{}
	if err = cli([]string{"stack", "git", "dns", "--dry-run"}, recovered, &store{dir: dir}, r); err != nil || !slices.Equal(r.calls, []string{"dnscheck:b"}) {
		t.Fatal(r.calls, err)
	}
}
