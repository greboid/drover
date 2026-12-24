package drover

import (
	"archive/tar"
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"g5d.dev/drover/internal"
)

// filesVolume makes the data of git_data, with links inside and out of it.
func filesVolume(t *testing.T) string {
	t.Helper()
	t.Setenv("DROVER_LOCAL_NODE", "a")
	outside := t.TempDir()
	mount := filepath.Join(outside, "_data")
	for _, dir := range []string{mount, filepath.Join(mount, "conf"), filepath.Join(mount, "conf", "sub")} {
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for name, body := range map[string]string{
		filepath.Join(outside, "secret"):     "secret",
		filepath.Join(mount, "a.log"):        "one\ntwo\n",
		filepath.Join(mount, "bin"):          "\x00\x01",
		filepath.Join(mount, "empty"):        "",
		filepath.Join(mount, "conf/app.ini"): "key=1",
	} {
		if err := os.WriteFile(name, []byte(body), 0o640); err != nil {
			t.Fatal(err)
		}
	}
	for name, target := range map[string]string{"latest": "conf/sub/../app.ini", "dir": "conf", "up": "../secret", "abs": "/etc/passwd", "loop": "loop"} {
		if err := os.Symlink(target, filepath.Join(mount, name)); err != nil {
			t.Fatal(err)
		}
	}
	if err := syscall.Mkfifo(filepath.Join(mount, "pipe"), 0o600); err != nil {
		t.Fatal(err)
	}
	fakeDocker(t, func(w http.ResponseWriter, r *http.Request, path string) {
		vol := map[string]any{"Name": "git_data", "Driver": "local", "Mountpoint": mount}
		switch path {
		case "/volumes":
			replyJSON(w, map[string]any{"Volumes": []any{vol}})
		case "/volumes/git_data":
			replyJSON(w, vol)
		case "/containers/json":
			replyJSON(w, []any{})
		default:
			unexpected(w, r)
		}
	})
	return mount
}

func TestVolumeFiles(t *testing.T) {
	filesVolume(t)
	list := func(p string) volumeFilesReport {
		t.Helper()
		r, err := opVolumeFiles(localCtx(), volumeFileParams{Volume: "git_data", Path: p})
		if err != nil {
			t.Fatal(p, err)
		}
		return r
	}
	names := func(r volumeFilesReport) string {
		var out []string
		for _, f := range r.Files {
			out = append(out, f.Name)
		}
		return strings.Join(out, " ")
	}
	r := list("/")
	if got := names(r); r.Entry.Type != "dir" || got != "conf a.log abs bin dir empty latest loop pipe up" {
		t.Errorf("root: %q %+v", got, r.Entry)
	}
	// Paths cannot leave the volume.
	if got := names(list("/../../conf")); got != "sub app.ini" {
		t.Errorf("conf: %q", got)
	}
	if got := names(list("dir")); got != "sub app.ini" {
		t.Errorf("dir: %q", got)
	}
	for p, want := range map[string]string{"a.log": "one\ntwo\n", "latest": "key=1", "dir/app.ini": "key=1", "empty": ""} {
		if r := list(p); r.Text == nil || *r.Text != want || r.Entry.Type != "file" || r.Entry.Mode.Perm() != 0o640 {
			t.Errorf("%s: %+v", p, r)
		}
	}
	if r := list("bin"); r.Text != nil || r.Entry.Size != 2 {
		t.Errorf("bin: %+v", r)
	}
	for p, target := range map[string]string{"up": "../secret", "abs": "/etc/passwd", "loop": "loop"} {
		if r := list(p); r.Entry.Type != "symlink" || r.Entry.Target != target || r.Text != nil {
			t.Errorf("%s: %+v", p, r)
		}
	}
	if r := list("pipe"); r.Entry.Type != "fifo" {
		t.Errorf("pipe: %+v", r)
	}
	if _, err := opVolumeFiles(localCtx(), volumeFileParams{Volume: "git_data", Path: "gone"}); !errors.Is(err, os.ErrNotExist) {
		t.Error(err)
	}
}

func TestVolumeFilesMountOptions(t *testing.T) {
	mount, running := t.TempDir(), false
	fakeDocker(t, func(w http.ResponseWriter, r *http.Request, path string) {
		if path == "/containers/json" {
			items := []map[string]any{}
			if running {
				items = append(items, map[string]any{"Id": "0123456789abcdef"})
			}
			replyJSON(w, items)
			return
		}
		replyJSON(w, map[string]any{"Name": "nfs", "Driver": "local", "Mountpoint": mount, "Options": map[string]string{"type": "nfs"}})
	})
	p := volumeFileParams{Volume: "nfs"}
	if _, err := opVolumeFiles(localCtx(), p); err == nil || !strings.Contains(err.Error(), "mount options") {
		t.Fatal(err)
	}
	if err := writeVolumeFile(localCtx(), volumeUploadParams{Volume: "nfs", Path: "/x"}, strings.NewReader("x")); err == nil {
		t.Fatal("wrote beneath an unmounted volume")
	}
	running = true
	if _, err := opVolumeFiles(localCtx(), p); err != nil {
		t.Fatal(err)
	}
}

func TestPreviewText(t *testing.T) {
	long := strings.Repeat("a", volumePreviewSize-1) + "é"
	if s, cut := previewText([]byte(long)); s == nil || !cut || len(*s) != volumePreviewSize-1 {
		t.Error("a character split by the limit")
	}
	if s, cut := previewText([]byte("é")); s == nil || cut || *s != "é" {
		t.Error("short text")
	}
	if s, _ := previewText([]byte("\xff\xfe")); s != nil {
		t.Error("binary shown as text")
	}
	if s, _ := previewText(bytes.Repeat([]byte{0xff}, volumePreviewSize+1)); s != nil {
		t.Error("long binary shown as text")
	}
}

// infoWriter collects a download and the info ahead of it.
type infoWriter struct {
	bytes.Buffer
	msgs collector
}

func (w *infoWriter) send(m message)  { w.msgs.send(m) }
func (w *infoWriter) data() io.Writer { return &w.Buffer }

func TestVolumeDownload(t *testing.T) {
	filesVolume(t)
	get := func(p string) (*infoWriter, downloadInfo, error) {
		t.Helper()
		w := &infoWriter{}
		ok, err := unlockedCommand([]string{"node", "a", "volume", "git_data", "download", p}, t.TempDir(), w)
		if !ok {
			t.Fatal("download takes the cluster lock")
		}
		var info downloadInfo
		if len(w.msgs) > 0 {
			json.Unmarshal(w.msgs[0].Data, &info)
		}
		return w, info, err
	}
	if w, info, err := get("/latest"); err != nil || w.String() != "key=1" || info != (downloadInfo{Name: "latest", Size: 5}) {
		t.Errorf("%q %+v %v", w.String(), info, err)
	}
	w, info, err := get("/conf")
	if err != nil || info != (downloadInfo{Name: "conf.tar", Size: -1}) {
		t.Fatal(info, err)
	}
	var names []string
	for tr := tar.NewReader(&w.Buffer); ; {
		h, err := tr.Next()
		if err != nil {
			break
		}
		names = append(names, h.Name)
	}
	if !slices.Contains(names, "app.ini") || slices.Contains(names, "a.log") {
		t.Errorf("tar of conf holds %v", names)
	}
	for _, p := range []string{"/up", "/abs", "/pipe", "/loop", "/gone"} {
		if w, _, err := get(p); err == nil || w.Len() > 0 {
			t.Errorf("%s: %q %v", p, w.String(), err)
		}
	}
}

func TestVolumeUpload(t *testing.T) {
	mount := filesVolume(t)
	upload := func(body io.Reader, args ...string) error {
		output = uploadClient{Writer: captureOutput(t), up: body}
		return cli(append([]string{"node", "a", "volume", "git_data", "upload"}, args...), database{}, &store{dir: t.TempDir()}, &recorder{})
	}
	check := func(name, body string, mode os.FileMode) {
		t.Helper()
		b, err := os.ReadFile(filepath.Join(mount, name))
		info, serr := os.Stat(filepath.Join(mount, name))
		if err != nil || serr != nil || string(b) != body || info.Mode() != mode {
			t.Errorf("%s: %q %v %v", name, b, info, err)
		}
	}
	if err := upload(strings.NewReader("new"), "/dir/new"); err != nil {
		t.Fatal(err)
	}
	check("conf/new", "new", 0o644)
	if err := upload(strings.NewReader("x"), "/a.log"); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatal(err)
	}
	// A replaced file keeps its mode.
	if err := upload(strings.NewReader("three"), "/a.log", "--replace"); err != nil {
		t.Fatal(err)
	}
	check("a.log", "three", 0o640)
	if err := upload(strings.NewReader("#!"), "/run", "--mode", "4755"); err != nil {
		t.Fatal(err)
	}
	check("run", "#!", 0o755|os.ModeSetuid)
	for _, p := range []string{"/", "/conf", "/up", "/latest", "/pipe", "/gone/x", "/a.log/x", "/up/x", "/" + internal.VolumeUploadName} {
		if err := upload(strings.NewReader("x"), p, "--replace"); err == nil {
			t.Errorf("uploaded to %s", p)
		}
	}
	// An upload cut short leaves the file as it was.
	if err := upload(io.MultiReader(strings.NewReader("part"), failingReader{}), "/a.log", "--replace"); err == nil {
		t.Fatal("a failed upload succeeded")
	}
	check("a.log", "three", 0o640)
	if _, err := os.Lstat(filepath.Join(mount, internal.VolumeUploadName)); !errors.Is(err, os.ErrNotExist) {
		t.Error("left a partial upload:", err)
	}
	if b, _ := os.ReadFile(filepath.Join(filepath.Dir(mount), "secret")); string(b) != "secret" {
		t.Error("wrote outside the volume")
	}
}

