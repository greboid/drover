package drover

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
)

func postTo(h http.Handler, path string, form url.Values) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.Header.Set("Sec-Fetch-Site", "same-origin")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func TestWebExec(t *testing.T) {
	s, ran := testWeb(t, grantWhoIs("*"), nil)
	h := s.handler()
	if body := get(h, "/stacks/web/app").Body.String(); !strings.Contains(body, `<form method="post" action="/exec/web/app"`) {
		t.Errorf("service page lacks the exec form:\n%s", body)
	}
	if w := postTo(h, "/exec/web/app", url.Values{"command": {"  "}}); w.Code != http.StatusBadRequest {
		t.Errorf("empty command: %d", w.Code)
	}
	w := postTo(h, "/exec/web/app", url.Values{"command": {`sh -c 'echo "hi there"'`}, "user": {"root"}, "node": {"a"}})
	if w.Code != http.StatusSeeOther {
		t.Fatalf("exec: %d %s", w.Code, w.Body.String())
	}
	waitWebJob(s.job(1, "alice@example"))
	want := []string{"stack", "web", "exec", "app", "--node", "a", "--user", "root", "--", "sh", "-c", `echo "hi there"`}
	if !slices.ContainsFunc(*ran, func(a []string) bool { return slices.Equal(a, want) }) {
		t.Errorf("ran %q", *ran)
	}
	denied, _ := testWeb(t, grantWhoIs("stack status"), nil)
	if w := postTo(denied.handler(), "/exec/web/app", url.Values{"command": {"ls"}}); w.Code != http.StatusForbidden {
		t.Errorf("ungranted exec: %d", w.Code)
	}
}

func TestWebEncrypt(t *testing.T) {
	_, recipient := testKey(t)
	s, _ := testWeb(t, grantWhoIs("*"), nil)
	run := s.run
	var queries [][]string
	s.run = func(args []string, client string, w io.Writer) error {
		switch {
		case strings.Join(args, " ") == "stack web --brief":
			emit(w, reportMsg(t, msgStack, stackReport{Name: "web", Mode: "singleton", Secrets: 2, SecretNames: []string{"one", "two"}}))
			return nil
		case len(args) > 2 && args[2] == "encrypt":
			queries = append(queries, args)
			if slices.Contains(args, secretRecipients) {
				io.WriteString(w, recipient+"\n")
			} else {
				io.WriteString(w, "set TOKEN in two.sops.yaml\n")
			}
			return nil
		}
		return run(args, client, w)
	}
	h := s.handler()
	body := get(h, "/stacks/web").Body.String()
	for _, want := range []string{`<form method="post" action="/encrypt/web"`, `<select name="secret"><option>one</option><option>two</option></select>`, `type="password"`} {
		if !strings.Contains(body, want) {
			t.Errorf("stack page lacks %q:\n%s", want, body)
		}
	}
	if w := postTo(h, "/encrypt/web", url.Values{"key": {"bad key"}, "value": {"v"}}); w.Code != http.StatusBadRequest {
		t.Errorf("bad key: %d", w.Code)
	}
	w := postTo(h, "/encrypt/web", url.Values{"key": {"TOKEN"}, "value": {"s3cret"}, "secret": {"two"}})
	if w.Code != http.StatusSeeOther {
		t.Fatalf("encrypt: %d %s", w.Code, w.Body.String())
	}
	if err := waitWebJob(s.job(1, "alice@example")); err != nil {
		t.Fatal(err)
	}
	if len(queries) != 2 || !slices.Contains(queries[0], secretRecipients) || !slices.Contains(queries[1], secretInstall) || !slices.Contains(queries[1], "two") {
		t.Fatalf("queries %q", queries)
	}
	for _, q := range queries {
		if strings.Contains(strings.Join(q, " "), "s3cret") {
			t.Errorf("plaintext sent in %q", q)
		}
	}
	job := get(h, "/jobs/1").Body.String()
	for _, want := range []string{"$ drover stack web encrypt --secret two TOKEN", "set TOKEN in two.sops.yaml"} {
		if !strings.Contains(job, want) {
			t.Errorf("job page lacks %q:\n%s", want, job)
		}
	}
	if strings.Contains(job, "s3cret") {
		t.Error("job page shows the value")
	}
}

func TestWebOptions(t *testing.T) {
	s, ran := testWeb(t, grantWhoIs("*"), nil)
	run := s.run
	s.run = func(args []string, client string, w io.Writer) error {
		if strings.Join(args, " ") == "stack web --brief" {
			a := act("move", "move to b", "move", "web", "b").confirm("Move web?").options(killedOption, waitOption)
			emit(w, reportMsg(t, msgStack, stackReport{Name: "web", Mode: "singleton", Actions: []action{a}}))
			return nil
		}
		return run(args, client, w)
	}
	h := s.handler()
	body := get(h, "/stacks/web").Body.String()
	for _, want := range []string{`data-options="[{&#34;Flag&#34;:&#34;--allow-killed&#34;`, `&#34;Value&#34;:&#34;3m0s&#34;`, ">Move to b<small>Copy its volumes there and run it there instead</small></button>", `<fieldset id="ask-options" hidden>`} {
		if !strings.Contains(body, want) {
			t.Errorf("stack page lacks %q:\n%s", want, body)
		}
	}
	form := url.Values{"args": {`["move","web","b"]`}, "opt": {"--allow-killed", "--wait-timeout=10m"}}
	if w := postTo(h, "/run", form); w.Code != http.StatusSeeOther {
		t.Fatalf("move: %d %s", w.Code, w.Body.String())
	}
	waitWebJob(s.job(1, "alice@example"))
	want := []string{"move", "web", "b", "--allow-killed", "--wait-timeout=10m"}
	if !slices.ContainsFunc(*ran, func(a []string) bool { return slices.Equal(a, want) }) {
		t.Errorf("ran %q", *ran)
	}
	for _, bad := range []string{"-x", "--wait-timeout=1 m", "plain"} {
		if w := postTo(h, "/run", url.Values{"args": {`["move","web","b"]`}, "opt": {bad}}); w.Code != http.StatusBadRequest {
			t.Errorf("option %q: %d", bad, w.Code)
		}
	}
}
