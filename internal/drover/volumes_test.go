package drover

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func volumeStack() Stack {
	s := registered()
	s.Config = json.RawMessage(`{"name":"git","services":{"db":{"image":"test","volumes":[{"type":"volume","source":"data","target":"/data"}]}},"volumes":{"data":{"name":"git_data"}}}`)
	return s
}

func TestVolumeOwner(t *testing.T) {
	db := database{"git": volumeStack()}
	git := volumeListing{Name: "git_data", Project: "git", Key: "data"}
	stale := volumeListing{Name: "git_old", Project: "git", Key: "old"}
	for _, tc := range []struct {
		node  string
		v     volumeListing
		stack string
		key   string
		state string
	}{
		{"A", git, "git", "data", volumeCurrent},
		{"b", git, "git", "data", volumeLeftover},
		{"a", stale, "git", "old", volumeLeftover},
		{"a", volumeListing{Name: "x_data", Project: "x", Key: "data"}, "", "data", volumeOrphan},
		{"a", volumeListing{Name: "cache"}, "", "", volumeUnmanaged},
	} {
		stack, key, state := volumeOwner(db, tc.node, tc.v)
		if stack != tc.stack || key != tc.key || state != tc.state {
			t.Errorf("%s on %s: %s %s %s", tc.v.Name, tc.node, stack, key, state)
		}
	}
	moving := volumeStack()
	moving.Move = &Migration{From: "a", To: "b", Phase: "copy"}
	if _, _, state := volumeOwner(database{"git": moving}, "b", git); state != volumeMoving {
		t.Fatal(state)
	}
}

func TestVolumeActions(t *testing.T) {
	keys := func(r volumeRow) []string {
		var out []string
		for _, a := range volumeActions(r) {
			out = append(out, a.Key)
		}
		return out
	}
	stopped := []volumeUser{{Name: "git-db-1"}}
	running := []volumeUser{{Name: "git-db-1", Running: true}}
	for _, tc := range []struct {
		r    volumeRow
		want []string
	}{
		{volumeRow{State: volumeCurrent, Users: stopped}, []string{"chmod", "chown", "clear"}},
		{volumeRow{State: volumeCurrent, Users: running}, []string{"chmod", "chown"}},
		{volumeRow{State: volumeLeftover}, []string{"chmod", "chown", "clear", "remove"}},
		{volumeRow{State: volumeUnmanaged, Users: stopped}, []string{"chmod", "chown", "clear"}},
		{volumeRow{State: volumeMoving}, nil},
	} {
		if got := keys(tc.r); !slices.Equal(got, tc.want) {
			t.Errorf("%+v: %v", tc.r, got)
		}
	}
	for _, a := range volumeActions(volumeRow{Node: "a", Name: "v", State: volumeLeftover}) {
		if a.Confirm == "" {
			t.Errorf("%s: no confirmation", a.Key)
		}
		if (a.Input != "") != (a.Key == "chmod" || a.Key == "chown") {
			t.Errorf("%s: input %q", a.Key, a.Input)
		}
	}
}

func TestParseOwner(t *testing.T) {
	for in, want := range map[string][2]int{"1000": {1000, -1}, "1000:100": {1000, 100}, ":100": {-1, 100}} {
		u, g, err := parseOwner(in)
		if err != nil || u != want[0] || g != want[1] {
			t.Errorf("%s: %d %d %v", in, u, g, err)
		}
	}
	for _, in := range []string{"", ":", "root", "-1", "1:x"} {
		if _, _, err := parseOwner(in); err == nil {
			t.Errorf("%q parsed", in)
		}
	}
}

