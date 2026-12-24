package drover

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/format/index"

	"g5d.dev/drover/internal"
)

// Immutable Git objects describe both sides of the update. Recording their
// IDs before changing any files lets a later opener finish an interrupted move.
type checkoutUpdate struct {
	Branch        plumbing.ReferenceName
	Before, After plumbing.Hash
	IndexOnly     bool
	OriginalIndex gitFiles `json:",omitempty"`
	TempName      string
}

const updateJournal = "drover-update.json"

func (r *stacksRepo) update(head *plumbing.Reference, next plumbing.Hash, indexOnly bool) error {
	for _, marker := range []string{"MERGE_HEAD", "CHERRY_PICK_HEAD", "REVERT_HEAD", "rebase-apply", "rebase-merge", "sequencer"} {
		if _, err := os.Stat(filepath.Join(r.gitDir, marker)); err == nil {
			return fmt.Errorf("Git operation in progress (%s)", marker)
		} else if !os.IsNotExist(err) {
			return err
		}
	}
	if head.Hash() == next {
		return nil
	}
	u := checkoutUpdate{Branch: head.Name(), Before: head.Hash(), After: next, IndexOnly: indexOnly, TempName: ".drover-update-" + rand.Text()}
	return r.applyUpdate(u, false)
}

// pullBlocker reports what would stop a fast-forward from head to next, or
// nil when next has not been fetched or nothing local is in the way.
func (r *stacksRepo) pullBlocker(head, next plumbing.Hash) error {
	if _, err := r.CommitObject(next); err != nil {
		return nil
	}
	if ff, err := r.isAncestor(head, next); err != nil {
		return err
	} else if !ff {
		return fmt.Errorf("local commits at %.12s are not in the registered commit", head.String())
	}
	before, err := r.filesAt(head)
	if err != nil {
		return err
	}
	after, err := r.filesAt(next)
	if err != nil {
		return err
	}
	paths := changedPaths(before, after)
	idx, err := r.Storer.Index()
	if err != nil {
		return err
	}
	for _, e := range idx.Entries {
		if slices.Contains(paths, e.Name) && (gitFile{e.Hash, e.Mode}) != before[e.Name] {
			return fmt.Errorf("staged change at %s prevents Git update", e.Name)
		}
	}
	root, err := os.OpenRoot(r.root)
	if err != nil {
		return err
	}
	defer root.Close()
	return checkWorktree(root, paths, before, after, false)
}

func (r *stacksRepo) recoverUpdate() error {
	data, err := os.ReadFile(filepath.Join(r.gitDir, updateJournal))
	if os.IsNotExist(err) {
		// A process can stop after locking Git but before writing its journal.
		head, err := r.Reference(plumbing.HEAD, false)
		if err != nil {
			return err
		}
		name := head.Name()
		if head.Type() == plumbing.SymbolicReference {
			name = head.Target()
		}
		ref, err := r.refPath(name)
		if err != nil {
			return err
		}
		own, err := r.lock.Stat()
		if err != nil {
			return err
		}
		for _, path := range []string{ref + ".lock", filepath.Join(r.gitDir, "index.lock")} {
			info, err := os.Lstat(path)
			if os.IsNotExist(err) {
				continue
			}
			if err != nil {
				return err
			}
			if os.SameFile(own, info) {
				if err = os.Remove(path); err != nil {
					return err
				}
			}
		}
		return nil
	}
	if err != nil {
		return err
	}
	var u checkoutUpdate
	if err = json.Unmarshal(data, &u); err != nil {
		return err
	}
	return r.applyUpdate(u, true)
}

// Link the checkout lock into Git's lockfile namespace. After interruption a
// new holder of the flock can identify and reclaim only Drover's own locks.
func (r *stacksRepo) gitLock(path string) (func(), error) {
	source := r.lock.Name()
	if err := os.Link(source, path); err != nil {
		a, e := r.lock.Stat()
		b, e2 := os.Lstat(path)
		if !os.IsExist(err) || e != nil || e2 != nil || !os.SameFile(a, b) {
			return nil, fmt.Errorf("lock %s: %w", path, err)
		}
	}
	return func() { os.Remove(path) }, nil
}

func (r *stacksRepo) refPath(name plumbing.ReferenceName) (string, error) {
	if name == plumbing.HEAD {
		return filepath.Join(r.gitDir, "HEAD"), nil
	}
	if !name.IsBranch() || name.Validate() != nil {
		return "", fmt.Errorf("invalid branch %q", name)
	}
	dir := r.gitDir
	raw, err := os.ReadFile(filepath.Join(dir, "commondir"))
	if err == nil {
		dir = strings.TrimSpace(string(raw))
		if !filepath.IsAbs(dir) {
			dir = filepath.Join(r.gitDir, dir)
		}
	} else if !os.IsNotExist(err) {
		return "", err
	}
	return filepath.Join(dir, name.String()), nil
}

