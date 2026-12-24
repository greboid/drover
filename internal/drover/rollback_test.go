package drover

import (
	"encoding/json"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"
)

// imageStore is a fake Docker image store keyed by short reference.
type imageStore struct {
	images map[string]string
	// pulled is the ID each reference has after a pull.
	pulled map[string]string
	pulls  []string
	// containers maps each project to the image ID its db service runs.
	containers map[string]string
}

func update(s Stack) error {
	before, err := (remote{}).images(s)
	if err != nil {
		return err
	}
	return (remote{}).pull(s, before)
}

func shortRef(ref string) string {
	ref = strings.TrimPrefix(ref, "docker.io/library/")
	return strings.TrimSuffix(ref, ":latest")
}

func fakeImages(t *testing.T, images, pulled map[string]string) *imageStore {
	t.Helper()
	st := &imageStore{images: images, pulled: pulled}
	fakeDocker(t, func(w http.ResponseWriter, r *http.Request, path string) {
		q := r.URL.Query()
		switch {
		case path == "/containers/json":
			list := []map[string]any{}
			for project, id := range st.containers {
				image := "test"
				if st.images[image] != id {
					image = id
				}
				list = append(list, map[string]any{"Id": project, "Image": image, "ImageID": id, "State": "running",
					"Labels": map[string]string{"com.docker.compose.project": project, "com.docker.compose.service": "db"}})
			}
			replyJSON(w, list)
		case path == "/images/create" && r.Method == http.MethodPost:
			ref := q.Get("fromImage") + ":" + q.Get("tag")
			st.pulls = append(st.pulls, ref)
			st.images[shortRef(ref)] = st.pulled[shortRef(ref)]
			replyJSON(w, map[string]string{"status": "Downloaded newer image"})
		case strings.HasPrefix(path, "/images/") && strings.HasSuffix(path, "/json") && r.Method == http.MethodGet:
			name := strings.TrimSuffix(strings.TrimPrefix(path, "/images/"), "/json")
			id, ok := st.images[name]
			if !ok && slices.Contains(slices.Collect(maps.Values(st.images)), name) {
				id, ok = name, true
			}
			if !ok {
				replyError(w, http.StatusNotFound, "No such image: "+name)
				return
			}
			replyJSON(w, map[string]any{"Id": id})
		case strings.HasPrefix(path, "/images/") && strings.HasSuffix(path, "/tag") && r.Method == http.MethodPost:
			source := strings.TrimSuffix(strings.TrimPrefix(path, "/images/"), "/tag")
			id, ok := st.images[source]
			if !ok {
				id = source
			}
			st.images[shortRef(q.Get("repo")+":"+q.Get("tag"))] = id
			w.WriteHeader(http.StatusCreated)
		default:
			unexpected(w, r)
		}
	})
	return st
}

func TestPullKeepsReplacedImages(t *testing.T) {
	t.Setenv("DROVER_LOCAL_NODE", "a")
	images := fakeImages(t, map[string]string{"test": "sha256:old", "tool": "sha256:tool"}, map[string]string{"test": "sha256:new", "tool": "sha256:tool"})
	s := registered()
	s.Config = json.RawMessage(`{"name":"git","services":{"db":{"image":"test"}},"jobs":{"backup":{"image":"tool"}}}`)
	if err := update(s); err != nil {
		t.Fatal(err)
	}
	if got := images.images[rollbackRef("git", "test")]; got != "sha256:old" {
		t.Fatalf("kept %q for test", got)
	}
	if _, ok := images.images[rollbackRef("git", "tool")]; ok {
		t.Fatal("kept an unchanged image")
	}
	if err := (remote{}).rollback(s); err != nil {
		t.Fatal(err)
	}
	if images.images["test"] != "sha256:old" || images.images[rollbackRef("git", "test")] != "sha256:new" {
		t.Fatalf("after rollback %v", images.images)
	}
	// A second rollback swaps back.
	if err := (remote{}).rollback(s); err != nil {
		t.Fatal(err)
	}
	if images.images["test"] != "sha256:new" {
		t.Fatalf("after second rollback %v", images.images)
	}
}

func TestRollbackWithoutKeptImages(t *testing.T) {
	t.Setenv("DROVER_LOCAL_NODE", "a")
	fakeImages(t, map[string]string{"test": "sha256:old"}, nil)
	if err := (remote{}).rollback(registered()); err == nil || !strings.Contains(err.Error(), "no images replaced") {
		t.Fatal(err)
	}
}

func TestRollbackSharedImage(t *testing.T) {
	t.Setenv("DROVER_LOCAL_NODE", "a")
	const old, updated = "sha256:old", "sha256:new"
	st := fakeImages(t, map[string]string{"test": old, "job": old}, map[string]string{"test": updated, "job": updated})
	st.containers = map[string]string{"git": old, "web": old}
	previous := projectStatuses
	projectStatuses = func(h string) ([]containerStatus, error) {
		return call[[]containerStatus](h, "projects.status", nil)
	}
	t.Cleanup(func() { projectStatuses = previous })
	db := database{}
	file := checkedOut(t, registered()).File
	for _, name := range []string{"git", "web"} {
		s := registered()
		s.File = file
		s.Config = json.RawMessage(`{"name":"` + name + `","services":{"db":{"image":"test"}},"jobs":{"backup":{"image":"job"}}}`)
		db[name] = s
	}
	recordCompose(t, func(_ nodeCtx, p composeParams) error {
		st.containers[p.Project] = st.images["test"]
		return nil
	})
	run := func(args ...string) {
		t.Helper()
		if err := cli(args, db, &store{dir: t.TempDir()}, remote{}); err != nil {
			t.Fatal(err)
		}
	}
	running := func(git, web string) {
		t.Helper()
		if st.containers["git"] != git || st.containers["web"] != web {
			t.Fatalf("running %v, want git %s and web %s", st.containers, git, web)
		}
	}

	run("update")
	running(updated, updated)
	for _, name := range []string{"git", "web"} {
		for _, image := range []string{"test", "job"} {
			if got := st.images[rollbackRef(name, image)]; got != old {
				t.Errorf("kept %q of %s for %s", got, image, name)
			}
		}
	}

	var out strings.Builder
	defer redirect(&out)()
	run("stack", "git", "rollback")
	running(old, updated)
	if !strings.Contains(out.String(), "also used by web") {
		t.Errorf("no warning about web in %q", out.String())
	}
	run("stack", "web", "rollback")
	running(old, old)
	run("stack", "git", "rollback")
	running(updated, old)

	// Stacks updated one at a time keep what they ran, not what was tagged.
	st.containers = map[string]string{"git": old, "web": old}
	st.images = map[string]string{"test": old, "job": old}
	run("stack", "git", "update")
	run("stack", "web", "update")
	running(updated, updated)
	if got := st.images[rollbackRef("web", "test")]; got != old {
		t.Errorf("kept %q for web", got)
	}
}

func TestRollbackCommand(t *testing.T) {
	db := database{"git": registered()}
	r := &recorder{}
	if err := cli([]string{"stack", "git", "rollback"}, db, &store{dir: t.TempDir()}, r); err != nil {
		t.Fatal(err)
	}
	if want := []string{"rollback:a", "start:a"}; !slices.Equal(r.calls, want) {
		t.Fatalf("calls %v", r.calls)
	}
	r = &recorder{fail: "rollback:a"}
	if err := cli([]string{"stack", "git", "rollback"}, db, &store{dir: t.TempDir()}, r); err == nil || !slices.Equal(r.calls, []string{"rollback:a"}) {
		t.Fatal(r.calls, err)
	}
}