type failingReader struct{}

func (failingReader) Read([]byte) (int, error) { return 0, errors.New("connection lost") }

// TestServeVolumeFile covers the protocol between nodes.
func TestServeVolumeFile(t *testing.T) {
	mount := filesVolume(t)
	open := func(serve func(net.Conn, *json.Decoder, *json.Encoder)) (net.Conn, *bufio.Reader, *json.Decoder, nodeReply) {
		t.Helper()
		client, server := net.Pipe()
		t.Cleanup(func() { client.Close() })
		go func() {
			defer server.Close()
			dec := json.NewDecoder(server)
			var req nodeRequest
			if dec.Decode(&req) == nil {
				serve(server, dec, json.NewEncoder(server))
			}
		}()
		if err := json.NewEncoder(client).Encode(nodeRequest{}); err != nil {
			t.Fatal(err)
		}
		r := bufio.NewReader(client)
		dec := json.NewDecoder(r)
		var rep nodeReply
		if err := dec.Decode(&rep); err != nil {
			t.Fatal(err)
		}
		return client, r, dec, rep
	}
	read := func(p string) (*bufio.Reader, *json.Decoder, nodeReply) {
		raw, _ := json.Marshal(volumeFileParams{Volume: "git_data", Path: p})
		_, r, dec, rep := open(func(c net.Conn, _ *json.Decoder, enc *json.Encoder) { serveVolumeRead(localCtx(), c, enc, raw) })
		return r, dec, rep
	}
	r, dec, rep := read("/a.log")
	if rep.err() != nil || string(rep.Result) != `{"Name":"a.log","Size":8}` {
		t.Fatal(string(rep.Result), rep.err())
	}
	stream, err := internal.VolumeStream(dec, r)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := readExport(stream, &out); err != nil || out.String() != "one\ntwo\n" {
		t.Fatal(out.String(), err)
	}
	raw, _ := json.Marshal(volumeReadParams{volumeFileParams{"git_data", "/a.log"}, &byteRange{Offset: 4, Length: 3}})
	_, r, dec, rep = open(func(c net.Conn, _ *json.Decoder, enc *json.Encoder) { serveVolumeRead(localCtx(), c, enc, raw) })
	if rep.err() != nil || string(rep.Result) != `{"Name":"a.log","Size":3,"Offset":4,"Total":8}` {
		t.Fatal(string(rep.Result), rep.err())
	}
	if stream, err = internal.VolumeStream(dec, r); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := readExport(stream, &out); err != nil || out.String() != "two" {
		t.Fatal(out.String(), err)
	}
	if _, _, rep := read("/up"); rep.err() == nil {
		t.Fatal("read outside the volume")
	}

	p := volumeUploadParams{volumeFileParams{"git_data", "/big"}, internal.VolumeWrite{UID: -1, GID: -1, Mode: 0o600}}
	raw, _ = json.Marshal(p)
	var sent volumeUploadParams
	if err := json.Unmarshal(raw, &sent); err != nil || sent != p {
		t.Fatalf("%s: %+v %v", raw, sent, err)
	}
	client, r, dec, rep := open(func(c net.Conn, dec *json.Decoder, enc *json.Encoder) {
		serveUpload(localCtx(), c, dec, enc, func(r io.Reader) error { return writeVolumeFile(localCtx(), sent, r) })
	})
	if rep.err() != nil {
		t.Fatal(rep.err())
	}
	body := strings.Repeat("x", 3<<20)
	w := newChunkStream(client)
	_, err = io.WriteString(w, body)
	if err := w.close(err); err != nil {
		t.Fatal(err)
	}
	if stream, err = internal.VolumeStream(dec, r); err != nil {
		t.Fatal(err)
	}
	var result exportChunk
	if err := stream.Decode(&result); err != nil || result.Error != "" {
		t.Fatal(err, result.Error)
	}
	if b, err := os.ReadFile(filepath.Join(mount, "big")); err != nil || string(b) != body {
		t.Fatal(len(b), err)
	}
}

