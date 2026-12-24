package drover

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	ccli "github.com/compose-spec/compose-go/v2/cli"
	"github.com/compose-spec/compose-go/v2/types"
	"github.com/docker/cli/cli/command"
	"github.com/docker/compose/v5/pkg/api"
	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
)

const (
	// pgUpgradeLabel marks the temporary server of an upgrade and names the
	// volume it fills.
	pgUpgradeLabel = "drover.postgres-upgrade"
	// pgUpgradeSuffix names the temporary server's own Compose project.
	pgUpgradeSuffix = "-pgupgrade"
	// pgStopTimeout covers the checkpoint of a shutdown after a large restore.
	pgStopTimeout = 10 * time.Minute
	// pgCleanupTimeout bounds removing the temporary server.
	pgCleanupTimeout = 2 * time.Minute
)

type postgresParams struct {
	Project, File, Hash string
	Files               []BoundFile `json:",omitempty"`
	Service, Image      string
	// User is the superuser; empty means the service's POSTGRES_USER.
	User string `json:",omitempty"`
	// Key is the Compose key of the new volume, as opPostgresCheck chose it.
	Key string `json:",omitempty"`
	// Wait is how many seconds the new server may take to accept connections.
	Wait int `json:",omitempty"`
	// Rehearse copies from a server in use and deletes the copy.
	Rehearse bool `json:",omitempty"`
}

type postgresInfo struct {
	// Old and New are major versions.
	Old, New int
	// Key and NewKey are Compose volume keys.
	Key, NewKey string
	SizeKB      int64
	Databases   []string
}

type postgresCopied struct {
	Databases, Tables int
	Rows              int64
	Warnings          []string `json:",omitempty"`
}

