package drover

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/compose-spec/compose-go/v2/types"
	git "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing/format/index"
)

// BoundFile is a file in the stacks checkout that a service bind-mounts, and
// the hash of its registered revision.
type BoundFile struct{ Path, Hash string }

// boundFiles lists the files Git tracks that p's services bind-mount. Others
// may differ between nodes, so they cannot be part of the registration.
func boundFiles(p Project) ([]BoundFile, error) {
	// The check command's checkout may not be a repository yet.
	if checkRoot != "" {
		return nil, nil
	}
	stacks := checkoutDir()
	var paths []string
	for _, s := range p.Services {
		for _, m := range s.Volumes {
			if rel, err := filepath.Rel(stacks, m.Source); m.Type != "bind" || err != nil || !filepath.IsLocal(rel) {
				continue
			}
			info, err := os.Lstat(m.Source)
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			if err != nil {
				return nil, err
			}
			if info.Mode().IsRegular() {
				paths = append(paths, m.Source)
			}
		}
	}
	if len(paths) == 0 {
		return nil, nil
	}
	slices.Sort(paths)
	if _, err := os.Stat(filepath.Join(stacks, ".git")); errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	repo, err := git.PlainOpenWithOptions(stacks, &git.PlainOpenOptions{EnableDotGitCommonDir: true})
	if err != nil {
		return nil, fmt.Errorf("%s: %w", stacks, err)
	}
	idx, err := repo.Storer.Index()
	if err != nil {
		return nil, fmt.Errorf("%s: %w", stacks, err)
	}
	var out []BoundFile
	for _, path := range slices.Compact(paths) {
		rel, err := filepath.Rel(stacks, path)
		if err != nil {
			return nil, err
		}
		if _, err = idx.Entry(filepath.ToSlash(rel)); errors.Is(err, index.ErrEntryNotFound) {
			continue
		} else if err != nil {
			return nil, err
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		out = append(out, BoundFile{path, sha256Hex(raw)})
	}
	return out, nil
}

// checkedFiles returns the files besides the Compose file that a checkout must
// hold at their registered revision: the bound files and the secrets documents,
// which may change without the Compose file, as stack encrypt does.
func (s Stack) checkedFiles() []BoundFile {
	files := slices.Clone(s.Files)
	for _, f := range s.Secrets {
		if f.Content != nil {
			files = append(files, BoundFile{f.Path, sha256Hex(f.Content)})
		}
	}
	return files
}

// filesLabel records the bound files a container started with, as secretsLabel
// does its secrets.
const filesLabel = "drover.files"

// filesDigest hashes the files that service s mounts, or returns "" for none.
func filesDigest(files []BoundFile, s types.ServiceConfig) string {
	var b strings.Builder
	for _, f := range files {
		if slices.ContainsFunc(s.Volumes, func(v types.ServiceVolumeConfig) bool {
			return v.Type == types.VolumeTypeBind && filepath.Clean(v.Source) == f.Path
		}) {
			fmt.Fprintf(&b, "%s %s\n", f.Path, f.Hash)
		}
	}
	if b.Len() == 0 {
		return ""
	}
	return sha256Hex([]byte(b.String()))
}
