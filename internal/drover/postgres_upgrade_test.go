package drover

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/docker/cli/cli/command"
	"github.com/docker/compose/v5/pkg/api"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
)

func TestSetPostgres(t *testing.T) {
	const tail = "volumes:\n  data:\n  db: # kept\n"
	for _, tc := range []struct{ name, in, want, err string }{
		{
			name: "short",
			in:   "services:\n  web: {image: pg-18, volumes: ['data:/d']}\n  db:\n    image: pg-18 # major\n    volumes:\n      - db:/var/lib/db:rw\n      - data:/d\n" + tail,
			want: "services:\n  web: {image: pg-18, volumes: ['data:/d']}\n  db:\n    image: pg-19:x # major\n    volumes:\n      - db-19:/var/lib/db:rw\n      - data:/d\nvolumes:\n  data:\n  db-19: # kept\n",
		},
		{
			name: "long and flow",
			in:   "volumes: {db: , other: {}}\nservices:\n  db: {volumes: [{type: volume, source: \"db\", target: /v}], image: 'pg-18'}\n",
			want: "volumes: {db-19: , other: {}}\nservices:\n  db: {volumes: [{type: volume, source: \"db-19\", target: /v}], image: 'pg-19:x'}\n",
		},
		{name: "variable", in: "services:\n  db:\n    image: pg-${V}\n    volumes: [db:/v]\n" + tail, err: "cannot change the image"},
		{name: "alias", in: "x: &v [db:/v]\nservices:\n  db:\n    image: pg-18\n    volumes: *v\n" + tail, err: "cannot change the volumes"},
		{name: "twice", in: "services:\n  db:\n    image: pg-18\n    volumes: [db:/v, db:/w]\n" + tail, err: "cannot change the volumes"},
		{name: "undeclared", in: "services:\n  db:\n    image: pg-18\n    volumes: [db:/v]\n", err: "cannot change volume db"},
		{name: "taken", in: "services:\n  db:\n    image: pg-18\n    volumes: [db:/v]\nvolumes:\n  db:\n  db-19:\n", err: "already declared"},
		{name: "wide characters", in: "services:\n  db: {x-n: \"é\", image: pg-18, volumes: [db:/v]}\n" + tail, want: "services:\n  db: {x-n: \"é\", image: pg-19:x, volumes: [db-19:/v]}\nvolumes:\n  data:\n  db-19: # kept\n"},
	} {
		got, err := setPostgres([]byte(tc.in), "db", "pg-18", "pg-19:x", "db", "db-19")
		if tc.name == "wide characters" && err != nil {
			// Refusing is fine; a wrong edit is not.
			continue
		}
		if tc.err != "" {
			if err == nil || !strings.Contains(err.Error(), tc.err) {
				t.Errorf("%s: got %q, %v", tc.name, got, err)
			}
			continue
		}
		if err != nil || string(got) != tc.want {
			t.Errorf("%s: got %q, %v", tc.name, got, err)
		}
	}
}

func TestUpgradedKey(t *testing.T) {
	for key, want := range map[string]string{"db": "db-19", "db-18": "db-19", "db18": "db-19", "db_18": "db-19", "db2": "db2-19", "18": "18-19"} {
		if got := upgradedKey(key, 18, 19); got != want || !ident.MatchString(got) {
			t.Errorf("%s: got %s, want %s", key, got, want)
		}
	}
}

func TestWithoutRole(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"a\nCREATE ROLE \"m-f\";\nCREATE ROLE x;\n\\connect y\nrow\n", "a\nCREATE ROLE x;\n\\connect y\nrow\n"},
		// A matching row of data stays.
		{"a\n\\connect y\nCREATE ROLE \"m-f\";\nCREATE ROLE \"m-f\";\n", "a\n\\connect y\nCREATE ROLE \"m-f\";\nCREATE ROLE \"m-f\";\n"},
		{"no newline", "no newline"},
	} {
		got, err := io.ReadAll(withoutRole(strings.NewReader(tc.in), `"m-f"`))
		if err != nil || string(got) != tc.want {
			t.Errorf("got %q, %v", got, err)
		}
	}
	pr, pw := io.Pipe()
	go func() { io.WriteString(pw, "a\nb"); pw.CloseWithError(errors.New("cut")) }()
	if _, err := io.ReadAll(withoutRole(pr, "x")); err == nil {
		t.Error("a truncated dump looked complete")
	}
}

