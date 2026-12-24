package drover

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// checkRoot is the checkout the check command reads in place of the one in the
// state directory.
var checkRoot string

func nodeCheckout() string { return filepath.Join(stateDir(), stacksName) }

// checkoutDir is the stacks checkout that secrets must be in.
func checkoutDir() string { return cmp.Or(checkRoot, nodeCheckout()) }

// relocate points paths in the checkout on a node at checkRoot, as a file may
// name them in full.
func (s *Stack) relocate() {
	from := nodeCheckout()
	if checkRoot == "" || checkRoot == from {
		return
	}
	s.Config = bytes.ReplaceAll(s.Config, []byte(`"`+from+`"`), []byte(`"`+checkRoot+`"`))
	s.Config = bytes.ReplaceAll(s.Config, []byte(`"`+from+`/`), []byte(`"`+checkRoot+`/`))
	for _, paths := range [][]string{s.Meta.State.HostFiles, s.Meta.State.HostDirectories} {
		for i, p := range paths {
			if rest, ok := strings.CutPrefix(p, from); ok && (rest == "" || rest[0] == '/') {
				paths[i] = checkRoot + rest
			}
		}
	}
}

// checkCommand checks the Compose files under a path as registering them
// would, without a daemon or Docker. Problems that only stop a registered
// stack from starting are warnings, as a new stack may still get its secrets.
func checkCommand(args []string, w io.Writer) error {
	pos, err := parseArgs(newFlags("check"), args)
	if err != nil {
		return err
	}
	if len(pos) > 1 {
		return errors.New(usage)
	}
	path := "."
	if len(pos) == 1 {
		path = pos[0]
	}
	if path, err = filepath.Abs(path); err != nil {
		return err
	}
	if path, err = filepath.EvalSymlinks(path); err != nil {
		return err
	}
	if !pathOK(path) {
		return fmt.Errorf("cannot check files in %s: Drover allows only letters, digits and _ . - in paths", path)
	}
	files, batch, err := composeFiles(path)
	if err != nil {
		return err
	}
	root := checkoutOf(path)
	checkRoot = root
	defer func() { checkRoot = "" }()

	seen := map[string]string{}
	failed, unmanaged := 0, 0
	for _, file := range files {
		show := file
		if rel, err := filepath.Rel(root, file); err == nil {
			show = rel
		}
		s, name, err := importFile(file, "")
		if batch && errors.Is(err, errUnmanaged) {
			unmanaged++
			say(w, show+": ", warnSpan("skipped"), ", no x-drover metadata")
			continue
		}
		if err == nil && seen[name] != "" {
			err = fmt.Errorf("project %s is already defined in %s", name, seen[name])
		}
		if err != nil {
			failed++
			say(w, show+": ", badSpan("failed"), ": "+err.Error())
			continue
		}
		seen[name] = show
		on := strings.Join(s.Meta.Placement.Nodes, ", ")
		if s.Meta.allNodes() {
			on = "every member"
		}
		say(w, show+": ", goodSpan("ok"), ", "+name+" "+modeOf(s.Meta)+" on "+on)
		if msg := s.Meta.deprecation(); msg != "" {
			warnf(w, "%s: %s", show, msg)
		}
		for _, problem := range startProblems(s) {
			warnf(w, "%s: %v", show, problem)
		}
	}
	switch {
	case failed > 0:
		return fmt.Errorf("%d of %d stacks would not register", failed, len(files)-unmanaged)
	case len(seen) == 0:
		return fmt.Errorf("no managed Compose files in %s", path)
	}
	return nil
}

// checkoutOf returns the Git checkout path is in, or the directory itself.
func checkoutOf(path string) string {
	if info, err := os.Stat(path); err == nil && !info.IsDir() {
		path = filepath.Dir(path)
	}
	for dir := path; ; dir = filepath.Dir(dir) {
		if _, err := os.Stat(filepath.Join(dir, ".git")); err == nil {
			return dir
		}
		if dir == filepath.Dir(dir) {
			return path
		}
	}
}

func startProblems(s Stack) []error {
	p, err := s.project()
	if err != nil {
		return []error{err}
	}
	var problems []error
	if err := s.secretsReady(p); err != nil {
		problems = append(problems, err)
	}
	for _, f := range s.Meta.State.HostFiles {
		if filepath.IsAbs(f) {
			continue
		}
		if info, err := os.Stat(filepath.Join(filepath.Dir(s.File.Path), f)); err != nil || !info.Mode().IsRegular() {
			problems = append(problems, fmt.Errorf("host file %s is not a file in the checkout", f))
		}
	}
	return problems
}
