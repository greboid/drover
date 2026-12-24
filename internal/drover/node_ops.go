package drover

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"filippo.io/age"
	cageid "g5d.dev/runcage/identity"
	"g5d.dev/runcage/sops"
)

var machineIDFile = "/etc/machine-id"

// identitySource locates the host's age identity, as runcage does. Tests set it.
var identitySource = cageid.DefaultSource

// identityTimeout bounds unsealing a systemd credential.
const identityTimeout = 45 * time.Second

// nodeCtx is the host a node operation runs on. env is added to the
// environment of Compose projects; docker overrides dockerSocket and
// identity overrides identitySource.
type nodeCtx struct {
	ctx           context.Context
	dir           string
	env           []string
	docker        string
	identity      func() cageid.Source
	machineIDFile string
}

func localCtx() nodeCtx {
	return nodeCtx{ctx: context.Background(), dir: stateDir(), identity: identitySource, machineIDFile: machineIDFile}
}

func (n nodeCtx) identities() ([]age.Identity, error) {
	src := identitySource
	if n.identity != nil {
		src = n.identity
	}
	ctx, cancel := context.WithTimeout(n.ctx, identityTimeout)
	defer cancel()
	return cageid.Load(ctx, src())
}

type none struct{}

type nameParams struct{ Name string }
type pathParams struct{ Path string }
type imageParams struct{ Image string }

func typed[P, R any](f func(nodeCtx, P) (R, error)) func(nodeCtx, json.RawMessage) (any, error) {
	return func(n nodeCtx, raw json.RawMessage) (any, error) {
		var p P
		if len(raw) > 0 {
			if err := json.Unmarshal(raw, &p); err != nil {
				return nil, err
			}
		}
		return f(n, p)
	}
}

// nodeOps are the operations a coordinator can run on a node, besides those
// that hold the connection, which handleNode serves.
var nodeOps map[string]func(nodeCtx, json.RawMessage) (any, error)

func init() {
	nodeOps = map[string]func(nodeCtx, json.RawMessage) (any, error){
		"node.uid":            typed(opUID),
		"node.machine-id":     typed(opMachineID),
		"node.reach":          typed(opReach),
		"volume.transfer.v2":  typed(func(nodeCtx, none) (none, error) { return none{}, nil }),
		"sync":                typed(opSync),
		"path.kind":           typed(opPathKind),
		"file.hash":           typed(opFileHash),
		"file.read":           typed(opFileRead),
		"file.publish":        typed(opFilePublish),
		"projects":            typed(opProjects),
		"projects.status":     typed(opProjectsStatus),
		"project.diagnostics": typed(opProjectDiagnostics),
		"project.containers":  typed(opProjectContainers),
		"container.inspect":   typed(opContainerInspect),
		"container.exec":      typed(opContainerExec),
		// v2 load the stack's file from the checkout; v1 took a rendered model.
		"compose.v2":            typed(opCompose),
		"compose.update.v2":     typed(opComposeUpdate),
		"compose.service":       typed(opComposeService),
		"stack.check":           typed(opStackCheck),
		"stacks.reset":          typed(opStacksReset),
		"compose.version":       typed(opComposeVersion),
		"image.id":              typed(opImageID),
		"image.digests":         typed(opImageDigests),
		"image.volumes":         typed(opImageVolumes),
		"image.pull":            typed(opImagePull),
		"image.tag":             typed(opImageTag),
		"network.inspect":       typed(opNetworkInspect),
		"volume.inspect":        typed(opVolumeInspect),
		"volume.list":           typed(opVolumeList),
		"volume.create":         typed(opVolumeCreate),
		"volume.remove":         typed(opVolumeRemove),
		"volume.delete":         typed(opVolumeDelete),
		"volume.clear":          typed(opVolumeClear),
		"volume.chmod":          typed(opVolumeChmod),
		"volume.chown":          typed(opVolumeChown),
		"stack.difference":      typed(opStackDifference),
		"stacks.differences":    typed(opStackDifferences),
		"volume.files":          typed(opVolumeFiles),
		"volume.file-delete":    typed(opVolumeFileDelete),
		"volume.file-rename":    typed(opVolumeFileRename),
		"volumes.list":          typed(opVolumesList),
		"storage.usage":         typed(opDiskUsage),
		"resource.usage":        typed(opResourceUsage),
		"deployments.list":      typed(opDeployments),
		"job.status":            typed(opJobStatus),
		"job.control":           typed(opJobControl),
		"job.run":               typed(opJobRun),
		"maintenance.sync":      typed(opMaintenanceSync),
		"volume.users":          typed(opVolumeUsers),
		"volume.size":           typed(opVolumeSize),
		"volume.free":           typed(opVolumeFree),
		"volume.occupied":       typed(opVolumeOccupied),
		"volumes.rename":        typed(opVolumesRename),
		"volume.import-commit":  typed(opVolumeImportCommit),
		"volume.import-discard": typed(opVolumeImportDiscard),
		"volume.send.v2":        typed(opVolumeSend),
		"postgres.check":        typed(opPostgresCheck),
		"postgres.copy":         typed(opPostgresCopy),
		// v2 use the runcage identity; v1 took a compose-sops key file.
		"secrets.check.v2":     typed(opSecretsCheck),
		"secrets.recipient.v2": typed(opSecretsRecipient),
		"secrets.rekey.v2":     typed(opSecretsRekey),
		"secrets.set":          typed(opSecretsSet),
		"docker.runtimes":      typed(opDockerRuntimes),
		"docker.restart":       typed(opDockerRestart),
		"identity.keys":        typed(opIdentityKeys),
		"identity.key-add":     typed(opIdentityKeyAdd),
		"identity.key-remove":  typed(opIdentityKeyRemove),
		"wireguard.peer":       typed(opWireguardPeer),
		"network.addresses":    typed(opNetworkAddresses),
		"network.ensure":       typed(opNetworkEnsure),
		"containers.list":      typed(opContainersList),
		"networks.list":        typed(opNetworksList),
		"network.probe":        typed(opNetworkProbe),
		"network.delete":       typed(opNetworkDelete),
	}
}

