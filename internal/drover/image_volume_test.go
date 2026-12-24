package drover

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestEmptyImageVolumeAfterShutdown(t *testing.T) {
	host := "test-source"
	dir := t.TempDir()
	data := filepath.Join(dir, "volume")
	if err := os.Mkdir(data, 0700); err != nil {
		t.Fatal(err)
	}
	name := strings.Repeat("a", 64)
	t.Setenv("DROVER_LOCAL_NODE", host)
	fakeDocker(t, func(w http.ResponseWriter, r *http.Request, path string) {
		switch {
		case path == "/containers/json":
			replyJSON(w, []map[string]string{{"Id": "c1"}})
		case path == "/containers/c1/json":
			replyJSON(w, map[string]any{
				"Id":     "c1",
				"Image":  "imageid",
				"State":  map[string]any{"ExitCode": 0},
				"Config": map[string]any{"Labels": map[string]string{"com.docker.compose.service": "db"}},
				"Mounts": []map[string]string{{"Type": "volume", "Name": name, "Source": data, "Destination": "/data"}},
			})
		case strings.HasPrefix(path, "/images/"):
			replyJSON(w, map[string]any{"Id": "imageid", "Config": map[string]any{"Volumes": map[string]any{"/data": map[string]any{}}}})
		case path == "/volumes/"+name:
			replyJSON(w, map[string]string{"Name": name, "Driver": "local", "Mountpoint": data})
		default:
			unexpected(w, r)
		}
	})
	writeOnStop := false
	recordCompose(t, func(_ nodeCtx, p composeParams) error {
		switch p.Action {
		case "stop":
			if writeOnStop {
				return os.WriteFile(filepath.Join(data, ".saved"), nil, 0600)
			}
		case "down":
			return os.WriteFile(filepath.Join(dir, "down"), nil, 0600)
		}
		return nil
	})
	s := registered()
	s.Owner = host
	p, err := s.project()
	if err != nil {
		t.Fatal(err)
	}
	if err = checkMounts(host, p, []string{"c1"}, nil); err == nil {
		t.Fatal("accepted unlisted image volume")
	}
	s.Meta.State.EmptyImageVolumes = map[string][]string{"db": {"/data"}}
	if err = checkMounts(host, p, []string{"c1"}, s.Meta.State.EmptyImageVolumes); err != nil {
		t.Fatal(err)
	}
	writeOnStop = true
	if err = (remote{}).stop(s, false); err == nil || !strings.Contains(err.Error(), "contains data") {
		t.Fatal(err)
	}
	if _, err = os.Stat(filepath.Join(dir, "down")); !os.IsNotExist(err) {
		t.Fatal("detached a nonempty volume")
	}
}

func TestEmptyImageVolumeNestedMount(t *testing.T) {
	host := "test-source"
	dir := t.TempDir()
	data := filepath.Join(dir, "volume")
	if err := os.MkdirAll(filepath.Join(data, "18", "docker"), 0700); err != nil {
		t.Fatal(err)
	}
	name := strings.Repeat("a", 64)
	t.Setenv("DROVER_LOCAL_NODE", host)
	fakeDocker(t, func(w http.ResponseWriter, r *http.Request, path string) {
		switch {
		case path == "/containers/json":
			replyJSON(w, []map[string]string{{"Id": "c1"}})
		case strings.HasPrefix(path, "/images/"):
			replyJSON(w, map[string]any{"Id": "imageid", "Config": map[string]any{"Volumes": map[string]any{"/var/lib/postgresql": map[string]any{}}}})
		case path == "/volumes/"+name:
			replyJSON(w, map[string]string{"Name": name, "Driver": "local", "Mountpoint": data})
		default:
			unexpected(w, r)
		}
	})
	m := containerMount{Type: "volume", Name: name, Source: data, Destination: "/var/lib/postgresql"}
	nested := []string{"/var/lib/postgresql", "/var/lib/postgresql/18/docker", "/var/lib/postgresqlx/18"}
	if err := verifyEmptyImageVolume(host, "imageid", "c1", m, nested); err != nil {
		t.Fatal(err)
	}
	if err := verifyEmptyImageVolume(host, "imageid", "c1", m, nil); err == nil {
		t.Fatal("accepted mountpoint directories without a nested mount")
	}
	for _, f := range []string{"18/docker/.x", "18/x", ".x"} {
		path := filepath.Join(data, f)
		if err := os.WriteFile(path, nil, 0600); err != nil {
			t.Fatal(err)
		}
		if err := verifyEmptyImageVolume(host, "imageid", "c1", m, nested); err == nil || !strings.Contains(err.Error(), "contains data") {
			t.Fatalf("%s: %v", f, err)
		}
		os.Remove(path)
	}
	if err := os.Remove(filepath.Join(data, "18", "docker")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/", filepath.Join(data, "18", "docker")); err != nil {
		t.Fatal(err)
	}
	if err := verifyEmptyImageVolume(host, "imageid", "c1", m, nested); err == nil {
		t.Fatal("accepted symlinked mountpoint")
	}
}
