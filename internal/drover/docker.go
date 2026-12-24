package drover

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	ccli "github.com/compose-spec/compose-go/v2/cli"
	"github.com/compose-spec/compose-go/v2/types"
	cerrdefs "github.com/containerd/errdefs"
	"github.com/containerd/platforms"
	"github.com/docker/cli/cli/command"
	cliflags "github.com/docker/cli/cli/flags"
	"github.com/docker/compose/v5/pkg/api"
	composesvc "github.com/docker/compose/v5/pkg/compose"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/events"
	"github.com/moby/moby/client"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/sirupsen/logrus"
)

// dockerSocket is the daemon local node operations use when DOCKER_HOST is unset.
var dockerSocket = "/var/run/docker.sock"

// unsetVariables counts Compose warnings about unset interpolation variables.
var unsetVariables atomic.Int64

type unsetHook struct{}

func (unsetHook) Levels() []logrus.Level { return []logrus.Level{logrus.WarnLevel} }
func (unsetHook) Fire(e *logrus.Entry) error {
	if strings.Contains(e.Message, "variable is not set") {
		unsetVariables.Add(1)
	}
	return nil
}

func init() {
	// Compose logs through logrus; its failures are returned as errors.
	logrus.SetOutput(io.Discard)
	logrus.AddHook(unsetHook{})
	// The Compose CLI injects its version at build time; the library does not.
	if api.ComposeVersion == "" {
		api.ComposeVersion = composeModuleVersion(debug.ReadBuildInfo())
	}
}

// composeModuleVersion returns the Compose library version as its CLI labels it.
func composeModuleVersion(info *debug.BuildInfo, ok bool) string {
	if !ok {
		return ""
	}
	for _, d := range info.Deps {
		if d.Path == "github.com/docker/compose/v5" {
			if d.Replace != nil {
				d = d.Replace
			}
			v := strings.TrimPrefix(d.Version, "v")
			v, _, _ = strings.Cut(v, "-")
			v, _, _ = strings.Cut(v, "+")
			return v
		}
	}
	return ""
}

// dockerHost returns the daemon address. Docker contexts are not consulted.
func (n nodeCtx) dockerHost() string {
	if n.docker != "" {
		return "unix://" + n.docker
	}
	return cmp.Or(os.Getenv("DOCKER_HOST"), "unix://"+dockerSocket)
}

// dockerCLI returns a Docker CLI for n's daemon that writes its output to
// out. Like the docker command, it reads registry credentials from the
// configuration in DOCKER_CONFIG.
func (n nodeCtx) dockerCLI(out io.Writer) (*command.DockerCli, error) {
	c, err := command.NewDockerCli(
		command.WithInputStream(io.NopCloser(strings.NewReader(""))),
		command.WithOutputStream(out),
		command.WithErrorStream(out),
	)
	if err != nil {
		return nil, err
	}
	opts := cliflags.NewClientOptions()
	opts.Hosts = []string{n.dockerHost()}
	if err := c.Initialize(opts); err != nil {
		return nil, err
	}
	return c, nil
}

func withDocker[T any](n nodeCtx, op string, f func(context.Context, *command.DockerCli) (T, error)) (T, error) {
	c, err := n.dockerCLI(io.Discard)
	if err != nil {
		var zero T
		return zero, fmt.Errorf("docker %s failed: %w", op, err)
	}
	defer c.Client().Close()
	v, err := f(n.ctx, c)
	if err != nil {
		return v, fmt.Errorf("docker %s failed: %w", op, err)
	}
	return v, nil
}

func shortID(id string) string {
	if len(id) > 12 {
		return id[:12]
	}
	return id
}

func listContainers(n nodeCtx, filters client.Filters, field func(container.Summary) string) ([]string, error) {
	return withDocker(n, "ps", func(ctx context.Context, d *command.DockerCli) ([]string, error) {
		r, err := d.Client().ContainerList(ctx, client.ContainerListOptions{All: true, Filters: filters})
		if err != nil {
			return nil, err
		}
		var out []string
		for _, c := range r.Items {
			if v := field(c); v != "" {
				out = append(out, v)
			}
		}
		return out, nil
	})
}

func containerID(c container.Summary) string { return shortID(c.ID) }

