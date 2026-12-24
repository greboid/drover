package drover

import (
	"archive/tar"
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"g5d.dev/drover/internal"
)

func fileTar(t *testing.T, name, body string) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o600, Uid: os.Getuid(), Gid: os.Getgid(), Size: int64(len(body)), Typeflag: tar.TypeReg}); err != nil {
		t.Fatal(err)
	}
	io.WriteString(tw, body)
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// importVolume makes the data of git_data, holding old, and returns its directory.
func importVolume(t *testing.T) string {
	t.Helper()
	mount := filepath.Join(t.TempDir(), "_data")
	if err := os.Mkdir(mount, 0o751); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mount, "old"), []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	return mount
}

func volumeFiles(t *testing.T, mount string) string {
	t.Helper()
	items, err := os.ReadDir(mount)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range items {
		names = append(names, e.Name())
	}
	return strings.Join(names, " ")
}

func TestImportCommand(t *testing.T) {
	good := fileTar(t, "data/new", "new")
	running := []containerStatus{{Project: "git", Service: "db", State: "running"}}
	strip := []string{"--strip-components", "1"}
	for _, tc := range []struct {
		name       string
		tar        []byte
		args       []string
		containers []containerStatus
		users      []string
		fail       string
		move       bool
		err        string
		files      string
		calls      []string
	}{
		{name: "running", tar: good, args: strip, containers: running, files: "new", calls: []string{"halt:a", "start:a"}},
		{name: "stopped", tar: good, args: strip, containers: []containerStatus{{Project: "git", State: "exited"}}, files: "new"},
		{name: "unstripped", tar: good, files: "data"},
		{name: "cut short", tar: good[:600], args: strip, containers: running, err: "git_data is unchanged", files: "old"},
		{name: "halt fails", tar: good, args: strip, containers: running, fail: "halt:a", err: "git_data is unchanged", files: "old", calls: []string{"halt:a", "start:a"}},
		{name: "in use", tar: good, args: strip, containers: running, users: []string{"0123456789abcdef"}, err: "used by running containers", files: "old", calls: []string{"halt:a", "start:a"}},
		{name: "start fails", tar: good, args: strip, containers: running, fail: "start:a", err: "start git on a", files: "new", calls: []string{"halt:a", "start:a"}},
		{name: "moving", tar: good, move: true, err: errMovePending.Error(), files: "old"},
		{name: "other node", tar: good, args: []string{"--node", "c"}, err: "does not run on c", files: "old"},
		{name: "no upload", err: "client that uploads", files: "old"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("DROVER_LOCAL_NODE", "a")
			mount := importVolume(t)
			volumeDocker(t, mount, &tc.users)
			stubContainers(t, map[string][]containerStatus{"a": tc.containers})
			msgs := captureOutput(t)
			if tc.tar != nil {
				output = uploadClient{Writer: msgs, up: bytes.NewReader(tc.tar)}
			}
			s := withData()
			if tc.move {
				s.Move = &Migration{From: "a", To: "b", ID: "x"}
			}
			db := database{"git": s}
			rec := &recorder{fail: tc.fail}
			err := cli(append([]string{"stack", "git", "volume", "data", "import"}, tc.args...), db, &store{dir: t.TempDir()}, rec)
			if tc.err == "" && err != nil || tc.err != "" && (err == nil || !strings.Contains(err.Error(), tc.err)) {
				t.Fatalf("error %v, output %s", err, msgs)
			}
			if got := volumeFiles(t, mount); got != tc.files {
				t.Errorf("volume holds %q", got)
			}
			if !slices.Equal(rec.calls, tc.calls) {
				t.Errorf("calls %v", rec.calls)
			}
			if got := volumeFiles(t, filepath.Dir(mount)); got != "_data" {
				t.Errorf("left %q beside the volume", got)
			}
			if pending := len(db["git"].Pending) > 0; pending != (tc.fail == "start:a") {
				t.Errorf("pending %v", db["git"].Pending)
			}
			// The tar has no entry for the root, so it keeps its mode.
			if info, err := os.Stat(mount); err != nil || info.Mode().Perm() != 0o751 {
				t.Errorf("root: %v %v", info, err)
			}
		})
	}
}

