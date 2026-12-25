package drover

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

const example = `x-drover:
  placement:
    mode: singleton
    nodes: [srv-a, srv-b]
  state: {type: local, migration: offline}
services:
  web:
    image: forgejo-test
    environment: {LITERAL: "$$HOME"}
    volumes: [data:/data]
    restart: always
  db:
    image: postgres-test
    volumes: [db:/var/lib/postgresql/data]
volumes:
  data:
  db:
`

func TestImportCompose(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "git")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "compose.yml")
	if err := os.WriteFile(file, []byte(example), 0600); err != nil {
		t.Fatal(err)
	}
	s, _, e := importFile(file, "srv-a")
	if e != nil {
		t.Fatal(e)
	}
	p, e := s.project()
	if e != nil || p.Name != "git" || p.Volumes["db"].Name != "git_db" {
		t.Fatalf("bad import %v", e)
	}
	hash, e := stackHash(file)
	if e != nil || s.File == nil || s.File.Path != file || s.File.Hash != hash {
		t.Fatal("registered revision missing", e)
	}
}

// Variables come from the .env beside the file, not the process environment.
func TestImportInterpolation(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "git")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "compose.yml")
	raw := strings.Replace(example, "image: forgejo-test", "image: forgejo-test:${TAG}", 1)
	if err := os.WriteFile(file, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TAG", "process")
	if _, _, err := importFile(file, "srv-a"); !errors.Is(err, errUnsetVariable) {
		t.Fatal("used the process environment", err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".env"), []byte("TAG=dotenv\n"), 0600); err != nil {
		t.Fatal(err)
	}
	s, _, err := importFile(file, "srv-a")
	if err != nil {
		t.Fatal(err)
	}
	p, err := s.project()
	if err != nil || p.Services["web"].Image != "forgejo-test:dotenv" {
		t.Fatal(p.Services["web"].Image, err)
	}
}

type recorder struct {
	fail  string
	calls []string
	// up lists the services running returns.
	up []string
}

func (r *recorder) action(name string) error {
	r.calls = append(r.calls, name)
	if r.fail == name {
		return errors.New("disconnected")
	}
	return nil
}
func (r *recorder) preflight(s Stack, to string, opts preflightOptions) error {
	if opts.skipVersion {
		return r.action("preflight-skip-version")
	}
	return r.action("preflight")
}
func (r *recorder) checkCompose(s Stack, h string) error     { return r.action("file:" + h) }
func (r *recorder) installHostFiles(s Stack, h string) error { return r.action("hostfiles:" + h) }
func (r *recorder) checkRecover(s Stack, to string, dry bool) error {
	if dry {
		return r.action("recoverdry:" + to)
	}
	return r.action("recovercheck:" + to)
}
func (r *recorder) removeOldVolumes(s Stack, to string) error {
	return r.action("removeold:" + to)
}
func (r *recorder) presync(s Stack) error { return r.action("presync:" + s.Owner) }
func (r *recorder) stop(s Stack, allowKilled bool) error {
	if allowKilled {
		return r.action("stop-allow-killed:" + s.Owner)
	}
	return r.action("stop:" + s.Owner)
}
func (r *recorder) sync(s Stack) error                { return r.action("copy:" + s.Owner) }
func (r *recorder) down(s Stack, h string) error      { return r.action("down:" + h) }
func (r *recorder) halt(s Stack) error                { return r.action("halt:" + s.Owner) }
func (r *recorder) running(s Stack) ([]string, error) { return r.up, nil }
func (r *recorder) downFormer(s Stack, h string) error {
	return r.action("down:" + s.Rename.From + ":" + h)
}
func (r *recorder) renameVolumes(s Stack, h string) error { return r.action("volumes:" + h) }
func (r *recorder) service(s Stack, action string, services []string) error {
	return r.action(strings.Join(append([]string{action, s.Owner}, services...), ":"))
}
func (r *recorder) start(s Stack, wait time.Duration) error {
	if wait != defaultWait {
		return r.action("start:" + s.Owner + ":" + wait.String())
	}
	return r.action("start:" + s.Owner)
}
func (r *recorder) images(Stack) (map[string]string, error) { return nil, nil }
func (r *recorder) pull(s Stack, _ map[string]string) error { return r.action("pull:" + s.Owner) }
func (r *recorder) rollback(s Stack) error                  { return r.action("rollback:" + s.Owner) }
func (r *recorder) postgresCheck(s Stack, p postgresParams) (postgresInfo, error) {
	return postgresInfo{Old: 18, New: 19, Key: "db", NewKey: "db-19", Databases: []string{"app"}}, r.action("pgcheck:" + p.Service + ":" + p.Image)
}
func (r *recorder) postgresCopy(s Stack, p postgresParams) (postgresCopied, error) {
	if p.Rehearse {
		return postgresCopied{}, r.action("pgrehearse:" + p.Key)
	}
	return postgresCopied{}, r.action("pgcopy:" + p.Key)
}
func (r *recorder) postgresDiscard(s Stack, volume string) error {
	return r.action("pgdiscard:" + volume)
}
func (r *recorder) discard(s Stack) error { return r.action("discard:" + s.Move.To) }
func (r *recorder) dns(s Stack, h string, dry bool) error {
	if dry {
		return r.action("dnscheck:" + h)
	}
	return r.action("dns:" + h)
}
func registered() Stack {
	file := filepath.Join(stateDir(), stacksName, "git", "compose.yml")
	s := Stack{File: &ComposeFile{Path: file, Hash: "h"}, Owner: "a", Config: json.RawMessage(`{"name":"git","services":{"db":{"image":"test"}}}`)}
	s.Meta.Placement.Nodes = []string{"a", "b"}
	return s
}