func TestVolumeFileGrants(t *testing.T) {
	for verb, want := range map[string]string{"files": "node volume files", "download": "node volume files", "upload": "node volume write", "delete": "node volume write", "rename": "node volume write", "clear": "node volume"} {
		args := []string{"node", "a", "volume", "git_data", verb, "/x"}
		if got := commandName(args); got != want {
			t.Errorf("%s needs %q", verb, got)
		}
		if ok, _ := unlockedCommand([]string{"node", "a", "volume", "--bad", verb, "/x"}, t.TempDir(), io.Discard); ok != (want == "node volume files") {
			t.Errorf("%s without the cluster lock: %v", verb, ok)
		}
	}
}

func TestChangeMovingVolume(t *testing.T) {
	t.Setenv("DROVER_LOCAL_NODE", "a")
	fakeDocker(t, func(w http.ResponseWriter, r *http.Request, path string) {
		switch path {
		case "/volumes":
			replyJSON(w, map[string]any{"Volumes": []map[string]any{{"Name": "git_data", "Driver": "local", "Labels": map[string]string{"com.docker.compose.project": "git", "com.docker.compose.volume": "data"}}}})
		case "/containers/json":
			replyJSON(w, []any{})
		default:
			unexpected(w, r)
		}
	})
	s := volumeStack()
	s.Move = &Migration{From: "a", To: "b", Phase: "copy"}
	output = uploadClient{Writer: captureOutput(t), up: strings.NewReader("x")}
	for _, args := range [][]string{{"upload", "/x"}, {"delete", "/x"}, {"rename", "/x", "y"}} {
		err := volumeCommandOnNode("a", append([]string{"git_data"}, args...), database{"git": s})
		if err == nil || !strings.Contains(err.Error(), "which is moving") {
			t.Errorf("%v: %v", args, err)
		}
	}
}

