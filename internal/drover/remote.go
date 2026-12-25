package drover

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path"
	"slices"
	"strings"
	"time"

	"golang.org/x/mod/semver"

	"g5d.dev/drover/internal"
)

// remote is the backend that runs node operations; cfg supplies credentials.
type remote struct{ cfg internal.Config }

// An unavailable hostname leaves automatic local routing disabled.
var coordinatorHostname, _ = os.Hostname()

func localNode(host string) bool {
	return host != "" && strings.EqualFold(host, localName())
}

type composeAction struct {
	Name string
	Wait int
	Pull string
}

func requireKind(host, path, kind string) error {
	got, err := call[string](host, "path.kind", pathParams{path})
	if err == nil && got != kind {
		err = fmt.Errorf("%s is %s, not %s", path, got, kind)
	}
	return err
}

func compose(host string, s Stack, action composeAction) error {
	p, err := s.project()
	if err != nil {
		return err
	}
	load := action.Name == "config" || action.Name == "up"
	if load && (s.File == nil || s.File.Hash == "") {
		return missingComposeFile(s.Owner)
	}
	dirs, files, err := s.hostBinds()
	if err != nil {
		return err
	}
	if load {
		for _, path := range dirs {
			if e := requireKind(host, path, "dir"); e != nil {
				return fmt.Errorf("expected provisioned directory %s on %s: %w", path, host, e)
			}
		}
	}
	// A move copies host files after the destination's config check.
	if action.Name == "up" {
		for _, path := range files {
			if e := requireKind(host, path, "file"); e != nil {
				return fmt.Errorf("expected host file %s on %s: %w", path, host, e)
			}
		}
	}
	params := s.composeParams(p.Name, action.Name)
	params.Wait, params.Pull = action.Wait, action.Pull
	if action.Name == "up" {
		params.Trigger, params.TriggeredBy = trigger.triggerName(), trigger.Client
	}
	_, err = call[none](host, "compose.v2", params)
	return err
}

func (s Stack) composeParams(project, action string) composeParams {
	params := composeParams{Project: project, Action: action}
	if s.File != nil {
		params.File, params.Hash, params.Files = s.File.Path, s.File.Hash, s.checkedFiles()
	}
	return params
}

func projectIDs(h, name string) ([]string, error) {
	return call[[]string](h, "project.containers", nameParams{name})
}
func emptyProject(h, name string) error {
	ids, e := projectIDs(h, name)
	if e == nil && len(ids) > 0 {
		return fmt.Errorf("%s already has containers for %s", h, name)
	}
	return e
}

type volumeInfo struct {
	Name, Driver, Mountpoint string
	Options, Labels          map[string]string
}

// localVolume returns the only volume in vols when it is the local volume name.
func localVolume(vols []volumeInfo, name string) (volumeInfo, bool) {
	if len(vols) != 1 || vols[0].Name != name || vols[0].Driver != "local" {
		return volumeInfo{}, false
	}
	return vols[0], true
}