func runNodeOp(n nodeCtx, op string, params json.RawMessage) (json.RawMessage, error) {
	f, ok := nodeOps[op]
	if !ok {
		return nil, fmt.Errorf("unknown node operation %q", op)
	}
	r, err := f(n, params)
	if err != nil {
		return nil, err
	}
	return json.Marshal(r)
}

func opUID(n nodeCtx, _ none) (string, error) { return strconv.Itoa(os.Getuid()), nil }

func opMachineID(n nodeCtx, _ none) (string, error) {
	raw, err := os.ReadFile(n.machineIDFile)
	if err != nil {
		return "", err
	}
	id, _, _ := strings.Cut(string(raw), "\n")
	if id == "" {
		return "", fmt.Errorf("%s is empty", n.machineIDFile)
	}
	return id, nil
}

// opReach returns the machine ID of another node as seen from this one.
func opReach(n nodeCtx, p nameParams) (string, error) {
	return call[string](p.Name, "node.machine-id", nil)
}

func opSync(n nodeCtx, _ none) (none, error) {
	syscall.Sync()
	return none{}, nil
}

// opPathKind follows symlinks, as test(1) does.
func opPathKind(n nodeCtx, p pathParams) (string, error) {
	info, err := os.Stat(p.Path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return "missing", nil
	case err != nil:
		return "", err
	case info.IsDir():
		return "dir", nil
	case info.Mode().IsRegular():
		return "file", nil
	case info.Mode()&fs.ModeSocket != 0:
		return "socket", nil
	case info.Mode()&fs.ModeDevice != 0:
		return "device", nil
	}
	return "other", nil
}

func sha256Hex(b []byte) string { return fmt.Sprintf("%x", sha256.Sum256(b)) }

type fileHashResult struct {
	Missing, Irregular bool
	Hash               string
}

// opFileHash treats symlinks as irregular.
func opFileHash(n nodeCtx, p pathParams) (fileHashResult, error) {
	info, err := os.Lstat(p.Path)
	if errors.Is(err, fs.ErrNotExist) {
		return fileHashResult{Missing: true}, nil
	}
	if err != nil {
		return fileHashResult{}, err
	}
	if !info.Mode().IsRegular() {
		return fileHashResult{Irregular: true}, nil
	}
	raw, err := os.ReadFile(p.Path)
	if err != nil {
		return fileHashResult{}, err
	}
	return fileHashResult{Hash: sha256Hex(raw)}, nil
}

