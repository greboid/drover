package drover

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/object"
)

type gitFile struct {
	Hash plumbing.Hash
	Mode filemode.FileMode
}

type gitFiles map[string]gitFile

func validGitPath(name string) bool {
	return fs.ValidPath(name) && name != "." && !slices.ContainsFunc(strings.Split(name, "/"), func(s string) bool { return strings.EqualFold(s, ".git") })
}

func (r *stacksRepo) filesAt(commit plumbing.Hash) (gitFiles, error) {
	files := gitFiles{}
	if commit.IsZero() {
		return files, nil
	}
	c, err := r.CommitObject(commit)
	if err != nil {
		return nil, err
	}
	t, err := c.Tree()
	if err != nil {
		return nil, err
	}
	walk := object.NewTreeWalker(t, true, nil)
	defer walk.Close()
	for {
		name, e, err := walk.Next()
		if err == io.EOF {
			if name != "" {
				return nil, fmt.Errorf("missing Git tree %s", name)
			}
			return files, nil
		}
		if err != nil {
			return nil, err
		}
		if !validGitPath(name) {
			return nil, fmt.Errorf("invalid Git path %q", name)
		}
		if e.Mode != filemode.Dir {
			files[name] = gitFile{e.Hash, e.Mode}
		}
	}
}

// Build trees bottom-up, including untouched entries and their original modes.
func (r *stacksRepo) writeTree(files gitFiles) (plumbing.Hash, error) {
	dirs := map[string]*object.Tree{".": {}}
	for name, f := range files {
		parent := path.Dir(name)
		for d := parent; dirs[d] == nil; d = path.Dir(d) {
			if _, ok := files[d]; ok {
				return plumbing.ZeroHash, fmt.Errorf("file/directory conflict at %s", d)
			}
			dirs[d] = &object.Tree{}
		}
		dirs[parent].Entries = append(dirs[parent].Entries, object.TreeEntry{Name: path.Base(name), Mode: f.Mode, Hash: f.Hash})
	}
	// Descendants sort after their parents. Store their hashes in the parent
	// before encoding it. The root has no entry in its own parent.
	names := slices.Sorted(maps.Keys(dirs))
	for _, name := range slices.Backward(names) {
		if name == "." {
			continue
		}
		h, err := r.storeTree(dirs[name])
		if err != nil {
			return plumbing.ZeroHash, err
		}
		parent := dirs[path.Dir(name)]
		parent.Entries = append(parent.Entries, object.TreeEntry{Name: path.Base(name), Mode: filemode.Dir, Hash: h})
	}
	return r.storeTree(dirs["."])
}
func (r *stacksRepo) storeTree(tree *object.Tree) (plumbing.Hash, error) {
	sort.Sort(object.TreeEntrySorter(tree.Entries))
	obj := r.Storer.NewEncodedObject()
	if err := tree.Encode(obj); err != nil {
		return plumbing.ZeroHash, err
	}
	return r.Storer.SetEncodedObject(obj)
}

func changedPaths(old, new gitFiles) []string {
	var paths []string
	for name, f := range old {
		if new[name] != f {
			paths = append(paths, name)
		}
	}
	for name := range new {
		if _, ok := old[name]; !ok {
			paths = append(paths, name)
		}
	}
	slices.Sort(paths)
	return paths
}