// checkedOut moves the state directory to a new one whose checkout holds
// example as the file of s, and records that revision.
func checkedOut(t *testing.T, s Stack) Stack {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("DROVER_STATE_DIR", dir)
	file := filepath.Join(dir, stacksName, "git", "compose.yml")
	if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(example), 0600); err != nil {
		t.Fatal(err)
	}
	hash, err := stackHash(file)
	if err != nil {
		t.Fatal(err)
	}
	s.File = &ComposeFile{Path: file, Hash: hash}
	return s
}
func TestRecoverFromDisk(t *testing.T) {
	for i, fail := range []string{"presync:a", "stop:a", "copy:a", "start:b"} {
		t.Run(fail, func(t *testing.T) {
			dir := t.TempDir()
			db := database{"git": registered()}
			r := &recorder{fail: fail}
			if e := cli([]string{"move", "git", "b"}, db, &store{dir: dir}, r); e == nil {
				t.Fatal("expected interruption")
			}
			recovered, e := loadDB(dir)
			if e != nil {
				t.Fatal(e)
			}
			if (recovered["git"].Owner == "b") != (i == 3) {
				t.Fatal("incorrect owner during interruption")
			}
			r = &recorder{}
			if cli([]string{"stack", "git", "apply"}, recovered, &store{dir: dir}, r) == nil || len(r.calls) != 0 {
				t.Fatal("applied during move")
			}
			if e = cli([]string{"resume", "git"}, recovered, &store{dir: dir}, r); e != nil {
				t.Fatal(e)
			}
			if !slices.Equal(r.calls, []string{"presync:a", "stop:a", "copy:a", "start:b"}[i:]) || recovered["git"].Owner != "b" || recovered["git"].Move != nil {
				t.Fatalf("unexpected recovery %v", r.calls)
			}
		})
	}
}
func TestResumeAll(t *testing.T) {
	dir := t.TempDir()
	db := database{"git": registered()}
	if cli([]string{"move", "--allow-killed", "git", "b"}, db, &store{dir: dir}, &recorder{fail: "copy:a"}) == nil {
		t.Fatal("expected interruption")
	}
	r := &recorder{}
	if e := cli([]string{"resume"}, db, &store{dir: dir}, r); e != nil || !slices.Equal(r.calls, []string{"copy:a", "start:b"}) {
		t.Fatal(r.calls, e)
	}
	if e := cli([]string{"resume"}, db, &store{dir: dir}, r); e == nil || e.Error() != "no pending migration" {
		t.Fatal(e)
	}
	if e := cli([]string{"move", "--dry-run", "git"}, db, &store{dir: dir}, r); e == nil || !strings.HasPrefix(e.Error(), "Usage") {
		t.Fatal(e)
	}
}
func TestAllowKilledFlag(t *testing.T) {
	dir := t.TempDir()
	db := database{"git": registered()}
	r := &recorder{fail: "stop:a"}
	if cli([]string{"move", "git", "b"}, db, &store{dir: dir}, r) == nil {
		t.Fatal("expected unclean stop")
	}
	r = &recorder{}
	if e := cli([]string{"resume", "git", "--allow-killed"}, db, &store{dir: dir}, r); e != nil {
		t.Fatal(e)
	}
	if !slices.Equal(r.calls, []string{"stop-allow-killed:a", "copy:a", "start:b"}) {
		t.Fatalf("unexpected calls %v", r.calls)
	}
	db = database{"git": registered()}
	r = &recorder{}
	if e := cli([]string{"move", "git", "b", "--allow-killed"}, db, &store{dir: t.TempDir()}, r); e != nil {
		t.Fatal(e)
	}
	if !slices.Contains(r.calls, "stop-allow-killed:a") {
		t.Fatalf("unexpected calls %v", r.calls)
	}
}
func TestWaitTimeoutFlag(t *testing.T) {
	dir := t.TempDir()
	db := database{"git": registered()}
	r := &recorder{fail: "start:b"}
	if cli([]string{"move", "git", "b"}, db, &store{dir: dir}, r) == nil {
		t.Fatal("expected start failure")
	}
	r = &recorder{}
	if e := cli([]string{"resume", "git", "--wait-timeout", "10m"}, db, &store{dir: dir}, r); e != nil {
		t.Fatal(e)
	}
	if !slices.Equal(r.calls, []string{"start:b:10m0s"}) {
		t.Fatalf("unexpected calls %v", r.calls)
	}
	r = &recorder{}
	if e := cli([]string{"stack", "git", "apply", "--wait-timeout", "5m"}, db, &store{dir: dir}, r); e != nil {
		t.Fatal(e)
	}
	if cli([]string{"stack", "git", "apply", "--allow-killed"}, db, &store{dir: dir}, r) == nil {
		t.Fatal("apply accepted --allow-killed")
	}
	if !slices.Equal(r.calls, []string{"start:b:5m0s"}) {
		t.Fatalf("unexpected calls %v", r.calls)
	}
}
func TestStopExitStates(t *testing.T) {
	for _, tc := range []struct {
		state       string
		allowKilled bool
		ok          bool
	}{
		{"false false 0", false, true}, {"false false 143", false, true},
		{"false false 137", false, false}, {"false false 137", true, true},
		{"false true 137", true, false}, {"false false 1", true, false}, {"true false 0", true, false},
	} {
		t.Run(fmt.Sprintf("%s-%t", tc.state, tc.allowKilled), func(t *testing.T) {
			var running, oom bool
			var code int
			if _, err := fmt.Sscanf(tc.state, "%t %t %d", &running, &oom, &code); err != nil {
				t.Fatal(err)
			}
			t.Setenv("DROVER_LOCAL_NODE", "a")
			recordCompose(t, func(nodeCtx, composeParams) error { return nil })
			fakeDocker(t, func(w http.ResponseWriter, r *http.Request, path string) {
				switch path {
				case "/containers/json":
					replyJSON(w, []map[string]string{{"Id": "c1"}})
				case "/containers/c1/json":
					replyJSON(w, map[string]any{
						"Id":     "c1",
						"State":  map[string]any{"Running": running, "OOMKilled": oom, "ExitCode": code, "FinishedAt": "2026-11-20T10:00:00Z"},
						"Config": map[string]any{"Labels": map[string]string{"com.docker.compose.service": "db"}},
					})
				default:
					unexpected(w, r)
				}
			})
			err := (remote{}).stop(registered(), tc.allowKilled)
			if tc.ok && (err == nil || !strings.Contains(err.Error(), "already has containers")) || !tc.ok && (err == nil || !strings.Contains(err.Error(), "unclean stop of c1 (service db")) {
				t.Fatal(err)
			}
		})
	}
}
func TestDryRunAndPreflightFailure(t *testing.T) {
	for _, failure := range []string{"", "preflight"} {
		dir := t.TempDir()
		db := database{"git": registered()}
		r := &recorder{fail: failure}
		args := []string{"move", "git", "b"}
		if failure == "" {
			args = append(args, "--dry-run")
		}
		e := cli(args, db, &store{dir: dir}, r)
		want := []string{"preflight"}
		if failure == "" {
			want = append(want, "file:b")
		}
		if (e != nil) != (failure != "") || !slices.Equal(r.calls, want) || db["git"].Move != nil {
			t.Fatal(r.calls, e)
		}
		if _, e = os.Stat(filepath.Join(dir, "state.json")); !os.IsNotExist(e) {
			t.Fatal("wrote a journal")
		}
	}
}
func TestFailedOwnershipCheckpoint(t *testing.T) {
	s := registered()
	s.Move = &Migration{From: "a", To: "b", Phase: "copy"}
	r := &recorder{}
	e := resume(s, r, func(Stack) error { return errors.New("disk full") }, runOptions{})
	if e == nil || !slices.Equal(r.calls, []string{"copy:a"}) {
		t.Fatal("started before durable ownership change")
	}
}
func TestDestinationVolumeLabels(t *testing.T) {
	src := volumeInfo{Name: "git_db", Labels: map[string]string{"com.docker.compose.project": "git", "com.docker.compose.volume": "db", "com.docker.compose.version": "2.39", "com.docker.compose.config-hash": "abc", "drover.transaction": "old"}}
	got := createVolumeLabels(src.Labels, "new")
	want := map[string]string{"drover.transaction": "new", "com.docker.compose.config-hash": "abc", "com.docker.compose.project": "git", "com.docker.compose.version": "2.39", "com.docker.compose.volume": "db"}
	if !maps.Equal(got, want) || src.Labels["drover.transaction"] != "old" {
		t.Fatal(got)
	}
	if got := createVolumeLabels(nil, "tx"); !maps.Equal(got, map[string]string{"drover.transaction": "tx"}) {
		t.Fatal(got)
	}
}
func TestRejectUnmanagedStorage(t *testing.T) {
	for _, config := range []string{
		`{"services":{"app":{"image":"app","volumes":[{"type":"volume","target":"/data"}]}}}`,
		`{"services":{"app":{"image":"app","volumes":[{"type":"bind","source":"/srv/data"}]}}}`,
		`{"services":{"app":{"image":"app"}},"volumes":{"db":{"name":"git_db","driver_opts":{"type":"nfs"}}}}`,
	} {
		s := registered()
		s.Config = json.RawMessage(`{"name":"git",` + config[1:])
		if _, e := s.project(); e == nil {
			t.Fatalf("accepted %s", config)
		}
	}
}

