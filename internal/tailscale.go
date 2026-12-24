package internal

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"
)

type TailscaleNode struct {
	HostName     string
	DNSName      string
	Online       bool
	TailscaleIPs []string
	Tags         []string
}

type TailscaleStatus struct {
	Self           *TailscaleNode
	Peer           map[string]*TailscaleNode
	CurrentTailnet *struct{ MagicDNSSuffix string }
}

var TailscaleSocket = "/var/run/tailscale/tailscaled.sock"

var tailscaleClient = &http.Client{Transport: &http.Transport{
	DisableKeepAlives: true,
	DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "unix", TailscaleSocket)
	},
}}

var ErrNoTailscale = errors.New("tailscaled is not running")

func tailscaleGet(ctx context.Context, v any, endpoint string, query url.Values) error {
	_, err := tailscaleDo(ctx, http.MethodGet, endpoint, query, nil, nil, v)
	return err
}

// tailscaleDo sends body, if any, to a LocalAPI endpoint, decodes the reply
// into v, if any, and returns the reply's headers.
func tailscaleDo(ctx context.Context, method, endpoint string, query url.Values, header http.Header, body []byte, v any) (http.Header, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	u := url.URL{Scheme: "http", Host: "local-tailscaled.sock", Path: "/localapi/v0/" + endpoint, RawQuery: query.Encode()}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	maps.Copy(req.Header, header)
	resp, err := tailscaleClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("tailscale %s: %w", endpoint, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("tailscale %s: %s: %s", endpoint, resp.Status, lastLine(string(body)))
	}
	if v != nil {
		if err := json.NewDecoder(resp.Body).Decode(v); err != nil {
			return nil, fmt.Errorf("tailscale %s: %w", endpoint, err)
		}
	}
	return resp.Header, nil
}

// TailscaleServeConfig returns the top-level fields of the serve config and
// its etag.
func TailscaleServeConfig(ctx context.Context) (map[string]json.RawMessage, string, error) {
	var c map[string]json.RawMessage
	h, err := tailscaleDo(ctx, http.MethodGet, "serve-config", nil, nil, nil, &c)
	if err != nil {
		return nil, "", err
	}
	return c, h.Get("Etag"), nil
}

// SetTailscaleServeConfig replaces the serve config if it still has etag.
func SetTailscaleServeConfig(ctx context.Context, c map[string]json.RawMessage, etag string) error {
	body, err := json.Marshal(c)
	if err != nil {
		return err
	}
	_, err = tailscaleDo(ctx, http.MethodPost, "serve-config", nil, http.Header{"If-Match": {etag}, "Content-Type": {"application/json"}}, body, nil)
	return err
}

// TailscaleAdvertise adds or removes a service from those the node advertises.
func TailscaleAdvertise(ctx context.Context, service string, on bool) error {
	var prefs struct{ AdvertiseServices []string }
	if err := tailscaleGet(ctx, &prefs, "prefs", nil); err != nil {
		return err
	}
	if slices.Contains(prefs.AdvertiseServices, service) == on {
		return nil
	}
	list := slices.DeleteFunc(prefs.AdvertiseServices, func(s string) bool { return s == service })
	if on {
		list = append(list, service)
	}
	body, err := json.Marshal(map[string]any{"AdvertiseServices": list, "AdvertiseServicesSet": true})
	if err != nil {
		return err
	}
	_, err = tailscaleDo(ctx, http.MethodPatch, "prefs", nil, http.Header{"Content-Type": {"application/json"}}, body, nil)
	return err
}

func TailscaleState(ctx context.Context) (TailscaleStatus, error) {
	var s TailscaleStatus
	if _, err := os.Stat(TailscaleSocket); err != nil {
		return s, ErrNoTailscale
	}
	err := tailscaleGet(ctx, &s, "status", nil)
	return s, err
}

// TaggedPeers returns the first address of each online peer carrying tag.
func TaggedPeers(s TailscaleStatus, tag string) []string {
	var addrs []string
	for _, n := range s.Peer {
		if n != nil && n.Online && len(n.TailscaleIPs) > 0 && slices.Contains(n.Tags, tag) {
			addrs = append(addrs, n.TailscaleIPs[0])
		}
	}
	slices.Sort(addrs)
	return addrs
}

type WhoIs struct {
	Node struct {
		Name string
		Tags []string
	}
	UserProfile struct{ LoginName string }
	CapMap      map[string][]json.RawMessage
}

func LookupWhoIs(ctx context.Context, ip string) (WhoIs, error) {
	var w WhoIs
	err := tailscaleGet(ctx, &w, "whois", url.Values{"addr": {ip}})
	return w, err
}

func lastLine(s string) string {
	s = strings.TrimSpace(s)
	return s[strings.LastIndex(s, "\n")+1:]
}