func opProjects(n nodeCtx, _ none) ([]string, error) {
	return listContainers(n, make(client.Filters).Add("label", api.ProjectLabel), func(c container.Summary) string {
		return c.Labels[api.ProjectLabel]
	})
}

func opProjectContainers(n nodeCtx, p nameParams) ([]string, error) {
	return listContainers(n, make(client.Filters).Add("label", api.ProjectLabel+"="+p.Name), containerID)
}

func opVolumeUsers(n nodeCtx, p nameParams) ([]string, error) {
	return listContainers(n, make(client.Filters).Add("volume", p.Name), containerID)
}

// containerFields render inspect results in the format of the docker inspect
// templates earlier builds used, which coordinators parse.
var containerFields = map[string]func(container.InspectResponse) (string, error){
	"service": func(c container.InspectResponse) (string, error) { return serviceLabel(c), nil },
	"image":   func(c container.InspectResponse) (string, error) { return c.Image, nil },
	"mounts": func(c container.InspectResponse) (string, error) {
		b, err := json.Marshal(c.Mounts)
		return string(b), err
	},
	"state": func(c container.InspectResponse) (string, error) {
		var s container.State
		if c.State != nil {
			s = *c.State
		}
		return fmt.Sprintf("%t %t %d|%s|%s", s.Running, s.OOMKilled, s.ExitCode, serviceLabel(c), s.FinishedAt), nil
	},
}

func serviceLabel(c container.InspectResponse) string {
	if c.Config == nil {
		return ""
	}
	return c.Config.Labels[api.ServiceLabel]
}

type containerParams struct{ ID, Field string }

func opContainerInspect(n nodeCtx, p containerParams) (string, error) {
	field, ok := containerFields[p.Field]
	if !ok {
		return "", fmt.Errorf("unknown container field %q", p.Field)
	}
	return withDocker(n, "inspect", func(ctx context.Context, d *command.DockerCli) (string, error) {
		r, err := d.Client().ContainerInspect(ctx, p.ID, client.ContainerInspectOptions{})
		if err != nil {
			return "", err
		}
		return field(r.Container)
	})
}

type imageID struct {
	ID      string
	Missing bool
}

func opImageID(n nodeCtx, p imageParams) (imageID, error) {
	return withDocker(n, "image inspect", func(ctx context.Context, d *command.DockerCli) (imageID, error) {
		r, err := d.Client().ImageInspect(ctx, p.Image)
		if cerrdefs.IsNotFound(err) {
			return imageID{Missing: true}, nil
		}
		return imageID{ID: r.ID}, err
	})
}

func opImageDigests(n nodeCtx, p imageParams) ([]string, error) {
	return withDocker(n, "image inspect", func(ctx context.Context, d *command.DockerCli) ([]string, error) {
		r, err := d.Client().ImageInspect(ctx, p.Image)
		return r.RepoDigests, err
	})
}

func opImageVolumes(n nodeCtx, p imageParams) (map[string]json.RawMessage, error) {
	return withDocker(n, "image inspect", func(ctx context.Context, d *command.DockerCli) (map[string]json.RawMessage, error) {
		r, err := d.Client().ImageInspect(ctx, p.Image)
		if err != nil || r.Config == nil || r.Config.Volumes == nil {
			return nil, err
		}
		vols := make(map[string]json.RawMessage, len(r.Config.Volumes))
		for k := range r.Config.Volumes {
			vols[k] = json.RawMessage("{}")
		}
		return vols, nil
	})
}

type pullParams struct{ Ref, Platform string }

func opImagePull(n nodeCtx, p pullParams) (none, error) {
	return withDocker(n, "image pull", func(ctx context.Context, d *command.DockerCli) (none, error) {
		auth, err := command.RetrieveAuthTokenFromImage(d.ConfigFile(), p.Ref)
		if err != nil {
			return none{}, err
		}
		opts := client.ImagePullOptions{RegistryAuth: auth}
		if p.Platform != "" {
			platform, err := platforms.Parse(p.Platform)
			if err != nil {
				return none{}, err
			}
			opts.Platforms = []ocispec.Platform{platform}
		}
		r, err := d.Client().ImagePull(ctx, p.Ref, opts)
		if err != nil {
			return none{}, err
		}
		return none{}, r.Wait(ctx)
	})
}

type tagParams struct{ Source, Target string }