func TestComposeVersionOrder(t *testing.T) {
	for _, tc := range []struct {
		source, destination string
		ok                  bool
	}{
		{"v2.9.1", "2.10.0", true}, {"2.10.0", "2.9.1", false}, {"v2.10.0", "2.10.0", true},
		{"2.10.0", "2.10.0-rc.2", false}, {"2.10.0-rc.2", "2.10.0-rc.10", true},
		{"2.10.0+build1", "2.10.0+build2", true}, {"dev", "2.10.0", false}, {"2.10.0", "unknown", false},
	} {
		if e := compareComposeVersions(tc.source, tc.destination); (e == nil) != tc.ok {
			t.Errorf("%s -> %s: %v", tc.source, tc.destination, e)
		}
	}
}

func TestMoveVersionOverride(t *testing.T) {
	for _, dry := range []bool{true, false} {
		args := []string{"move", "git", "--skip-compose-version-check", "b"}
		want := []string{"preflight-skip-version", "file:b"}
		if dry {
			args = append(args, "--dry-run")
		} else {
			want = append(want, "presync:a", "stop:a", "copy:a", "start:b")
		}
		r := &recorder{}
		if e := cli(args, database{"git": registered()}, &store{dir: t.TempDir()}, r); e != nil || !slices.Equal(want, r.calls) {
			t.Fatal(e, r.calls)
		}
	}
}

