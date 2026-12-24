package drover

import (
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

type containerMount struct{ Type, Name, Source, Destination string }

var anonymousVolumeName = regexp.MustCompile(`^[0-9a-f]{64}$`)

// nested holds the destinations of the container's other mounts. Their
// mountpoint directories inside m are allowed.
func verifyEmptyImageVolume(host, image, container string, m containerMount, nested []string) error {
	if m.Type != "volume" || !anonymousVolumeName.MatchString(m.Name) || !pathOK(m.Source) {
		return errors.New("expected an anonymous Docker volume")
	}
	targets, err := call[map[string]json.RawMessage](host, "image.volumes", imageParams{image})
	if err != nil {
		return err
	}
	if _, ok := targets[m.Destination]; !ok {
		return errors.New("mount is not declared by the running image")
	}
	vols, err := call[[]volumeInfo](host, "volume.inspect", nameParams{m.Name})
	if err != nil {
		return err
	}
	if v, ok := localVolume(vols, m.Name); !ok || v.Mountpoint != m.Source || len(v.Options) != 0 || v.Labels["com.docker.compose.project"] != "" {
		return errors.New("unexpected source volume identity or storage driver")
	}
	users, err := call[[]string](host, "volume.users", nameParams{m.Name})
	if err != nil {
		return err
	}
	if !slices.Equal(users, []string{container}) {
		return errors.New("volume is not exclusive to the source container")
	}
	occupied, err := call[bool](host, "volume.occupied", occupiedParams{Name: m.Name, Allowed: mountpointDirs(m.Destination, nested)})
	if err != nil {
		return err
	}
	if occupied {
		return fmt.Errorf("volume %s contains data; preserve it in a declared project volume before moving", m.Name)
	}
	return nil
}

// mountpointDirs returns the paths, relative to dest, of every directory on
// the way to a mount nested under dest.
func mountpointDirs(dest string, nested []string) []string {
	var dirs []string
	for _, n := range nested {
		rel, ok := strings.CutPrefix(n, dest+"/")
		if !pathOK(n) || !ok {
			continue
		}
		for p := rel; p != "."; p = filepath.Dir(p) {
			if !slices.Contains(dirs, p) {
				dirs = append(dirs, p)
			}
		}
	}
	slices.Sort(dirs)
	return dirs
}
