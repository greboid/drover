package drover

import (
	"archive/tar"
	"bufio"
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"g5d.dev/drover/internal"
)

// volumeDocker serves a volume git_data at mountpoint and the running containers using it.
func volumeDocker(t *testing.T, mountpoint string, users *[]string) {
	fakeDocker(t, func(w http.ResponseWriter, r *http.Request, path string) {
		switch path {
		case "/volumes/git_data":
			replyJSON(w, map[string]any{"Name": "git_data", "Driver": "local", "Mountpoint": mountpoint})
		case "/containers/json":
			var items []map[string]any
			for _, id := range *users {
				items = append(items, map[string]any{"Id": id})
			}
			replyJSON(w, items)
		default:
			unexpected(w, r)
		}
	})
}

func TestVolumeExport(t *testing.T) {
	t.Setenv("DROVER_LOCAL_NODE", "a")
	mount := t.TempDir()
	if err := os.WriteFile(filepath.Join(mount, "data.db"), []byte("rows"), 0o600); err != nil {
		t.Fatal(err)
	}
	var users []string
	volumeDocker(t, mount, &users)
	s := registered()
	s.Config = json.RawMessage(`{"name":"git","services":{"db":{"image":"test","volumes":[{"type":"volume","source":"data","target":"/data"}]}},"volumes":{"data":{"name":"git_data"}}}`)
	dir := t.TempDir()
	if err := (&store{dir: dir}).save(database{"git": s}); err != nil {
		t.Fatal(err)
	}
	d := newDaemon(dir, &recorder{}, nil)

	// Through the client protocol, as the CLI receives it.
	client, server := net.Pipe()
	go d.handle(server)
	var msgs, data bytes.Buffer
	if err := exchange(client, client, []string{"stack", "git", "volume", "data", "export"}, splitWriter{Writer: &msgs, out: &data}); err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(&data)
	var names []string
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		names = append(names, h.Name)
	}
	if strings.Join(names, " ") != "./ data.db" {
		t.Fatalf("entries %v", names)
	}
	if !strings.Contains(msgs.String(), "exporting git_data from a") || strings.Contains(msgs.String(), "rows") {
		t.Fatalf("messages %q", msgs.String())
	}

	users = []string{"0123456789abcdef"}
	err := d.run([]string{"stack", "git", "volume", "data", "export"}, "a", splitWriter{Writer: &msgs, out: &data})
	if err == nil || !strings.Contains(err.Error(), "--live") {
		t.Fatal(err)
	}
	data.Reset()
	if err := d.run([]string{"stack", "git", "volume", "data", "export", "--live"}, "a", splitWriter{Writer: &msgs, out: &data}); err != nil || data.Len() == 0 {
		t.Fatal(data.Len(), err)
	}
	for _, args := range [][]string{
		{"stack", "git", "volume", "other", "export"},
		{"stack", "git", "volume", "data"},
		{"stack", "git", "volume", "data", "export", "--node", "b"},
	} {
		if err := d.run(args, "a", splitWriter{Writer: &msgs, out: &data}); err == nil {
			t.Errorf("%v: exported", args)
		}
	}
}

// rawStream frames p as Docker's multiplexed stdout.
func rawStream(p string) []byte {
	head := make([]byte, 8)
	head[0] = 1
	binary.BigEndian.PutUint32(head[4:], uint32(len(p)))
	return append(head, p...)
}

func TestExecCommand(t *testing.T) {
	t.Setenv("DROVER_LOCAL_NODE", "a")
	var created map[string]any
	exit := 0
	fakeDocker(t, func(w http.ResponseWriter, r *http.Request, path string) {
		switch {
		case path == "/containers/json":
			filters := r.URL.Query().Get("filters")
			if !strings.Contains(filters, "com.docker.compose.service=db") || !strings.Contains(filters, "running") {
				replyError(w, http.StatusBadRequest, "filters "+filters)
				return
			}
			replyJSON(w, []map[string]any{{"Id": "c2", "Names": []string{"/git-db-2"}}, {"Id": "c1", "Names": []string{"/git-db-1"}}})
		case path == "/containers/c1/exec":
			json.NewDecoder(r.Body).Decode(&created)
			replyJSON(w, map[string]string{"Id": "e1"})
		case path == "/exec/e1/start":
			conn, rw, err := w.(http.Hijacker).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			defer conn.Close()
			rw.WriteString("HTTP/1.1 101 UPGRADED\r\nContent-Type: application/vnd.docker.multiplexed-stream\r\nConnection: Upgrade\r\nUpgrade: tcp\r\n\r\n")
			rw.Write(rawStream("migrated\n"))
			rw.Flush()
			// Close only the write side, so unread client data cannot reset the connection.
			conn.(*net.UnixConn).CloseWrite()
			io.Copy(io.Discard, conn)
		case path == "/exec/e1/json":
			replyJSON(w, map[string]any{"ID": "e1", "ExitCode": exit})
		default:
			unexpected(w, r)
		}
	})
	dir := t.TempDir()
	if err := (&store{dir: dir}).save(database{"git": registered()}); err != nil {
		t.Fatal(err)
	}
	d := newDaemon(dir, &recorder{}, nil)
	var out bytes.Buffer
	if err := d.run([]string{"stack", "git", "exec", "db", "--user", "app", "--", "migrate", "--all"}, "a", &out); err != nil {
		t.Fatal(err)
	}
	if out.String() != "migrated\n" {
		t.Fatalf("output %q", out.String())
	}
	if created["User"] != "app" || created["Cmd"].([]any)[1] != "--all" {
		t.Fatalf("exec %v", created)
	}
	exit = 2
	if err := d.run([]string{"stack", "git", "exec", "db", "--", "migrate"}, "a", &out); err == nil || !strings.Contains(err.Error(), "exited with code 2") {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"stack", "git", "exec", "db"},
		{"stack", "git", "exec", "db", "--"},
		{"stack", "git", "exec", "web", "--", "ls"},
	} {
		if err := d.run(args, "a", &out); err == nil {
			t.Errorf("%v: ran", args)
		}
	}
}

func TestServeExport(t *testing.T) {
	mount := t.TempDir()
	if err := os.WriteFile(filepath.Join(mount, "big"), bytes.Repeat([]byte("x"), 3*exportChunkSize), 0o600); err != nil {
		t.Fatal(err)
	}
	users := []string{"0123456789abcdef"}
	volumeDocker(t, mount, &users)
	fetch := func(p exportParams) ([]byte, error) {
		client, server := net.Pipe()
		raw, _ := json.Marshal(p)
		go func() {
			defer server.Close()
			serveExport(localCtx(), server, json.NewEncoder(server), raw)
		}()
		r := bufio.NewReader(client)
		dec := json.NewDecoder(r)
		var rep nodeReply
		if err := dec.Decode(&rep); err != nil || rep.err() != nil {
			t.Fatal(err, rep.err())
		}
		stream, err := internal.VolumeStream(dec, r)
		if err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		err = readExport(stream, &out)
		return out.Bytes(), err
	}
	if _, err := fetch(exportParams{Volume: "git_data"}); err == nil || !strings.Contains(err.Error(), "running containers") {
		t.Fatal(err)
	}
	out, err := fetch(exportParams{Volume: "git_data", Live: true})
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(bytes.NewReader(out))
	if _, err := tr.Next(); err != nil {
		t.Fatal(err)
	}
	h, err := tr.Next()
	if err != nil || h.Name != "big" || h.Size != 3*exportChunkSize {
		t.Fatal(h, err)
	}
}
