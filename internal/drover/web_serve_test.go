package drover

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestWebServeConfig(t *testing.T) {
	const sock = "/var/drover/web.sock"
	svc := `{"TCP":{"443":{"HTTPS":true},"80":{"HTTP":true}},` +
		`"Web":{"drover.t.ts.net:443":{"Handlers":{"/":{"Proxy":"unix:/var/drover/web.sock"}}},` +
		`"drover.t.ts.net:80":{"Handlers":{"/":{"Redirect":"301:https://drover.t.ts.net${REQUEST_URI}"}}}}}`
	cur := map[string]json.RawMessage{
		"TCP": json.RawMessage(`{"22":{"TCPForward":"x:22"},"443":{"HTTPS":true},"80":{"HTTP":true}}`),
		"Web": json.RawMessage(`{"a.t.ts.net:443":{"Handlers":{"/":{"Proxy":"unix:/var/drover/web.sock"}}},` +
			`"a.t.ts.net:80":{"Handlers":{"/":{"Redirect":"301:https://a.t.ts.net${REQUEST_URI}"}}},` +
			`"other.t.ts.net:443":{"Handlers":{"/":{"Text":"hi"}}}}`),
		"Services":    json.RawMessage(`{"svc:x":{"Tun":true}}`),
		"AllowFunnel": json.RawMessage(`{"a.t.ts.net:443":false}`),
	}
	got, err := webServeConfig(cur, "a.t.ts.net", "drover", "drover.t.ts.net", sock)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"AllowFunnel":{"a.t.ts.net:443":false},` +
		`"TCP":{"22":{"TCPForward":"x:22"}},` +
		`"Web":{"other.t.ts.net:443":{"Handlers":{"/":{"Text":"hi"}}}},` +
		`"Services":{"svc:x":{"Tun":true},"svc:drover":` + svc + `}}`
	if same, err := sameJSON(got, json.RawMessage(want)); err != nil || !same {
		b, _ := json.Marshal(got)
		t.Fatalf("got %s\nwant %s", b, want)
	}
	again, err := webServeConfig(got, "a.t.ts.net", "drover", "drover.t.ts.net", sock)
	if same, _ := sameJSON(got, again); err != nil || !same {
		t.Fatal("expected no further change", err)
	}

	// Entries on 80 and 443 that drover did not add stay.
	foreign := map[string]json.RawMessage{
		"TCP": json.RawMessage(`{"443":{"TCPForward":"127.0.0.1:8443"}}`),
		"Web": json.RawMessage(`{"a.t.ts.net:80":{"Handlers":{"/":{"Proxy":"http://127.0.0.1:8080"}}}}`),
	}
	got, err = webServeConfig(foreign, "a.t.ts.net", "drover", "drover.t.ts.net", sock)
	if err != nil {
		t.Fatal(err)
	}
	want = `{"TCP":{"443":{"TCPForward":"127.0.0.1:8443"}},` +
		`"Web":{"a.t.ts.net:80":{"Handlers":{"/":{"Proxy":"http://127.0.0.1:8080"}}}},` +
		`"Services":{"svc:drover":` + svc + `}}`
	if same, err := sameJSON(got, json.RawMessage(want)); err != nil || !same {
		b, _ := json.Marshal(got)
		t.Fatalf("got %s\nwant %s", b, want)
	}

	if got, err := webServeConfig(nil, "a.t.ts.net", "drover", "drover.t.ts.net", "/s"); err != nil || len(got) != 1 {
		t.Fatal(got, err)
	}
	if _, err := webServeConfig(map[string]json.RawMessage{"Web": json.RawMessage(`[]`)}, "a.t.ts.net", "drover", "drover.t.ts.net", "/s"); err == nil {
		t.Fatal("expected an error for a malformed config")
	}
}

func TestForwardedClient(t *testing.T) {
	var remote string
	h := forwardedClient(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { remote = r.RemoteAddr }))
	for xff, want := range map[string]string{
		"100.64.0.2": "100.64.0.2:0",
		"fd7a::2":    "[fd7a::2]:0",
		"":           "",
		"a, b":       "",
	} {
		remote = ""
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.Header.Set("X-Forwarded-For", xff)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if remote != want || (want == "") != (w.Code == http.StatusForbidden) {
			t.Errorf("%q: remote %q code %d", xff, remote, w.Code)
		}
	}
}
