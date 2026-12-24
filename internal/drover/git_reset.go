package drover

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/format/index"
	"github.com/go-git/go-git/v5/plumbing/object"

	"g5d.dev/drover/internal"
)

// discardedRefs holds what each reset discarded. Nothing pushes or prunes it.
const discardedRefs = "refs/drover/discarded/"

type resetParams struct{ DryRun bool }

type droppedCommit struct{ Hash, Subject string }

type resetResult struct {
	Before, After string
	Files         []string        `json:",omitempty"`
	Commits       []droppedCommit `json:",omitempty"`
	// Saved is the ref holding the discarded files and commits.
	Saved string `json:",omitempty"`
}

func opStacksReset(n nodeCtx, p resetParams) (resetResult, error) {
	for {
		res, err := resetStacks(n.ctx, filepath.Join(n.dir, stacksName), p.DryRun)
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			return res, err
		}
		select {
		case <-n.ctx.Done():
			return res, n.ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

// resetStacks makes the checkout's tracked files match its upstream branch,
// first saving local edits and commits under discardedRefs. Untracked files
// stay; one the upstream also has is saved and replaced.
func resetStacks(ctx context.Context, dir string, dryRun bool) (resetResult, error) {
	var res resetResult
	ctx, cancel := context.WithTimeout(ctx, gitTimeout)
	defer cancel()
	r, err := lockStacks(dir)
	if err != nil {
		return res, err
	}
	defer r.close()
	// An interrupted update that local edits stop from finishing is replaced below.
	recoverErr := r.recoverUpdate()
	for _, marker := range []string{"rebase-apply", "rebase-merge", "sequencer"} {
		if _, err := os.Stat(filepath.Join(r.gitDir, marker)); err == nil {
			return res, fmt.Errorf("Git operation in progress (%s); finish or abort it on the node", marker)
		}
	}
	head, err := r.Head()
	if err != nil {
		return res, errors.Join(err, recoverErr)
	}
	if !head.Name().IsBranch() {
		return res, errors.New("checkout is not on a branch")
	}
	u, err := r.upstream(head)
	if err != nil {
		return res, fmt.Errorf("upstream of %s: %w", head.Name().Short(), err)
	}
	tip, err := r.fetch(ctx, u)
	if err != nil {
		return res, fmt.Errorf("fetch: %w", err)
	}
	res.Before, res.After = head.Hash().String(), tip.String()
	if res.Commits, err = r.commitsOutside(head.Hash(), tip); err != nil {
		return res, err
	}
	before, err := r.filesAt(head.Hash())
	if err != nil {
		return res, err
	}
	after, err := r.filesAt(tip)
	if err != nil {
		return res, err
	}
	root, err := os.OpenRoot(r.root)
	if err != nil {
		return res, err
	}
	defer root.Close()
	local, err := r.localChanges(root, before, after)
	if err != nil {
		return res, err
	}
	res.Files = local.changed
	if dryRun {
		return res, nil
	}
	if len(res.Files) > 0 || len(res.Commits) > 0 {
		if res.Saved, err = r.saveDiscarded(root, head.Hash(), tip, local.files); err != nil {
			return res, fmt.Errorf("save local changes: %w", err)
		}
	}
	tempName := ".drover-update-" + rand.Text()
	if err := r.installFiles(root, local.restore, before, after, tempName); err != nil {
		return res, err
	}
	if err := r.writeIndex(before); err != nil {
		return res, err
	}
	for _, marker := range []string{"MERGE_HEAD", "MERGE_MSG", "MERGE_MODE", "CHERRY_PICK_HEAD", "REVERT_HEAD", updateJournal} {
		if err := os.Remove(filepath.Join(r.gitDir, marker)); err != nil && !os.IsNotExist(err) {
			return res, err
		}
	}
	if head.Hash() == tip {
		return res, nil
	}
	// Every file now holds its old or new version, as after an interrupted update.
	up := checkoutUpdate{Branch: head.Name(), Before: head.Hash(), After: tip, TempName: tempName}
	raw, err := json.Marshal(up)
	if err != nil {
		return res, err
	}
	if err := internal.WriteAtomic(filepath.Join(r.gitDir, updateJournal), raw, 0600); err != nil {
		return res, err
	}
	return res, r.applyUpdate(up, true)
}

type localState struct {
	// files is the tracked files as they are on disk.
	files gitFiles
	// changed lists what a reset discards.
	changed []string
	// restore lists files that hold neither their old nor their new version.
	restore []string
}

func (r *stacksRepo) localChanges(root *os.Root, before, after gitFiles) (localState, error) {
	l := localState{files: gitFiles{}}
	names := changedPaths(before, gitFiles{})
	for name := range after {
		if _, ok := before[name]; !ok {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	for _, name := range names {
		old, new := before[name], after[name]
		if old.Mode == filemode.Submodule || new.Mode == filemode.Submodule {
			if old != new {
				return l, fmt.Errorf("cannot update submodule %s automatically", name)
			}
			l.files[name] = old
			continue
		}
		f, err := worktreeEntry(root, name, before, after)
		if err != nil {
			return l, err
		}
		if f.Mode == filemode.Dir {
			if new.Mode == 0 {
				continue
			}
			if err := checkDirectory(root, name, before); err != nil {
				return l, err
			}
			if !hasChildren(before, name) {
				l.changed = append(l.changed, "replaced by a directory: "+name)
				l.restore = append(l.restore, name)
			}
			continue
		}
		if f.Mode != 0 {
			l.files[name] = f
		}
		if f == old || f == new {
			continue
		}
		kind := "modified"
		switch {
		case f.Mode == 0:
			kind = "deleted"
		case old.Mode == 0:
			kind = "untracked"
		}
		l.changed = append(l.changed, kind+": "+name)
		l.restore = append(l.restore, name)
	}
	idx, err := r.Storer.Index()
	if err != nil {
		return l, err
	}
	for _, e := range idx.Entries {
		staged := gitFile{e.Hash, e.Mode}
		if e.Stage != 0 || !validGitPath(e.Name) || staged == before[e.Name] || staged == after[e.Name] {
			continue
		}
		f, err := worktreeEntry(root, e.Name, before, after)
		if err != nil {
			return l, err
		}
		if f == staged {
			continue
		}
		l.changed = append(l.changed, "staged: "+e.Name)
		// The version on disk is the one saved when both were edited.
		if !slices.Contains(l.restore, e.Name) || f.Mode == 0 {
			l.files[e.Name] = staged
		}
	}
	return l, nil
}

func (r *stacksRepo) commitsOutside(head, tip plumbing.Hash) ([]droppedCommit, error) {
	if in, err := r.isAncestor(head, tip); err != nil || in {
		return nil, err
	}
	upstream, err := r.CommitObject(tip)
	if err != nil {
		return nil, err
	}
	seen := map[plumbing.Hash]bool{}
	err = object.NewCommitPreorderIter(upstream, nil, nil).ForEach(func(c *object.Commit) error {
		seen[c.Hash] = true
		return nil
	})
	if err != nil {
		return nil, err
	}
	local, err := r.CommitObject(head)
	if err != nil {
		return nil, err
	}
	var out []droppedCommit
	err = object.NewCommitPreorderIter(local, seen, nil).ForEach(func(c *object.Commit) error {
		subject, _, _ := strings.Cut(c.Message, "\n")
		out = append(out, droppedCommit{c.Hash.String(), subject})
		return nil
	})
	return out, err
}

func (r *stacksRepo) saveDiscarded(root *os.Root, head, tip plumbing.Hash, files gitFiles) (string, error) {
	for name, f := range files {
		if f.Mode == filemode.Submodule || r.Storer.HasEncodedObject(f.Hash) == nil {
			continue
		}
		now, data, err := diskFile(root, name)
		if err != nil {
			return "", err
		}
		if now != f {
			return "", fmt.Errorf("%s changed while it was being saved", name)
		}
		obj := &plumbing.MemoryObject{}
		obj.SetType(plumbing.BlobObject)
		if _, err := obj.Write(data); err != nil {
			return "", err
		}
		if _, err := r.Storer.SetEncodedObject(obj); err != nil {
			return "", err
		}
	}
	tree, err := r.writeTree(files)
	if err != nil {
		return "", err
	}
	saved, err := r.newCommit(tree, fmt.Sprintf("Checkout before reset to %.12s", tip.String()), []plumbing.Hash{head})
	if err != nil {
		return "", err
	}
	name := plumbing.ReferenceName(discardedRefs + time.Now().UTC().Format("20060102T150405.000Z"))
	return name.String(), r.Storer.SetReference(plumbing.NewHashReference(name, saved))
}

func (r *stacksRepo) writeIndex(files gitFiles) error {
	path := filepath.Join(r.gitDir, "index")
	release, err := r.gitLock(path + ".lock")
	if err != nil {
		return err
	}
	defer release()
	idx := &index.Index{Version: 2}
	for _, name := range changedPaths(files, gitFiles{}) {
		e := idx.Add(name)
		e.Hash, e.Mode = files[name].Hash, files[name].Mode
	}
	var encoded bytes.Buffer
	if err := index.NewEncoder(&encoded).Encode(idx); err != nil {
		return err
	}
	return internal.WriteAtomic(path, encoded.Bytes(), 0644)
}

func resetCheckoutCommand(ctx context.Context, node string, args []string, db database, st *store, b backend) error {
	flags := newFlags("reset-checkout")
	dryRun := flags.Bool("dry-run", false, "list what would be discarded only")
	if err := parseFlags(flags, args); err != nil {
		return err
	}
	res, err := call[resetResult](node, "stacks.reset", resetParams{DryRun: *dryRun})
	if err != nil {
		return fmt.Errorf("reset checkout: %w", err)
	}
	printReset(output, node, res, *dryRun)
	if *dryRun {
		return nil
	}
	if err := st.forgetCommits(res, db); err != nil {
		return err
	}
	return st.pullRefresh(ctx, db, filepath.Join(st.dir, stacksName), b, selection{node: node})
}

// forgetCommits moves the registered commit to the new tip when the reset
// discarded it, as no pulled checkout could contain it again.
func (st *store) forgetCommits(res resetResult, db database) error {
	if !slices.ContainsFunc(res.Commits, func(d droppedCommit) bool { return d.Hash == st.state.Commit }) {
		return nil
	}
	st.commit = res.After
	return st.save(db)
}

func printReset(w io.Writer, node string, res resetResult, dryRun bool) {
	verb := "discarded "
	if dryRun {
		verb = "would discard "
	}
	for _, f := range res.Files {
		step(w, node, verb+f)
	}
	for _, c := range res.Commits {
		step(w, node, fmt.Sprintf("%scommit %.12s %s", verb, c.Hash, c.Subject))
	}
	if len(res.Files) == 0 && len(res.Commits) == 0 {
		step(w, node, "no local changes to discard")
	}
	if res.Saved != "" {
		step(w, node, "saved them as ", res.Saved)
	}
	switch {
	case dryRun && res.Before != res.After:
		step(w, node, fmt.Sprintf("would move the checkout from %.12s to %.12s", res.Before, res.After))
	case !dryRun:
		step(w, node, fmt.Sprintf("checkout is at %.12s", res.After))
	}
}
