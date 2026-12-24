package drover

import (
	"archive/tar"
	"bufio"
	"bytes"
	"encoding/base64"
	"encoding/gob"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"g5d.dev/drover/internal"
)

type fakeContainerFS struct {
	files   map[string]string
	dirs    []string
	putPath string
	put     map[string]string
}

func (f *fakeContainerFS) stat(p string) (map[string]any, bool) {
	if slices.Contains(f.dirs, p) {
		return map[string]any{"name": filepath.Base(p), "mode": uint32(fs.ModeDir | 0o755)}, true
	}
	if body, ok := f.files[p]; ok {
		return map[string]any{"name": filepath.Base(p), "size": len(body), "mode": 0o644}, true
	}
	return nil, false
}

func serveContainerFS(t *testing.T) *fakeContainerFS {
	f := &fakeContainerFS{files: map[string]string{"/data/app.conf": "key=1"}, dirs: []string{"/", "/data"}}
	fakeDocker(t, func(w http.ResponseWriter, r *http.Request, path string) {
		p := r.URL.Query().Get("path")
		switch {
		case path == "/containers/json":
			replyJSON(w, []map[string]any{{"Id": "c1", "Names": []string{"/git-db-1"}, "State": "exited"}})
		case path == "/containers/c1/archive" && (r.Method == http.MethodHead || r.Method == http.MethodGet):
			st, ok := f.stat(p)
			if !ok {
				replyError(w, http.StatusNotFound, "no such file")
				return
			}
			raw, _ := json.Marshal(st)
			w.Header().Set("X-Docker-Container-Path-Stat", base64.StdEncoding.EncodeToString(raw))
			if r.Method == http.MethodHead {
				return
			}
			tw := tar.NewWriter(w)
			body := f.files[p]
			tw.WriteHeader(&tar.Header{Name: filepath.Base(p), Mode: 0o644, Size: int64(len(body)), Typeflag: tar.TypeReg})
			io.WriteString(tw, body)
			tw.Close()
		case path == "/containers/c1/archive" && r.Method == http.MethodPut:
			f.putPath, f.put = p, map[string]string{}
			tr := tar.NewReader(r.Body)
			for {
				h, err := tr.Next()
				if errors.Is(err, io.EOF) {
					break
				}
				if err != nil {
					replyError(w, http.StatusBadRequest, err.Error())
					return
				}
				body, _ := io.ReadAll(tr)
				f.put[h.Name] = string(body)
			}
		default:
			unexpected(w, r)
		}
	})
	return f
}

func copyDaemon(t *testing.T) *daemon {
	t.Helper()
	t.Setenv("DROVER_LOCAL_NODE", "a")
	dir := t.TempDir()
	if err := (&store{dir: dir}).save(database{"git": registered()}); err != nil {
		t.Fatal(err)
	}
	return newDaemon(dir, &recorder{}, nil)
}

// exchangeWith runs args on d through the client protocol, as the CLI does.
func exchangeWith(d *daemon, args []string, w io.Writer) error {
	client, server := net.Pipe()
	go d.handle(server)
	defer client.Close()
	return exchange(client, client, args, w)
}

func TestCopyOut(t *testing.T) {
	serveContainerFS(t)
	d := copyDaemon(t)
	dst := filepath.Join(t.TempDir(), "local.conf")
	var msgs bytes.Buffer
	cc := &copyClient{Writer: &msgs, dst: dst}
	if err := cc.wait(exchangeWith(d, []string{"stack", "git", "cp", "db:/data/app.conf", dst}, cc)); err != nil {
		t.Fatal(err, msgs.String())
	}
	if raw, err := os.ReadFile(dst); err != nil || string(raw) != "key=1" {
		t.Fatalf("%q %v", raw, err)
	}
	var tarOut bytes.Buffer
	if err := exchangeWith(d, []string{"stack", "git", "cp", "db:/data/app.conf", "-"}, splitWriter{Writer: &msgs, out: &tarOut}); err != nil {
		t.Fatal(err)
	}
	if h, err := tar.NewReader(&tarOut).Next(); err != nil || h.Name != "app.conf" {
		t.Fatal(h, err)
	}
	if err := exchangeWith(d, []string{"stack", "git", "cp", "db:/missing", "-"}, splitWriter{Writer: &msgs, out: &tarOut}); err == nil {
		t.Fatal("copied a missing path")
	}
}

