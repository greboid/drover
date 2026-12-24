package drover

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	git "github.com/go-git/go-git/v5"
	gitconfig "github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/plumbing/protocol/packp"
	"github.com/go-git/go-git/v5/plumbing/storer"
	"github.com/go-git/go-git/v5/plumbing/transport"
	"github.com/go-git/go-git/v5/plumbing/transport/client"
	"github.com/go-git/go-git/v5/plumbing/transport/file"
	"github.com/go-git/go-git/v5/plumbing/transport/server"
	"github.com/go-git/go-git/v5/storage/filesystem"

	"g5d.dev/drover/internal"
)

// Read local remotes in process. When serving a push to a filesystem URL,
// delegate the server side to receive-pack so its policies and hooks run.
type localTransport struct{}

// The in-process server walks every advertised "have". Only send hashes the
// local remote actually has, as a network server would negotiate.
type localUpload struct {
	transport.UploadPackSession
	objects storer.EncodedObjectStorer
}

func (l localTransport) NewUploadPackSession(ep *transport.Endpoint, a transport.AuthMethod) (transport.UploadPackSession, error) {
	repo, err := git.PlainOpen(ep.Path)
	if err != nil {
		return nil, err
	}
	store := repo.Storer
	session, err := server.NewClient(server.MapLoader{ep.String(): store}).NewUploadPackSession(ep, a)
	if err != nil {
		return nil, err
	}
	return localUpload{session, store}, nil
}

func (s localUpload) UploadPack(ctx context.Context, req *packp.UploadPackRequest) (*packp.UploadPackResponse, error) {
	var known []plumbing.Hash
	for _, h := range req.Haves {
		err := s.objects.HasEncodedObject(h)
		if err == nil {
			known = append(known, h)
		} else if !errors.Is(err, plumbing.ErrObjectNotFound) {
			return nil, err
		}
	}
	req.Haves = known
	return s.UploadPackSession.UploadPack(ctx, req)
}

func (localTransport) NewReceivePackSession(ep *transport.Endpoint, auth transport.AuthMethod) (transport.ReceivePackSession, error) {
	bin, err := exec.LookPath("git-receive-pack")
	if err != nil {
		return nil, fmt.Errorf("local Git server: %w", err)
	}
	return file.NewClient("", bin).NewReceivePackSession(ep, auth)
}

func init() { client.InstallProtocol("file", localTransport{}) }

const gitTimeout = 5 * time.Minute

var errNoCheckout = errors.New("not a Git checkout")

var errNotCloned = errors.New("the stacks repository is not cloned yet")

type stacksRepo struct {
	*git.Repository
	root, gitDir string
	lock         *os.File
}

func openStacks(dir string) (*stacksRepo, error) {
	r, err := lockStacks(dir)
	if err != nil {
		return nil, err
	}
	if err := r.recoverUpdate(); err != nil {
		r.close()
		return nil, err
	}
	return r, nil
}

// lockStacks opens the checkout without finishing an interrupted update.
func lockStacks(dir string) (*stacksRepo, error) {
	if _, err := os.Stat(filepath.Join(dir, ".git")); os.IsNotExist(err) {
		return nil, errNoCheckout
	} else if err != nil {
		return nil, err
	}
	repo, err := git.PlainOpenWithOptions(dir, &git.PlainOpenOptions{EnableDotGitCommonDir: true})
	if err != nil {
		return nil, err
	}
	meta := repo.Storer.(*filesystem.Storage).Filesystem().Root()
	lock, err := internal.LockFile(meta, "drover.lock")
	if err != nil {
		return nil, err
	}
	return &stacksRepo{repo, dir, meta, lock}, nil
}

func (r *stacksRepo) close() {
	r.share()
	r.lock.Close()
}

func (r *stacksRepo) isAncestor(a, b plumbing.Hash) (bool, error) {
	if a == b {
		return true, nil
	}
	ancestor, err := r.CommitObject(a)
	if err != nil {
		return false, err
	}
	tip, err := r.CommitObject(b)
	if err != nil {
		return false, err
	}
	return ancestor.IsAncestor(tip)
}

func cloneStacks(ctx context.Context, dir string, cfg internal.Config) error {
	ctx, cancel := context.WithTimeout(ctx, gitTimeout)
	defer cancel()
	opts := &git.CloneOptions{URL: cfg.Git.URL}
	if cfg.Git.Branch != "" {
		opts.ReferenceName = plumbing.NewBranchReferenceName(cfg.Git.Branch)
	}
	_, err := git.PlainCloneContext(ctx, dir, false, opts)
	return err
}

func gitOrigin(dir string) (string, error) {
	r, err := openStacks(dir)
	if err != nil {
		return "", err
	}
	defer r.close()
	remote, err := r.Remote("origin")
	if err != nil {
		return "", err
	}
	if len(remote.Config().URLs) == 0 {
		return "", errors.New("missing origin URL")
	}
	return remote.Config().URLs[0], nil
}

type upstream struct {
	remote   string
	tracking plumbing.ReferenceName
}

func (r *stacksRepo) upstream(head *plumbing.Reference) (upstream, error) {
	cfg, err := r.Config()
	if err != nil {
		return upstream{}, err
	}
	b := cfg.Branches[head.Name().Short()]
	if b == nil || b.Remote == "" || b.Merge == "" {
		return upstream{}, plumbing.ErrReferenceNotFound
	}
	remote := cfg.Remotes[b.Remote]
	if remote == nil {
		return upstream{}, git.ErrRemoteNotFound
	}
	for _, spec := range remote.Fetch {
		if spec.Match(b.Merge) {
			return upstream{b.Remote, spec.Dst(b.Merge)}, nil
		}
	}
	return upstream{}, fmt.Errorf("no fetch refspec for %s", b.Merge)
}

