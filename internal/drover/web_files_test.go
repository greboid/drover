package drover

import (
	"archive/tar"
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	archive "github.com/moby/go-archive"
)

func TestWebExport(t *testing.T) {
	s, _ := testWeb(t, grantWhoIs("*"), nil)
	run := s.run
	s.run = func(args []string, client string, w io.Writer) error {
		switch strings.Join(args, " ") {
		case "volumes --brief":
			emit(w, reportMsg(t, msgVolumes, volumesReport{Volumes: []volumeRow{
				{Node: "a", Name: "web_data", Stack: "web", Key: "data", State: volumeCurrent, Users: []volumeUser{{Name: "web-app-1", Running: true}}},
				{Node: "a", Name: "web_cache", Stack: "web", Key: "cache", State: volumeCurrent},
			}}))
			return nil
		case "stack web volume data export --node a --live":
			step(w, "web", "exporting")
			io.WriteString(dataWriter(w), "TAR")
			return nil
		case "stack web volume cache export --node a":
			return errors.New("no such volume")
		case "stack web volume broken export":
			io.WriteString(dataWriter(w), "PART")
			return errors.New("node went away")
		}
		return run(args, client, w)
	}
	h := s.handler()
	body := get(h, "/volumes").Body.String()
	for _, want := range []string{`href="/export/web/data?live=1&amp;node=a"`, ">Export live</a>", `href="/export/web/cache?node=a"`, ">Export</a>"} {
		if !strings.Contains(body, want) {
			t.Errorf("volumes page lacks %q:\n%s", want, body)
		}
	}
	w := get(h, "/export/web/data?node=a&live=1")
	if w.Code != http.StatusOK || w.Body.String() != "TAR" || w.Header().Get("Content-Disposition") != `attachment; filename=web-data.tar` {
		t.Errorf("export: %d %v %q", w.Code, w.Header(), w.Body.String())
	}
	w = get(h, "/export/web/cache?node=a")
	if w.Code != http.StatusBadGateway || !strings.Contains(w.Body.String(), "no such volume") {
		t.Errorf("failed export: %d %q", w.Code, w.Body.String())
	}
	srv := httptest.NewServer(h)
	defer srv.Close()
	res, err := http.Get(srv.URL + "/export/web/broken")
	if err == nil {
		_, err = io.ReadAll(res.Body)
		res.Body.Close()
	}
	if err == nil {
		t.Error("an export failing midway completed")
	}
}

