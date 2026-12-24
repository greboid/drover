package drover

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"g5d.dev/drover/internal"
)

func TestNotifier(t *testing.T) {
	type body struct{ Message, Channel string }
	got := make(chan body, 10)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-API-Key") != "secret" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		mac := hmac.New(sha256.New, []byte("signing"))
		mac.Write(raw)
		if r.Header.Get("X-Drover-Signature") != "sha256="+hex.EncodeToString(mac.Sum(nil)) {
			http.Error(w, "bad signature", http.StatusUnauthorized)
			return
		}
		var b body
		json.Unmarshal(raw, &b)
		got <- b
	}))
	defer srv.Close()
	t.Setenv("NOTIFY_KEY", "secret")
	t.Setenv("NOTIFY_SECRET", "signing")
	cfg := internal.DefaultConfig()
	if newNotifier(cfg, t.TempDir(), "n1") != nil {
		t.Fatal("notifier without a url")
	}
	var none *notifier
	none.report("refresh", errors.New("ignored"))

	cfg.Notify.URL, cfg.Notify.Channel = srv.URL, "#ops"
	n := newNotifier(cfg, t.TempDir(), "n1")
	n.report("refresh", nil)
	n.report("refresh", errors.New("web: down\nfailed"))
	n.report("refresh", errors.New("web: down failed"))
	n.report("git pull", errors.New(strings.Repeat("x", 1000)))
	n.report("refresh", nil)
	n.report("refresh", nil)
	if len(n.queue) != 3 {
		t.Fatalf("queued %d messages, want 3", len(n.queue))
	}
	ctx := t.Context()
	go n.run(ctx)
	var msgs []string
	for range 3 {
		b := <-got
		if b.Channel != "#ops" {
			t.Fatalf("channel %q", b.Channel)
		}
		msgs = append(msgs, b.Message)
	}
	if msgs[0] != "drover n1: refresh failed: web: down failed" || msgs[2] != "drover n1: refresh recovered" {
		t.Fatal(msgs)
	}
	if !strings.HasPrefix(msgs[1], "drover n1: git pull failed: xxx") || len([]rune(msgs[1])) != maxNotifyLength {
		t.Fatal(msgs[1])
	}
	if slices.ContainsFunc(msgs, func(m string) bool { return strings.Contains(m, "\n") }) {
		t.Fatal(msgs)
	}
}