type fileContent struct {
	// Mode is octal as stat %a prints it; Owner is uid:gid.
	Mode, Owner string
	Content     []byte
}

func opFileRead(n nodeCtx, p pathParams) (fileContent, error) {
	info, err := os.Lstat(p.Path)
	if err != nil {
		return fileContent{}, err
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !info.Mode().IsRegular() || !ok {
		return fileContent{}, fmt.Errorf("%s is not a regular file", p.Path)
	}
	raw, err := os.ReadFile(p.Path)
	if err != nil {
		return fileContent{}, err
	}
	return fileContent{Mode: strconv.FormatUint(uint64(st.Mode&0o7777), 8), Owner: fmt.Sprintf("%d:%d", st.Uid, st.Gid), Content: raw}, nil
}

type publishParams struct {
	Path, Hash, Label string
	// Install writes a missing file; otherwise an existing one is only checked.
	Install bool
	// Mode and Owner default to the parent directory's.
	Mode, Owner string
	Content     []byte
}

func opFilePublish(n nodeCtx, p publishParams) (none, error) {
	if !cleanAbs(p.Path) {
		return none{}, fmt.Errorf("invalid path %q", p.Path)
	}
	return none{}, publishFile(p)
}

type composeParams struct {
	Project, Action string
	// File is the stack's Compose file in the stacks checkout and Hash the
	// stackHash of its registered revision.
	File, Hash string
	Files      []BoundFile `json:",omitempty"`
	Wait       int
	Pull       string
	// Services limits start, stop and restart of compose.service; empty covers every service.
	Services []string `json:",omitempty"`
	// Trigger is the command an up is recorded with and TriggeredBy its host.
	Trigger     string `json:",omitempty"`
	TriggeredBy string `json:",omitempty"`
}

func opCompose(n nodeCtx, p composeParams) (none, error) {
	switch {
	case p.Action == "up" && p.Pull != "never" && p.Pull != "missing":
		return none{}, errors.New("invalid compose up options")
	case p.Action == "start" || p.Action == "restart" || len(p.Services) > 0:
		return none{}, errors.New("use compose.service to act on services")
	}
	return runCompose(n, p)
}

// serviceName matches the names Compose accepts for services.
var serviceName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]*$`)

func opComposeService(n nodeCtx, p composeParams) (none, error) {
	if !slices.Contains([]string{"start", "stop", "restart"}, p.Action) {
		return none{}, fmt.Errorf("unknown service action %q", p.Action)
	}
	for _, s := range p.Services {
		if !serviceName.MatchString(s) {
			return none{}, fmt.Errorf("invalid service %q", s)
		}
	}
	return runCompose(n, p)
}

// opComposeUpdate serves coordinators that update with a pulling up rather
// than image.pull followed by compose.v2.
func opComposeUpdate(n nodeCtx, p composeParams) (none, error) {
	p.Action, p.Pull = "up", "always"
	return runCompose(n, p)
}

func runCompose(n nodeCtx, p composeParams) (none, error) {
	if !ident.MatchString(p.Project) {
		return none{}, fmt.Errorf("invalid project %q", p.Project)
	}
	defer differences.forget(n, p.Project)
	load := false
	switch p.Action {
	case "start", "stop", "restart", "down":
	case "config":
		load = true
	case "up":
		if p.Wait < 1 || !slices.Contains([]string{"always", "missing", "never"}, p.Pull) {
			return none{}, errors.New("invalid compose up options")
		}
		load = true
	default:
		return none{}, fmt.Errorf("unknown compose action %q", p.Action)
	}
	// Stop and down need no file, so a stack registered without one can go down.
	if p.File == "" && !load {
		return none{}, composeRun(n, p)
	}
	if p.Action == "up" {
		// Compose registers a changed job again, with its schedule running, and
		// a stack in maintenance may have just moved here.
		defer func() {
			if _, err := opMaintenanceSync(n, maintenanceParams{}); err != nil {
				slog.Warn("maintenance", "project", p.Project, "err", err)
			}
		}()
	}
	lock, err := lockStackFile(n, stackParams{File: p.File, Hash: p.Hash, Files: p.Files}, load)
	if err != nil {
		return none{}, err
	}
	if lock != nil {
		defer lock.Close()
	}
	if p.Action == "up" {
		return none{}, deployStack(n, p)
	}
	return none{}, composeRun(n, p)
}

type jobParams struct{ Project, File, Hash, Job string }

// jobResult is a job run's exit code and the end of its output. Error
// reports a run that could not start or did not finish.
type jobResult struct {
	ExitCode int
	Output   string
	Error    string `json:",omitempty"`
}

// opJobRun runs a job of a stack and waits for it, holding the stack's lock.
func opJobRun(n nodeCtx, p jobParams) (jobResult, error) {
	switch {
	case !ident.MatchString(p.Project):
		return jobResult{}, fmt.Errorf("invalid project %q", p.Project)
	case !serviceName.MatchString(p.Job):
		return jobResult{}, fmt.Errorf("invalid job %q", p.Job)
	}
	lock, err := lockStackFile(n, stackParams{File: p.File, Hash: p.Hash}, true)
	if err != nil {
		return jobResult{}, err
	}
	defer lock.Close()
	return jobRun(n, p), nil
}

// lockStackFile locks the directory of a stack's file in the checkout. With
// check, the checkout must hold the registered revision both before and after
// the lock is taken, and the directory must exist; otherwise a missing
// directory returns no lock.
func lockStackFile(n nodeCtx, p stackParams, check bool) (*stackLock, error) {
	if !n.inStacks(p.File) {
		return nil, fmt.Errorf("invalid Compose file %q", p.File)
	}
	// A stack added since this node's last pull has no directory to lock yet.
	if check {
		if _, err := opStackCheck(n, p); err != nil {
			return nil, err
		}
	}
	dir := filepath.Dir(p.File)
	lock, err := lockStack(n.ctx, dir)
	if err != nil {
		return nil, fmt.Errorf("project lock: %w", err)
	}
	if !check {
		return lock, nil
	}
	if lock == nil {
		return nil, fmt.Errorf("%s is missing", dir)
	}
	if _, err := opStackCheck(n, p); err != nil {
		lock.Close()
		return nil, err
	}
	return lock, nil
}

// lockStack flocks a stack's directory, the lock other tools running Compose
// for the stack also take. A missing directory returns no lock.
func lockStack(ctx context.Context, dir string) (*stackLock, error) {
	for {
		lock, err := tryLockStack(dir)
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			return lock, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

type stackParams struct {
	File, Hash string
	Files      []BoundFile `json:",omitempty"`
}

// stale returns the file of the stack that is not at its registered revision,
// or "".
func (p stackParams) stale() (string, error) {
	h, err := stackHash(p.File)
	if err != nil || h != p.Hash {
		return p.File, err
	}
	for _, f := range p.Files {
		raw, err := os.ReadFile(f.Path)
		if err != nil || sha256Hex(raw) != f.Hash {
			return f.Path, err
		}
	}
	return "", nil
}

// opStackCheck checks that the checkout holds the registered revision of a
// stack, pulling the checkout once when it does not.
func opStackCheck(n nodeCtx, p stackParams) (none, error) {
	if !n.inStacks(p.File) || p.Hash == "" {
		return none{}, fmt.Errorf("invalid Compose file %q", p.File)
	}
	for _, f := range p.Files {
		if !n.inStacks(f.Path) {
			return none{}, fmt.Errorf("invalid stack file %q", f.Path)
		}
	}
	file, _ := p.stale()
	if file == "" {
		return none{}, nil
	}
	if err := pullStacksWait(n.ctx, filepath.Join(n.dir, stacksName)); err != nil {
		return none{}, fmt.Errorf("%s differs from the registered revision; pull stacks: %w", file, err)
	}
	file, err := p.stale()
	if err != nil {
		return none{}, err
	}
	if file != "" {
		return none{}, fmt.Errorf("%s differs from the registered revision after pulling stacks", file)
	}
	return none{}, nil
}

// pullStacksWait pulls the checkout, waiting for a pull already running.
func pullStacksWait(ctx context.Context, dir string) error {
	for {
		err := pullStacks(ctx, dir)
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

// inStacks reports whether path is a clean path inside this node's stacks checkout.
func (n nodeCtx) inStacks(path string) bool {
	rel, err := filepath.Rel(filepath.Join(n.dir, stacksName), path)
	return pathOK(path) && err == nil && filepath.IsLocal(rel)
}

// volume returns a local volume whose mountpoint is safe to pass to commands.
func (n nodeCtx) volume(name string) (volumeInfo, error) {
	vols, err := opVolumeInspect(n, nameParams{name})
	if err != nil {
		return volumeInfo{}, err
	}
	v, ok := localVolume(vols, name)
	if !ok || !pathOK(v.Mountpoint) {
		return volumeInfo{}, fmt.Errorf("unexpected volume identity or storage driver: %s", name)
	}
	return v, nil
}

// Report disk usage in KiB, matching du.
func opVolumeSize(n nodeCtx, p nameParams) (int64, error) {
	v, err := n.volume(p.Name)
	if err != nil {
		return 0, err
	}
	// Count blocks as du does: hard-linked files once, symlinks not followed.
	var blocks int64
	seen := map[[2]uint64]bool{}
	err = filepath.WalkDir(v.Mountpoint, func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		st, ok := info.Sys().(*syscall.Stat_t)
		if !ok {
			return fmt.Errorf("no block count for %s", info.Name())
		}
		if !d.IsDir() && st.Nlink > 1 {
			key := [2]uint64{uint64(st.Dev), st.Ino}
			if seen[key] {
				return nil
			}
			seen[key] = true
		}
		blocks += st.Blocks
		return nil
	})
	return (blocks + 1) / 2, err
}

type occupiedParams struct {
	Name string
	// Allowed are directories, relative to the mountpoint, that may exist.
	Allowed []string
}

func opVolumeOccupied(n nodeCtx, p occupiedParams) (bool, error) {
	v, err := n.volume(p.Name)
	if err != nil {
		return false, err
	}
	// Allowed directories are descended; any other entry, hidden ones included, occupies it.
	occupied := false
	err = filepath.WalkDir(v.Mountpoint, func(path string, d fs.DirEntry, err error) error {
		if err != nil || path == v.Mountpoint {
			return err
		}
		rel, err := filepath.Rel(v.Mountpoint, path)
		if err != nil || d.IsDir() && slices.Contains(p.Allowed, rel) {
			return err
		}
		occupied = true
		return filepath.SkipAll
	})
	return occupied, err
}

type sendParams struct {
	Volume, To, Transaction string
	// Live tolerates files vanishing during the copy. Verify only lists differences.
	Live, Verify bool
}

type secretParams struct {
	Content []byte
}

// opSecretsCheck reports "valid" when the document decrypts and validates.
func opSecretsCheck(n nodeCtx, p secretParams) (string, error) {
	if _, err := decryptDocument(n, p.Content); err != nil {
		return "", sopsError("check", err)
	}
	return "valid", nil
}

func decryptDocument(n nodeCtx, doc []byte) ([]sops.Secret, error) {
	if len(doc) > sops.MaxDocumentSize {
		return nil, fmt.Errorf("document exceeds the %d byte limit", sops.MaxDocumentSize)
	}
	ids, err := n.identities()
	if err != nil {
		return nil, err
	}
	return sops.Decrypt(doc, ids, sops.DefaultLimits)
}

// Send one recipient per line for the calling node to parse.
func opSecretsRecipient(n nodeCtx, _ none) (string, error) {
	ids, err := n.identities()
	if err != nil {
		return "", sopsError("recipient", err)
	}
	return strings.Join(cageid.Recipients(ids), "\n"), nil
}

type rekeyParams struct {
	Add, Remove []string
	Content     []byte
}

// opSecretsRekey returns the document re-encrypted to the changed
// recipients, without the trailing newline earlier builds trimmed.
func opSecretsRekey(n nodeCtx, p rekeyParams) (string, error) {
	out, _, err := sops.Rekey(p.Content, nil, p.Add, p.Remove, sops.DefaultLimits)
	if errors.Is(err, sops.ErrIdentityRequired) {
		var ids []age.Identity
		if ids, err = n.identities(); err == nil {
			out, _, err = sops.Rekey(p.Content, ids, p.Add, p.Remove, sops.DefaultLimits)
		}
	}
	if err != nil {
		return "", sopsError("rekey", err)
	}
	return strings.TrimSpace(string(out)), nil
}

func sopsError(op string, err error) error { return fmt.Errorf("secrets %s failed: %w", op, err) }