func TestWebImport(t *testing.T) {
	s, ran := testWeb(t, grantWhoIs("*"), nil)
	run := s.run
	var got string
	var uploadErr error
	finish := make(chan struct{})
	s.run = func(args []string, client string, w io.Writer) error {
		switch {
		case strings.Join(args, " ") == "volumes --brief":
			emit(w, reportMsg(t, msgVolumes, volumesReport{Volumes: []volumeRow{
				{Node: "a", Name: "web_data", Stack: "web", Key: "data", State: volumeCurrent},
				{Node: "a", Name: "web_old", Stack: "web", Key: "old", State: volumeLeftover},
			}}))
			return nil
		case len(args) < 5 || args[4] != "import":
			return run(args, client, w)
		}
		*ran = append(*ran, args)
		if args[3] == "broken" {
			return errors.New("no such volume")
		}
		var b []byte
		b, uploadErr = io.ReadAll(uploadOf(w))
		got = string(b)
		if uploadErr == nil {
			<-finish
		}
		return uploadErr
	}
	h := s.handler()
	body := get(h, "/volumes").Body.String()
	if !strings.Contains(body, `data-import="/import/web/data" data-node="a"`) || strings.Contains(body, "/import/web/old") {
		t.Errorf("volumes page offers the wrong imports:\n%s", body)
	}
	srv := httptest.NewServer(h)
	defer srv.Close()
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	content := strings.Repeat("tar", 1<<20)
	// upload posts content, or the start of it when cut is set.
	upload := func(key string, cut bool, fields ...string) (int, string) {
		t.Helper()
		var buf bytes.Buffer
		mw := multipart.NewWriter(&buf)
		for i := 0; i+1 < len(fields); i += 2 {
			mw.WriteField(fields[i], fields[i+1])
		}
		fw, _ := mw.CreateFormFile("file", "in.tar")
		io.WriteString(fw, content)
		if cut {
			buf.Truncate(1 << 20)
		} else {
			mw.Close()
		}
		res, err := client.Post(srv.URL+"/import/web/"+key, mw.FormDataContentType(), &buf)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		return res.StatusCode, res.Header.Get("Location")
	}
	code, loc := upload("data", false, "node", "a", "strip", "1", "without_peer", "1")
	if code != http.StatusSeeOther || loc != "/jobs/1" {
		t.Fatalf("import: %d %q", code, loc)
	}
	// The request ends with the upload, before the job does.
	close(finish)
	if err := waitWebJob(s.job(1, "alice@example")); err != nil {
		t.Fatal(err)
	}
	want := []string{"stack", "web", "volume", "data", "import", "--node", "a", "--strip-components", "1", withoutPeerFlag}
	if last := (*ran)[len(*ran)-1]; !slices.Equal(last, want) || got != content {
		t.Errorf("imported %d bytes with %v", len(got), last)
	}
	if code, loc := upload("broken", false, "node", "a"); code != http.StatusSeeOther || loc != "/jobs/2" {
		t.Errorf("import failing before the upload: %d %q", code, loc)
	}
	if err := waitWebJob(s.job(2, "alice@example")); err == nil {
		t.Error("failed import succeeded")
	}
	upload("data", true, "node", "a")
	if err := waitWebJob(s.job(3, "alice@example")); err == nil || uploadErr == nil {
		t.Error("a cut upload read as complete")
	}
	if code, _ := upload("data", false, "strip", "x"); code != http.StatusBadRequest {
		t.Errorf("bad strip: %d", code)
	}
	denied, _ := testWeb(t, grantWhoIs("stack volume"), nil)
	srv.Config.Handler = denied.handler()
	if code, _ := upload("data", false); code != http.StatusForbidden {
		t.Errorf("import without its grant: %d", code)
	}
}

func TestWebCopyOut(t *testing.T) {
	s, _ := testWeb(t, grantWhoIs("*"), nil)
	run := s.run
	s.run = func(args []string, client string, w io.Writer) error {
		var dir bool
		switch strings.Join(args, " ") {
		case "stack web cp --node a app:/etc/hosts -":
		case "stack web cp --node a app:/etc -":
			dir = true
		default:
			return run(args, client, w)
		}
		info, _ := json.Marshal(archive.CopyInfo{Path: strings.TrimPrefix(args[len(args)-2], "app:"), Exists: true, IsDir: dir})
		emit(w, message{Kind: msgCopyInfo, Data: info})
		tw := tar.NewWriter(dataWriter(w))
		if dir {
			tw.WriteHeader(&tar.Header{Typeflag: tar.TypeDir, Name: "etc/", Mode: 0o755})
		}
		tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: "hosts", Mode: 0o644, Size: 5})
		io.WriteString(tw, "hello")
		return tw.Close()
	}
	h := s.handler()
	body := get(h, "/stacks/web/app").Body.String()
	for _, want := range []string{`<form method="get" action="/copy/web/app"`, `enctype="multipart/form-data"`, `<input type="hidden" name="node" value="a">`} {
		if !strings.Contains(body, want) {
			t.Errorf("service page lacks %q:\n%s", want, body)
		}
	}
	w := get(h, "/copy/web/app?node=a&path=/etc/hosts")
	if w.Code != http.StatusOK || w.Body.String() != "hello" || w.Header().Get("Content-Disposition") != `attachment; filename=hosts` || w.Header().Get("Content-Length") != "5" {
		t.Errorf("file: %d %v %q", w.Code, w.Header(), w.Body.String())
	}
	w = get(h, "/copy/web/app?node=a&path=/etc")
	if w.Code != http.StatusOK || w.Header().Get("Content-Disposition") != `attachment; filename=etc.tar` {
		t.Errorf("dir: %d %v", w.Code, w.Header())
	}
	if _, err := tar.NewReader(w.Body).Next(); err != nil {
		t.Errorf("dir is not a tar: %v", err)
	}
	if w := get(h, "/copy/web/app?path=etc"); w.Code != http.StatusBadRequest {
		t.Errorf("relative path: %d", w.Code)
	}
}