func TestCopyIn(t *testing.T) {
	f := serveContainerFS(t)
	d := copyDaemon(t)
	src := filepath.Join(t.TempDir(), "new.conf")
	if err := os.WriteFile(src, []byte("key=2"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		dst, dir, name string
	}{
		{"db:/data", "/data", "new.conf"},
		{"db:/data/renamed.conf", "/data", "renamed.conf"},
	} {
		args := []string{"stack", "git", "cp", src, tc.dst}
		c, _ := parseCommand(args)
		sent, w, finish, err := copyArgs(c, args)
		if err != nil {
			t.Fatal(err)
		}
		if slices.Contains(sent, src) {
			t.Fatalf("sent the local path: %v", sent)
		}
		u := w.(uploadClient)
		var msgs bytes.Buffer
		if err := finish(exchangeWith(d, sent, uploadClient{Writer: &msgs, up: u.up})); err != nil {
			t.Fatal(tc.dst, err)
		}
		if f.putPath != tc.dir || f.put[tc.name] != "key=2" {
			t.Fatalf("%s: put %s %v", tc.dst, f.putPath, f.put)
		}
		if !strings.Contains(msgs.String(), "copied to db:") {
			t.Fatalf("messages %q", msgs.String())
		}
	}
	// A tar on stdin extracts into a directory.
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	tw.WriteHeader(&tar.Header{Name: "x", Mode: 0o644, Size: 1, Typeflag: tar.TypeReg})
	tw.Write([]byte("y"))
	tw.Close()
	var msgs bytes.Buffer
	if err := exchangeWith(d, []string{"stack", "git", "cp", "-", "db:/data"}, uploadClient{Writer: &msgs, up: bytes.NewReader(buf.Bytes())}); err != nil || f.put["x"] != "y" {
		t.Fatal(f.put, err)
	}
	if err := exchangeWith(d, []string{"stack", "git", "cp", "-", "db:/data/app.conf"}, uploadClient{Writer: &msgs, up: bytes.NewReader(buf.Bytes())}); err == nil {
		t.Fatal("extracted a tar onto a file")
	}
	for _, args := range [][]string{
		{"stack", "git", "cp", "a", "b"},
		{"stack", "git", "cp", "db:/a", "db:/b"},
		{"stack", "git", "cp", "web:/a", "-"},
		{"stack", "git", "cp", "db:relative", "-"},
	} {
		if err := exchangeWith(d, args, splitWriter{Writer: &msgs, out: io.Discard}); err == nil {
			t.Errorf("%v: copied", args)
		}
	}
}

func TestServeCopy(t *testing.T) {
	f := serveContainerFS(t)
	p := copyParams{Project: "git", Service: "db", Path: "/data/app.conf"}
	raw, _ := json.Marshal(p)
	client, server := net.Pipe()
	go func() {
		defer server.Close()
		serveCopyOut(localCtx(), server, json.NewEncoder(server), raw)
	}()
	r := bufio.NewReader(client)
	dec := json.NewDecoder(r)
	var rep nodeReply
	if err := dec.Decode(&rep); err != nil || rep.err() != nil || !strings.Contains(string(rep.Result), `"Exists":true`) {
		t.Fatal(string(rep.Result), err, rep.err())
	}
	stream, err := internal.VolumeStream(dec, r)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := readExport(stream, &out); err != nil || !strings.Contains(out.String(), "key=1") {
		t.Fatal(err)
	}

	// Copy in: the node acknowledges, reads gob chunks and replies with the result.
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	tw.WriteHeader(&tar.Header{Name: "z", Mode: 0o644, Size: 2, Typeflag: tar.TypeReg})
	tw.Write([]byte("zz"))
	tw.Close()
	p.Path = "/data"
	raw, _ = json.Marshal(p)
	client, server = net.Pipe()
	go func() {
		defer server.Close()
		sdec := json.NewDecoder(server)
		var req nodeRequest
		if err := sdec.Decode(&req); err != nil {
			return
		}
		serveCopyIn(localCtx(), server, sdec, json.NewEncoder(server), req.Params)
	}()
	if err := json.NewEncoder(client).Encode(nodeRequest{Op: "container.copy-in", Params: raw}); err != nil {
		t.Fatal(err)
	}
	r = bufio.NewReader(client)
	dec = json.NewDecoder(r)
	if err := dec.Decode(&rep); err != nil || rep.err() != nil {
		t.Fatal(err, rep.err())
	}
	enc := gob.NewEncoder(client)
	go func() {
		enc.Encode(exportChunk{Data: buf.Bytes()})
		enc.Encode(exportChunk{Done: true})
	}()
	stream, err = internal.VolumeStream(dec, r)
	if err != nil {
		t.Fatal(err)
	}
	var result exportChunk
	if err := stream.Decode(&result); err != nil || result.Error != "" || f.put["z"] != "zz" {
		t.Fatal(err, result.Error, f.put)
	}
}