var imageRef = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._/:@-]*$`)

type pgServer struct {
	d    *command.DockerCli
	id   string
	user string
	// host is empty for the image's default.
	host string
}

func (s pgServer) command(name string, args ...string) []string {
	cmd := []string{name, "--no-password", "-U", s.user}
	if s.host != "" {
		cmd = append(cmd, "-h", s.host)
	}
	return append(cmd, args...)
}

// script runs SQL in a database and returns its rows, with columns separated by |.
func (s pgServer) script(ctx context.Context, database, sql string) ([]string, error) {
	var out bytes.Buffer
	cmd := s.command("psql", "-XAtq", "-v", "ON_ERROR_STOP=1", "-d", database)
	if err := execStream(ctx, s.d, s.id, cmd, strings.NewReader(sql), &out); err != nil {
		return nil, err
	}
	var rows []string
	for line := range strings.Lines(out.String()) {
		if line = strings.TrimRight(line, "\r\n"); line != "" {
			rows = append(rows, line)
		}
	}
	return rows, nil
}

func (s pgServer) value(ctx context.Context, sql string) (string, error) {
	rows, err := s.script(ctx, "postgres", sql)
	if err != nil {
		return "", err
	}
	if len(rows) != 1 {
		return "", fmt.Errorf("expected one row, got %d, from %s", len(rows), sql)
	}
	return rows[0], nil
}

func (s pgServer) databases(ctx context.Context) ([]string, error) {
	return s.script(ctx, "postgres", "SELECT datname FROM pg_database WHERE datallowconn AND NOT datistemplate ORDER BY datname COLLATE \"C\";\n")
}

// execStream runs cmd in a container with stdin, which may be nil, and writes
// its output to out. A failure carries the end of what cmd wrote to stderr.
func execStream(ctx context.Context, d *command.DockerCli, id string, cmd []string, stdin io.Reader, out io.Writer) error {
	created, err := d.Client().ExecCreate(ctx, id, client.ExecCreateOptions{Cmd: cmd, AttachStdin: stdin != nil, AttachStdout: true, AttachStderr: true})
	if err != nil {
		return err
	}
	att, err := d.Client().ExecAttach(ctx, created.ID, client.ExecAttachOptions{})
	if err != nil {
		return err
	}
	stop := context.AfterFunc(ctx, att.Close)
	defer stop()
	defer att.Close()
	sent := make(chan error, 1)
	if stdin == nil {
		sent <- nil
	} else {
		go func() {
			_, err := io.Copy(att.Conn, stdin)
			// An incomplete script must not be committed as if it were whole.
			if err == nil {
				err = att.CloseWrite()
			} else {
				att.Close()
			}
			sent <- err
		}()
	}
	stderr := &tailBuffer{limit: 4 << 10}
	_, err = stdcopy.StdCopy(out, stderr, att.Reader)
	att.Close()
	if c, ok := stdin.(io.Closer); ok {
		c.Close()
	}
	inputErr := <-sent
	if ctx.Err() != nil {
		return ctx.Err()
	}
	// The exit code tells more than a failed write to a command that has ended.
	inspect, ierr := d.Client().ExecInspect(ctx, created.ID, client.ExecInspectOptions{})
	if ierr != nil {
		return errors.Join(err, ierr)
	}
	if !inspect.Running && inspect.ExitCode != 0 {
		return fmt.Errorf("%s exited with code %d: %s", cmd[0], inspect.ExitCode, strings.TrimSpace(stderr.String()))
	}
	if err = errors.Join(err, inputErr); err == nil && inspect.Running {
		err = errors.New("still running after its output ended")
	}
	if err != nil {
		return fmt.Errorf("%s: %w", cmd[0], err)
	}
	return nil
}

// withoutRole drops the statement creating role, a quoted name, from a
// pg_dumpall script: initdb has already created it in the new server. Roles
// come before any data, so nothing after the first \connect is looked at.
func withoutRole(r io.Reader, role string) io.Reader {
	in := bufio.NewReader(r)
	var head bytes.Buffer
	for {
		line, err := in.ReadString('\n')
		if strings.TrimRight(line, "\r\n") == "CREATE ROLE "+role+";" {
			break
		}
		head.WriteString(line)
		if err != nil || strings.HasPrefix(line, `\connect `) {
			break
		}
	}
	return io.MultiReader(&head, in)
}

// pgCopy loads everything in from into to, which must hold only what initdb
// and the image's entrypoint created.
func pgCopy(ctx context.Context, from, to pgServer) error {
	role, err := from.value(ctx, "SELECT quote_ident(current_user);\n")
	if err != nil {
		return err
	}
	// pg_dumpall creates the databases itself, with their locales.
	if _, err = to.script(ctx, "postgres", "SELECT format('DROP DATABASE %I', datname) FROM pg_database WHERE NOT datistemplate AND datname <> 'postgres' \\gexec\n"); err != nil {
		return err
	}
	pr, pw := io.Pipe()
	dumped := make(chan error, 1)
	go func() {
		err := execStream(ctx, from.d, from.id, from.command("pg_dumpall"), nil, pw)
		pw.CloseWithError(err)
		dumped <- err
	}()
	restore := to.command("psql", "-Xq", "-v", "ON_ERROR_STOP=1", "-d", "postgres")
	err = execStream(ctx, to.d, to.id, restore, withoutRole(pr, role), io.Discard)
	pr.Close()
	dumpErr := <-dumped
	if dumpErr != nil && !errors.Is(dumpErr, io.ErrClosedPipe) {
		return fmt.Errorf("dump: %w", dumpErr)
	}
	if err != nil {
		return fmt.Errorf("restore: %w", err)
	}
	return dumpErr
}

// pgTables lists the row count of every table, which \gexec runs, then the
// position of every sequence. The contents of extensions' tables are not dumped.
const pgTables = `SELECT format('SELECT %L, count(*) FROM ONLY %I.%I', 'table ' || format('%I.%I', n.nspname, c.relname), n.nspname, c.relname)
FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
WHERE c.relkind = 'r' AND c.relpersistence <> 't' AND n.nspname !~ '^pg_' AND n.nspname <> 'information_schema'
AND NOT EXISTS (SELECT 1 FROM pg_depend d WHERE d.classid = 'pg_class'::regclass AND d.objid = c.oid AND d.deptype = 'e')
ORDER BY n.nspname COLLATE "C", c.relname COLLATE "C" \gexec
SELECT 'sequence ' || format('%I.%I', s.schemaname, s.sequencename), coalesce(s.last_value::text, 'unused')
FROM pg_sequences s JOIN pg_namespace n ON n.nspname = s.schemaname JOIN pg_class c ON c.relnamespace = n.oid AND c.relname = s.sequencename
WHERE c.relpersistence <> 't' AND NOT EXISTS (SELECT 1 FROM pg_depend d WHERE d.classid = 'pg_class'::regclass AND d.objid = c.oid AND d.deptype = 'e')
ORDER BY s.schemaname COLLATE "C", s.sequencename COLLATE "C";
`

func (s pgServer) contents(ctx context.Context) (out []string, copied postgresCopied, err error) {
	roles, err := s.script(ctx, "postgres", "SELECT 'role ' || quote_ident(rolname) FROM pg_roles WHERE rolname !~ '^pg_' ORDER BY rolname COLLATE \"C\";\n")
	if err != nil {
		return nil, copied, err
	}
	out = roles
	dbs, err := s.databases(ctx)
	if err != nil {
		return nil, copied, err
	}
	copied.Databases = len(dbs)
	for _, db := range dbs {
		rows, err := s.script(ctx, db, pgTables)
		if err != nil {
			return nil, copied, fmt.Errorf("database %s: %w", db, err)
		}
		out = append(out, "database "+db)
		for _, r := range rows {
			out = append(out, "database "+db+" "+r)
			if i := strings.LastIndex(r, "|"); i >= 0 && strings.HasPrefix(r, "table ") {
				n, err := strconv.ParseInt(r[i+1:], 10, 64)
				if err != nil {
					return nil, copied, fmt.Errorf("database %s: unexpected count %q", db, r)
				}
				copied.Tables++
				copied.Rows += n
			}
		}
	}
	return out, copied, nil
}

func missingFrom(a, b []string, limit int) []string {
	have := map[string]bool{}
	for _, v := range b {
		have[v] = true
	}
	var out []string
	more := 0
	for _, v := range a {
		switch {
		case have[v]:
		case len(out) < limit:
			out = append(out, v)
		default:
			more++
		}
	}
	if more > 0 {
		out = append(out, fmt.Sprintf("%d more", more))
	}
	return out
}

func compareContents(old, copied []string) error {
	if slices.Equal(old, copied) {
		return nil
	}
	only, extra := missingFrom(old, copied, 5), missingFrom(copied, old, 5)
	return fmt.Errorf("the copy differs: old server has %s; new server has %s", orNone(only), orNone(extra))
}

func orNone(v []string) string {
	if len(v) == 0 {
		return "nothing else"
	}
	return strings.Join(v, ", ")
}

// pgConfiguration lists what a data directory configures, which a dump leaves out.
func (s pgServer) configuration(ctx context.Context) (settings, access []string, err error) {
	if settings, err = s.script(ctx, "postgres", "SELECT name || ' = ' || coalesce(setting, '') FROM pg_file_settings ORDER BY seqno;\n"); err != nil {
		return nil, nil, err
	}
	access, err = s.script(ctx, "postgres", "SELECT concat_ws(' ', type, array_to_string(database, ','), array_to_string(user_name, ','), address, netmask, auth_method, array_to_string(options, ' ')) FROM pg_hba_file_rules WHERE type IS NOT NULL ORDER BY line_number;\n")
	return settings, access, err
}

// idle waits for clients from outside the stack to be gone. The stack's own
// may take a moment to disappear after they stop.
func (s pgServer) idle(ctx context.Context) error {
	var users []string
	for try := range 10 {
		if try > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(time.Second):
			}
		}
		var err error
		users, err = s.script(ctx, "postgres", "SELECT DISTINCT concat_ws(' ', usename, 'on', datname, 'from', coalesce(host(client_addr), 'a local socket')) FROM pg_stat_activity WHERE backend_type = 'client backend' AND datname IS NOT NULL AND pid <> pg_backend_pid();\n")
		if err != nil || len(users) == 0 {
			return err
		}
	}
	return fmt.Errorf("the database is still in use by %s", strings.Join(users, ", "))
}

// ready waits for the server to accept connections over TCP, which the
// temporary one an entrypoint runs during initialisation does not.
func (s pgServer) ready(ctx context.Context, wait time.Duration) error {
	deadline := time.Now().Add(wait)
	for {
		_, err := s.value(ctx, "SELECT 1;\n")
		if err == nil {
			return nil
		}
		c, ierr := s.d.Client().ContainerInspect(ctx, s.id, client.ContainerInspectOptions{})
		if ierr != nil {
			return ierr
		}
		if st := c.Container.State; st == nil || !st.Running {
			return fmt.Errorf("the new server exited while starting: %s", containerTail(ctx, s.d, s.id))
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("the new server did not accept connections within %s: %w", wait, err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

func containerTail(ctx context.Context, d *command.DockerCli, id string) string {
	r, err := d.Client().ContainerLogs(ctx, id, client.ContainerLogsOptions{ShowStdout: true, ShowStderr: true, Tail: "10"})
	if err != nil {
		return err.Error()
	}
	defer r.Close()
	out := &tailBuffer{limit: 4 << 10}
	stdcopy.StdCopy(out, out, r)
	return strings.TrimSpace(out.String())
}

func (p postgresParams) check() error {
	switch {
	case !ident.MatchString(p.Project):
		return fmt.Errorf("invalid project %q", p.Project)
	case !serviceName.MatchString(p.Service):
		return fmt.Errorf("invalid service %q", p.Service)
	case !imageRef.MatchString(p.Image):
		return fmt.Errorf("invalid image %q", p.Image)
	case strings.HasPrefix(p.User, "-"):
		return fmt.Errorf("invalid user %q", p.User)
	}
	return nil
}

// load returns the registered project and the superuser's name.
func (p postgresParams) load(ctx context.Context, n nodeCtx) (*types.Project, string, error) {
	project, err := loadDeployed(ctx, n, p.Project, p.File, p.Files, ccli.WithoutEnvironmentResolution)
	if err != nil {
		return nil, "", err
	}
	if project, err = project.WithServicesEnvironmentResolved(true); err != nil {
		return nil, "", err
	}
	svc, ok := project.Services[p.Service]
	if !ok {
		return nil, "", fmt.Errorf("no service %q", p.Service)
	}
	env := func(name string) string {
		if v := svc.Environment[name]; v != nil {
			return *v
		}
		return ""
	}
	if env("POSTGRES_INITDB_WALDIR") != "" {
		return nil, "", errors.New("POSTGRES_INITDB_WALDIR keeps part of the server outside its data volume; upgrade it by hand")
	}
	user := p.User
	if user == "" {
		user = env("POSTGRES_USER")
	}
	if user == "" {
		user = "postgres"
	}
	if strings.HasPrefix(user, "-") {
		return nil, "", fmt.Errorf("invalid user %q", user)
	}
	return project, user, nil
}

func dataMount(svc types.ServiceConfig, dir string) (int, error) {
	best := -1
	for i, v := range svc.Volumes {
		target := strings.TrimRight(v.Target, "/")
		if dir != target && !strings.HasPrefix(dir, target+"/") {
			continue
		}
		if best < 0 || len(target) > len(strings.TrimRight(svc.Volumes[best].Target, "/")) {
			best = i
		}
	}
	if best < 0 || svc.Volumes[best].Type != types.VolumeTypeVolume || svc.Volumes[best].Source == "" {
		return 0, fmt.Errorf("data directory %s is not in a named volume", dir)
	}
	return best, nil
}

// upgradedKey names the volume for version next after the one for version old.
func upgradedKey(key string, old, next int) string {
	base := strings.TrimRight(strings.TrimSuffix(key, strconv.Itoa(old)), "-_")
	if base == "" {
		base = key
	}
	return base + "-" + strconv.Itoa(next)
}

var pgVersion = regexp.MustCompile(`\(PostgreSQL\) (\d+)`)

func imagePostgres(ctx context.Context, d *command.DockerCli, image string) (int, error) {
	created, err := d.Client().ContainerCreate(ctx, client.ContainerCreateOptions{
		Config:     &container.Config{Image: image, Entrypoint: []string{"postgres"}, Cmd: []string{"--version"}},
		HostConfig: &container.HostConfig{NetworkMode: "none"},
	})
	if err != nil {
		return 0, err
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), pgCleanupTimeout)
		defer cancel()
		if _, err := d.Client().ContainerRemove(ctx, created.ID, client.ContainerRemoveOptions{Force: true, RemoveVolumes: true}); err != nil {
			slog.Warn("postgres upgrade: remove version check", "err", err)
		}
	}()
	wait := d.Client().ContainerWait(ctx, created.ID, client.ContainerWaitOptions{Condition: container.WaitConditionNextExit})
	if _, err = d.Client().ContainerStart(ctx, created.ID, client.ContainerStartOptions{}); err != nil {
		return 0, fmt.Errorf("%s does not look like a PostgreSQL image: %w", image, err)
	}
	select {
	case err = <-wait.Error:
		return 0, err
	case <-wait.Result:
	}
	out := containerTail(ctx, d, created.ID)
	m := pgVersion.FindStringSubmatch(out)
	if m == nil {
		return 0, fmt.Errorf("%s does not look like a PostgreSQL image: %s", image, out)
	}
	return strconv.Atoi(m[1])
}

// opPostgresCheck checks that a service's server can be copied to one running
// Image, which the node must have.
func opPostgresCheck(n nodeCtx, p postgresParams) (postgresInfo, error) {
	if err := p.check(); err != nil {
		return postgresInfo{}, err
	}
	if _, err := opStackCheck(n, stackParams{File: p.File, Hash: p.Hash, Files: p.Files}); err != nil {
		return postgresInfo{}, err
	}
	info, err := withDocker(n, "postgres check", func(ctx context.Context, d *command.DockerCli) (info postgresInfo, err error) {
		project, user, err := p.load(ctx, n)
		if err != nil {
			return info, err
		}
		id, err := serviceContainer(ctx, d, p.Project, p.Service, true)
		if err != nil {
			return info, err
		}
		old := pgServer{d: d, id: id, user: user}
		num, err := old.value(ctx, "SHOW server_version_num;\n")
		if err != nil {
			return info, err
		}
		v, err := strconv.Atoi(num)
		if err != nil {
			return info, err
		}
		info.Old = v / 10000
		if info.New, err = imagePostgres(ctx, d, p.Image); err != nil {
			return info, err
		}
		if info.New <= info.Old {
			return info, fmt.Errorf("%s runs PostgreSQL %d and %s has %d; only a later major version needs an upgrade", p.Service, info.Old, p.Image, info.New)
		}
		dir, err := old.value(ctx, "SHOW data_directory;\n")
		if err != nil {
			return info, err
		}
		svc := project.Services[p.Service]
		mount, err := dataMount(svc, dir)
		if err != nil {
			return info, err
		}
		info.Key = svc.Volumes[mount].Source
		info.NewKey = upgradedKey(info.Key, info.Old, info.New)
		if super, err := old.value(ctx, "SHOW is_superuser;\n"); err != nil {
			return info, err
		} else if super != "on" {
			return info, fmt.Errorf("%s is not a superuser; name one with --user", user)
		}
		spaces, err := old.value(ctx, "SELECT count(*) FROM pg_tablespace WHERE spcname !~ '^pg_';\n")
		if err != nil {
			return info, err
		}
		if spaces != "0" {
			return info, errors.New("it has tablespaces, which are outside the data directory; upgrade it by hand")
		}
		closed, err := old.script(ctx, "postgres", "SELECT datname FROM pg_database WHERE NOT datallowconn AND datname <> 'template0';\n")
		if err != nil {
			return info, err
		}
		if len(closed) > 0 {
			return info, fmt.Errorf("databases that refuse connections would not be copied: %s", strings.Join(closed, ", "))
		}
		info.Databases, err = old.databases(ctx)
		return info, err
	})
	if err != nil {
		return info, err
	}
	name := p.Project + "_" + info.NewKey
	have, err := opVolumeList(n, none{})
	if err != nil {
		return info, err
	}
	if slices.Contains(have, name) {
		return info, fmt.Errorf("volume %s already exists, from an earlier upgrade; remove it first if its data is not needed", name)
	}
	if info.SizeKB, err = opVolumeSize(n, nameParams{p.Project + "_" + info.Key}); err != nil {
		return info, err
	}
	free, err := opVolumeFree(n, none{})
	if err != nil {
		return info, err
	}
	if free < info.SizeKB {
		return info, fmt.Errorf("the copy needs up to %s and %s is free", sizeText(info.SizeKB), sizeText(free))
	}
	return info, nil
}

// upgradeProject returns a project of its own that runs service on image
// with its data in volume, reachable only from inside the container.
func upgradeProject(project *types.Project, service, image, volume string, mount int) *types.Project {
	svc := project.Services[service]
	svc.Image, svc.PullPolicy, svc.ContainerName, svc.Restart = image, types.PullPolicyNever, "", "no"
	svc.Networks, svc.NetworkMode, svc.Ports, svc.Expose = nil, "none", nil, nil
	svc.DependsOn, svc.Links, svc.ExternalLinks = nil, nil, nil
	svc.PreStart, svc.PostStart, svc.PreStop = nil, nil, nil
	svc.HealthCheck = &types.HealthCheckConfig{Disable: true}
	grace := types.Duration(pgStopTimeout)
	svc.StopGracePeriod = &grace
	// Without the service's own labels, which proxies and backups act on.
	svc.Labels = types.Labels{pgUpgradeLabel: volume}
	name := project.Name + pgUpgradeSuffix
	svc.CustomLabels = types.Labels{
		api.ProjectLabel:    name,
		api.ServiceLabel:    service,
		api.VersionLabel:    api.ComposeVersion,
		api.WorkingDirLabel: project.WorkingDir,
		api.OneoffLabel:     "False",
	}
	svc.Volumes = slices.Clone(svc.Volumes)
	const key = "drover-upgrade"
	svc.Volumes[mount].Source = key
	volumes := types.Volumes{key: {Name: volume, External: true}}
	for _, v := range svc.Volumes {
		if own, ok := project.Volumes[v.Source]; ok && v.Type == types.VolumeTypeVolume {
			volumes[v.Source] = types.VolumeConfig{Name: own.Name, External: true}
		}
	}
	return &types.Project{
		Name:        name,
		WorkingDir:  project.WorkingDir,
		Environment: project.Environment,
		Services:    types.Services{service: svc},
		Volumes:     volumes,
		Secrets:     project.Secrets,
	}
}

// opPostgresCopy copies a service's server into a new volume through a
// temporary server running Image, and compares the two. On failure the volume
// is deleted; the old server is only read.
func opPostgresCopy(n nodeCtx, p postgresParams) (result postgresCopied, err error) {
	if err := p.check(); err != nil {
		return result, err
	}
	if !ident.MatchString(p.Key) {
		return result, fmt.Errorf("invalid volume %q", p.Key)
	}
	// Keeps other tools from starting the stack's other services meanwhile.
	lock, err := lockStackFile(n, stackParams{File: p.File, Hash: p.Hash, Files: p.Files}, true)
	if err != nil {
		return result, err
	}
	defer lock.Close()
	if err = removeStaleUpgrades(n, p.Project); err != nil {
		return result, err
	}
	volume := p.Project + "_" + p.Key
	have, err := opVolumeList(n, none{})
	if err != nil {
		return result, err
	}
	if slices.Contains(have, volume) {
		return result, fmt.Errorf("volume %s already exists", volume)
	}
	return withDocker(n, "postgres copy", func(ctx context.Context, d *command.DockerCli) (result postgresCopied, err error) {
		project, user, err := p.load(ctx, n)
		if err != nil {
			return result, err
		}
		id, err := serviceContainer(ctx, d, p.Project, p.Service, true)
		if err != nil {
			return result, err
		}
		old := pgServer{d: d, id: id, user: user}
		dir, err := old.value(ctx, "SHOW data_directory;\n")
		if err != nil {
			return result, err
		}
		mount, err := dataMount(project.Services[p.Service], dir)
		if err != nil {
			return result, err
		}
		if !p.Rehearse {
			if err = onlyRunning(n, p.Project, id); err != nil {
				return result, err
			}
			if err = old.idle(ctx); err != nil {
				return result, err
			}
		}
		svc, err := newComposeService(d)
		if err != nil {
			return result, err
		}
		temporary := upgradeProject(project, p.Service, p.Image, volume, mount)
		// Without a config hash, Compose does not compare the volume with its file.
		labels := map[string]string{api.ProjectLabel: p.Project, api.VolumeLabel: p.Key, api.VersionLabel: api.ComposeVersion}
		if _, err = d.Client().VolumeCreate(ctx, client.VolumeCreateOptions{Name: volume, Driver: "local", Labels: labels}); err != nil {
			return result, err
		}
		defer func() {
			ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), pgCleanupTimeout)
			defer cancel()
			keep := err == nil && !p.Rehearse
			timeout := 10 * time.Second
			if e := svc.Down(ctx, temporary.Name, api.DownOptions{RemoveOrphans: true, Timeout: &timeout}); e != nil {
				err = errors.Join(err, fmt.Errorf("remove the temporary server: %w", e))
				keep = false
			}
			if !keep {
				if _, e := d.Client().VolumeRemove(ctx, volume, client.VolumeRemoveOptions{}); e != nil {
					err = errors.Join(err, fmt.Errorf("remove volume %s: %w", volume, e))
				}
			}
		}()
		wait := time.Duration(max(p.Wait, 1)) * time.Second
		if err = svc.Up(ctx, temporary, api.UpOptions{
			Create: api.CreateOptions{Recreate: api.RecreateForce},
			Start:  api.StartOptions{Project: temporary, OnExit: api.CascadeIgnore},
		}); err != nil {
			return result, fmt.Errorf("start the new server: %w", err)
		}
		newID, err := serviceContainer(ctx, d, temporary.Name, p.Service, false)
		if err != nil {
			return result, err
		}
		next := pgServer{d: d, id: newID, user: user, host: "127.0.0.1"}
		if err = next.ready(ctx, wait); err != nil {
			return result, err
		}
		if err = pgCopy(ctx, old, next); err != nil {
			return result, err
		}
		copied, result, err := next.contents(ctx)
		if err != nil {
			return result, err
		}
		if !p.Rehearse {
			had, _, err := old.contents(ctx)
			if err != nil {
				return result, err
			}
			if err = compareContents(had, copied); err != nil {
				return result, err
			}
		}
		if result.Warnings, err = lostConfiguration(ctx, old, next); err != nil {
			return result, err
		}
		if p.Rehearse {
			return result, nil
		}
		// A dump has no planner statistics.
		if err = execStream(ctx, d, newID, next.command("vacuumdb", "--all", "--analyze-only", "--quiet"), nil, io.Discard); err != nil {
			return result, err
		}
		if err = svc.Stop(ctx, temporary.Name, api.StopOptions{}); err != nil {
			return result, fmt.Errorf("stop the new server: %w", err)
		}
		c, err := d.Client().ContainerInspect(ctx, newID, client.ContainerInspectOptions{})
		if err != nil {
			return result, err
		}
		if st := c.Container.State; st == nil || st.Running || st.ExitCode != 0 {
			return result, fmt.Errorf("the new server did not shut down cleanly: %s", containerTail(ctx, d, newID))
		}
		return result, nil
	})
}

// lostConfiguration describes the configuration in the old data directory
// that the new one lacks.
func lostConfiguration(ctx context.Context, old, next pgServer) ([]string, error) {
	oldSettings, oldAccess, err := old.configuration(ctx)
	if err != nil {
		return nil, err
	}
	newSettings, newAccess, err := next.configuration(ctx)
	if err != nil {
		return nil, err
	}
	var out []string
	if lost := missingFrom(oldSettings, newSettings, 20); len(lost) > 0 {
		out = append(out, "settings in the old data directory that are not carried over: "+strings.Join(lost, ", "))
	}
	if lost := missingFrom(oldAccess, newAccess, 20); len(lost) > 0 {
		out = append(out, "pg_hba.conf rules that are not carried over: "+strings.Join(lost, "; "))
	}
	return out, nil
}

// onlyRunning refuses running containers of project other than id, such as
// another service or a run of a job.
func onlyRunning(n nodeCtx, project, id string) error {
	names, err := listContainers(n, make(client.Filters).Add("label", api.ProjectLabel+"="+project).Add("status", "running"), func(c container.Summary) string {
		if c.ID == id {
			return ""
		}
		return strings.TrimPrefix(firstName(c.Names), "/")
	})
	if err == nil && len(names) > 0 {
		err = fmt.Errorf("%s still running, which may write to the database", strings.Join(names, ", "))
	}
	return err
}

// removeStaleUpgrades deletes the temporary server and incomplete volume an
// interrupted upgrade of project, or of any when it is empty, left on this
// host. The caller holds the cluster lock, so none is running.
func removeStaleUpgrades(n nodeCtx, project string) error {
	filters := make(client.Filters).Add("label", pgUpgradeLabel)
	if project != "" {
		filters.Add("label", api.ProjectLabel+"="+project+pgUpgradeSuffix)
	}
	volumes := map[string]string{}
	if _, err := listContainers(n, filters, func(c container.Summary) string {
		volumes[c.ID] = c.Labels[pgUpgradeLabel]
		return ""
	}); err != nil {
		return err
	}
	var errs []error
	for _, id := range slices.Sorted(maps.Keys(volumes)) {
		slog.Info("postgres upgrade: removing interrupted copy", "volume", volumes[id])
		_, err := withDocker(n, "rm", func(ctx context.Context, d *command.DockerCli) (none, error) {
			_, err := d.Client().ContainerRemove(ctx, id, client.ContainerRemoveOptions{Force: true, RemoveVolumes: true})
			return none{}, err
		})
		if err == nil {
			_, err = opVolumeDelete(n, nameParams{volumes[id]})
		}
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}
