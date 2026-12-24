package drover

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/compose-spec/compose-go/v2/types"
	"github.com/docker/compose/v5/pkg/api"
)

func TestSecretsChanged(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "secrets.sops.yaml")
	if err := os.WriteFile(file, []byte("a"), 0600); err != nil {
		t.Fatal(err)
	}
	p := &types.Project{
		WorkingDir: dir,
		Secrets:    types.Secrets{"s": {File: "secrets.sops.yaml"}},
		Services: types.Services{
			"app":   {Name: "app", Secrets: []types.ServiceSecretConfig{{Source: "s"}}},
			"plain": {Name: "plain"},
		},
	}
	label := func() string {
		t.Helper()
		d, err := secretsDigest(p, p.Services["app"])
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	if d, _ := secretsDigest(p, p.Services["plain"]); d != "" {
		t.Fatalf("plain service digest %q, want none", d)
	}
	old := label()
	if old == "" {
		t.Fatal("no digest for a service with a secret")
	}
	if err := os.WriteFile(file, []byte("b"), 0600); err != nil {
		t.Fatal(err)
	}
	now := label()
	if now == old {
		t.Fatal("digest did not follow the file contents")
	}
	for k, s := range p.Services {
		s.CustomLabels = map[string]string{}
		if k == "app" {
			s.CustomLabels[secretsLabel] = now
		}
		p.Services[k] = s
	}
	containers := []api.ContainerSummary{
		{Service: "app", Labels: map[string]string{secretsLabel: old}},
		{Service: "app", Labels: map[string]string{secretsLabel: old}},
		{Service: "plain", Labels: map[string]string{}},
		{Service: "gone", Labels: map[string]string{secretsLabel: old}},
	}
	if got := inputsChanged(p, containers); !reflect.DeepEqual(got, []string{"app"}) {
		t.Fatalf("changed = %v, want [app]", got)
	}
	containers[0].Labels[secretsLabel], containers[1].Labels[secretsLabel] = now, now
	if got := inputsChanged(p, containers); got != nil {
		t.Fatalf("changed = %v, want none", got)
	}
}