func inspectVolume(h, name, project, key string) (volumeInfo, error) {
	vols, e := call[[]volumeInfo](h, "volume.inspect", nameParams{name})
	if e != nil {
		return volumeInfo{}, e
	}
	v, ok := localVolume(vols, name)
	if !ok || len(v.Options) > 0 || !pathOK(v.Mountpoint) || v.Labels["com.docker.compose.project"] != project || v.Labels["com.docker.compose.volume"] != key {
		return volumeInfo{}, fmt.Errorf("unexpected volume identity or storage driver: %s", name)
	}
	return v, nil
}
func (remote) preflight(s Stack, to string, opts preflightOptions) error {
	p, e := s.project()
	if e != nil {
		return e
	}
	if e = emptyProject(to, p.Name); e != nil {
		return e
	}
	if e = checkRoute(s.Owner, to); e != nil {
		return e
	}
	if !opts.skipVersion {
		var versions [2]string
		for i, h := range []string{s.Owner, to} {
			if versions[i], e = call[string](h, "compose.version", nil); e != nil {
				return e
			}
		}
		if e = compareComposeVersions(versions[0], versions[1]); e != nil {
			return e
		}
	}
	return preflightResources(s, p, to, opts)
}
func checkRoute(from, to string) error {
	var ids [2]string
	for i, h := range []string{from, to} {
		var e error
		if ids[i], e = call[string](h, "node.machine-id", nil); e != nil {
			return fmt.Errorf("read machine ID: %w", e)
		}
	}
	src, dst := ids[0], ids[1]
	if src == "" || dst == "" || src == dst {
		return errors.New("source and destination machine identities must be distinct")
	}
	// The source pushes volume data, so it must reach the destination itself.
	if !localNode(from) {
		via, e := call[string](from, "node.reach", nameParams{to})
		if e != nil {
			return fmt.Errorf("reach %s from %s: %w", to, from, e)
		}
		if via != dst {
			return errors.New("destination machine identity differs via source")
		}
	}
	return nil
}
func compareComposeVersions(source, destination string) error {
	src := "v" + strings.TrimPrefix(source, "v")
	dst := "v" + strings.TrimPrefix(destination, "v")
	if !semver.IsValid(src) || !semver.IsValid(dst) {
		return fmt.Errorf("cannot compare Compose versions (source %q, destination %q); use --skip-compose-version-check to override", source, destination)
	}
	if semver.Compare(dst, src) < 0 {
		return fmt.Errorf("destination Compose %s is older than source %s; use --skip-compose-version-check to override", destination, source)
	}
	return nil
}

// imageIDOn returns the ID of a service's image on host, or "" when it is missing.
func imageIDOn(host, service, image string) (string, error) {
	r, err := call[imageID](host, "image.id", imageParams{image})
	if err != nil {
		return "", fmt.Errorf("service %s, image %s: %w", service, image, err)
	}
	if r.Missing {
		return "", nil
	}
	return r.ID, nil
}

func inspectImageID(host, service, image string) (string, error) {
	id, err := imageIDOn(host, service, image)
	if err == nil && id == "" {
		err = fmt.Errorf("service %s, image %s: no such image on %s", service, image, host)
	}
	return id, err
}

// sourceDigestRef prefers the digest pinned in Compose, then a repository
// digest from the source, or returns "" if neither is available.
func sourceDigestRef(host, image string) (string, error) {
	if strings.Contains(image, "@") {
		return image, nil
	}
	digests, err := call[[]string](host, "image.digests", imageParams{image})
	if err != nil {
		return "", err
	}
	repo := imageRepo(image)
	for _, d := range digests {
		if r, digest, ok := strings.Cut(d, "@"); ok && imageRepo(r) == repo && strings.HasPrefix(digest, "sha256:") {
			return d, nil
		}
	}
	return "", nil
}

// imageRepo strips any tag or digest and Docker Hub's implicit prefixes.
func imageRepo(image string) string {
	image, _, _ = strings.Cut(image, "@")
	if i := strings.LastIndex(image, ":"); i > strings.LastIndex(image, "/") {
		image = image[:i]
	}
	image = strings.TrimPrefix(image, "docker.io/")
	return strings.TrimPrefix(image, "library/")
}

// Pull a missing image, or replace one that differs if we have a digest.
// Only tag the pulled image if the service uses an unpinned reference.
func prepareDestinationImage(host, service string, svc Service, want, digestRef string, dryRun bool) error {
	mismatch := func(have string) error {
		return fmt.Errorf("service %s, image %s: source has %s, %s has %s", service, svc.Image, want, host, have)
	}
	have, err := imageIDOn(host, service, svc.Image)
	switch {
	case err != nil:
		return err
	case have == "":
	case have == want:
		return nil
	case digestRef == "":
		return mismatch(have)
	}
	ref := svc.Image
	if digestRef != "" {
		ref = digestRef
	}
	if dryRun {
		stepf(output, host, "would pull %s for %s and verify image ID %s before shutdown", ref, service, want)
		return nil
	}
	if _, err = call[none](host, "image.pull", pullParams{Ref: ref, Platform: svc.Platform}); err != nil {
		return fmt.Errorf("pull %s for %s: %w", ref, service, err)
	}
	if ref != svc.Image {
		if _, err = call[none](host, "image.tag", tagParams{Source: ref, Target: svc.Image}); err != nil {
			return fmt.Errorf("tag %s as %s for %s: %w", ref, svc.Image, service, err)
		}
	}
	id, err := inspectImageID(host, service, svc.Image)
	if err != nil {
		return err
	}
	if id != want {
		return mismatch(id)
	}
	return nil
}