func opImageTag(n nodeCtx, p tagParams) (none, error) {
	return withDocker(n, "image tag", func(ctx context.Context, d *command.DockerCli) (none, error) {
		_, err := d.Client().ImageTag(ctx, client.ImageTagOptions{Source: p.Source, Target: p.Target})
		return none{}, err
	})
}

func opNetworkInspect(n nodeCtx, p nameParams) (none, error) {
	return withDocker(n, "network inspect", func(ctx context.Context, d *command.DockerCli) (none, error) {
		_, err := d.Client().NetworkInspect(ctx, p.Name, client.NetworkInspectOptions{})
		return none{}, err
	})
}

func opVolumeInspect(n nodeCtx, p nameParams) ([]volumeInfo, error) {
	return withDocker(n, "volume inspect", func(ctx context.Context, d *command.DockerCli) ([]volumeInfo, error) {
		r, err := d.Client().VolumeInspect(ctx, p.Name, client.VolumeInspectOptions{})
		if err != nil {
			return nil, err
		}
		v := r.Volume
		return []volumeInfo{{Name: v.Name, Driver: v.Driver, Mountpoint: v.Mountpoint, Options: v.Options, Labels: v.Labels}}, nil
	})
}

func opVolumeList(n nodeCtx, _ none) ([]string, error) {
	return withDocker(n, "volume ls", func(ctx context.Context, d *command.DockerCli) ([]string, error) {
		r, err := d.Client().VolumeList(ctx, client.VolumeListOptions{})
		if err != nil {
			return nil, err
		}
		names := make([]string, 0, len(r.Items))
		for _, v := range r.Items {
			names = append(names, v.Name)
		}
		return names, nil
	})
}

type volumeCreateParams struct {
	Name, Transaction string
	Labels            map[string]string
}

func opVolumeCreate(n nodeCtx, p volumeCreateParams) (none, error) {
	return withDocker(n, "volume create", func(ctx context.Context, d *command.DockerCli) (none, error) {
		_, err := d.Client().VolumeCreate(ctx, client.VolumeCreateOptions{Name: p.Name, Driver: "local", Labels: createVolumeLabels(p.Labels, p.Transaction)})
		return none{}, err
	})
}

type volumeRemoveParams struct{ Name, Transaction string }

// opVolumeRemove removes a volume created by the move Transaction; a missing volume is not an error.
func opVolumeRemove(n nodeCtx, p volumeRemoveParams) (none, error) {
	return withDocker(n, "volume rm", func(ctx context.Context, d *command.DockerCli) (none, error) {
		r, err := d.Client().VolumeInspect(ctx, p.Name, client.VolumeInspectOptions{})
		if cerrdefs.IsNotFound(err) {
			return none{}, nil
		}
		if err != nil {
			return none{}, err
		}
		if p.Transaction == "" || r.Volume.Labels[transactionLabel] != p.Transaction {
			return none{}, fmt.Errorf("volume %s was not created by move %s", p.Name, p.Transaction)
		}
		_, err = d.Client().VolumeRemove(ctx, p.Name, client.VolumeRemoveOptions{})
		return none{}, err
	})
}

// opVolumeFree returns the KiB available to new volumes.
func opVolumeFree(n nodeCtx, _ none) (int64, error) {
	root, err := withDocker(n, "info", func(ctx context.Context, d *command.DockerCli) (string, error) {
		r, err := d.Client().Info(ctx, client.InfoOptions{})
		return r.Info.DockerRootDir, err
	})
	if err != nil {
		return 0, err
	}
	var st syscall.Statfs_t
	if err := syscall.Statfs(root+"/volumes", &st); err != nil {
		return 0, err
	}
	return int64(st.Bavail) * st.Frsize / 1024, nil
}

func opDockerRuntimes(n nodeCtx, _ none) ([]string, error) {
	return withDocker(n, "info", func(ctx context.Context, d *command.DockerCli) ([]string, error) {
		r, err := d.Client().Info(ctx, client.InfoOptions{})
		return slices.Sorted(maps.Keys(r.Info.Runtimes)), err
	})
}

func opComposeVersion(n nodeCtx, _ none) (string, error) {
	if api.ComposeVersion == "" {
		return "", errors.New("unknown Compose library version")
	}
	return api.ComposeVersion, nil
}

// newComposeService returns a Compose service that answers every prompt with its default.
func newComposeService(d command.Cli) (api.Compose, error) {
	return composesvc.NewComposeService(d, composesvc.WithPrompt(defaultPrompt))
}

