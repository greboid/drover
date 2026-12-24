package drover

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	git "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
)

// stackCommit is the last commit that changed a stack's directory.
type stackCommit struct {
	Hash, Subject string
	// Modified is set when the Compose file differs from the commit.
	Modified bool `json:",omitempty"`
}

func (c *stackCommit) same(o *stackCommit) bool {
	return c == o || c != nil && o != nil && *c == *o
}

func (c stackCommit) Short() string { return c.Hash[:min(len(c.Hash), 7)] }

// commitOf returns the commit checked out in stacks that last changed the
// directory of file. It only reads, so takes no lock.
func commitOf(ctx context.Context, stacks, file string) (stackCommit, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	rel, err := filepath.Rel(stacks, file)
	if err != nil || !filepath.IsLocal(rel) {
		return stackCommit{}, fmt.Errorf("%s is outside %s", file, stacks)
	}
	rel = filepath.ToSlash(rel)
	repo, err := git.PlainOpenWithOptions(stacks, &git.PlainOpenOptions{EnableDotGitCommonDir: true})
	if errors.Is(err, git.ErrRepositoryNotExists) {
		return stackCommit{}, errNoCheckout
	}
	if err != nil {
		return stackCommit{}, err
	}
	head, err := repo.Head()
	if err != nil {
		return stackCommit{}, err
	}
	c, err := repo.CommitObject(head.Hash())
	if err != nil {
		return stackCommit{}, err
	}
	raw, err := os.ReadFile(file)
	if err != nil {
		return stackCommit{}, err
	}
	committed, err := entryAt(c, rel)
	if err != nil {
		return stackCommit{}, err
	}
	out := stackCommit{Modified: committed != plumbing.ComputeHash(plumbing.BlobObject, raw)}
	dir := rel
	if i := strings.LastIndex(rel, "/"); i >= 0 {
		dir = rel[:i]
	}
	want, err := entryAt(c, dir)
	if err != nil {
		return stackCommit{}, err
	}
	for {
		// As git log does, follow a parent that has the same directory.
		var next *object.Commit
		for i := range c.NumParents() {
			if err := ctx.Err(); err != nil {
				return stackCommit{}, err
			}
			parent, err := c.Parent(i)
			if errors.Is(err, plumbing.ErrObjectNotFound) {
				// The clone is shallow.
				continue
			}
			if err != nil {
				return stackCommit{}, err
			}
			got, err := entryAt(parent, dir)
			if err != nil {
				return stackCommit{}, err
			}
			if got == want {
				next = parent
				break
			}
		}
		if next == nil {
			break
		}
		c = next
	}
	out.Hash = c.Hash.String()
	out.Subject, _, _ = strings.Cut(strings.TrimSpace(c.Message), "\n")
	return out, nil
}

// entryAt returns the hash of path in c, or the zero hash when it is missing.
func entryAt(c *object.Commit, path string) (plumbing.Hash, error) {
	t, err := c.Tree()
	if err != nil {
		return plumbing.ZeroHash, err
	}
	e, err := t.FindEntry(path)
	if errors.Is(err, object.ErrEntryNotFound) || errors.Is(err, object.ErrDirectoryNotFound) {
		return plumbing.ZeroHash, nil
	}
	if err != nil {
		return plumbing.ZeroHash, err
	}
	return e.Hash, nil
}