func TestImportReplacesLeftover(t *testing.T) {
	mount := importVolume(t)
	var users []string
	volumeDocker(t, mount, &users)
	staged := filepath.Join(filepath.Dir(mount), importName)
	if err := os.MkdirAll(filepath.Join(staged, "stale"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := stageImport(localCtx(), importParams{Volume: "git_data"}, bytes.NewReader(fileTar(t, "new", "new"))); err != nil {
		t.Fatal(err)
	}
	if got := volumeFiles(t, staged); got != "new" {
		t.Fatalf("staged %q", got)
	}
}

func TestServeImport(t *testing.T) {
	mount := importVolume(t)
	var users []string
	volumeDocker(t, mount, &users)
	send := func(volume string) importResult {
		raw, _ := json.Marshal(importParams{Volume: volume})
		client, server := net.Pipe()
		defer client.Close()
		go func() {
			defer server.Close()
			dec := json.NewDecoder(server)
			var req nodeRequest
			if err := dec.Decode(&req); err == nil {
				serveImport(localCtx(), server, dec, json.NewEncoder(server), req.Params)
			}
		}()
		if err := json.NewEncoder(client).Encode(nodeRequest{Op: "volume.import", Params: raw}); err != nil {
			t.Fatal(err)
		}
		r := bufio.NewReader(client)
		dec := json.NewDecoder(r)
		var rep nodeReply
		if err := dec.Decode(&rep); err != nil || rep.err() != nil {
			t.Fatal(err, rep.err())
		}
		out := newChunkStream(client)
		_, err := out.Write(fileTar(t, "new", strings.Repeat("x", 3<<20)))
		if err := out.close(err); err != nil {
			t.Fatal(err)
		}
		stream, err := internal.VolumeStream(dec, r)
		if err != nil {
			t.Fatal(err)
		}
		var result importResult
		if err := stream.Decode(&result); err != nil {
			t.Fatal(err)
		}
		return result
	}
	if r := send("git_data"); r.Error != "" || r.Stats.Entries != 1 || r.Stats.Bytes != 3<<20 {
		t.Fatalf("%+v", r)
	}
	if got := volumeFiles(t, mount); got != "old" {
		t.Fatalf("staging changed the volume: %q", got)
	}
	// The whole upload is read before an error is returned.
	if r := send("missing"); r.Error == "" {
		t.Fatal("imported into a missing volume")
	}
}

func TestImportGrantAndLock(t *testing.T) {
	for want, args := range map[string][]string{
		"stack volume import": {"stack", "git", "volume", "data", "import", "--node", "a"},
		"stack volume":        {"stack", "git", "volume", "data", "export"},
	} {
		if got := commandName(args); got != want {
			t.Errorf("%v needs %q", args, got)
		}
	}
	if ok, err := unlockedCommand([]string{"stack", "git", "volume", "data", "import"}, t.TempDir(), io.Discard); ok {
		t.Fatal("import ran without the cluster lock:", err)
	}
}

// endless is an upload that never finishes by itself.
type endless struct{}

func (endless) Read(p []byte) (int, error) { return len(p), nil }

func TestRefusedUploadReportsError(t *testing.T) {
	d := copyDaemon(t)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	go d.serve(l)
	for range 20 {
		c, err := net.Dial("tcp", l.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		err = exchange(c, c, []string{"stack", "missing", "cp", "-", "db:/data"}, uploadClient{Writer: io.Discard, up: endless{}})
		c.Close()
		if err == nil || strings.Contains(err.Error(), "daemon connection") {
			t.Fatal(err)
		}
	}
}

// crashing stands in for a daemon that dies at a step.
type crashing struct {
	*recorder
	at string
}

func (c crashing) halt(s Stack) error {
	c.recorder.halt(s)
	if c.at == "halt" {
		panic("killed")
	}
	return nil
}

func (c crashing) start(Stack, time.Duration) error { panic("killed") }

func TestInterruptedImportRestarts(t *testing.T) {
	for at, files := range map[string]string{"halt": "old", "start": "new"} {
		t.Run(at, func(t *testing.T) {
			t.Setenv("DROVER_LOCAL_NODE", "a")
			mount := importVolume(t)
			var users []string
			volumeDocker(t, mount, &users)
			stubContainers(t, map[string][]containerStatus{"a": {{Project: "git", Service: "db", State: "running"}}})
			output = uploadClient{Writer: captureOutput(t), up: bytes.NewReader(fileTar(t, "new", "new"))}
			dir := t.TempDir()
			db := database{"git": withData()}
			func() {
				defer func() { recover() }()
				cli([]string{"stack", "git", "volume", "data", "import"}, db, &store{dir: dir}, crashing{&recorder{}, at})
				t.Error("not interrupted")
			}()
			if got := volumeFiles(t, mount); got != files {
				t.Errorf("volume holds %q", got)
			}
			saved, err := readState(dir)
			if err != nil || !slices.Equal(saved.Stacks["git"].Pending, []string{"a"}) {
				t.Fatalf("pending %v, %v", saved.Stacks["git"].Pending, err)
			}
			r := &recorder{}
			st := &store{dir: dir, state: saved}
			none := func(string) ([]string, error) { return nil, nil }
			if err := reconcileRefresh(saved.Stacks, saved.Stacks, []string{"a"}, r, none, st.writer(saved.Stacks), selection{}); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(r.calls, []string{"start:a"}) || len(saved.Stacks["git"].Pending) != 0 {
				t.Fatalf("calls %v, pending %v", r.calls, saved.Stacks["git"].Pending)
			}
		})
	}
}

func TestRemoveStaleImports(t *testing.T) {
	mount := importVolume(t)
	staged := filepath.Join(filepath.Dir(mount), importName)
	if err := os.Mkdir(staged, 0o700); err != nil {
		t.Fatal(err)
	}
	fakeDocker(t, func(w http.ResponseWriter, r *http.Request, path string) {
		if path != "/volumes" {
			unexpected(w, r)
			return
		}
		replyJSON(w, map[string]any{"Volumes": []any{map[string]any{"Name": "git_data", "Driver": "local", "Mountpoint": mount}}})
	})
	if err := removeStaleImports(localCtx()); err != nil {
		t.Fatal(err)
	}
	if got := volumeFiles(t, filepath.Dir(mount)); got != "_data" || volumeFiles(t, mount) != "old" {
		t.Fatalf("left %q", got)
	}
}