func TestCompareContents(t *testing.T) {
	if err := compareContents([]string{"a", "b"}, []string{"a", "b"}); err != nil {
		t.Error(err)
	}
	if err := compareContents([]string{"a", "t|2"}, []string{"a", "t|1"}); err == nil || !strings.Contains(err.Error(), "old server has t|2; new server has t|1") {
		t.Error(err)
	}
}

func TestUpgradePostgresCommand(t *testing.T) {
	setup := func(t *testing.T) (*store, string, database) {
		dir, stacks, db := renameFixture(t, "srv-a")
		stubProjects(t, "srv-a")
		return &store{dir: dir}, stacks, db
	}
	upgrade := func(extra ...string) []string {
		return append([]string{"stack", "git", "postgres-upgrade", "db", "pg:19"}, extra...)
	}
	check := "pgcheck:db:pg:19"

	t.Run("refused", func(t *testing.T) {
		st, _, db := setup(t)
		for want, args := range map[string][]string{
			"no service":   {"stack", "git", "postgres-upgrade", "nope", "pg:19"},
			"already uses": {"stack", "git", "postgres-upgrade", "db", "postgres-test"},
		} {
			r := &recorder{}
			if err := cli(args, db, st, r); err == nil || !strings.Contains(err.Error(), want) || len(r.calls) != 0 {
				t.Error(want, r.calls, err)
			}
		}
		shared := db["git"]
		p, err := shared.project()
		if err != nil {
			t.Fatal(err)
		}
		p.Services["web"].Volumes[0].Source = "db"
		if shared.Config, err = json.Marshal(p); err != nil {
			t.Fatal(err)
		}
		r := &recorder{}
		if err := cli(upgrade(), database{"git": shared}, st, r); err == nil || !strings.Contains(err.Error(), "service web also uses volume db") || !slices.Equal(r.calls, []string{check}) {
			t.Error(r.calls, err)
		}
		stopped := database{"git": held(db["git"], "srv-a")}
		if err := cli(upgrade(), stopped, st, &recorder{}); err == nil || !strings.Contains(err.Error(), "start it first") {
			t.Error(err)
		}
	})

	t.Run("dry run", func(t *testing.T) {
		st, stacks, db := setup(t)
		r := &recorder{up: []string{"db", "web"}}
		if err := cli(upgrade("--dry-run"), db, st, r); err != nil {
			t.Fatal(err)
		}
		if want := []string{check, "pgrehearse:db-19"}; !slices.Equal(r.calls, want) {
			t.Fatalf("calls %v", r.calls)
		}
		if got := gitRun(t, stacks, "status", "--porcelain"); got != "" || len(db["git"].Pending) != 0 {
			t.Fatal(got, db["git"].Pending)
		}
	})

	t.Run("upgraded", func(t *testing.T) {
		st, stacks, db := setup(t)
		r := &recorder{up: []string{"db", "web"}}
		if err := cli(upgrade(), db, st, r); err != nil {
			t.Fatal(err)
		}
		if want := []string{check, "stop:srv-a:web", "pgcopy:db-19", "start:srv-a"}; !slices.Equal(r.calls, want) {
			t.Fatalf("calls %v", r.calls)
		}
		if got := strings.TrimSpace(gitRun(t, stacks, "log", "-1", "--format=%s")); got != "Upgrade git db to PostgreSQL 19" {
			t.Fatal(got)
		}
		saved, err := loadDB(st.dir)
		if err != nil {
			t.Fatal(err)
		}
		s := saved["git"]
		p, err := s.project()
		if err != nil || p.Services["db"].Image != "pg:19" || p.Volumes["db-19"].Name != "git_db-19" || len(s.Pending) != 0 || s.Owner != "srv-a" {
			t.Fatalf("%+v %v", s, err)
		}
		if _, ok := p.Volumes["db"]; ok {
			t.Fatal("the old volume is still declared")
		}
	})

	// Whatever fails before the commit, the stack starts again as it was.
	for _, fail := range []string{"stop:srv-a:web", "pgcopy:db-19"} {
		t.Run(fail, func(t *testing.T) {
			st, stacks, db := setup(t)
			r := &recorder{up: []string{"db", "web"}, fail: fail}
			if err := cli(upgrade(), db, st, r); err == nil {
				t.Fatal("no error")
			}
			if r.calls[len(r.calls)-1] != "start:srv-a" || len(db["git"].Pending) != 0 {
				t.Fatal(r.calls, db["git"].Pending)
			}
			if raw, _ := os.ReadFile(db["git"].File.Path); string(raw) != example {
				t.Fatal("file changed")
			}
			if got := strings.TrimSpace(gitRun(t, stacks, "log", "-1", "--format=%s")); got != "init" {
				t.Fatal(got)
			}
		})
	}

	t.Run("does not start", func(t *testing.T) {
		st, _, db := setup(t)
		r := &recorder{up: []string{"db"}, fail: "start:srv-a"}
		if err := cli(upgrade(), db, st, r); err == nil || !strings.Contains(err.Error(), "unchanged in volume git_db") {
			t.Fatal(err)
		}
		// The next refresh tries again.
		if want := []string{check, "pgcopy:db-19", "start:srv-a"}; !slices.Equal(r.calls, want) || !slices.Equal(db["git"].Pending, []string{"srv-a"}) {
			t.Fatal(r.calls, db["git"].Pending)
		}
	})

	t.Run("repository served by the stack", func(t *testing.T) {
		st, stacks, db := setup(t)
		gitRun(t, stacks, "remote", "add", "origin", "https://Git.example/servers/stacks.git")
		s := db["git"]
		p, err := s.project()
		if err != nil {
			t.Fatal(err)
		}
		web := p.Services["web"]
		web.Labels = map[string]string{vhostLabel(): "git.example"}
		p.Services["web"] = web
		if s.Config, err = json.Marshal(p); err != nil {
			t.Fatal(err)
		}
		t.Setenv("DROVER_LOCAL_NODE", "srv-b")
		r := &recorder{up: []string{"db", "web"}}
		if err := cli(upgrade(), database{"git": s}, st, r); err == nil || !strings.Contains(err.Error(), "run this on srv-a") || len(r.calls) != 0 {
			t.Fatal(r.calls, err)
		}
		// A dry run stops nothing.
		r = &recorder{up: []string{"db", "web"}}
		if err := cli(upgrade("--dry-run"), database{"git": s}, st, r); err != nil {
			t.Fatal(err)
		}
	})

	// The node gets the commit by pulling, so one that was not pushed is undone.
	t.Run("not pushed to another node", func(t *testing.T) {
		st, stacks, db := setup(t)
		origin := filepath.Join(t.TempDir(), "origin.git")
		gitRun(t, stacks, "clone", "-q", "--bare", stacks, origin)
		gitRun(t, stacks, "remote", "add", "origin", origin)
		gitRun(t, stacks, "fetch", "-q", "origin")
		branch := strings.TrimSpace(gitRun(t, stacks, "branch", "--show-current"))
		gitRun(t, stacks, "branch", "-q", "--set-upstream-to=origin/"+branch)
		t.Setenv("DROVER_LOCAL_NODE", "srv-b")
		t.Setenv("GIT_TOKEN", "")
		r := &recorder{up: []string{"db"}}
		err := cli(upgrade(), db, st, r)
		if err == nil || !strings.Contains(err.Error(), "was not pushed") {
			t.Fatal(err)
		}
		if want := []string{check, "pgcopy:db-19", "pgdiscard:git_db-19", "start:srv-a"}; !slices.Equal(r.calls, want) {
			t.Fatal(r.calls)
		}
		if raw, _ := os.ReadFile(db["git"].File.Path); string(raw) != example {
			t.Fatal("file changed")
		}
		if got := gitRun(t, stacks, "status", "--porcelain"); got != "" {
			t.Fatal(got)
		}
	})
}