func checkParents(root *os.Root, name string) error {
	for d := filepath.Dir(name); d != "."; d = filepath.Dir(d) {
		stat, err := root.Lstat(d)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return err
		}
		if !stat.IsDir() {
			return fmt.Errorf("non-directory parent %s", d)
		}
	}
	return nil
}

func hasChildren(files gitFiles, name string) bool {
	for k := range files {
		if strings.HasPrefix(k, name+"/") {
			return true
		}
	}
	return false
}

// A file-to-directory change can hide old or future leaves below a file.
// The parent itself is checked separately and removed before creating leaves.
func worktreeEntry(root *os.Root, name string, before, after gitFiles) (gitFile, error) {
	parent := ""
	for part := range strings.SplitSeq(filepath.Dir(name), "/") {
		parent = filepath.Join(parent, part)
		info, err := root.Lstat(parent)
		if os.IsNotExist(err) {
			return gitFile{}, nil
		}
		if err != nil {
			return gitFile{}, err
		}
		if !info.IsDir() {
			if before[parent].Mode != 0 || after[parent].Mode != 0 {
				return gitFile{}, nil
			}
			return gitFile{}, fmt.Errorf("non-directory parent %s", parent)
		}
	}
	f, _, err := diskFile(root, name)
	return f, err
}

func checkDirectory(root *os.Root, name string, before gitFiles) error {
	return fs.WalkDir(root.FS(), name, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if p != name && before[p].Mode == 0 && (!d.IsDir() || !hasChildren(before, p)) {
			return fmt.Errorf("untracked file in the way: %s", p)
		}
		return nil
	})
}

func checkWorktree(root *os.Root, paths []string, before, after gitFiles, recovery bool) error {
	for _, name := range paths {
		old, new := before[name], after[name]
		if old.Mode == filemode.Submodule || new.Mode == filemode.Submodule {
			return fmt.Errorf("cannot update submodule %s automatically", name)
		}
		f, err := worktreeEntry(root, name, before, after)
		if err != nil {
			return err
		}
		if f == old || recovery && f == new {
			continue
		}
		if f.Mode == filemode.Dir && (hasChildren(before, name) || hasChildren(after, name)) {
			if new.Mode != 0 {
				if err := checkDirectory(root, name, before); err != nil {
					return err
				}
			}
			continue
		}
		if recovery && f.Mode == 0 && hasChildren(before, name) {
			continue
		}
		return fmt.Errorf("working tree change at %s prevents Git update", name)
	}
	return nil
}

func (r *stacksRepo) applyUpdate(u checkoutUpdate, recovery bool) error {
	if !strings.HasPrefix(u.TempName, ".drover-update-") || filepath.Base(u.TempName) != u.TempName {
		return errors.New("invalid checkout temporary filename")
	}
	ref, err := r.refPath(u.Branch)
	if err != nil {
		return err
	}
	if err = os.MkdirAll(filepath.Dir(ref), 0755); err != nil {
		return err
	}
	releaseRef, err := r.gitLock(ref + ".lock")
	if err != nil {
		return err
	}
	defer releaseRef()
	indexPath := filepath.Join(r.gitDir, "index")
	releaseIndex, err := r.gitLock(indexPath + ".lock")
	if err != nil {
		return err
	}
	defer releaseIndex()
	current, err := r.Reference(plumbing.HEAD, false)
	if err != nil {
		return err
	}
	if current.Type() == plumbing.SymbolicReference && current.Target() != u.Branch || current.Type() == plumbing.HashReference && u.Branch != plumbing.HEAD {
		return errors.New("checkout branch changed during Git update")
	}
	head, err := r.Head()
	var tip plumbing.Hash
	if err == nil {
		tip = head.Hash()
	} else if !errors.Is(err, plumbing.ErrReferenceNotFound) {
		return err
	}
	// The branch moves last. If it already moved, later operator edits are
	// outside the transaction and must be left alone.
	journal := filepath.Join(r.gitDir, updateJournal)
	if recovery && tip == u.After {
		return os.Remove(journal)
	}
	if tip != u.Before {
		return errors.New("checkout HEAD changed during Git update")
	}
	before, err := r.filesAt(u.Before)
	if err != nil {
		return err
	}
	after, err := r.filesAt(u.After)
	if err != nil {
		return err
	}
	paths := changedPaths(before, after)
	idx, err := r.Storer.Index()
	if err != nil {
		return err
	}
	byName := make(map[string]*index.Entry, len(idx.Entries))
	for _, entry := range idx.Entries {
		if !validGitPath(entry.Name) {
			return fmt.Errorf("invalid index path %q", entry.Name)
		}
		if entry.Stage != 0 {
			return fmt.Errorf("unresolved index entry %s", entry.Name)
		}
		if byName[entry.Name] != nil {
			return fmt.Errorf("duplicate index entry %s", entry.Name)
		}
		byName[entry.Name] = entry
		for d := filepath.Dir(entry.Name); d != "."; d = filepath.Dir(d) {
			if after[d].Mode != 0 && before[d] != after[d] && before[entry.Name].Mode == 0 {
				return fmt.Errorf("staged file in the way: %s", entry.Name)
			}
		}
	}
	if u.IndexOnly && !recovery {
		u.OriginalIndex = gitFiles{}
	}
	for _, name := range paths {
		for d := filepath.Dir(name); d != "."; d = filepath.Dir(d) {
			if after[name].Mode != 0 && byName[d] != nil && before[d].Mode == 0 {
				return fmt.Errorf("staged file in the way: %s", d)
			}
		}
		var staged gitFile
		if e := byName[name]; e != nil {
			staged = gitFile{e.Hash, e.Mode}
			if e.SkipWorktree {
				return fmt.Errorf("sparse checkout path %s", name)
			}
		}
		expected := before[name]
		if u.IndexOnly {
			if !recovery {
				u.OriginalIndex[name] = staged
			}
			expected = u.OriginalIndex[name]
		}
		if staged != expected && !(recovery && staged == after[name]) {
			return fmt.Errorf("staged change at %s prevents Git update", name)
		}
	}
	root, err := os.OpenRoot(r.root)
	if err != nil {
		return err
	}
	defer root.Close()
	if !u.IndexOnly {
		if err := checkWorktree(root, paths, before, after, recovery); err != nil {
			return err
		}
	}
	if !recovery {
		raw, err := json.Marshal(u)
		if err != nil {
			return err
		}
		if err = internal.WriteAtomic(journal, raw, 0600); err != nil {
			return err
		}
	}
	if !u.IndexOnly {
		if err := r.installFiles(root, paths, before, after, u.TempName); err != nil {
			return err
		}
	}
	idx.Entries = slices.DeleteFunc(idx.Entries, func(e *index.Entry) bool {
		return before[e.Name] != after[e.Name]
	})
	for _, name := range paths {
		if f, ok := after[name]; ok {
			entry := idx.Add(name)
			entry.Mode = f.Mode
			entry.Hash = f.Hash
		}
	}
	var encoded bytes.Buffer
	if err = index.NewEncoder(&encoded).Encode(idx); err != nil {
		return err
	}
	if err = internal.WriteAtomic(indexPath, encoded.Bytes(), 0644); err != nil {
		return err
	}
	if tip != u.After {
		if err = internal.WriteAtomic(ref, []byte(u.After.String()+"\n"), 0644); err != nil {
			return err
		}
	}
	return os.Remove(journal)
}

