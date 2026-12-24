package drover

import (
	"context"
	"testing"

	ccli "github.com/compose-spec/compose-go/v2/cli"
	"github.com/compose-spec/compose-go/v2/types"
	"github.com/docker/compose/v5/pkg/api"
)

// upRecorder records the options of Up; other methods are not expected.
type upRecorder struct {
	api.Compose
	opts []api.UpOptions
}

func (r *upRecorder) Ps(context.Context, string, api.PsOptions) ([]api.ContainerSummary, error) {
	return nil, nil
}

func (r *upRecorder) Up(_ context.Context, _ *types.Project, o api.UpOptions) error {
	r.opts = append(r.opts, o)
	return nil
}

func TestComposeUpRemovesOrphans(t *testing.T) {
	for _, tc := range []struct {
		env  map[string]string
		want bool
	}{
		{nil, true},
		{map[string]string{"COMPOSE_IGNORE_ORPHANS": "true"}, false},
	} {
		r := &upRecorder{}
		load := func(...ccli.ProjectOptionsFn) (*types.Project, error) {
			return &types.Project{Name: "app", Environment: tc.env, Services: types.Services{"web": {Name: "web"}}}, nil
		}
		if err := composeUp(t.Context(), r, composeParams{Action: "up", Pull: "missing"}, load); err != nil {
			t.Fatal(err)
		}
		if len(r.opts) != 1 || r.opts[0].Create.RemoveOrphans != tc.want || r.opts[0].Create.IgnoreOrphans == tc.want {
			t.Errorf("%v: got %+v, want remove=%v", tc.env, r.opts, tc.want)
		}
	}
}