func defaultPrompt(_ string, def bool) (bool, error) { return def, nil }

// composeRun runs a Compose action in process. Tests replace it.
var composeRun = runComposeLibrary

// runComposeLibrary does what `docker compose -f <file> <action>` does from
// the file's directory. Stop and down find the containers by project name, so
// a stack whose file is gone can still be taken down.
func runComposeLibrary(n nodeCtx, p composeParams) error {
	_, err := withDocker(n, "compose "+p.Action, func(ctx context.Context, d *command.DockerCli) (none, error) {
		svc, err := newComposeService(d)
		if err != nil {
			return none{}, err
		}
		load := func(fns ...ccli.ProjectOptionsFn) (*types.Project, error) {
			return loadDeployed(ctx, n, p.Project, p.File, p.Files, fns...)
		}
		switch p.Action {
		case "config":
			project, err := load(ccli.WithInterpolation(true), ccli.WithResolvedPaths(true), ccli.WithNormalization(true), ccli.WithConsistency(true), ccli.WithDiscardEnvFile)
			if err == nil {
				project, err = project.WithServicesEnvironmentResolved(true)
			}
			if err == nil {
				err = project.CheckContainerNameUnicity()
			}
			return none{}, err
		case "up":
			up := func(fns ...ccli.ProjectOptionsFn) (*types.Project, error) {
				project, err := load(fns...)
				if err == nil {
					err = ensureNetworks(n, projectDroverNetworks(project))
				}
				return project, err
			}
			return none{}, composeUp(ctx, svc, p, up)
		case "start":
			return none{}, svc.Start(ctx, p.Project, api.StartOptions{AttachTo: p.Services})
		case "stop":
			// No timeout, so each container gets its stop_grace_period.
			return none{}, svc.Stop(ctx, p.Project, api.StopOptions{Services: p.Services})
		case "restart":
			return none{}, svc.Restart(ctx, p.Project, api.RestartOptions{Services: p.Services})
		case "down":
			return none{}, svc.Down(ctx, p.Project, api.DownOptions{RemoveOrphans: true})
		}
		return none{}, fmt.Errorf("unknown compose action %q", p.Action)
	})
	return err
}

// jobRun runs a job in process. Tests replace it.
var jobRun = runJobLibrary

const jobOutputLimit = 64 << 10

type tailBuffer struct {
	mu    sync.Mutex
	limit int
	buf   []byte
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, p...)
	if over := len(t.buf) - t.limit; over > 0 {
		t.buf = slices.Clone(t.buf[over:])
	}
	return len(p), nil
}

func (t *tailBuffer) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return string(t.buf)
}

// runJobLibrary does what `docker compose -f <file> run --no-recreate <job>`
// does for a job: it starts the job's stopped dependencies without recreating
// any, then runs the job through the engine's jobs API.
func runJobLibrary(n nodeCtx, p jobParams) jobResult {
	out := &tailBuffer{limit: jobOutputLimit}
	code, err := func() (int, error) {
		c, err := n.dockerCLI(out)
		if err != nil {
			return 0, err
		}
		defer c.Client().Close()
		svc, err := newComposeService(c)
		if err != nil {
			return 0, err
		}
		project, err := loadDeployed(n.ctx, n, p.Project, p.File, nil, ccli.WithoutEnvironmentResolution)
		if err != nil {
			return 0, err
		}
		if project, err = jobProject(project, p.Job); err != nil {
			return 0, err
		}
		return svc.RunJob(n.ctx, project, p.Job, api.RunOptions{
			Project:              project,
			Service:              p.Job,
			QuietPull:            true,
			Recreate:             api.RecreateNever,
			RecreateDependencies: api.RecreateNever,
		})
	}()
	r := jobResult{ExitCode: code, Output: out.String()}
	if err != nil {
		r.Error = err.Error()
		if code == 0 {
			r.ExitCode = 1
		}
	}
	return r
}