func checkHost(h string, s Stack) error {
	uid, e := call[string](h, "node.uid", nil)
	if e != nil {
		return e
	}
	if uid != "0" {
		return fmt.Errorf("root access required on %s for numeric volume ownership", h)
	}
	return compose(h, s, composeAction{Name: "config"})
}

// checkDestination checks what s needs of to, whatever its owner's state.
func checkDestination(s Stack, p Project, to string, dryRun bool) error {
	if e := s.verifySecrets(to, p); e != nil {
		return e
	}
	if e := verifyRuntime(to, p); e != nil {
		return e
	}
	if nets := slices.Sorted(maps.Values(p.droverNetworks())); len(nets) > 0 && !dryRun {
		if _, e := call[none](to, "network.ensure", namesParams{nets}); e != nil {
			return fmt.Errorf("drover networks on %s: %w", to, e)
		}
	}
	for _, network := range p.Networks {
		if network.External {
			if _, e := call[none](to, "network.inspect", nameParams{network.Name}); e != nil {
				return fmt.Errorf("external network %s required on %s: %w", network.Name, to, e)
			}
		}
	}
	return nil
}

func checkDevices(host string, svc Service) error {
	for _, m := range svc.Volumes {
		if m.Type == "bind" && m.Source == "/var/run/docker.sock" {
			if e := requireKind(host, m.Source, "socket"); e != nil {
				return e
			}
		}
	}
	for _, d := range svc.Devices {
		kind, e := call[string](host, "path.kind", pathParams{d.Source})
		if e != nil {
			return e
		}
		if kind == "missing" {
			return fmt.Errorf("device %s missing on %s", d.Source, host)
		}
	}
	return nil
}

var errVolumeExists = errors.New("already exists; archive it before moving")

func preflightResources(s Stack, p Project, to string, opts preflightOptions) error {
	dryRun := opts.dryRun
	// A cleanup may have removed a stopped stack's containers and images.
	held := hasNode(s.Held, s.Owner)
	for _, h := range []string{s.Owner, to} {
		if e := checkHost(h, s); e != nil {
			return e
		}
		if _, e := call[none](h, "volume.transfer.v2", nil); e != nil {
			return e
		}
	}
	if e := checkDestination(s, p, to, dryRun); e != nil {
		return e
	}
	_, files, e := s.hostBinds()
	if e != nil {
		return e
	}
	for _, path := range files {
		if _, e = checkHostFile(s.Owner, path, to, path, dryRun); e != nil {
			return e
		}
	}
	for k, svc := range p.Services {
		if svc.Provider != nil {
			continue
		}
		a, e := imageIDOn(s.Owner, k, svc.Image)
		if e != nil {
			return e
		}
		switch {
		case a != "":
			ref, e := sourceDigestRef(s.Owner, svc.Image)
			if e != nil {
				return e
			}
			if e = prepareDestinationImage(to, k, svc, a, ref, dryRun); e != nil {
				return e
			}
		case !held:
			return fmt.Errorf("service %s, image %s: no such image on %s", k, svc.Image, s.Owner)
		}
		for _, m := range svc.Volumes {
			if m.Type == "bind" && m.Source == "/var/run/docker.sock" {
				if e = requireKind(s.Owner, m.Source, "socket"); e != nil {
					return e
				}
			}
		}
		if e = checkDevices(to, svc); e != nil {
			return e
		}
	}
	ids, e := projectIDs(s.Owner, p.Name)
	if e != nil {
		return e
	}
	if len(ids) == 0 && !held {
		return errors.New("source project has no containers; verify its Compose project name")
	}
	if e = checkMounts(s.Owner, p, ids, s.Meta.State.EmptyImageVolumes); e != nil {
		return e
	}
	names, e := call[[]string](to, "volume.list", nil)
	if e != nil {
		return e
	}
	var needed int64
	for key, vol := range p.ownVolumes() {
		if slices.Contains(names, vol.Name) {
			if !opts.replace {
				return fmt.Errorf("destination volume %s %w", vol.Name, errVolumeExists)
			}
			kb, e := oldVolume(to, vol.Name, p.Name, key)
			if e != nil {
				return e
			}
			if dryRun {
				stepf(output, to, "volume %s (%s) would be deleted and replaced", vol.Name, sizeText(kb))
			}
			needed -= kb
		}
		if _, e := inspectVolume(s.Owner, vol.Name, p.Name, key); e != nil {
			return e
		}
		users, e := call[[]string](s.Owner, "volume.users", nameParams{vol.Name})
		if e != nil {
			return e
		}
		for _, user := range users {
			if !slices.Contains(ids, user) {
				return fmt.Errorf("source volume %s shared with another container", vol.Name)
			}
		}
		kb, e := call[int64](s.Owner, "volume.size", nameParams{vol.Name})
		if e != nil {
			return e
		}
		needed += kb
	}
	free, e := call[int64](to, "volume.free", nil)
	if e != nil {
		return e
	}
	if free < needed {
		return errors.New("insufficient destination volume space")
	}
	return nil
}

