package drover

import (
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/compose-spec/compose-go/v2/types"
)

const jobModel = `{"name":"git","services":{"db":{"image":"test","volumes":[{"type":"volume","source":"data","target":"/data"}]}},
	"jobs":{"clean":{"image":"test","triggers":{"schedule":[{"cron":"0 4 * * *"}]},
		"volumes":[{"type":"volume","source":"data","target":"/data"},{"type":"volume","source":"cache","target":"/cache"}]}},
	"volumes":{"data":{"name":"git_data"},"cache":{"name":"runner-cache","external":true}}}`

func TestJobExternalVolumes(t *testing.T) {
	s := registered()
	s.Config = json.RawMessage(jobModel)
	p, err := s.project()
	if err != nil {
		t.Fatal(err)
	}
	if got := slices.Sorted(maps.Keys(p.ownVolumes())); !slices.Equal(got, []string{"data"}) {
		t.Fatal(got)
	}
	for name, edit := range map[string][2]string{
		"service uses external": {`"source":"data","target":"/data"}]}}`, `"source":"cache","target":"/data"}]}}`},
		"external bad name":     {`"name":"runner-cache"`, `"name":"Runner cache"`},
		"job undeclared volume": {`"source":"cache","target":"/cache"`, `"source":"other","target":"/cache"`},
		"job bind":              {`{"type":"volume","source":"cache","target":"/cache"}`, `{"type":"bind","source":"/srv","target":"/srv"}`},
		"job without image":     {`"clean":{"image":"test",`, `"clean":{`},
		"job secret":            {`"clean":{"image":"test",`, `"clean":{"image":"test","secrets":[{"source":"x","target":"/run/sops/x.yaml"}],`},
		"job annotation":        {`"clean":{"image":"test",`, `"clean":{"image":"test","annotations":{"g5d.dev/runcage/mode":"x"},`},
	} {
		s := registered()
		s.Config = json.RawMessage(strings.Replace(jobModel, edit[0], edit[1], 1))
		if string(s.Config) == jobModel {
			t.Fatalf("%s: edit did not apply", name)
		}
		if _, err := s.project(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestWithJobResources(t *testing.T) {
	p := &types.Project{
		Name: "git",
		Services: types.Services{"db": {Name: "db", ContainerSpec: types.ContainerSpec{
			Volumes: []types.ServiceVolumeConfig{{Type: types.VolumeTypeVolume, Source: "data", Target: "/data"}},
		}}},
		Jobs: types.Jobs{"clean": {Name: "clean", ContainerSpec: types.ContainerSpec{
			Volumes: []types.ServiceVolumeConfig{
				{Type: types.VolumeTypeVolume, Source: "cache", Target: "/cache"},
				{Type: types.VolumeTypeBind, Source: "/srv", Target: "/srv"},
			},
			Networks: map[string]*types.ServiceNetworkConfig{"jobs": nil},
			Secrets:  []types.ServiceSecretConfig{{Source: "token"}},
		}}},
		Volumes:  types.Volumes{"data": {Name: "git_data"}, "cache": {Name: "runner-cache", External: true}, "unused": {Name: "git_unused"}},
		Networks: types.Networks{"jobs": {Name: "git_jobs"}, "unused": {Name: "git_unused"}},
		Secrets:  types.Secrets{"token": {File: "/t"}, "unused": {File: "/u"}},
	}
	got := withJobResources(p, p.WithoutUnnecessaryResources())
	if v := slices.Sorted(maps.Keys(got.Volumes)); !slices.Equal(v, []string{"cache", "data"}) {
		t.Fatal(v)
	}
	if n := slices.Sorted(maps.Keys(got.Networks)); !slices.Equal(n, []string{"jobs"}) {
		t.Fatal(n)
	}
	if s := slices.Sorted(maps.Keys(got.Secrets)); !slices.Equal(s, []string{"token"}) {
		t.Fatal(s)
	}
}

func TestIsJobChanged(t *testing.T) {
	changed := errors.New("job \"clean\" has changed: run `docker compose down` to remove it, then `up` again")
	if !isJobChanged(changed) || isJobChanged(nil) || isJobChanged(errors.New("job \"clean\" failed")) {
		t.Fatal("misclassified")
	}
}
