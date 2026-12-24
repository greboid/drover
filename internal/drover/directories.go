package drover

import (
	"fmt"
	"path/filepath"
	"slices"
)

// resolveBinds resolves declared host paths. Relative entries are against the
// Compose file's directory, which is at the same path on every node.
func (s Stack) resolveBinds(kind string, entries []string) ([]string, error) {
	var paths []string
	for _, entry := range entries {
		path := entry
		if !filepath.IsAbs(entry) {
			if entry == "" || s.File == nil {
				return nil, fmt.Errorf("invalid relative host %s %q", kind, entry)
			}
			path = filepath.Join(filepath.Dir(s.File.Path), entry)
		}
		if !pathOK(path) || path == "/var/run/docker.sock" || slices.Contains(paths, path) {
			return nil, fmt.Errorf("invalid or conflicting host %s %q", kind, entry)
		}
		paths = append(paths, path)
	}
	return paths, nil
}

func (s Stack) hostBinds() (dirs, files []string, err error) {
	if dirs, err = s.resolveBinds("directory", s.Meta.State.HostDirectories); err != nil {
		return nil, nil, err
	}
	if files, err = s.resolveBinds("file", s.Meta.State.HostFiles); err != nil {
		return nil, nil, err
	}
	for _, f := range files {
		if slices.Contains(dirs, f) {
			return nil, nil, fmt.Errorf("conflicting host file and directory %q", f)
		}
	}
	return dirs, files, nil
}

func (s Stack) allBinds() ([]string, error) {
	dirs, files, err := s.hostBinds()
	return append(dirs, files...), err
}