// oldVolume returns the KiB held by a volume of project on host that nothing uses.
func oldVolume(host, name, project, key string) (int64, error) {
	if _, e := inspectVolume(host, name, project, key); e != nil {
		return 0, e
	}
	users, e := call[[]string](host, "volume.users", nameParams{name})
	if e != nil {
		return 0, e
	}
	if len(users) > 0 {
		return 0, fmt.Errorf("volume %s on %s is used by containers %s", name, host, strings.Join(users, ", "))
	}
	return call[int64](host, "volume.size", nameParams{name})
}

// removeOldVolumes deletes s's volumes on to, such as those an earlier move left.
func (remote) removeOldVolumes(s Stack, to string) error {
	p, e := s.project()
	if e != nil {
		return e
	}
	names, e := call[[]string](to, "volume.list", nil)
	if e != nil {
		return e
	}
	own := p.ownVolumes()
	for _, key := range slices.Sorted(maps.Keys(own)) {
		name := own[key].Name
		if !slices.Contains(names, name) {
			continue
		}
		if _, e = oldVolume(to, name, p.Name, key); e != nil {
			return e
		}
		step(output, p.Name, "deleting the old copy of "+name+" on ", nodeSpan(to))
		if _, e = call[none](to, "volume.delete", nameParams{name}); e != nil {
			return e
		}
	}
	return nil
}