// postgresTestImages returns the images to upgrade between, of PostgreSQL 18
// and 19. They have no default, as CI shares the Docker of a live host.
func postgresTestImages(t *testing.T) (string, string) {
	t.Helper()
	from, to := os.Getenv("DROVER_TEST_POSTGRES_OLD"), os.Getenv("DROVER_TEST_POSTGRES_NEW")
	if from == "" || to == "" {
		t.Skip("DROVER_TEST_POSTGRES_OLD and DROVER_TEST_POSTGRES_NEW are not set")
	}
	return from, to
}

// TestPostgresCopyDocker upgrades a real server. As root it needs to run
// beside the daemon.
func TestPostgresCopyDocker(t *testing.T) {
	oldImage, newImage := postgresTestImages(t)
	previous := dockerSocket
	dockerSocket = "/var/run/docker.sock"
	t.Cleanup(func() { dockerSocket = previous })
	c, err := client.New(client.WithHost("unix://" + dockerSocket))
	if err != nil {
		t.Skip(err)
	}
	defer c.Close()
	ctx := t.Context()
	for _, image := range []string{oldImage, newImage} {
		if _, err := c.ImageInspect(ctx, image); err != nil {
			t.Skip("test image unavailable: ", err)
		}
	}
	n := localCtx()
	n.ctx, n.dir = ctx, t.TempDir()
	project := fmt.Sprintf("drovertest%d", time.Now().UnixNano())
	dir := filepath.Join(n.dir, stacksName, "app")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "compose.yml")
	body := []byte(fmt.Sprintf(`name: %s
services:
  app:
    image: %[2]s
    network_mode: none
    entrypoint: [sleep, "600"]
    init: true
  db:
    image: %[2]s
    network_mode: none
    environment: {POSTGRES_USER: app-user, POSTGRES_DB: main, POSTGRES_PASSWORD: secret}
    healthcheck: {test: [CMD, pg_isready, -h, 127.0.0.1, -U, app-user], interval: 1s, retries: 60}
    volumes: ["db:/var/lib/postgresql/data"]
volumes:
  db:
`, project, oldImage))
	compose := func(action string, services ...string) {
		t.Helper()
		if err := os.WriteFile(file, body, 0600); err != nil {
			t.Fatal(err)
		}
		hash, err := stackHash(file)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := runCompose(n, composeParams{Project: project, Action: action, File: file, Hash: hash, Wait: 90, Pull: "never", Services: services}); err != nil {
			t.Fatal(action, err)
		}
	}
	t.Cleanup(func() {
		n.ctx = context.Background()
		for _, p := range []string{project, project + pgUpgradeSuffix} {
			runCompose(n, composeParams{Project: p, Action: "down"})
		}
		for _, k := range []string{"db", "db-19"} {
			c.VolumeRemove(n.ctx, project+"_"+k, client.VolumeRemoveOptions{Force: true})
		}
	})
	query := func(database, sql string) []string {
		t.Helper()
		rows, err := withDocker(n, "query", func(ctx context.Context, d *command.DockerCli) ([]string, error) {
			id, err := serviceContainer(ctx, d, project, "db", true)
			if err != nil {
				return nil, err
			}
			return pgServer{d: d, id: id, user: "app-user"}.script(ctx, database, sql)
		})
		if err != nil {
			t.Fatal(err)
		}
		return rows
	}
	compose("up")
	query("main", `CREATE ROLE other LOGIN PASSWORD 'x';
CREATE TABLE "Odd table" (id bigserial PRIMARY KEY, v text NOT NULL);
INSERT INTO "Odd table" (v) SELECT 'CREATE ROLE "app-user";' || chr(10) || repeat('é\.', 2000) FROM generate_series(1, 3000);
ALTER TABLE "Odd table" OWNER TO other;
CREATE EXTENSION vector;
CREATE TABLE vectors (v vector(3));
INSERT INTO vectors VALUES ('[1,2,3]');
CREATE DATABASE "second db" OWNER other;
ALTER SYSTEM SET work_mem = '7MB';
`)
	query("second db", "CREATE SCHEMA s; CREATE TABLE s.t AS SELECT generate_series(1, 10) AS i;")
	sum := `SELECT count(*), md5(string_agg(id || v, '' ORDER BY id)) FROM "Odd table";`
	want := query("main", sum)

	hash, err := stackHash(file)
	if err != nil {
		t.Fatal(err)
	}
	params := postgresParams{Project: project, File: file, Hash: hash, Service: "db", Image: newImage, Key: "db-19", Wait: 60}
	volumes := func() []string {
		t.Helper()
		names, err := opVolumeList(n, none{})
		if err != nil {
			t.Fatal(err)
		}
		names = slices.DeleteFunc(names, func(v string) bool { return !strings.HasPrefix(v, project) })
		slices.Sort(names)
		return names
	}
	onlyOld := []string{project + "_db"}

	if os.Getuid() == 0 {
		info, err := opPostgresCheck(n, params)
		if err != nil || info.Old != 18 || info.New != 19 || info.Key != "db" || info.NewKey != "db-19" || !slices.Equal(info.Databases, []string{"main", "postgres", "second db"}) {
			t.Fatalf("%+v %v", info, err)
		}
		same := params
		same.Image = oldImage
		if _, err := opPostgresCheck(n, same); err == nil || !strings.Contains(err.Error(), "only a later major") {
			t.Fatal(err)
		}
	}
	if _, err := opPostgresCopy(n, params); err == nil || !strings.Contains(err.Error(), "still running") || !slices.Equal(volumes(), onlyOld) {
		t.Fatal("copied beside a running service", err, volumes())
	}
	rehearsal := params
	rehearsal.Rehearse = true
	if r, err := opPostgresCopy(n, rehearsal); err != nil || r.Tables != 3 || r.Rows != 3011 || !slices.Equal(volumes(), onlyOld) {
		t.Fatalf("%+v %v %v", r, err, volumes())
	}

	if _, err := runCompose(n, composeParams{Project: project, Action: "stop", File: file, Hash: hash, Services: []string{"app"}}); err != nil {
		t.Fatal(err)
	}
	// As left by an upgrade killed during the copy.
	stale, err := withDocker(n, "stale", func(ctx context.Context, d *command.DockerCli) (string, error) {
		if _, err := d.Client().VolumeCreate(ctx, client.VolumeCreateOptions{Name: project + "_db-19"}); err != nil {
			return "", err
		}
		r, err := d.Client().ContainerCreate(ctx, client.ContainerCreateOptions{
			Config:     &container.Config{Image: newImage, Labels: map[string]string{pgUpgradeLabel: project + "_db-19", api.ProjectLabel: project + pgUpgradeSuffix}},
			HostConfig: &container.HostConfig{Binds: []string{project + "_db-19:/var/lib/postgresql/data"}, NetworkMode: "none"},
		})
		return r.ID, err
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := removeStaleUpgrades(n, project); err != nil || !slices.Equal(volumes(), onlyOld) {
		t.Fatal(err, volumes())
	}
	if _, err := c.ContainerInspect(ctx, stale, client.ContainerInspectOptions{}); err == nil {
		t.Fatal("the interrupted upgrade's server was kept")
	}

	// A restore that fails part way leaves nothing behind.
	broken := params
	broken.Image = oldImage
	broken.Wait = 60
	query("main", "CREATE FUNCTION f() RETURNS int LANGUAGE c AS '$libdir/vector', 'vector_in'; UPDATE pg_proc SET probin = '$libdir/missing' WHERE proname = 'f';")
	if _, err := opPostgresCopy(n, broken); err == nil || !strings.Contains(err.Error(), "restore: psql exited") || !slices.Equal(volumes(), onlyOld) {
		t.Fatal("broken restore", err, volumes())
	}
	query("main", "DROP FUNCTION f();")

	r, err := opPostgresCopy(n, params)
	if err != nil {
		t.Fatal(err)
	}
	if r.Databases != 3 || r.Tables != 3 || r.Rows != 3011 || !slices.ContainsFunc(r.Warnings, func(w string) bool { return strings.Contains(w, "work_mem = 7MB") }) {
		t.Fatalf("%+v", r)
	}
	if body, err = setPostgres(body, "db", oldImage, newImage, "db", "db-19"); err != nil {
		t.Fatal(err)
	}
	compose("up")
	if got := query("main", "SHOW server_version_num;"); !strings.HasPrefix(got[0], "19") {
		t.Fatal(got)
	}
	if got := query("main", sum); !slices.Equal(got, want) {
		t.Fatal(got, want)
	}
	if got := query("main", `INSERT INTO "Odd table" (v) VALUES ('new') RETURNING id;`); !slices.Equal(got, []string{"3001"}) {
		t.Fatal("sequence not carried over", got)
	}
	if got := query("postgres", "SELECT rolname FROM pg_authid WHERE rolname = 'other' AND rolpassword LIKE 'SCRAM%';"); len(got) != 1 {
		t.Fatal("password not carried over")
	}
	if got := volumes(); !slices.Equal(got, []string{project + "_db", project + "_db-19"}) {
		t.Fatal(got)
	}
}

// TestPostgresUpgradeEndToEnd runs the command against the real daemon, so it
// needs root beside it. The images are as for TestPostgresCopyDocker.
func TestPostgresUpgradeEndToEnd(t *testing.T) {
	if os.Getuid() != 0 {
		t.Skip("needs root")
	}
	oldImage, newImage := postgresTestImages(t)
	previous := dockerSocket
	dockerSocket = "/var/run/docker.sock"
	t.Cleanup(func() { dockerSocket = previous })
	c, err := client.New(client.WithHost("unix://" + dockerSocket))
	if err != nil {
		t.Skip(err)
	}
	defer c.Close()
	ctx := t.Context()
	if _, err := c.ImageInspect(ctx, oldImage); err != nil {
		t.Skip("test image unavailable: ", err)
	}
	state := t.TempDir()
	t.Setenv("DROVER_STATE_DIR", state)
	t.Setenv("DROVER_LOCAL_NODE", "srv-a")
	project := fmt.Sprintf("drovertest%d", time.Now().UnixNano())
	file := filepath.Join(state, stacksName, project, "compose.yml")
	if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
		t.Fatal(err)
	}
	body := fmt.Sprintf(`x-drover:
  placement: {mode: singleton, nodes: [srv-a]}
  state: {type: local, migration: offline}
services:
  app:
    image: %[1]s
    entrypoint: [sh, -c, 'until psql -h db -U app -c "CREATE TABLE IF NOT EXISTS t AS SELECT 7 AS v"; do sleep 1; done; exec sleep 600']
    init: true
    environment: {PGPASSWORD: secret}
    depends_on: {db: {condition: service_healthy, restart: true}}
  db:
    image: %[1]s
    environment: {POSTGRES_USER: app, POSTGRES_PASSWORD: secret}
    healthcheck: {test: [CMD, pg_isready, -h, 127.0.0.1, -U, app], interval: 1s, retries: 60}
    volumes:
      - db:/var/lib/postgresql/data
volumes:
  db:
`, oldImage)
	if err := os.WriteFile(file, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	s, _, err := importFile(file, "srv-a")
	if err != nil {
		t.Fatal(err)
	}
	n := localCtx()
	stubbed := projectStatuses
	projectStatuses = func(h string) ([]containerStatus, error) {
		return call[[]containerStatus](h, "projects.status", nil)
	}
	t.Cleanup(func() { projectStatuses = stubbed })
	t.Cleanup(func() {
		for _, p := range []string{project, project + pgUpgradeSuffix} {
			runCompose(n, composeParams{Project: p, Action: "down"})
		}
		for _, k := range []string{"db", "db-19"} {
			c.VolumeRemove(context.Background(), project+"_"+k, client.VolumeRemoveOptions{Force: true})
		}
	})
	db, st := database{project: s}, &store{dir: state}
	if err := (remote{}).start(s, time.Minute); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"--dry-run"}, nil} {
		time.Sleep(2 * time.Second)
		if err := cli(append([]string{"stack", project, "postgres-upgrade", "db", newImage}, args...), db, st, remote{}); err != nil {
			t.Fatal(args, err)
		}
	}
	got, err := withDocker(n, "query", func(ctx context.Context, d *command.DockerCli) ([]string, error) {
		id, err := serviceContainer(ctx, d, project, "db", true)
		if err != nil {
			return nil, err
		}
		return pgServer{d: d, id: id, user: "app"}.script(ctx, "app", "SELECT current_setting('server_version_num')::int / 10000, v FROM t;")
	})
	if err != nil || !slices.Equal(got, []string{"19|7"}) {
		t.Fatal(got, err)
	}
	if up, err := (remote{}).running(db[project]); err != nil || !slices.Equal(up, []string{"app", "db"}) || len(db[project].Pending) != 0 {
		t.Fatal(up, db[project].Pending, err)
	}
	// Adopting the old volume again would need it to be as it was.
	if names, err := opVolumeList(n, none{}); err != nil || !slices.Contains(names, project+"_db") {
		t.Fatal(names, err)
	}
}