func (r *stacksRepo) installFiles(root *os.Root, paths []string, before, after gitFiles, tempName string) error {
	for _, name := range slices.Backward(paths) {
		if after[name].Mode != 0 {
			continue
		}
		f, err := worktreeEntry(root, name, before, after)
		if err != nil {
			return err
		}
		if f.Mode == 0 || f.Mode == filemode.Dir {
			continue
		}
		if err = root.Remove(name); err != nil {
			return err
		}
		for d := filepath.Dir(name); d != "."; d = filepath.Dir(d) {
			if err = root.Remove(d); err != nil {
				break
			}
		}
	}
	for _, name := range paths {
		new := after[name]
		if new.Mode == 0 {
			continue
		}
		if err := checkParents(root, name); err != nil {
			return err
		}
		existing, _, err := diskFile(root, name)
		if err != nil {
			return err
		}
		if existing == new {
			continue
		}
		if existing.Mode == filemode.Dir {
			if err = root.Remove(name); err != nil {
				return err
			}
		}
		if err = root.MkdirAll(filepath.Dir(name), 0755); err != nil {
			return err
		}
		// Rename each complete leaf into place. Recovery can then distinguish
		// a completed write from a pending one by its blob hash.
		if err = r.replaceGitLeaf(root, name, new, tempName); err != nil {
			return err
		}
	}
	return nil
}

// The journal reserves this name for the duration of the update. Retrying a
// partial write recreates the temporary leaf before renaming it into place.
func (r *stacksRepo) replaceGitLeaf(root *os.Root, name string, file gitFile, tempName string) error {
	blob, err := r.BlobObject(file.Hash)
	if err != nil {
		return err
	}
	reader, err := blob.Reader()
	if err != nil {
		return err
	}
	defer reader.Close()

	tmp := filepath.Join(filepath.Dir(name), tempName)
	if err := root.Remove(tmp); err != nil && !os.IsNotExist(err) {
		return err
	}
	if file.Mode == filemode.Symlink {
		data, err := io.ReadAll(reader)
		if err != nil {
			return err
		}
		if err := root.Symlink(string(data), tmp); err != nil {
			return err
		}
	} else {
		perm, err := file.Mode.ToOSFileMode()
		if err != nil {
			return err
		}
		f, err := root.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			return err
		}
		if _, err = io.Copy(f, reader); err == nil {
			err = f.Chmod(perm.Perm())
		}
		if err == nil {
			err = f.Sync()
		}
		closeErr := f.Close()
		if err != nil {
			return err
		}
		if closeErr != nil {
			return closeErr
		}
	}
	return root.Rename(tmp, name)
}