func checkMounts(h string, p Project, ids []string, empty map[string][]string) error {
	for _, id := range ids {
		out, e := call[string](h, "container.inspect", containerParams{ID: id, Field: "service"})
		if e != nil {
			return e
		}
		if _, ok := p.Jobs[out]; ok {
			continue
		}
		svc, ok := p.Services[out]
		if !ok {
			return fmt.Errorf("unexpected source service %s", out)
		}
		image, e := call[string](h, "container.inspect", containerParams{ID: id, Field: "image"})
		if e != nil {
			return e
		}
		cached, e := inspectImageID(h, out, svc.Image)
		if e != nil {
			return e
		}
		if cached != image {
			return fmt.Errorf("source service %s differs from cached image", out)
		}
		raw, e := call[string](h, "container.inspect", containerParams{ID: id, Field: "mounts"})
		if e != nil {
			return e
		}
		var mounts []containerMount
		if e = json.Unmarshal([]byte(raw), &mounts); e != nil {
			return e
		}
		for _, actual := range mounts {
			found := false
			for _, m := range svc.Volumes {
				volume := m.Type == "volume" && p.Volumes[m.Source].Name == actual.Name
				if strings.TrimRight(m.Target, "/") == strings.TrimRight(actual.Destination, "/") && m.Type == actual.Type && (volume || m.Type == "bind" && m.Source == actual.Source) {
					found = true
					break
				}
			}
			for _, sec := range svc.Secrets {
				if actual.Type == "bind" && path.Clean(sec.Target) == path.Clean(actual.Destination) && p.Secrets[sec.Source].File == actual.Source {
					found = true
				}
			}
			if !found {
				if !slices.Contains(empty[out], actual.Destination) {
					return fmt.Errorf("unmanaged source %s mount %s on %s (source %s)", actual.Type, actual.Destination, out, actual.Source)
				}
				var nested []string
				for _, other := range mounts {
					nested = append(nested, strings.TrimRight(other.Destination, "/"))
				}
				if err := verifyEmptyImageVolume(h, image, id, actual, nested); err != nil {
					return fmt.Errorf("image volume %s on %s: %w", actual.Destination, out, err)
				}
			}
		}
	}
	return nil
}
func noUsers(h, name string) error {
	out, e := call[[]string](h, "volume.users", nameParams{name})
	if e == nil && len(out) > 0 {
		return fmt.Errorf("volume %s still attached on %s", name, h)
	}
	return e
}
func (remote) stop(s Stack, allowKilled bool) error {
	p, e := s.project()
	if e != nil {
		return e
	}
	if e = compose(s.Owner, s, composeAction{Name: "stop"}); e != nil {
		return e
	}
	ids, e := projectIDs(s.Owner, p.Name)
	if e != nil {
		return e
	}
	for _, id := range ids {
		inspect, e := call[string](s.Owner, "container.inspect", containerParams{ID: id, Field: "state"})
		if e != nil {
			return e
		}
		state, rest, _ := strings.Cut(inspect, "|")
		service, finished, _ := strings.Cut(rest, "|")
		// Job runs keep failed containers; down removes them.
		if _, ok := p.Jobs[service]; ok {
			continue
		}
		switch {
		case state == "false false 0" || state == "false false 143":
		case state == "false false 137" && allowKilled:
			warnf(output, "accepting SIGKILL exit of %s (service %s, finished %s)", id, service, finished)
		case state == "false false 137":
			return fmt.Errorf("unclean stop of %s (service %s, finished %s): killed; check it, then resume with --allow-killed to accept", id, service, finished)
		default:
			return fmt.Errorf("unclean stop of %s (service %s, finished %s): %s", id, service, finished, state)
		}
	}
	// Keep stopped containers attached until any disposable image volumes have
	// been checked again, including data written during graceful shutdown.
	if len(s.Meta.State.EmptyImageVolumes) > 0 {
		if e = checkMounts(s.Owner, p, ids, s.Meta.State.EmptyImageVolumes); e != nil {
			return e
		}
	}
	if e = compose(s.Owner, s, composeAction{Name: "down"}); e != nil {
		return e
	}
	return emptyProject(s.Owner, p.Name)
}
func (remote) down(s Stack, host string) error {
	return compose(host, s, composeAction{Name: "down"})
}
func (remote) presync(s Stack) error { return transfer(s, true) }
func (remote) sync(s Stack) error    { return transfer(s, false) }

// A live pass copies the bulk of the data while the source runs, so the cold
// pass after shutdown only transfers changes. Only the cold pass is verified.
func transfer(s Stack, live bool) error {
	p, e := s.project()
	if e != nil {
		return e
	}
	m := s.Move
	if e = checkRoute(m.From, m.To); e != nil {
		return e
	}
	if !live {
		if e = emptyProject(m.From, p.Name); e != nil {
			return e
		}
	}
	if e = emptyProject(m.To, p.Name); e != nil {
		return e
	}
	own := p.ownVolumes()
	for _, k := range slices.Sorted(maps.Keys(own)) {
		name := own[k].Name
		src, e := inspectVolume(m.From, name, p.Name, k)
		if e != nil {
			return e
		}
		if !live {
			if e = noUsers(m.From, name); e != nil {
				return e
			}
		}
		if _, e = call[none](m.To, "volume.create", volumeCreateParams{Name: src.Name, Transaction: m.ID, Labels: src.Labels}); e != nil {
			return e
		}
		dst, e := inspectVolume(m.To, name, p.Name, k)
		if e != nil {
			return e
		}
		if dst.Labels[transactionLabel] != m.ID {
			return fmt.Errorf("destination volume %s belongs to another transaction", name)
		}
		for k, v := range src.Labels {
			if k != transactionLabel && dst.Labels[k] != v {
				return fmt.Errorf("destination volume label mismatch: %s", k)
			}
		}
		if e = noUsers(m.To, name); e != nil {
			return e
		}
		params := sendParams{Volume: name, To: m.To, Transaction: m.ID, Live: live}
		if _, e = call[string](m.From, "volume.send.v2", params); e != nil {
			return e
		}
		if live {
			continue
		}
		params.Verify = true
		diff, e := call[string](m.From, "volume.send.v2", params)
		if e != nil {
			return e
		}
		if strings.TrimSpace(diff) != "" {
			return fmt.Errorf("verification differs for %s", name)
		}
	}
	if live {
		return nil
	}
	_, e = call[none](m.To, "sync", nil)
	return e
}
func (r remote) dns(s Stack, node string, dryRun bool) error { return pointDNS(r.cfg, s, node, dryRun) }