// volumesDocker serves volumes with the given users, and records removals.
func volumesDocker(t *testing.T, mounts map[string]string, users map[string][]volumeUser, removed *[]string) {
	fakeDocker(t, func(w http.ResponseWriter, r *http.Request, path string) {
		switch {
		case path == "/volumes" && r.Method == http.MethodGet:
			var vols []map[string]any
			for _, name := range []string{"git_data", "git_old", "cache"} {
				labels := map[string]string{}
				if after, ok := strings.CutPrefix(name, "git_"); ok {
					labels = map[string]string{"com.docker.compose.project": "git", "com.docker.compose.volume": after}
				}
				vols = append(vols, map[string]any{"Name": name, "Driver": "local", "Labels": labels, "Mountpoint": mounts[name]})
			}
			replyJSON(w, map[string]any{"Volumes": vols})
		case strings.HasPrefix(path, "/volumes/") && r.Method == http.MethodGet:
			name := strings.TrimPrefix(path, "/volumes/")
			replyJSON(w, map[string]any{"Name": name, "Driver": "local", "Mountpoint": mounts[name]})
		case strings.HasPrefix(path, "/volumes/") && r.Method == http.MethodDelete:
			*removed = append(*removed, strings.TrimPrefix(path, "/volumes/"))
			w.WriteHeader(http.StatusNoContent)
		case path == "/containers/json":
			var f map[string]map[string]bool
			json.Unmarshal([]byte(r.URL.Query().Get("filters")), &f)
			var items []map[string]any
			for vol, us := range users {
				for _, u := range us {
					if len(f["volume"]) > 0 && !f["volume"][vol] || f["status"]["running"] && !u.Running {
						continue
					}
					state := "exited"
					if u.Running {
						state = "running"
					}
					items = append(items, map[string]any{"Id": u.Name + "0000000000", "Names": []string{"/" + u.Name}, "State": state, "Mounts": []map[string]any{{"Type": "volume", "Name": vol}}})
				}
			}
			replyJSON(w, items)
		default:
			unexpected(w, r)
		}
	})
}

func TestVolumeCommands(t *testing.T) {
	t.Setenv("DROVER_LOCAL_NODE", "a")
	data, old := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(old, "f"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	users := map[string][]volumeUser{"git_data": {{Name: "git-db-1", Running: true}}}
	var removed []string
	volumesDocker(t, map[string]string{"git_data": data, "git_old": old, "cache": t.TempDir()}, users, &removed)
	db := database{"git": volumeStack()}

	vs, err := opVolumesList(localCtx(), none{})
	if err != nil {
		t.Fatal(err)
	}
	rows := volumeRows(db, map[string][]volumeListing{"a": vs})
	var got []string
	for _, r := range rows {
		got = append(got, r.Name+" "+r.Stack+"/"+r.Key+" "+r.State+" "+userNames(r.Users))
	}
	if want := []string{"cache / unmanaged ", "git_data git/data current git-db-1 (running)", "git_old git/old leftover "}; !slices.Equal(got, want) {
		t.Fatalf("rows %q", got)
	}

	run := func(args ...string) error {
		return cli(append([]string{"node", "a", "volume"}, args...), db, &store{dir: t.TempDir()}, &recorder{})
	}
	for _, args := range [][]string{
		{"git_data", "clear"},
		{"git_data", "remove"},
		{"git_old", "chmod", "999"},
		{"git_old", "chown", "root"},
		{"git_old", "wipe"},
		{"missing", "clear"},
	} {
		if err := run(args...); err == nil {
			t.Errorf("%v: ran", args)
		}
	}
	if err := run("git_data", "chmod", "755"); err != nil {
		t.Fatalf("chmod of a volume in use: %v", err)
	}
	if err := run("git_old", "chmod", "750"); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(filepath.Join(old, "f")); err != nil || info.Mode().Perm() != 0o750 {
		t.Fatal(info.Mode(), err)
	}
	if err := run("git_old", "clear"); err != nil {
		t.Fatal(err)
	}
	if entries, _ := os.ReadDir(old); len(entries) != 0 {
		t.Fatalf("left %v", entries)
	}
	if err := run("git_old", "remove"); err != nil || !slices.Equal(removed, []string{"git_old"}) {
		t.Fatal(removed, err)
	}
	// Stopped, the stack's own volume may be changed but not removed.
	users["git_data"][0].Running = false
	if err := run("git_data", "clear"); err != nil {
		t.Fatal(err)
	}
	if err := run("git_data", "remove"); err == nil || !strings.Contains(err.Error(), "runs on a") {
		t.Fatal(err)
	}
}