func TestInspectImageDiagnostic(t *testing.T) {
	status, message := http.StatusNotFound, "No such image: registry.example/worker:latest"
	fakeDocker(t, func(w http.ResponseWriter, r *http.Request, path string) {
		replyError(w, status, message)
	})
	t.Setenv("DROVER_LOCAL_NODE", "n1")
	for _, want := range []string{"no such image on n1", "permission denied"} {
		_, err := inspectImageID("n1", "worker", "registry.example/worker:latest")
		if err == nil {
			t.Fatal("expected inspect error")
		}
		for _, detail := range []string{"service worker", "registry.example/worker:latest", "n1", want} {
			if !strings.Contains(err.Error(), detail) {
				t.Fatalf("missing %q in %v", detail, err)
			}
		}
		status, message = http.StatusInternalServerError, "permission denied"
	}
}

func TestDestinationPull(t *testing.T) {
	const digest = "registry.example/app@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	for _, tc := range []struct {
		mode                string
		digest              string
		dry, pulled, failed bool
	}{
		{"missing", "", false, true, false}, {"missing", "", true, false, false}, {"cached", "", false, false, false},
		{"daemon-error", "", false, false, true}, {"pull-error", "", false, true, true}, {"changed-tag", "", false, true, true},
		{"different", "", false, false, true}, {"different", digest, false, true, false}, {"different", digest, true, false, false},
		{"missing", digest, false, true, false}, {"cached", digest, false, false, false}, {"pull-error", digest, false, true, true},
	} {
		t.Run(fmt.Sprintf("%s-digest-%t-dry-%t", tc.mode, tc.digest != "", tc.dry), func(t *testing.T) {
			ref := cmp.Or(tc.digest, "registry.example/app:latest")
			pulled, tagged := false, false
			t.Setenv("DROVER_LOCAL_NODE", "dest")
			fakeDocker(t, func(w http.ResponseWriter, r *http.Request, path string) {
				q := r.URL.Query()
				switch {
				case path == "/images/registry.example/app:latest/json":
					switch {
					case tc.mode == "daemon-error":
						replyError(w, http.StatusInternalServerError, "permission denied")
					case tc.mode == "cached":
						replyJSON(w, map[string]string{"Id": "original"})
					case tagged || pulled && ref == "registry.example/app:latest":
						replyJSON(w, map[string]string{"Id": map[bool]string{true: "newer", false: "original"}[tc.mode == "changed-tag"]})
					case tc.mode == "different":
						replyJSON(w, map[string]string{"Id": "newer"})
					default:
						replyError(w, http.StatusNotFound, "No such image: registry.example/app:latest")
					}
				case path == "/images/create" && r.Method == http.MethodPost:
					sep := ":"
					if strings.HasPrefix(q.Get("tag"), "sha256:") {
						sep = "@"
					}
					if got := q.Get("fromImage") + sep + q.Get("tag"); got != ref || q.Get("platform") != "linux/amd64" {
						replyError(w, http.StatusBadRequest, "unexpected pull of "+got+" for "+q.Get("platform"))
						return
					}
					pulled = true
					if tc.mode == "pull-error" {
						replyJSON(w, map[string]any{"error": "unauthorized", "errorDetail": map[string]string{"message": "unauthorized"}})
						return
					}
					replyJSON(w, map[string]string{"status": "Downloaded newer image"})
				case path == "/images/"+ref+"/tag" && r.Method == http.MethodPost:
					if q.Get("repo") != "registry.example/app" || q.Get("tag") != "latest" {
						replyError(w, http.StatusBadRequest, "unexpected tag")
						return
					}
					tagged = true
				default:
					unexpected(w, r)
				}
			})
			err := prepareDestinationImage("dest", "app", Service{Image: "registry.example/app:latest", Platform: "linux/amd64"}, "original", tc.digest, tc.dry)
			if (err != nil) != tc.failed {
				t.Fatalf("unexpected outcome: %v", err)
			}
			if pulled != tc.pulled {
				t.Fatal("unexpected pull", pulled)
			}
		})
	}
}