func TestWebVolumeFiles(t *testing.T) {
	mount := filesVolume(t)
	newServer := func(grants ...string) (*web, http.Handler, *[]string) {
		s, _ := testWeb(t, grantWhoIs(grants...), nil)
		run, up := s.run, new([]string)
		s.run = func(args []string, client string, w io.Writer) error {
			switch {
			case volumeFileVerb(mustParse(args)) == "upload":
				b, err := io.ReadAll(uploadOf(w))
				*up = append(slices.Clone(args), string(b))
				return err
			case len(args) > 3 && args[0] == "node" && args[2] == "volume":
				_, err := unlockedCommand(args, "", w)
				return err
			}
			return run(args, client, w)
		}
		return s, s.handler(), up
	}
	s, h, up := newServer("*")
	if body := get(h, "/volumes").Body.String(); !strings.Contains(body, `href="/files/a/web_data"`) {
		t.Errorf("volumes page has no link:\n%s", body)
	}
	expect := func(h http.Handler, at string, want ...string) string {
		t.Helper()
		body := get(h, at).Body.String()
		for _, w := range want {
			if !strings.Contains(body, w) {
				t.Errorf("%s lacks %q:\n%s", at, w, body)
			}
		}
		return body
	}
	expect(h, "/files/a/git_data", `href="/files/a/git_data?path=%2Fconf"`, `href="/files/a/git_data/download?path=%2Fa.log"`, `action="/files/a/git_data"`)
	expect(h, "/files/a/git_data?path=/a.log", "one\ntwo", `id="back" hidden`)
	expect(h, "/files/a/git_data?path=/conf", "Delete /conf and everything in it", "New name or path for /conf/app.ini")
	expect(h, "/files/a/git_data?path=/dir", "Delete the symlink /dir ")
	if body := get(h, "/files/a/git_data").Body.String(); strings.Contains(body, "New name or path for / ") || strings.Contains(body, "Delete / ") {
		t.Error("offers to change the volume's root")
	}
	expect(h, "/files/a/git_data?path=/bin", "not a text file")
	expect(h, "/files/a/git_data?path=/up", "../secret")
	expect(h, "/files/a/git_data?path=/gone", "Error.")

	w := get(h, "/files/a/git_data/download?path=/empty")
	if w.Code != http.StatusOK || w.Body.Len() != 0 || w.Header().Get("Content-Disposition") != "attachment; filename=empty" {
		t.Errorf("empty file: %d %v", w.Code, w.Header())
	}
	w = get(h, "/files/a/git_data/download?path=/a.log")
	if w.Body.String() != "one\ntwo\n" || w.Header().Get("Content-Length") != "8" {
		t.Errorf("a.log: %q %v", w.Body.String(), w.Header())
	}
	if w = get(h, "/files/a/git_data/download?path=/conf"); w.Header().Get("Content-Disposition") != "attachment; filename=conf.tar" {
		t.Errorf("conf: %v", w.Header())
	}

	os.WriteFile(filepath.Join(mount, "clip.MP4"), []byte("\x00123456789"), 0o644)
	os.WriteFile(filepath.Join(mount, "pic.svg"), []byte("<svg/>"), 0o644)
	os.WriteFile(filepath.Join(mount, "none.png"), nil, 0o644)
	expect(h, "/files/a/git_data?path=/clip.MP4", `<video class="file-media" src="/files/a/git_data/view?path=%2Fclip.MP4"`)
	expect(h, "/files/a/git_data?path=/pic.svg", `<img class="file-media" src="/files/a/git_data/view?path=%2Fpic.svg"`, "&lt;svg/&gt;")
	if body := expect(h, "/files/a/git_data?path=/none.png"); strings.Contains(body, "file-media") {
		t.Error("shows an empty image")
	}
	view := func(h http.Handler, p, rng string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("GET", "/files/a/git_data/view?path="+p, nil)
		if rng != "" {
			r.Header.Set("Range", rng)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	for _, tc := range []struct {
		rng, body, contentRange string
		code                    int
	}{
		{"", "\x00123456789", "", 200},
		{"bytes=0-", "\x00123456789", "bytes 0-9/10", 206},
		{"bytes=2-4", "234", "bytes 2-4/10", 206},
		{"bytes=8-99", "89", "bytes 8-9/10", 206},
		{"bytes=-3", "789", "bytes 7-9/10", 206},
		{"bytes=-99", "\x00123456789", "bytes 0-9/10", 206},
		{"bytes=10-", "", "bytes */10", 416},
		{"bytes=4-2", "\x00123456789", "", 200},
		{"bytes=0-1,3-4", "\x00123456789", "", 200},
	} {
		w := view(h, "/clip.MP4", tc.rng)
		if w.Code != tc.code || w.Body.String() != tc.body || w.Header().Get("Content-Range") != tc.contentRange || w.Header().Get("Content-Length") != strconv.Itoa(len(tc.body)) || w.Header().Get("Content-Type") != "video/mp4" {
			t.Errorf("%q: %d %q %v", tc.rng, w.Code, w.Body, w.Header())
		}
	}
	if w := view(h, "/none.png", "bytes=0-"); w.Code != 200 || w.Body.Len() != 0 {
		t.Errorf("empty image: %d", w.Code)
	}
	if w := view(h, "/pic.svg", ""); w.Header().Get("Content-Type") != "image/svg+xml" || !strings.Contains(w.Header().Get("Content-Security-Policy"), "sandbox") {
		t.Errorf("svg: %v", w.Header())
	}
	if w := view(h, "/a.log", ""); w.Code != http.StatusUnsupportedMediaType {
		t.Errorf("viewed a.log: %d", w.Code)
	}

	post := func(h http.Handler) *httptest.ResponseRecorder {
		var buf bytes.Buffer
		mw := multipart.NewWriter(&buf)
		mw.WriteField("path", "/conf")
		mw.WriteField("mode", "600")
		mw.WriteField("replace", "1")
		fw, _ := mw.CreateFormFile("file", "new.ini")
		io.WriteString(fw, "body")
		mw.Close()
		r := httptest.NewRequest("POST", "/files/a/git_data", &buf)
		r.Header.Set("Content-Type", mw.FormDataContentType())
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	if w := post(h); w.Code != http.StatusSeeOther {
		t.Fatal(w.Code, w.Body.String())
	}
	if err := waitWebJob(s.job(1, "alice@example")); err != nil {
		t.Fatal(err)
	}
	if want := []string{"node", "a", "volume", "git_data", "upload", "/conf/new.ini", "--mode", "600", "--replace", "body"}; !slices.Equal(*up, want) {
		t.Errorf("uploaded %v", *up)
	}

	_, h, _ = newServer("status", "cluster status", "node volume files")
	if body := expect(h, "/files/a/git_data", "a.log"); strings.Contains(body, "Upload here") || strings.Contains(body, "Delete ") {
		t.Error("offers changes without the grant")
	}
	if w := post(h); w.Code != http.StatusForbidden {
		t.Error("uploaded without the grant:", w.Code)
	}
	_, h, _ = newServer("status", "cluster status", "node volume")
	if body := expect(h, "/files/a/git_data", "not granted"); strings.Contains(body, "a.log") {
		t.Error("listed files without the grant")
	}
	if w := get(h, "/files/a/git_data/download?path=/a.log"); w.Code != http.StatusForbidden {
		t.Error("downloaded without the grant:", w.Code)
	}
	if w := view(h, "/clip.MP4", ""); w.Code != http.StatusForbidden {
		t.Error("viewed without the grant:", w.Code)
	}
}

func mustParse(args []string) cliCommand {
	c, _ := parseCommand(args)
	return c
}

func TestVolumeFileChanges(t *testing.T) {
	mount := filesVolume(t)
	run := func(args ...string) error {
		captureOutput(t)
		return cli(append([]string{"node", "a", "volume", "git_data"}, args...), database{}, &store{dir: t.TempDir()}, &recorder{})
	}
	exists := func(name string) bool {
		_, err := os.Lstat(filepath.Join(mount, name))
		return err == nil
	}
	for _, args := range [][]string{
		{"delete", "/"}, {"delete", "/", "--recursive"}, {"delete", "/conf/.."}, {"delete", "/gone"}, {"delete", "/gone", "--recursive"},
		{"delete", "/conf"}, {"delete", "/up/x"}, {"delete"}, {"delete", ""}, {"delete", "/bin", "/a.log"},
		{"rename", "/bin"}, {"rename", "/bin", ""}, {"rename", "/bin", "a.log"}, {"rename", "/bin", "conf"}, {"rename", "/bin", "/up"}, {"rename", "/", "/x"},
		{"rename", "/bin", "/"}, {"rename", "/gone", "/x"}, {"rename", "/conf", "/conf/sub/x"}, {"rename", "/bin", "/gone/x"},
	} {
		if err := run(args...); err == nil {
			t.Errorf("%v succeeded", args)
		}
	}
	if got := volumeFiles(t, mount); got != "a.log abs bin conf dir empty latest loop pipe up" {
		t.Fatalf("refused changes left %q", got)
	}
	for _, args := range [][]string{
		{"rename", "/bin", "bin2"}, {"rename", "/bin2", "/conf/bin3"}, {"rename", "/conf/bin3", "../bin4"}, {"rename", "/conf/sub", "/moved"},
		{"delete", "/a.log"}, {"delete", "/moved"}, {"delete", "/up"},
		// The symlink goes, and not the directory it leads to.
		{"delete", "/dir", "--recursive"},
	} {
		if err := run(args...); err != nil {
			t.Errorf("%v: %v", args, err)
		}
	}
	if got := volumeFiles(t, mount); got != "abs bin4 conf empty latest loop pipe" || !exists("conf/app.ini") {
		t.Fatalf("volume holds %q", got)
	}
	if err := run("delete", "/conf", "--recursive"); err != nil || exists("conf") {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(mount), "secret")); err != nil {
		t.Error("changed a file outside the volume:", err)
	}
}
