package drover

import (
	"slices"
	"testing"
)

func TestVhosts(t *testing.T) {
	s := Stack{Config: []byte(`{"name":"web","services":{
		"a":{"labels":{"com.chameth.vhost":"b.example  a.example"}},
		"b":{"labels":{"com.chameth.vhost":"a.example","other":"x.example"}},
		"c":{}}}`)}
	if h := s.vhosts(); !slices.Equal(h, []string{"a.example", "b.example"}) {
		t.Fatal(h)
	}
	t.Setenv("DROVER_VHOST_LABEL", "other")
	if h := s.vhosts(); !slices.Equal(h, []string{"x.example"}) {
		t.Fatal(h)
	}
}

func TestProjectJobsOnly(t *testing.T) {
	for _, tc := range []struct {
		jobs string
		ok   bool
	}{
		{`{"prune":{"image":"tool","triggers":{"schedule":[{"cron":"0 3 * * *"}]}}}`, true},
		{`{"prune":{"image":"tool"}}`, false},
		{`{}`, false},
	} {
		s := Stack{Config: []byte(`{"name":"cleanup","services":{},"jobs":` + tc.jobs + `}`)}
		if _, err := s.project(); (err == nil) != tc.ok {
			t.Errorf("%s: got %v, want ok=%v", tc.jobs, err, tc.ok)
		}
	}
}