func TestDestinationPullPinned(t *testing.T) {
	const repo = "registry.example/app"
	const digest = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	for _, tc := range []struct {
		name, image, pulledID string
	}{
		{"digest", repo + "@" + digest, "original"},
		{"tag-and-digest", repo + ":v1@" + digest, "original"},
		{"wrong-image-id", repo + ":v1@" + digest, "different"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("DROVER_LOCAL_NODE", "source")
			pulled := false
			fakeDocker(t, func(w http.ResponseWriter, r *http.Request, path string) {
				switch path {
				case "/images/" + tc.image + "/json":
					switch {
					case localNode("source"):
						replyJSON(w, map[string]any{
							"Id":          "original",
							"RepoDigests": []string{repo + "@sha256:" + strings.Repeat("a", 64), repo + "@" + digest},
						})
					case pulled:
						replyJSON(w, map[string]string{"Id": tc.pulledID})
					default:
						replyError(w, http.StatusNotFound, "No such image: "+tc.image)
					}
				case "/images/create":
					q := r.URL.Query()
					if q.Get("fromImage") != repo || q.Get("tag") != digest {
						replyError(w, http.StatusBadRequest, "pull did not use the pinned digest")
						return
					}
					pulled = true
					replyJSON(w, map[string]string{"status": "Pulled image"})
				default:
					unexpected(w, r)
				}
			})
			ref, err := sourceDigestRef("source", tc.image)
			if err != nil {
				t.Fatal(err)
			}
			t.Setenv("DROVER_LOCAL_NODE", "dest")
			err = prepareDestinationImage("dest", "app", Service{Image: tc.image}, "original", ref, false)
			if tc.pulledID == "original" && err != nil {
				t.Fatal(err)
			}
			if tc.pulledID != "original" && (err == nil || !strings.Contains(err.Error(), "dest has different")) {
				t.Fatalf("expected an image ID mismatch, got %v", err)
			}
			if !pulled {
				t.Fatal("did not pull the pinned image")
			}
		})
	}
}