// transactionLabel marks a destination volume with the move that created it.
const transactionLabel = "drover.transaction"

const defaultWait = 3 * time.Minute

func (r remote) start(s Stack, wait time.Duration) error {
	if s.Move != nil {
		p, e := s.project()
		if e != nil {
			return e
		}
		for k, spec := range p.ownVolumes() {
			v, e := inspectVolume(s.Owner, spec.Name, p.Name, k)
			if e != nil {
				return e
			}
			if v.Labels[transactionLabel] != s.Move.ID {
				return fmt.Errorf("verified destination volume %s was replaced", v.Name)
			}
		}
	}
	// A move starts only the image preflight verified.
	pull := "missing"
	if s.Move != nil {
		pull = "never"
	}
	return up(s, wait, pull)
}

// rollbackRepo holds the images updates replaced, tagged so that pruning
// dangling images keeps them.
const rollbackRepo = "drover-rollback"

func rollbackRef(project, image string) string {
	return rollbackRepo + ":" + project + "." + sha256Hex([]byte(image))[:12]
}

// images returns the ID of the image each service and job of s uses on its
// owner, by reference: the one its containers were created from, as another
// stack may have moved the tag since, or else the one tagged.
func (remote) images(s Stack) (map[string]string, error) {
	p, err := s.project()
	if err != nil {
		return nil, err
	}
	cs, err := projectStatuses(s.Owner)
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, w := range p.workloads() {
		if _, ok := out[w.Image]; ok {
			continue
		}
		if out[w.Image], err = imageIDOn(s.Owner, w.String(), w.Image); err != nil {
			return nil, err
		}
	}
	for ref, tagged := range out {
		for _, c := range cs {
			svc, ok := p.Services[c.Service]
			if !ok || c.Project != p.Name || c.Oneoff || svc.Image != ref || c.ImageID == "" || c.ImageID == tagged {
				continue
			}
			// Docker lists a container by image ID once its tag has moved.
			if c.Image == ref || strings.HasPrefix(c.Image, "sha256:") {
				out[ref] = c.ImageID
				break
			}
		}
	}
	return out, nil
}

// pull fetches the image of every service and job on the stack's owner,
// keeping each image it replaces, given by reference in before, for rollback.
func (remote) pull(s Stack, before map[string]string) error {
	p, err := s.project()
	if err != nil {
		return err
	}
	seen := map[pullParams]bool{}
	for _, w := range p.workloads() {
		ref := pullParams{Ref: w.Image, Platform: w.Platform}
		if seen[ref] {
			continue
		}
		seen[ref] = true
		if _, err := call[none](s.Owner, "image.pull", ref); err != nil {
			return fmt.Errorf("pull %s for %s: %w", w.Image, w, err)
		}
		if before[w.Image] == "" {
			continue
		}
		after, err := imageIDOn(s.Owner, w.String(), w.Image)
		if err != nil {
			return err
		}
		if after != before[w.Image] {
			if _, err := call[none](s.Owner, "image.tag", tagParams{Source: before[w.Image], Target: rollbackRef(p.Name, w.Image)}); err != nil {
				return fmt.Errorf("keep %s for rollback: %w", w.Image, err)
			}
		}
	}
	return nil
}