func TestWebCopyIn(t *testing.T) {
	s, ran := testWeb(t, grantWhoIs("*"), nil)
	run := s.run
	var got string
	var hdr *tar.Header
	var info archive.CopyInfo
	s.run = func(args []string, client string, w io.Writer) error {
		if len(args) < 3 || args[2] != "cp" {
			return run(args, client, w)
		}
		*ran = append(*ran, args)
		i := slices.Index(args, sourceFlag)
		raw, _ := base64.StdEncoding.DecodeString(args[i+1])
		json.Unmarshal(raw, &info)
		tr := tar.NewReader(uploadOf(w))
		var err error
		if hdr, err = tr.Next(); err != nil {
			return err
		}
		b, _ := io.ReadAll(tr)
		got = string(b)
		return nil
	}
	h := s.handler()
	upload := func(fields ...string) *httptest.ResponseRecorder {
		var buf bytes.Buffer
		mw := multipart.NewWriter(&buf)
		for i := 0; i+1 < len(fields); i += 2 {
			mw.WriteField(fields[i], fields[i+1])
		}
		fw, _ := mw.CreateFormFile("file", "notes.txt")
		io.WriteString(fw, "some notes")
		mw.Close()
		r := httptest.NewRequest(http.MethodPost, "/copy/web/app", &buf)
		r.Header.Set("Content-Type", mw.FormDataContentType())
		r.Header.Set("Sec-Fetch-Site", "same-origin")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	w := upload("path", "/srv/", "node", "a")
	if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/jobs/1" {
		t.Fatalf("upload: %d %s", w.Code, w.Body.String())
	}
	if err := waitWebJob(s.job(1, "alice@example")); err != nil {
		t.Fatal(err)
	}
	last := (*ran)[len(*ran)-1]
	if hdr.Name != "notes.txt" || hdr.Mode != 0o644 || hdr.Uid != 0 || got != "some notes" || info.Path != "/notes.txt" || info.IsDir ||
		!slices.Contains(last, "app:/srv/") || !slices.Contains(last, "--node") || slices.Contains(last, "--archive") {
		t.Errorf("uploaded %+v %q %+v with %v", hdr, got, info, last)
	}
	if w := upload("path", "/srv/", "owner", "1000:50", "mode", "600"); w.Code != http.StatusSeeOther {
		t.Fatalf("upload with owner: %d %s", w.Code, w.Body.String())
	}
	if err := waitWebJob(s.job(2, "alice@example")); err != nil {
		t.Fatal(err)
	}
	if last := (*ran)[len(*ran)-1]; hdr.Uid != 1000 || hdr.Gid != 50 || hdr.Mode != 0o600 || !slices.Contains(last, "--archive") {
		t.Errorf("owner and mode not kept: %+v with %v", hdr, last)
	}
	for _, bad := range [][]string{{"owner", "bob"}, {"owner", "1:x"}, {"mode", "999"}, {"mode", "17777"}} {
		if w := upload("path", "/srv/", bad[0], bad[1]); w.Code != http.StatusBadRequest {
			t.Errorf("%s %q: %d", bad[0], bad[1], w.Code)
		}
	}
}