func TestImageRepo(t *testing.T) {
	for in, want := range map[string]string{
		"postgres:18-alpine":                    "postgres",
		"docker.io/library/postgres":            "postgres",
		"registry:5000/team/app:v1":             "registry:5000/team/app",
		"registry:5000/team/app":                "registry:5000/team/app",
		"git.example/containers/pg@sha256:abcd": "git.example/containers/pg",
	} {
		if got := imageRepo(in); got != want {
			t.Errorf("%s: got %s, want %s", in, got, want)
		}
	}
}

func TestGlobalProxyRegistrationAndApply(t *testing.T) {
	dir := t.TempDir()
	stacks := filepath.Join(dir, stacksName, "proxy")
	if err := os.MkdirAll(stacks, 0700); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(stacks, "compose.yaml")
	yaml := "name: proxy\n" + example
	if err := os.WriteFile(file, []byte(yaml), 0600); err != nil {
		t.Fatal(err)
	}
	db := database{}
	r := &recorder{}
	adopt := []string{"node", "srv-a", "adopt", "proxy"}
	if err := cli([]string{"register", "proxy"}, db, &store{dir: dir}, r); err == nil || err.Error() != usage {
		t.Fatalf("register should be gone: %v", err)
	}
	for _, args := range [][]string{{"node", "srv-a", "adopt", "missing"}, {"node", "elsewhere", "adopt", "proxy"}} {
		if err := cli(args, db, &store{dir: dir}, r); err == nil {
			t.Fatalf("unexpected success %v", args)
		}
	}
	if err := cli(adopt, db, &store{dir: dir}, r); err != nil || db["proxy"].Owner != "srv-a" {
		t.Fatal(err)
	}
	if !slices.Equal(r.calls, []string{"start:srv-a"}) {
		t.Fatal("adopt did not start the stack", r.calls)
	}
	r.calls = nil
	if err := os.WriteFile(file, []byte(strings.Replace(yaml, "mode: singleton", "mode: global", 1)), 0600); err != nil {
		t.Fatal(err)
	}
	if err := cli([]string{"refresh"}, db, &store{dir: dir}, r); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(r.calls, []string{"start:srv-a", "start:srv-b"}) {
		t.Fatal("refresh did not start the changed global stack", r.calls)
	}
	r.calls = nil
	if err := cli(adopt, db, &store{dir: dir}, r); err == nil || !strings.Contains(err.Error(), "global") {
		t.Fatalf("adopted a global stack: %v", err)
	}
	if err := cli([]string{"stack", "proxy", "apply", "--node", "srv-b"}, db, &store{dir: dir}, r); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(r.calls, []string{"start:srv-b"}) || db["proxy"].Owner != "" {
		t.Fatal("unexpected global deployment", r.calls)
	}
	r.calls = nil
	if err := cli([]string{"stack", "proxy", "apply"}, db, &store{dir: dir}, r); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(r.calls, []string{"start:srv-a", "start:srv-b"}) {
		t.Fatal(r.calls)
	}
	for _, args := range [][]string{{"move", "proxy", "srv-b"}, {"stack", "proxy", "apply", "--node", "other"}} {
		if err := cli(args, db, &store{dir: dir}, r); err == nil {
			t.Fatalf("unexpected success %v", args)
		}
	}
	if err := os.WriteFile(file, []byte(yaml), 0600); err != nil {
		t.Fatal(err)
	}
	if err := cli(adopt, db, &store{dir: dir}, r); err == nil {
		t.Fatal("allowed unsafe global to singleton conversion")
	}
}
