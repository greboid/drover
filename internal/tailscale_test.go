package internal

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestTailscaleLocalAPI(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "tailscaled.sock")
	var patched []string
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Host != "local-tailscaled.sock":
			http.Error(w, "bad host", http.StatusForbidden)
		case r.URL.Path == "/localapi/v0/status":
			w.Write([]byte(`{"Self":{"HostName":"a"},"Peer":{"k":{"HostName":"b","Online":true,"TailscaleIPs":["100.64.0.2"],"Tags":["tag:drover"]}}}`))
		case r.URL.Path == "/localapi/v0/serve-config" && r.Method == http.MethodGet:
			w.Header().Set("Etag", "e1")
			w.Write([]byte(`{"TCP":{"22":{"TCPForward":"x:22"}}}`))
		case r.URL.Path == "/localapi/v0/serve-config" && r.Method == http.MethodPost:
			body, _ := io.ReadAll(r.Body)
			if r.Header.Get("If-Match") != "e1" || string(body) != `{"TCP":{}}` {
				http.Error(w, "bad set "+string(body), http.StatusPreconditionFailed)
			}
		case r.URL.Path == "/localapi/v0/prefs" && r.Method == http.MethodGet:
			w.Write([]byte(`{"AdvertiseServices":["svc:x"]}`))
		case r.URL.Path == "/localapi/v0/prefs" && r.Method == http.MethodPatch:
			body, _ := io.ReadAll(r.Body)
			patched = append(patched, string(body))
			w.Write([]byte(`{}`))
		case r.URL.Path == "/localapi/v0/whois" && r.URL.Query().Get("addr") == "100.64.0.2":
			w.Write([]byte(`{"Node":{"Name":"b.ts.net.","Tags":["tag:drover"]},"UserProfile":{"LoginName":"tagged-devices"}}`))
		default:
			http.Error(w, "no match", http.StatusNotFound)
		}
	})}
	go srv.Serve(l)
	t.Cleanup(func() { srv.Close() })
	previous := TailscaleSocket
	TailscaleSocket = sock
	t.Cleanup(func() { TailscaleSocket = previous })

	s, err := TailscaleState(context.Background())
	if err != nil || s.Self.HostName != "a" || len(TaggedPeers(s, "tag:drover")) != 1 {
		t.Fatal(s, err)
	}
	w, err := LookupWhoIs(context.Background(), "100.64.0.2")
	if err != nil || w.Node.Name != "b.ts.net." {
		t.Fatal(w, err)
	}
	c, etag, err := TailscaleServeConfig(context.Background())
	if err != nil || etag != "e1" || string(c["TCP"]) != `{"22":{"TCPForward":"x:22"}}` {
		t.Fatal(c, etag, err)
	}
	if err := SetTailscaleServeConfig(context.Background(), map[string]json.RawMessage{"TCP": json.RawMessage(`{}`)}, "e1"); err != nil {
		t.Fatal(err)
	}
	if err := SetTailscaleServeConfig(context.Background(), nil, "e0"); err == nil {
		t.Fatal("expected a precondition failure")
	}
	for _, a := range []struct {
		svc string
		on  bool
	}{{"svc:x", true}, {"svc:y", false}, {"svc:drover", true}, {"svc:x", false}} {
		if err := TailscaleAdvertise(context.Background(), a.svc, a.on); err != nil {
			t.Fatal(err)
		}
	}
	if want := []string{
		`{"AdvertiseServices":["svc:x","svc:drover"],"AdvertiseServicesSet":true}`,
		`{"AdvertiseServices":[],"AdvertiseServicesSet":true}`,
	}; !slices.Equal(patched, want) {
		t.Fatalf("patched %q", patched)
	}
	if _, err := LookupWhoIs(context.Background(), "100.64.0.3"); err == nil || !strings.Contains(err.Error(), "no match") {
		t.Fatal("expected the API error", err)
	}
}

func TestTaggedPeers(t *testing.T) {
	s := TailscaleStatus{Peer: map[string]*TailscaleNode{
		"a":       {Online: true, TailscaleIPs: []string{"100.64.0.2", "fd7a::2"}, Tags: []string{"tag:server", "tag:drover"}},
		"b":       {Online: true, TailscaleIPs: []string{"100.64.0.1"}, Tags: []string{"tag:drover"}},
		"offline": {TailscaleIPs: []string{"100.64.0.3"}, Tags: []string{"tag:drover"}},
		"other":   {Online: true, TailscaleIPs: []string{"100.64.0.4"}, Tags: []string{"tag:server"}},
		"noip":    {Online: true, Tags: []string{"tag:drover"}},
		"nil":     nil,
	}}
	if got := TaggedPeers(s, "tag:drover"); !slices.Equal(got, []string{"100.64.0.1", "100.64.0.2"}) {
		t.Fatalf("%v", got)
	}
}
