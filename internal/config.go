package internal

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/netip"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

const (
	configName      = "config.yml"
	defaultDebounce = Duration(2 * time.Second)
	defaultPull     = Duration(5 * time.Minute)
	// DefaultCreds is the credentials file, relative to the stacks checkout.
	DefaultCreds         = "creds.sops.yaml"
	DefaultDiscoveryPort = 7419
	DefaultDiscoveryTag  = "tag:drover"
	DefaultWireguardPort = 51820
	DefaultInterface     = "drover0"
	DefaultMeshNetwork   = "10.64.0.0/10"
	DefaultContainers    = "10.128.0.0/9"
	DefaultWebService    = "drover"
)

var serviceLabel = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// Duration accepts Go duration strings and a bare 0.
type Duration time.Duration

func (d *Duration) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind == yaml.ScalarNode && n.Value == "0" {
		*d = 0
		return nil
	}
	v, err := time.ParseDuration(n.Value)
	if err != nil || n.Kind != yaml.ScalarNode {
		return fmt.Errorf("line %d: %q is not a duration such as 0, 30s or 5m", n.Line, n.Value)
	}
	*d = Duration(v)
	return nil
}

type Config struct {
	Debounce    Duration
	Credentials struct {
		// File is a sops document relative to the stacks checkout.
		File string
	}
	Discovery DiscoveryConfig
	Notify    NotifyConfig
	Wireguard WireguardConfig
	Web       WebConfig
	Git       struct {
		// URL is cloned into the stacks directory when it is missing.
		URL    string
		Branch string
		// Pull is the git pull interval; zero disables pulling.
		// An omitted value keeps the default set before decoding.
		Pull Duration
	}
}

type DiscoveryConfig struct {
	Port int
	Tag  string
}

type WebConfig struct {
	// Port serves the web UI on each tailscale address; zero disables it.
	Port int
	// Serve publishes the web UI as a tailscale service over HTTPS,
	// redirecting HTTP.
	Serve bool
	// Service names the tailscale service, without the svc: prefix.
	Service string
}

type WireguardConfig struct {
	Interface string
	// Port is the WireGuard UDP port on each node's tailscale addresses.
	Port int
	// Network holds each node's mesh address: the low 22 bits of its
	// tailscale IPv4 address within this prefix.
	Network string
	// Containers holds a /16 for each drover network, split into a /24 per node.
	Containers string
}

type NotifyConfig struct {
	URL     string
	Channel string
}

func DefaultConfig() Config {
	var c Config
	c.Git.Pull = defaultPull
	c.Credentials.File = DefaultCreds
	c.Wireguard.defaults()
	return c
}

// removedSettings were supported by earlier builds; ignoring them would
// silently change behaviour.
var removedSettings = []string{"peers", "stacks", "git.push", "credentials.age-key-file"}

// fallbackConfig is read when the drover directory has no config.yml, so an
// OS image can ship settings in /etc while /var holds host-local state.
var fallbackConfig = "/etc/drover/config.yml"