// jobProject narrows project to job and the services it depends on, with job
// and the jobs it depends on as services, as `docker compose run` does.
func jobProject(project *types.Project, job string) (*types.Project, error) {
	jobs := project.AllJobs()
	if _, ok := jobs[job]; !ok {
		return nil, fmt.Errorf("no such job: %s", job)
	}
	project, err := project.WithSelectedJob(job)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	var add func(string) error
	add = func(name string) error {
		if seen[name] {
			return nil
		}
		seen[name] = true
		j := jobs[name]
		if composesvc.ManualTriggerDisabled(j) {
			return composesvc.ManualTriggerDisabledErr(name)
		}
		for dep := range j.DependsOn {
			if _, ok := jobs[dep]; ok {
				if err := add(dep); err != nil {
					return err
				}
			}
		}
		project.Services[name] = composesvc.JobAsService(project, name, j)
		return nil
	}
	if err = add(job); err != nil {
		return nil, err
	}
	return project.WithServicesEnvironmentResolved(true)
}

// composeUp follows `up -d --wait --wait-timeout <Wait> --no-build --pull <Pull> --remove-orphans`.
func composeUp(ctx context.Context, svc api.Compose, p composeParams, load func(...ccli.ProjectOptionsFn) (*types.Project, error)) error {
	project, err := loadUp(load)
	if err != nil {
		return err
	}
	if len(project.Services) == 0 && !slices.ContainsFunc(slices.Collect(maps.Values(project.Jobs)), composesvc.HasSchedule) {
		return errors.New("no service selected")
	}
	for name, s := range project.Services {
		s.PullPolicy = p.Pull
		project.Services[name] = s
	}
	// A move prepares only service images on the destination.
	jobPull := p.Pull
	if jobPull == "never" {
		jobPull = "missing"
	}
	for name, j := range project.Jobs {
		j.PullPolicy = jobPull
		project.Jobs[name] = j
	}
	containers, err := svc.Ps(ctx, project.Name, api.PsOptions{All: true})
	if err != nil {
		return err
	}
	opts := api.UpOptions{
		Create: createOptions(project, inputsChanged(project, containers)),
		Start: api.StartOptions{
			Project:     project,
			OnExit:      api.CascadeIgnore,
			Wait:        true,
			WaitTimeout: time.Duration(p.Wait) * time.Second,
		},
	}
	err = svc.Up(ctx, project, opts)
	if !isJobChanged(err) || len(project.Jobs) == 0 {
		return err
	}
	// The engine keeps a job's spec immutable: replace the project's jobs.
	if err = svc.Down(ctx, project.Name, api.DownOptions{Project: &types.Project{Name: project.Name, Jobs: project.Jobs}}); err != nil {
		return err
	}
	return svc.Up(ctx, project, opts)
}

// isJobChanged reports whether err is Compose refusing a job registered with
// a different spec. Compose returns it unwrapped, so only its text tells.
func isJobChanged(err error) bool {
	return err != nil && strings.Contains(err.Error(), "has changed: run `docker compose down` to remove it")
}

// loadStack loads file as adze does: from the file's directory with that
// directory's .env, and without the process environment. COMPOSE_FILE has no
// effect, as the file is named.
func loadStack(ctx context.Context, file string, fns ...ccli.ProjectOptionsFn) (*types.Project, error) {
	opts, err := ccli.NewProjectOptions([]string{file}, append(fns,
		ccli.WithWorkingDirectory(filepath.Dir(file)),
		ccli.WithEnvFiles(),
		ccli.WithDotEnv,
		ccli.WithConfigFileEnv,
		ccli.WithDefaultConfigPath,
	)...)
	if err != nil {
		return nil, err
	}
	return opts.LoadProject(ctx)
}

// loadDeployed loads a stack's file for Compose to run, with the labels the
// Compose CLI adds.
func loadDeployed(ctx context.Context, n nodeCtx, name, file string, files []BoundFile, fns ...ccli.ProjectOptionsFn) (*types.Project, error) {
	project, err := loadStack(ctx, file, append([]ccli.ProjectOptionsFn{ccli.WithEnv(n.env)}, fns...)...)
	if err != nil {
		return nil, err
	}
	if project.Name != name {
		return nil, fmt.Errorf("%s names project %s, not %s", file, project.Name, name)
	}
	for k, s := range project.Services {
		s.CustomLabels = map[string]string{
			api.ProjectLabel:     project.Name,
			api.ServiceLabel:     k,
			api.VersionLabel:     api.ComposeVersion,
			api.WorkingDirLabel:  project.WorkingDir,
			api.ConfigFilesLabel: strings.Join(project.ComposeFiles, ","),
			api.OneoffLabel:      "False",
		}
		digest, err := secretsDigest(project, s)
		if err != nil {
			return nil, fmt.Errorf("service %s: %w", k, err)
		}
		if digest != "" {
			s.CustomLabels[secretsLabel] = digest
		}
		if digest = filesDigest(files, s); digest != "" {
			s.CustomLabels[filesLabel] = digest
		}
		project.Services[k] = s
	}
	prepareNetworks(project)
	return withJobResources(project, project.WithoutUnnecessaryResources()), nil
}

