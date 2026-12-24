package drover

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"

	"g5d.dev/drover/internal"
)

var ident = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)
var hostName = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]*$`)
var safePath = regexp.MustCompile(`^/[a-zA-Z0-9_./-]+$`)

func pathOK(s string) bool { return safePath.MatchString(s) && cleanAbs(s) }

func cleanAbs(s string) bool { return filepath.IsAbs(s) && filepath.Clean(s) == s && s != "/" }

// Placement modes. A global placement lists no nodes; registration fills
// in the cluster's members.
const (
	modeSingleton = "singleton"
	modeEach      = "each"
	modeGlobal    = "global"
)

type Metadata struct {
	Placement struct {
		Mode  string
		Nodes []string
	}
	State struct {
		Type              string
		Migration         string
		HostFiles         []string            `yaml:"host_files"`
		EmptyImageVolumes map[string][]string `yaml:"empty_image_volumes"`
		HostDirectories   []string            `yaml:"host_directories"`
	}
	// aliased marks a global placement with nodes, read as each.
	aliased bool
}

type Mount struct{ Type, Source, Target string }
type Service struct {
	Platform                          string
	Image                             string
	Volumes                           []Mount
	Devices                           []struct{ Source string }
	Labels                            map[string]string
	VolumesFrom                       any            `json:"volumes_from"`
	DependsOn                         map[string]any `json:"depends_on"`
	Provider                          *Provider
	Runtime                           string
	Restart                           string
	Annotations                       map[string]string
	Secrets                           []struct{ Source, Target string }
	Networks                          map[string]json.RawMessage
	Build, Profiles, Develop, Configs any
	Triggers                          *struct{ Schedule []json.RawMessage }
}

// Provider is a Compose provider service; none are supported.
type Provider struct {
	Type    string
	Options map[string][]string
}

type ProjectSecret struct {
	File, Environment, Content string
	External                   bool
}
type Project struct {
	Name     string
	Services map[string]Service
	Jobs     map[string]Service
	Volumes  map[string]ProjectVolume
	Networks map[string]ProjectNetwork
	Secrets  map[string]ProjectSecret
	Configs  any
}

type ProjectNetwork struct {
	Name, Driver string
	External     bool
	Options      map[string]string `json:"driver_opts"`
	Ipam         struct {
		Driver  string
		Config  []any
		Options map[string]string
	}
	EnableIPv6 *bool `json:"enable_ipv6"`
}

type ProjectVolume struct {
	Name, Driver string
	External     bool
	Options      map[string]string `json:"driver_opts"`
}
type Migration struct{ From, To, ID, Phase string }

// ComposeFile is a stack's Compose file in the stacks checkout and the
// stackHash of the revision registered.
type ComposeFile struct {
	Path string
	Hash string
}

// Stack is a registered stack. Config is the model of the registered revision,
// for drover's own checks; nodes run Compose on File.
type Stack struct {
	File    *ComposeFile `json:",omitempty"`
	Secrets []SecretFile `json:",omitempty"`
	Files   []BoundFile  `json:",omitempty"`
	Meta    Metadata
	Config  json.RawMessage
	Owner   string
	Move    *Migration
	// Drain lists nodes that left a multi-node placement, or that a singleton was
	// recovered from, and may still run the stack; refresh takes it down there.
	Drain []string `json:",omitempty"`
	// DrainedFrom is the node a drain moved this singleton off, which undrain
	// returns it to. Any other change of owner clears it.
	DrainedFrom string `json:",omitempty"`
	// Pending lists nodes where this registration has not yet started.
	Pending []string `json:",omitempty"`
	// Held lists nodes where the stack was stopped on request. It stays
	// stopped there until a command starts it.
	Held []string `json:",omitempty"`
	// Maintenance lists nodes where only commands that name the stack deploy it.
	Maintenance []string `json:",omitempty"`
	// Rename is set until every node has finished a change of the stack's name.
	Rename *Renaming `json:",omitempty"`
}

// nodes lists every node s is placed on, drains or is owned by.
func (s Stack) nodes() []string {
	nodes := slices.Concat(s.Meta.Placement.Nodes, s.Drain)
	if s.Owner != "" {
		nodes = append(nodes, s.Owner)
	}
	return nodes
}

func (s *Stack) clearReturned() {
	if strings.EqualFold(s.DrainedFrom, s.Owner) {
		s.DrainedFrom = ""
	}
}

func (s Stack) targets() []string {
	if s.multi() {
		return slices.Clone(s.Meta.Placement.Nodes)
	}
	if s.Owner == "" {
		return nil
	}
	return []string{s.Owner}
}

// sameRegistration compares stacks apart from the work refresh still has to do.
func sameRegistration(a, b Stack) bool {
	a.Drain, a.Pending, b.Drain, b.Pending = nil, nil, nil, nil
	return sameStack(a, b)
}

func markStarted(s *Stack, host string, write func(Stack) error) error {
	i := slices.Index(s.Pending, host)
	if i < 0 {
		return nil
	}
	s.Pending = slices.Delete(slices.Clone(s.Pending), i, i+1)
	return write(*s)
}

// hold records that s is to stay stopped on host. Stopping does not affect
// jobs, so a stack with no services is not held.
func hold(s *Stack, host string, write func(Stack) error) error {
	p, err := s.project()
	if err != nil {
		return err
	}
	if len(p.Services) == 0 || hasNode(s.Held, host) {
		return nil
	}
	s.Held = append(slices.Clone(s.Held), host)
	slices.Sort(s.Held)
	return write(*s)
}

func release(s *Stack, host string, write func(Stack) error) error {
	if !hasNode(s.Held, host) {
		return nil
	}
	s.Held = without(s.Held, host)
	return write(*s)
}

// setOwner gives singleton s to host. A stack held stopped or in maintenance
// stays so there.
func (s *Stack) setOwner(host string) {
	if len(s.Held) > 0 {
		s.Held = []string{host}
	}
	if len(s.Maintenance) > 0 {
		s.Maintenance = []string{host}
	}
	s.Owner = host
}

func without(nodes []string, host string) []string {
	return slices.DeleteFunc(slices.Clone(nodes), func(h string) bool { return strings.EqualFold(h, host) })
}

// drainNodes lists the nodes that may still run old once s replaces it, less
// s's placement: old's draining nodes and where old ran. A singleton only
// keeps the nodes it was recovered from, which may be in its placement.
func drainNodes(old, s Stack) []string {
	if !s.multi() {
		if old.multi() {
			return nil
		}
		return slices.DeleteFunc(slices.Clone(old.Drain), func(h string) bool { return strings.EqualFold(h, s.Owner) })
	}
	ran := []string{old.Owner}
	if old.multi() {
		ran = old.Meta.Placement.Nodes
	}
	var nodes []string
	for _, h := range slices.Concat(old.Drain, ran) {
		if h != "" && !slices.Contains(s.Meta.Placement.Nodes, h) {
			nodes = append(nodes, h)
		}
	}
	slices.Sort(nodes)
	return slices.Compact(nodes)
}

// stackHash identifies a revision of a Compose file and the .env beside it.
func stackHash(file string) (string, error) {
	raw, err := os.ReadFile(file)
	if err != nil {
		return "", err
	}
	env, err := os.ReadFile(filepath.Join(filepath.Dir(file), ".env"))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	return sha256Hex(fmt.Appendf(nil, "%s\n%s\n", sha256Hex(raw), sha256Hex(env))), nil
}

func (s Stack) project() (Project, error) {
	var p Project
	err := json.Unmarshal(s.Config, &p)
	if err != nil {
		return p, err
	}
	if !ident.MatchString(p.Name) || len(p.Services) == 0 && !p.hasScheduledJobs() || p.Configs != nil {
		return p, errors.New("expected a named self-contained Compose project")
	}
	if err = p.checkSecrets(); err != nil {
		return p, err
	}
	for k, v := range p.Volumes {
		if v.External && ident.MatchString(v.Name) {
			continue
		}
		if !ident.MatchString(k) || v.Name != p.Name+"_"+k || v.External || (v.Driver != "" && v.Driver != "local") || len(v.Options) > 0 {
			return p, fmt.Errorf("volume %s must be project-scoped local storage", k)
		}
	}
	if err = p.checkNetworks(); err != nil {
		return p, err
	}
	binds, err := s.allBinds()
	if err != nil {
		return p, err
	}
	for service, targets := range s.Meta.State.EmptyImageVolumes {
		svc, ok := p.Services[service]
		if !ok {
			return p, fmt.Errorf("empty_image_volumes: unknown service %s", service)
		}
		for _, target := range targets {
			if !pathOK(target) {
				return p, fmt.Errorf("invalid empty image volume target %q", target)
			}
			for _, m := range svc.Volumes {
				if filepath.Clean(m.Target) == target {
					return p, fmt.Errorf("%s on %s is already a declared Compose mount", target, service)
				}
			}
		}
	}
	for _, w := range p.workloads() {
		v := w.Service
		if !ident.MatchString(w.name) || v.Image == "" || v.Build != nil || v.Profiles != nil || v.VolumesFrom != nil || v.Develop != nil || v.Configs != nil {
			return p, fmt.Errorf("unsupported %s", w)
		}
		for _, m := range v.Volumes {
			switch m.Type {
			case "volume":
				vol, ok := p.Volumes[m.Source]
				if !ok {
					return p, fmt.Errorf("undeclared volume on %s", w)
				}
				// A move does not copy external volumes, so only jobs may use them.
				if vol.External && w.kind != "job" {
					return p, fmt.Errorf("external volume %s on %s; only jobs may use external volumes", m.Source, w)
				}
			case "bind":
				if !pathOK(m.Source) || (m.Source != "/var/run/docker.sock" && !slices.Contains(binds, m.Source)) {
					return p, fmt.Errorf("unsupported bind on %s", w)
				}
			default:
				return p, fmt.Errorf("unsupported mount on %s", w)
			}
		}
		for _, d := range v.Devices {
			if !pathOK(d.Source) {
				return p, fmt.Errorf("unsupported device on %s", w)
			}
		}
	}
	return p, nil
}

// ownVolumes returns p's volumes less external ones, which moves leave alone.
func (p Project) ownVolumes() map[string]ProjectVolume {
	own := maps.Clone(p.Volumes)
	maps.DeleteFunc(own, func(_ string, v ProjectVolume) bool { return v.External })
	return own
}

type workload struct {
	Service
	kind, name string
}

func (w workload) String() string { return w.kind + " " + w.name }

// hasScheduledJobs reports whether p has a job with a schedule, which lets
// it register without services, as `docker compose up` allows.
func (p Project) hasScheduledJobs() bool {
	for _, j := range p.Jobs {
		if j.Triggers != nil && len(j.Triggers.Schedule) > 0 {
			return true
		}
	}
	return false
}

// workloads lists p's services, then its jobs, each sorted by name.
func (p Project) workloads() []workload {
	var out []workload
	for _, k := range slices.Sorted(maps.Keys(p.Services)) {
		out = append(out, workload{p.Services[k], "service", k})
	}
	for _, k := range slices.Sorted(maps.Keys(p.Jobs)) {
		out = append(out, workload{p.Jobs[k], "job", k})
	}
	return out
}

var errUnmanaged = errors.New("missing top-level x-drover metadata")

func readMeta(file string) (Metadata, []byte, error) {
	var m Metadata
	raw, err := os.ReadFile(file)
	if err != nil {
		return m, nil, err
	}
	var doc struct {
		Meta yaml.Node `yaml:"x-drover"`
	}
	if err = yaml.Unmarshal(raw, &doc); err != nil {
		return m, nil, err
	}
	if doc.Meta.Kind == 0 {
		return m, nil, errUnmanaged
	}
	if unknown := internal.UnknownYAMLKeys(&doc.Meta, reflect.TypeFor[Metadata]()); len(unknown) > 0 {
		return m, nil, fmt.Errorf("x-drover: drover %s does not know %s; upgrade this host if a newer build added it, or correct it", buildVersion, strings.Join(unknown, ", "))
	}
	b, err := yaml.Marshal(&doc.Meta)
	if err != nil {
		return m, nil, err
	}
	dec := yaml.NewDecoder(bytes.NewReader(b))
	dec.KnownFields(true)
	err = dec.Decode(&m)
	if m.Placement.Mode == modeGlobal && len(m.Placement.Nodes) > 0 {
		m.Placement.Mode, m.aliased = modeEach, true
	}
	return m, raw, err
}

func (m Metadata) deprecation() string {
	if !m.aliased {
		return ""
	}
	return "placement mode global with nodes is deprecated; use mode each, or global without nodes for every member"
}

func importFile(file, owner string) (Stack, string, error) {
	var s Stack
	abs, err := filepath.Abs(file)
	if err != nil {
		return s, "", err
	}
	hash, err := stackHash(abs)
	if err != nil {
		return s, "", err
	}
	if s.Meta, _, err = readMeta(abs); err != nil {
		return s, "", err
	}
	m := s.Meta
	if m.State.Type != "local" || m.State.Migration != "offline" {
		return s, "", errors.New("expected local/offline state")
	}
	switch m.Placement.Mode {
	case modeSingleton, modeEach:
		if len(m.Placement.Nodes) == 0 {
			return s, "", fmt.Errorf("placement mode %s needs nodes", m.Placement.Mode)
		}
	case modeGlobal:
	default:
		return s, "", errors.New("expected placement mode singleton, each or global")
	}
	if owner != "" && !m.allNodes() && !slices.Contains(m.Placement.Nodes, owner) {
		return s, "", errors.New("supply an eligible owner for singleton registration")
	}
	for _, n := range m.Placement.Nodes {
		if !hostName.MatchString(n) {
			return s, "", errors.New("invalid node name")
		}
	}
	b, err := composeConfig(abs)
	if errors.Is(err, errUnsetVariable) {
		return s, "", err
	}
	if err != nil {
		return s, "", fmt.Errorf("compose config failed for %s: %w", file, err)
	}
	if current, err := stackHash(abs); err != nil || current != hash {
		return s, "", cmp.Or(err, errors.New("Compose file changed during registration; retry"))
	}
	s.File = &ComposeFile{Path: abs, Hash: hash}
	s.Config = b
	s.relocate()
	if m.Placement.Mode == modeSingleton {
		s.Owner = owner
	}
	p, err := s.project()
	if err != nil {
		return s, "", err
	}
	if s.Secrets, err = readSecrets(p); err != nil {
		return s, p.Name, err
	}
	s.Files, err = boundFiles(p)
	return s, p.Name, err
}

func (m Metadata) multi() bool {
	return m.Placement.Mode == modeEach || m.Placement.Mode == modeGlobal
}
func (s Stack) multi() bool { return s.Meta.multi() }

func (m Metadata) allNodes() bool { return m.Placement.Mode == modeGlobal }

// on returns s targeted at host, as each instance of a multi-node stack is.
func (s Stack) on(host string) Stack {
	s.Owner = host
	return s
}

func (s Stack) replay() string { return string(s.Config) }

// vhostLabel names the service label listing space-separated hostnames whose DNS follows the stack.
func vhostLabel() string {
	if l := os.Getenv("DROVER_VHOST_LABEL"); l != "" {
		return l
	}
	return "com.chameth.vhost"
}

func (s Stack) vhosts() []string {
	var p Project
	if json.Unmarshal(s.Config, &p) != nil {
		return nil
	}
	var hosts []string
	for _, svc := range p.Services {
		hosts = append(hosts, strings.Fields(svc.Labels[vhostLabel()])...)
	}
	slices.Sort(hosts)
	return slices.Compact(hosts)
}