// LoadConfig reads config.yml from the drover directory, then fallbackConfig;
// if neither exists it returns defaults. An unreadable drover directory, as
// for a non-root client, also falls back.
func LoadConfig(dir string) (Config, error) {
	c := DefaultConfig()
	file := filepath.Join(dir, configName)
	raw, err := os.ReadFile(file)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, fs.ErrPermission) {
		file = fallbackConfig
		raw, err = os.ReadFile(file)
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return c, err
	}
	var doc yaml.Node
	if err = yaml.NewDecoder(bytes.NewReader(raw)).Decode(&doc); err != nil && !errors.Is(err, io.EOF) {
		return c, fmt.Errorf("%s: %w", file, err)
	}
	// Settings from a newer build are ignored, so a shared config can gain
	// them before every host is upgraded.
	unknown := UnknownYAMLKeys(&doc, reflect.TypeFor[Config]())
	for _, k := range unknown {
		if slices.Contains(removedSettings, k) {
			return c, fmt.Errorf("%s: setting %s is no longer supported", file, k)
		}
	}
	if len(unknown) > 0 {
		log.Printf("warning: %s: ignoring unknown settings %s", file, strings.Join(unknown, ", "))
	}
	if doc.Kind != 0 {
		if err = doc.Decode(&c); err != nil {
			return c, fmt.Errorf("%s: %w", file, err)
		}
	}
	if c.Debounce < 0 {
		return c, errors.New("debounce must not be negative")
	}
	if c.Debounce == 0 {
		c.Debounce = defaultDebounce
	}
	if c.Git.Pull < 0 {
		return c, errors.New("git pull interval must not be negative")
	}
	if c.Discovery.Port == 0 {
		c.Discovery.Port = DefaultDiscoveryPort
	}
	if c.Discovery.Tag == "" {
		c.Discovery.Tag = DefaultDiscoveryTag
	}
	if err = c.Wireguard.defaults(); err != nil {
		return c, err
	}
	if !strings.HasPrefix(c.Discovery.Tag, "tag:") || len(c.Discovery.Tag) == len("tag:") {
		return c, fmt.Errorf("discovery tag %q must have the form tag:name", c.Discovery.Tag)
	}
	if c.Discovery.Port < 1 || c.Discovery.Port > 65535 {
		return c, fmt.Errorf("discovery port %d is out of range", c.Discovery.Port)
	}
	if c.Web.Port < 0 || c.Web.Port > 65535 || c.Web.Port != 0 && c.Web.Port == c.Discovery.Port {
		return c, fmt.Errorf("web port %d is out of range or the discovery port", c.Web.Port)
	}
	c.Web.Service = cmp.Or(c.Web.Service, DefaultWebService)
	if !serviceLabel.MatchString(c.Web.Service) {
		return c, fmt.Errorf("web service %q must be a DNS label of lowercase letters, digits and hyphens", c.Web.Service)
	}
	if f := c.Credentials.File; f == "" || !filepath.IsLocal(f) {
		return c, fmt.Errorf("credentials file %q must be a path inside the stacks checkout", f)
	}
	if t := os.Getenv("DROVER_DNS_RRCLONE"); t != "" && strings.Contains(fmt.Sprintf(t, "node"), "%!") {
		return c, fmt.Errorf("DROVER_DNS_RRCLONE %q must contain exactly one %%s for the node name and no other verbs", t)
	}
	if u := c.Notify.URL; u != "" && !strings.HasPrefix(u, "https://") && !strings.HasPrefix(u, "http://") {
		return c, fmt.Errorf("notify url %q must be http or https", u)
	}
	if c.Notify.Channel != "" && c.Notify.URL == "" {
		return c, errors.New("notify channel requires a notify url")
	}
	if c.Git.Branch != "" && c.Git.URL == "" {
		return c, errors.New("git branch requires a git url")
	}
	return c, nil
}

func (w *WireguardConfig) defaults() error {
	w.Interface = cmp.Or(w.Interface, DefaultInterface)
	w.Port = cmp.Or(w.Port, DefaultWireguardPort)
	w.Network = cmp.Or(w.Network, DefaultMeshNetwork)
	w.Containers = cmp.Or(w.Containers, DefaultContainers)
	if len(w.Interface) > 15 || strings.ContainsAny(w.Interface, "/ \t\n") {
		return fmt.Errorf("wireguard interface %q is not a valid interface name", w.Interface)
	}
	if w.Port < 1 || w.Port > 65535 {
		return fmt.Errorf("wireguard port %d is out of range", w.Port)
	}
	mesh, err := w.Prefix()
	if err != nil {
		return err
	}
	c, err := w.ContainerPrefix()
	if err != nil {
		return err
	}
	if c.Overlaps(mesh) {
		return fmt.Errorf("wireguard containers %s overlaps network %s", c, mesh)
	}
	return nil
}

// ContainerPrefix parses Containers, which must be IPv4 and hold at least one /16.
func (w WireguardConfig) ContainerPrefix() (netip.Prefix, error) {
	p, err := netip.ParsePrefix(w.Containers)
	if err != nil || !p.Addr().Is4() || p.Bits() > 16 || p != p.Masked() {
		return p, fmt.Errorf("wireguard containers %q must be a masked IPv4 prefix of /16 or shorter", w.Containers)
	}
	return p, nil
}

// Prefix parses Network, which must be IPv4 and hold at least 22 host bits.
func (w WireguardConfig) Prefix() (netip.Prefix, error) {
	p, err := netip.ParsePrefix(w.Network)
	if err != nil || !p.Addr().Is4() || p.Bits() > 10 || p != p.Masked() {
		return p, fmt.Errorf("wireguard network %q must be a masked IPv4 prefix of /10 or shorter", w.Network)
	}
	return p, nil
}