// withJobResources adds to trimmed the networks, volumes and secrets of p that
// p's jobs use, as WithoutUnnecessaryResources keeps only those of services.
// A volume left out would reach the engine by its key, not its name.
func withJobResources(p, trimmed *types.Project) *types.Project {
	for _, job := range p.Jobs {
		for k := range job.Networks {
			if n, ok := p.Networks[k]; ok {
				trimmed.Networks[k] = n
			}
		}
		for _, m := range job.Volumes {
			if v, ok := p.Volumes[m.Source]; ok && m.Type == types.VolumeTypeVolume {
				trimmed.Volumes[m.Source] = v
			}
		}
		for _, sec := range job.Secrets {
			if v, ok := p.Secrets[sec.Source]; ok {
				trimmed.Secrets[sec.Source] = v
			}
		}
	}
	return trimmed
}

// secretsLabel records the secret files a container started with. Custom
// labels are outside Compose's config hash, so plain `docker compose up`
// does not see it as a change.
const secretsLabel = "drover.secrets"

// secretsDigest hashes the file secrets service s mounts, or "" for none.
func secretsDigest(p *types.Project, s types.ServiceConfig) (string, error) {
	h := sha256.New()
	n := 0
	for _, sec := range s.Secrets {
		file := p.Secrets[sec.Source].File
		if file == "" {
			continue
		}
		if !filepath.IsAbs(file) {
			file = filepath.Join(p.WorkingDir, file)
		}
		raw, err := os.ReadFile(file)
		if err != nil {
			return "", err
		}
		fmt.Fprintf(h, "%s %d\n", sec.Source, len(raw))
		h.Write(raw)
		n++
	}
	if n == 0 {
		return "", nil
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// inputsChanged returns the services with a container whose secret or bound
// files differ from the project's.
func inputsChanged(p *types.Project, containers []api.ContainerSummary) []string {
	var out []string
	for _, c := range containers {
		s, ok := p.Services[c.Service]
		differs := func(label string) bool { return c.Labels[label] != s.CustomLabels[label] }
		if ok && (differs(secretsLabel) || differs(filesLabel)) && !slices.Contains(out, c.Service) {
			out = append(out, c.Service)
		}
	}
	slices.Sort(out)
	return out
}

// Serialize registrations so each registration gets its own interpolation warnings.
var importMu sync.Mutex

// composeConfig returns the model of file with every profile, as
// `docker compose --profile '*' -f file config --format json` prints it,
// loaded as loadStack does.
func composeConfig(file string) ([]byte, error) {
	importMu.Lock()
	defer importMu.Unlock()
	before := unsetVariables.Load()
	project, err := loadStack(context.Background(), file,
		ccli.WithInterpolation(true),
		ccli.WithResolvedPaths(true),
		ccli.WithNormalization(true),
		ccli.WithConsistency(true),
		ccli.WithDefaultProfiles("*"),
		ccli.WithDiscardEnvFile,
	)
	var b []byte
	if err == nil {
		project, err = project.WithServicesEnvironmentResolved(true)
	}
	if err == nil {
		err = project.CheckContainerNameUnicity()
	}
	if err == nil {
		b, err = project.MarshalJSON()
		b = []byte(strings.ReplaceAll(string(b), "$", "$$"))
	}
	if err == nil && unsetVariables.Load() != before {
		err = errUnsetVariable
	}
	return b, err
}

var errUnsetVariable = errors.New("unset Compose interpolation variable; set it in the .env beside the Compose file")

type containerStatus struct {
	Project, Service, ID, Image, State, Health, Status string
	// ImageID is empty from nodes whose build does not report it.
	ImageID  string `json:",omitempty"`
	ExitCode int
	Oneoff   bool

	// Restarts and OOMKilled are only set by containerDetails.
	Restarts  int  `json:"-"`
	OOMKilled bool `json:"-"`
}

var exitCode = regexp.MustCompile(`^Exited \((-?\d+)\)`)

// healthOf returns the container's health, or "" without a healthcheck.
func healthOf(c container.Summary) string {
	if c.Health != nil && c.Health.Status != container.NoHealthcheck {
		return string(c.Health.Status)
	}
	switch {
	case strings.Contains(c.Status, "(healthy)"):
		return string(container.Healthy)
	case strings.Contains(c.Status, "(unhealthy)"):
		return string(container.Unhealthy)
	case strings.Contains(c.Status, "(health: starting)"):
		return string(container.Starting)
	}
	return ""
}

func opProjectsStatus(n nodeCtx, _ none) ([]containerStatus, error) {
	return withDocker(n, "ps", func(ctx context.Context, d *command.DockerCli) ([]containerStatus, error) {
		r, err := d.Client().ContainerList(ctx, client.ContainerListOptions{All: true, Filters: make(client.Filters).Add("label", api.ProjectLabel)})
		if err != nil {
			return nil, err
		}
		out := make([]containerStatus, 0, len(r.Items))
		for _, c := range r.Items {
			cs := containerStatus{
				Project: c.Labels[api.ProjectLabel],
				Service: c.Labels[api.ServiceLabel],
				ID:      shortID(c.ID),
				Image:   c.Image,
				ImageID: c.ImageID,
				State:   string(c.State),
				Health:  healthOf(c),
				Status:  c.Status,
				Oneoff:  c.Labels[api.OneoffLabel] == "True",
			}
			if m := exitCode.FindStringSubmatch(c.Status); m != nil {
				cs.ExitCode, _ = strconv.Atoi(m[1])
			}
			out = append(out, cs)
		}
		return out, nil
	})
}

// containerDetails is opProjectsStatus with what only an inspect tells. A
// container removed meanwhile is left out.
func containerDetails(n nodeCtx) ([]containerStatus, error) {
	cs, err := opProjectsStatus(n, none{})
	if err != nil {
		return nil, err
	}
	return withDocker(n, "inspect", func(ctx context.Context, d *command.DockerCli) ([]containerStatus, error) {
		out := cs[:0]
		for _, c := range cs {
			r, err := d.Client().ContainerInspect(ctx, c.ID, client.ContainerInspectOptions{})
			if cerrdefs.IsNotFound(err) {
				continue
			}
			if err != nil {
				return nil, err
			}
			c.Restarts = r.Container.RestartCount
			c.OOMKilled = r.Container.State != nil && r.Container.State.OOMKilled
			out = append(out, c)
		}
		return out, nil
	})
}

type oomEvent struct {
	project, service string
	at               time.Time
}

// oomLog collects the engine's out-of-memory events, as a container's
// OOMKilled is cleared when Docker restarts it.
type oomLog struct {
	mu     sync.Mutex
	events []oomEvent
}

func (l *oomLog) take() []oomEvent {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := l.events
	l.events = nil
	return out
}

// watch follows the events until n's context ends, reconnecting where it left off.
func (l *oomLog) watch(n nodeCtx) {
	since := time.Now()
	for n.ctx.Err() == nil {
		_, err := withDocker(n, "events", func(ctx context.Context, d *command.DockerCli) (none, error) {
			r := d.Client().Events(ctx, client.EventsListOptions{
				Since: fmt.Sprintf("%d.%09d", since.Unix(), since.Nanosecond()),
				Filters: make(client.Filters).Add("type", string(events.ContainerEventType)).
					Add("event", string(events.ActionOOM)).Add("label", api.ProjectLabel),
			})
			for {
				select {
				case err := <-r.Err:
					return none{}, err
				case m := <-r.Messages:
					at := time.Unix(0, m.TimeNano)
					since = at.Add(1)
					if m.Actor.Attributes[api.OneoffLabel] == "True" {
						continue
					}
					l.mu.Lock()
					l.events = append(l.events, oomEvent{m.Actor.Attributes[api.ProjectLabel], m.Actor.Attributes[api.ServiceLabel], at})
					l.mu.Unlock()
				}
			}
		})
		if n.ctx.Err() == nil {
			slog.Debug("container events", "err", err)
		}
		select {
		case <-n.ctx.Done():
		case <-time.After(10 * time.Second):
		}
	}
}
