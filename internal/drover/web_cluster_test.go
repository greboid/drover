package drover

import (
	"bytes"
	"encoding/base64"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
)

// recordRuns makes s record the commands it runs and answer the recipients query with recipient.
func recordRuns(s *web, recipient string) func() [][]string {
	var mu sync.Mutex
	var ran [][]string
	run := s.run
	s.run = func(args []string, client string, w io.Writer) error {
		switch args[0] {
		case "cluster", recipientsCommand:
			mu.Lock()
			ran = append(ran, args)
			mu.Unlock()
			if args[0] == recipientsCommand {
				io.WriteString(w, recipient+"\n")
			}
			return nil
		}
		return run(args, client, w)
	}
	return func() [][]string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(ran)
	}
}

func TestWebClusterPage(t *testing.T) {
	s, _ := testWeb(t, grantWhoIs("*"), nil)
	body := get(s.handler(), "/cluster").Body.String()
	for _, want := range []string{"<h1>Cluster</h1>", `<a href="/cluster" class="side-item active">`, `name="GIT_TOKEN" class="mono" type="password"`,
		`name="MYDNSHOST_API_USER" class="mono" autocomplete="off"`, `<input type="checkbox" name="nodes" value="a"> a`, `action="/cluster/backup-key"`,
		"data-peer-down", `name="without_peer"`} {
		if !strings.Contains(body, want) {
			t.Errorf("cluster page lacks %q:\n%s", want, body)
		}
	}
}

func TestWebCreds(t *testing.T) {
	s, _ := testWeb(t, grantWhoIs("*"), nil)
	ran := recordRuns(s, "")
	var got map[string]string
	s.creds = func(v map[string]string) ([]byte, error) { got = v; return []byte("sealed"), nil }
	w := postTo(s.handler(), "/cluster/creds", url.Values{"GIT_TOKEN": {" s3cr3t "}, "NOTIFY_KEY": {""}, "without_peer": {"1"}})
	if w.Code != http.StatusSeeOther {
		t.Fatalf("creds: %d %s", w.Code, w.Body.String())
	}
	if err := waitWebJob(s.job(1, "alice@example")); err != nil {
		t.Fatal(err)
	}
	want := []string{"cluster", "creds", credsInstall, base64.StdEncoding.EncodeToString([]byte("sealed")), withoutPeerFlag}
	if len(got) != 1 || got["GIT_TOKEN"] != "s3cr3t" || !slices.EqualFunc(ran(), [][]string{want}, slices.Equal) {
		t.Errorf("sealed %v, ran %q", got, ran())
	}
	if body := get(s.handler(), "/jobs/1").Body.String(); !strings.Contains(body, "$ drover cluster creds --without-peer") || strings.Contains(body, "s3cr3t") {
		t.Errorf("job page:\n%s", body)
	}
}

func TestWebBackupKey(t *testing.T) {
	s, _ := testWeb(t, grantWhoIs("*"), nil)
	ran := recordRuns(s, "")
	h := s.handler()
	if w := postTo(h, "/cluster/backup-key", nil); w.Code != http.StatusSeeOther {
		t.Fatalf("backup-key: %d %s", w.Code, w.Body.String())
	}
	if err := waitWebJob(s.job(1, "alice@example")); err != nil {
		t.Fatal(err)
	}
	r := ran()
	if len(r) != 1 || len(r[0]) != 4 || r[0][2] != backupInstall || !strings.HasPrefix(r[0][3], "age1") {
		t.Fatalf("ran %q", r)
	}
	if body := get(h, "/jobs/1").Body.String(); !strings.Contains(body, `<a href="/jobs/1/file" download>Download drover-backup-`) || !strings.Contains(body, "downloaded only once") {
		t.Errorf("job page lacks the identity download:\n%s", body)
	}
	w := get(h, "/jobs/1/file")
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "# public key: "+r[0][3]) || !strings.Contains(w.Body.String(), "AGE-SECRET-KEY-") {
		t.Errorf("identity: %d %q", w.Code, w.Body.String())
	}
	if w := get(h, "/jobs/1/file"); w.Code != http.StatusGone {
		t.Errorf("second download: %d", w.Code)
	}
	if body := get(h, "/jobs/1").Body.String(); strings.Contains(body, "/jobs/1/file") {
		t.Error("job page still offers the downloaded identity")
	}
}

func TestWebEncryptDocument(t *testing.T) {
	_, recipient := testKey(t)
	s, _ := testWeb(t, grantWhoIs("*"), nil)
	ran := recordRuns(s, recipient)
	h := s.handler()
	post := func(nodes ...string) *httptest.ResponseRecorder {
		var buf bytes.Buffer
		mw := multipart.NewWriter(&buf)
		for _, n := range nodes {
			mw.WriteField("nodes", n)
		}
		fw, _ := mw.CreateFormFile("file", "app.yaml")
		io.WriteString(fw, "TOKEN: s3cret\n")
		mw.Close()
		r := httptest.NewRequest(http.MethodPost, "/cluster/encrypt", &buf)
		r.Header.Set("Content-Type", mw.FormDataContentType())
		r.Header.Set("Sec-Fetch-Site", "same-origin")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	if w := post(); w.Code != http.StatusBadRequest {
		t.Errorf("no nodes: %d", w.Code)
	}
	if w := post("a"); w.Code != http.StatusSeeOther {
		t.Fatalf("encrypt: %d %s", w.Code, w.Body.String())
	}
	if err := waitWebJob(s.job(1, "alice@example")); err != nil {
		t.Fatal(err)
	}
	if r := ran(); !slices.EqualFunc(r, [][]string{{recipientsCommand, "a"}}, slices.Equal) {
		t.Errorf("ran %q", r)
	}
	for range 2 {
		w := get(h, "/jobs/1/file")
		if w.Code != http.StatusOK || w.Header().Get("Content-Disposition") != "attachment; filename=app.sops.yaml" || strings.Contains(w.Body.String(), "s3cret") || !strings.Contains(w.Body.String(), "sops:") {
			t.Fatalf("document: %d %v %q", w.Code, w.Header(), w.Body.String())
		}
	}
	if body := get(h, "/jobs/1").Body.String(); !strings.Contains(body, "$ drover cluster encrypt --nodes a") {
		t.Errorf("job page:\n%s", body)
	}
}

func TestWebActionOptions(t *testing.T) {
	s, _ := testWeb(t, grantWhoIs("*"), nil)
	run := s.run
	s.run = func(args []string, client string, w io.Writer) error {
		if strings.Join(args, " ") == "stack web --brief" {
			emit(w, reportMsg(t, msgStack, stackReport{Name: "web", Mode: "singleton", Actions: []action{
				act("apply", "apply", "stack", "web", "apply").options(waitOption),
				act("start", "start", "stack", "web", "start").options(waitOption)}}))
			return nil
		}
		return run(args, client, w)
	}
	body := get(s.handler(), "/stacks/web").Body.String()
	for _, want := range []string{`<span class="split"><button type="submit" class="btn primary">Apply</button><button type="button" class="btn primary" data-ask`,
		`<button type="button" class="preview" data-ask title="Start with options">options</button>`} {
		if !strings.Contains(body, want) {
			t.Errorf("stack page lacks %q:\n%s", want, body)
		}
	}
}