func (r *stacksRepo) fetch(ctx context.Context, u upstream) (plumbing.Hash, error) {
	err := r.FetchContext(ctx, &git.FetchOptions{RemoteName: u.remote})
	if err != nil && !errors.Is(err, git.NoErrAlreadyUpToDate) {
		return plumbing.ZeroHash, err
	}
	ref, err := r.Reference(u.tracking, true)
	if err != nil {
		return plumbing.ZeroHash, err
	}
	return ref.Hash(), nil
}

func pullStacks(ctx context.Context, dir string) error {
	ctx, cancel := context.WithTimeout(ctx, gitTimeout)
	defer cancel()
	r, err := openStacks(dir)
	if err != nil {
		return err
	}
	defer r.close()
	head, err := r.Head()
	if err != nil {
		return err
	}
	u, err := r.upstream(head)
	if err != nil {
		return err
	}
	tip, err := r.fetch(ctx, u)
	if err != nil {
		return err
	}
	behind, err := r.isAncestor(tip, head.Hash())
	if err != nil || behind {
		return err
	}
	ff, err := r.isAncestor(head.Hash(), tip)
	if err != nil {
		return err
	}
	if !ff {
		return errors.New("fast-forward pull requires reconciliation of local commits")
	}
	if err := r.update(head, tip, false); err != nil {
		return err
	}
	slog.Info("git: updated", "path", dir, "commit", tip.String()[:12])
	return nil
}

type forgejoToken struct {
	token  string
	origin string
}

func (forgejoToken) Name() string   { return "forgejo-token" }
func (forgejoToken) String() string { return "forgejo-token" }
func (t forgejoToken) SetAuth(r *http.Request) {
	if strings.TrimSuffix(r.URL.String(), "/") == t.origin || strings.HasPrefix(r.URL.String(), t.origin+"/") {
		r.Header.Set("Authorization", "token "+t.token)
	}
}

func pushStacks(ctx context.Context, cfg internal.Config, dir, stacks string) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, gitTimeout)
	defer cancel()
	r, err := openStacks(stacks)
	if errors.Is(err, errNoCheckout) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer r.close()
	head, err := r.Head()
	if errors.Is(err, plumbing.ErrReferenceNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	u, err := r.upstream(head)
	if errors.Is(err, plumbing.ErrReferenceNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	tracking, err := r.Reference(u.tracking, true)
	if err != nil {
		return true, err
	}
	published, err := r.isAncestor(head.Hash(), tracking.Hash())
	if err != nil || published {
		return !published, err
	}
	creds, err := credentials(cfg, dir, "GIT_TOKEN")
	if err != nil || creds["GIT_TOKEN"] == "" {
		return true, err
	}

	remote, err := r.Remote("origin")
	if err != nil {
		return true, err
	}
	if len(remote.Config().URLs) == 0 {
		return true, errors.New("missing origin URL")
	}
	opts := &git.PushOptions{RemoteName: "origin", RefSpecs: []gitconfig.RefSpec{gitconfig.RefSpec(head.Name().String() + ":" + head.Name().String())}}
	ep, err := transport.NewEndpoint(remote.Config().URLs[0])
	if err != nil {
		return true, err
	}
	if ep.Protocol == "https" || ep.Protocol == "http" {
		opts.Auth = forgejoToken{creds["GIT_TOKEN"], strings.TrimRight(remote.Config().URLs[0], "/")}
	}
	for attempt := 0; ; attempt++ {
		err = r.PushContext(ctx, opts)
		if err == nil || errors.Is(err, git.NoErrAlreadyUpToDate) {
			slog.Info("git: pushed", "path", stacks, "commit", head.Hash().String()[:12])
			return false, nil
		}
		// go-git v5 exposes its local fast-forward check as an untyped error.
		if attempt == 2 || err.Error() != "non-fast-forward update: "+head.Name().String() {
			return true, fmt.Errorf("push: %w", err)
		}
		tip, err := r.fetch(ctx, u)
		if err != nil {
			return true, fmt.Errorf("fetch: %w", err)
		}
		next, err := r.mergeTip(head.Hash(), tip)
		if err != nil {
			return true, fmt.Errorf("merge: %w", err)
		}
		if err = r.update(head, next, false); err != nil {
			return true, fmt.Errorf("checkout: %w", err)
		}
		head, err = r.Head()
		if err != nil {
			return true, err
		}
	}
}

func (r *stacksRepo) newCommit(tree plumbing.Hash, message string, parents []plumbing.Hash) (plumbing.Hash, error) {
	// The global scope needs $HOME, which a systemd service does not have.
	scope := gitconfig.SystemScope
	if _, err := os.UserHomeDir(); err != nil {
		scope = gitconfig.LocalScope
	}
	cfg, err := r.ConfigScoped(scope)
	if err != nil {
		return plumbing.ZeroHash, err
	}
	identity := object.Signature{Name: cfg.User.Name, Email: cfg.User.Email, When: time.Now()}
	if identity.Email == "" {
		identity.Name = "drover"
		identity.Email = "drover@" + localName()
	}
	c := object.Commit{Author: identity, Committer: identity, ParentHashes: parents, TreeHash: tree, Message: strings.TrimRight(message, "\n") + "\n"}
	obj := r.Storer.NewEncodedObject()
	if err = c.Encode(obj); err != nil {
		return plumbing.ZeroHash, err
	}
	return r.Storer.SetEncodedObject(obj)
}