// rollback swaps each image of the stack on its owner with the one the last
// update replaced, keeping the current one in its place.
func (r remote) rollback(s Stack) error {
	p, err := s.project()
	if err != nil {
		return err
	}
	current, err := r.images(s)
	if err != nil {
		return err
	}
	seen := map[string]bool{}
	swapped := 0
	for _, w := range p.workloads() {
		if seen[w.Image] {
			continue
		}
		seen[w.Image] = true
		keep := rollbackRef(p.Name, w.Image)
		prev, err := imageIDOn(s.Owner, w.String(), keep)
		if err != nil {
			return err
		}
		if prev == "" {
			continue
		}
		tagged, err := imageIDOn(s.Owner, w.String(), w.Image)
		if err != nil {
			return err
		}
		cur := current[w.Image]
		if cur == prev {
			// The update pulled an image that the containers never started with.
			cur = tagged
		}
		if cur == prev {
			continue
		}
		// Rolling back another stack may have moved the tag already.
		if tagged != prev {
			if _, err := call[none](s.Owner, "image.tag", tagParams{Source: prev, Target: w.Image}); err != nil {
				return fmt.Errorf("restore %s: %w", w.Image, err)
			}
			warnShared(s.Owner, p.Name, w.Image, tagged)
		}
		if cur != "" {
			if _, err := call[none](s.Owner, "image.tag", tagParams{Source: cur, Target: keep}); err != nil {
				return fmt.Errorf("keep %s: %w", w.Image, err)
			}
		}
		stepf(output, s.Owner, "%s: %s -> %s", w.Image, shortImageID(cur), shortImageID(prev))
		swapped++
	}
	if swapped == 0 {
		return fmt.Errorf("no images replaced by an update are kept on %s", s.Owner)
	}
	return nil
}

// warnShared names the other projects on host with containers of image id,
// which image referred to until project was rolled back.
func warnShared(host, project, image, id string) {
	cs, err := projectStatuses(host)
	if err != nil || id == "" {
		return
	}
	var others []string
	for _, c := range cs {
		if c.Project != project && c.ImageID == id {
			others = append(others, c.Project)
		}
	}
	slices.Sort(others)
	if others = slices.Compact(others); len(others) > 0 {
		warnf(output, "%s on %s is also used by %s, which will be rolled back too when next started", image, host, strings.Join(others, ", "))
	}
}

func shortImageID(id string) string {
	if id == "" {
		return "none"
	}
	return shortID(strings.TrimPrefix(id, "sha256:"))
}

func (remote) discard(s Stack) error {
	p, err := s.project()
	if err != nil {
		return err
	}
	m := s.Move
	if err = emptyProject(m.To, p.Name); err != nil {
		return err
	}
	own := p.ownVolumes()
	for _, k := range slices.Sorted(maps.Keys(own)) {
		if _, err := call[none](m.To, "volume.remove", volumeRemoveParams{Name: own[k].Name, Transaction: m.ID}); err != nil {
			return err
		}
	}
	return nil
}

func (remote) service(s Stack, action string, services []string) error {
	p, err := s.project()
	if err != nil {
		return err
	}
	params := s.composeParams(p.Name, action)
	params.Services = services
	_, err = call[none](s.Owner, "compose.service", params)
	return err
}

// running lists s's services with a running container on its owner.
func (remote) running(s Stack) ([]string, error) {
	p, err := s.project()
	if err != nil {
		return nil, err
	}
	cs, err := projectStatuses(s.Owner)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, c := range cs {
		if _, ok := p.Services[c.Service]; ok && c.Project == p.Name && !c.Oneoff && (c.State == "running" || c.State == "restarting") {
			out = append(out, c.Service)
		}
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}

// halt stops the project's containers and leaves them in place.
func (remote) halt(s Stack) error { return compose(s.Owner, s, composeAction{Name: "stop"}) }

func up(s Stack, wait time.Duration, pull string) error {
	p, err := s.project()
	if err != nil {
		return err
	}
	if err := s.secretsReady(p); err != nil {
		return err
	}
	if wait <= 0 {
		wait = defaultWait
	}
	seconds := int(max(wait.Round(time.Second), time.Second) / time.Second)
	return compose(s.Owner, s, composeAction{Name: "up", Wait: seconds, Pull: pull})
}

func createVolumeLabels(labels map[string]string, tx string) map[string]string {
	out := maps.Clone(labels)
	if out == nil {
		out = map[string]string{}
	}
	out[transactionLabel] = tx
	return out
}