func (r *stacksRepo) mergeTip(local, remote plumbing.Hash) (plumbing.Hash, error) {
	l, err := r.CommitObject(local)
	if err != nil {
		return plumbing.ZeroHash, err
	}
	other, err := r.CommitObject(remote)
	if err != nil {
		return plumbing.ZeroHash, err
	}
	bases, err := l.MergeBase(other)
	if err != nil {
		return plumbing.ZeroHash, err
	}
	if len(bases) != 1 {
		return plumbing.ZeroHash, errors.New("merge requires a unique common ancestor")
	}
	base := bases[0].Hash
	if base == local {
		return remote, nil
	}
	if base == remote {
		return local, nil
	}
	original, err := r.filesAt(base)
	if err != nil {
		return plumbing.ZeroHash, err
	}
	merged, err := r.filesAt(local)
	if err != nil {
		return plumbing.ZeroHash, err
	}
	incoming, err := r.filesAt(remote)
	if err != nil {
		return plumbing.ZeroHash, err
	}
	for _, name := range changedPaths(original, incoming) {
		if original[name] != merged[name] {
			return plumbing.ZeroHash, fmt.Errorf("both branches changed %s", name)
		}
		if f, exists := incoming[name]; exists {
			merged[name] = f
		} else {
			delete(merged, name)
		}
	}
	tree, err := r.writeTree(merged)
	if err != nil {
		return plumbing.ZeroHash, err
	}
	return r.newCommit(tree, "Merge upstream stacks changes", []plumbing.Hash{local, remote})
}

// diskFile reads a single leaf without following symlinks. Its caller checks ancestors.
func diskFile(root *os.Root, name string) (gitFile, []byte, error) {
	info, err := root.Lstat(name)
	if errors.Is(err, fs.ErrNotExist) {
		return gitFile{}, nil, nil
	}
	if err != nil {
		return gitFile{}, nil, err
	}
	mode, err := filemode.NewFromOSFileMode(info.Mode())
	if err != nil {
		return gitFile{}, nil, err
	}
	var data []byte
	switch {
	case mode.IsRegular():
		data, err = root.ReadFile(name)
	case mode == filemode.Symlink:
		var target string
		target, err = root.Readlink(name)
		data = []byte(target)
	case mode == filemode.Dir:
		return gitFile{Mode: mode}, nil, nil
	default:
		return gitFile{}, nil, fmt.Errorf("unsupported file %s", name)
	}
	if err != nil {
		return gitFile{}, nil, err
	}
	return gitFile{plumbing.ComputeHash(plumbing.BlobObject, data), mode}, data, nil
}

func commitFiles(ctx context.Context, dir, message string, paths []string) error {
	r, err := openStacks(dir)
	if errors.Is(err, errNoCheckout) {
		return nil
	}
	if err != nil {
		return err
	}
	defer r.close()
	head, err := r.Head()
	var parents []plumbing.Hash
	if errors.Is(err, plumbing.ErrReferenceNotFound) {
		ref, e := r.Reference(plumbing.HEAD, false)
		if e != nil {
			return e
		}
		head = plumbing.NewHashReference(ref.Target(), plumbing.ZeroHash)
	} else if err != nil {
		return err
	} else {
		parents = []plumbing.Hash{head.Hash()}
	}
	files, err := r.filesAt(head.Hash())
	if err != nil {
		return err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	for _, p := range paths {
		if err := ctx.Err(); err != nil {
			return err
		}
		name, err := filepath.Rel(dir, p)
		if err != nil {
			return err
		}
		if !validGitPath(name) {
			return fmt.Errorf("invalid commit path %s", name)
		}
		if err := checkParents(root, name); err != nil {
			return err
		}
		f, data, err := diskFile(root, name)
		if err != nil {
			return err
		}
		if f.Mode == 0 {
			delete(files, name)
			continue
		}
		if !f.Mode.IsFile() {
			return fmt.Errorf("cannot commit %s", name)
		}
		obj := &plumbing.MemoryObject{}
		obj.SetType(plumbing.BlobObject)
		if _, err = obj.Write(data); err != nil {
			return err
		}
		if _, err = r.Storer.SetEncodedObject(obj); err != nil {
			return err
		}
		files[name] = f
	}
	tree, err := r.writeTree(files)
	if err != nil {
		return err
	}
	if len(parents) > 0 {
		parent, err := r.CommitObject(head.Hash())
		if err != nil {
			return err
		}
		if parent.TreeHash == tree {
			return nil
		}
	}
	next, err := r.newCommit(tree, message, parents)
	if err != nil {
		return err
	}
	return r.update(head, next, true)
}
