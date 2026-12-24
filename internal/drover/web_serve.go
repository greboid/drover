package drover

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"time"

	"g5d.dev/drover/internal"
)

const webSocketName = "web.sock"

// serveWebTailscale serves h on a root-only socket in dir and keeps tailscale
// serve publishing it as svc:service. The returned func stops advertising the
// service, so its traffic moves to other hosts.
func serveWebTailscale(ctx context.Context, h http.Handler, dir, service string) (func(), error) {
	sock := filepath.Join(dir, webSocketName)
	if err := os.Remove(sock); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	l, err := net.Listen("unix", sock)
	if err != nil {
		return nil, err
	}
	if err = os.Chmod(sock, 0o600); err != nil {
		l.Close()
		return nil, err
	}
	srv := &http.Server{Handler: forwardedClient(h), ReadHeaderTimeout: 10 * time.Second, BaseContext: func(net.Listener) context.Context { return ctx }}
	go srv.Serve(l)
	go func() {
		<-ctx.Done()
		srv.Close()
	}()
	pubCtx, stop := context.WithCancel(ctx)
	published := make(chan struct{})
	go func() {
		defer close(published)
		publishWeb(pubCtx, sock, service)
	}()
	return func() {
		stop()
		<-published
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := internal.TailscaleAdvertise(ctx, "svc:"+service, false); err != nil {
			slog.Error("web: stop advertising service", "service", service, "err", err)
		}
	}, nil
}

// forwardedClient takes the caller from X-Forwarded-For, which tailscale serve
// always overwrites; only root can reach the socket.
func forwardedClient(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ip, err := netip.ParseAddr(r.Header.Get("X-Forwarded-For"))
		if err != nil {
			http.Error(w, "unknown tailnet caller", http.StatusForbidden)
			return
		}
		r.RemoteAddr = netip.AddrPortFrom(ip, 0).String()
		next.ServeHTTP(w, r)
	})
}

// publishWeb applies the serve config, then checks it every few minutes in
// case serve is reset.
func publishWeb(ctx context.Context, sock, service string) {
	logged := false
	for {
		wait := 5 * time.Minute
		url, changed, err := applyServeConfig(ctx, sock, service)
		switch {
		case err != nil:
			slog.Error("web: tailscale serve", "err", err, "retry", time.Minute)
			wait = time.Minute
			logged = false
		case changed || !logged:
			slog.Info("web", "url", url)
			logged = true
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

func applyServeConfig(ctx context.Context, sock, service string) (string, bool, error) {
	s, err := internal.TailscaleState(ctx)
	if err != nil {
		return "", false, err
	}
	if s.Self == nil || s.CurrentTailnet == nil || s.CurrentTailnet.MagicDNSSuffix == "" {
		return "", false, errors.New("tailscale has no MagicDNS suffix")
	}
	svcHost := service + "." + s.CurrentTailnet.MagicDNSSuffix
	url := "https://" + svcHost + "/"
	cur, etag, err := internal.TailscaleServeConfig(ctx)
	if err != nil {
		return url, false, err
	}
	want, err := webServeConfig(cur, strings.TrimSuffix(s.Self.DNSName, "."), service, svcHost, sock)
	if err != nil {
		return url, false, err
	}
	same, err := sameJSON(cur, want)
	if err != nil {
		return url, false, err
	}
	if !same {
		if err = internal.SetTailscaleServeConfig(ctx, want, etag); err != nil {
			return url, false, err
		}
	}
	return url, !same, internal.TailscaleAdvertise(ctx, "svc:"+service, true)
}

// webServeConfig sets svc:service in cfg to HTTPS on 443 proxying to sock and
// an HTTP redirect on 80, and removes the node-level entries earlier versions
// added for node, keeping all other entries.
func webServeConfig(cfg map[string]json.RawMessage, node, service, svcHost, sock string) (map[string]json.RawMessage, error) {
	out := maps.Clone(cfg)
	if out == nil {
		out = map[string]json.RawMessage{}
	}
	type handlers struct {
		Handlers map[string]map[string]string
	}
	proxy := handlers{map[string]map[string]string{"/": {"Proxy": "unix:" + sock}}}
	redirect := func(host string) handlers {
		return handlers{map[string]map[string]string{"/": {"Redirect": "301:https://" + host + "${REQUEST_URI}"}}}
	}
	web, err := rawMap(out, "Web")
	if err != nil {
		return nil, err
	}
	tcp, err := rawMap(out, "TCP")
	if err != nil {
		return nil, err
	}
	for port, h := range map[string]handlers{"443": proxy, "80": redirect(node)} {
		key := node + ":" + port
		if same, err := sameJSON(web[key], h); err == nil && same {
			delete(web, key)
			delete(tcp, port)
		}
	}
	for key, m := range map[string]map[string]json.RawMessage{"Web": web, "TCP": tcp} {
		if err := putRawMap(out, key, m); err != nil {
			return nil, err
		}
	}
	services, err := rawMap(out, "Services")
	if err != nil {
		return nil, err
	}
	b, err := json.Marshal(map[string]any{
		"TCP": map[string]any{"443": map[string]bool{"HTTPS": true}, "80": map[string]bool{"HTTP": true}},
		"Web": map[string]handlers{svcHost + ":443": proxy, svcHost + ":80": redirect(svcHost)},
	})
	if err != nil {
		return nil, err
	}
	services["svc:"+service] = b
	if err := putRawMap(out, "Services", services); err != nil {
		return nil, err
	}
	return out, nil
}

func rawMap(cfg map[string]json.RawMessage, key string) (map[string]json.RawMessage, error) {
	m := map[string]json.RawMessage{}
	if raw, ok := cfg[key]; ok && string(raw) != "null" {
		if err := json.Unmarshal(raw, &m); err != nil {
			return nil, fmt.Errorf("serve config %s: %w", key, err)
		}
	}
	return m, nil
}

// putRawMap stores m under key, or drops key when m is empty, as tailscale
// omits empty maps.
func putRawMap(cfg map[string]json.RawMessage, key string, m map[string]json.RawMessage) error {
	if len(m) == 0 {
		delete(cfg, key)
		return nil
	}
	b, err := json.Marshal(m)
	cfg[key] = b
	return err
}

func sameJSON(a, b any) (bool, error) {
	norm := func(v any) (any, error) {
		raw, err := json.Marshal(v)
		if err != nil {
			return nil, err
		}
		var out any
		err = json.Unmarshal(raw, &out)
		return out, err
	}
	na, err := norm(a)
	if err != nil {
		return false, err
	}
	nb, err := norm(b)
	if err != nil {
		return false, err
	}
	return reflect.DeepEqual(na, nb), nil
}
