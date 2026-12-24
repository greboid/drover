package drover

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fakeVolume serves the inspection of a local volume at a temp mountpoint.
func fakeVolume(t *testing.T) (string, string) {
	t.Helper()
	data := t.TempDir()
	name := strings.Repeat("a", 64)
	fakeDocker(t, func(w http.ResponseWriter, r *http.Request, path string) {
		if path != "/volumes/"+name {
			unexpected(w, r)
			return
		}
		replyJSON(w, map[string]string{"Name": name, "Driver": "local", "Mountpoint": data})
	})
	return name, data
}

func TestVolumeSizeCountsHardLinksOnce(t *testing.T) {
	name, data := fakeVolume(t)
	if err := os.WriteFile(filepath.Join(data, "f"), make([]byte, 64<<10), 0600); err != nil {
		t.Fatal(err)
	}
	single, err := opVolumeSize(localCtx(), nameParams{name})
	if err != nil || single < 64 {
		t.Fatal(single, err)
	}
	if err := os.Link(filepath.Join(data, "f"), filepath.Join(data, "g")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("f", filepath.Join(data, "l")); err != nil {
		t.Fatal(err)
	}
	// Some filesystems give the symlink or the grown directory blocks of their own.
	if linked, err := opVolumeSize(localCtx(), nameParams{name}); err != nil || linked < single || linked >= single+64 {
		t.Fatal("hard link or symlink counted again", single, linked, err)
	}
}

func TestVolumeOccupied(t *testing.T) {
	name, data := fakeVolume(t)
	occupied := func(allowed ...string) bool {
		t.Helper()
		got, err := opVolumeOccupied(localCtx(), occupiedParams{Name: name, Allowed: allowed})
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	if occupied() {
		t.Fatal("empty volume occupied")
	}
	if err := os.MkdirAll(filepath.Join(data, "a", "b"), 0700); err != nil {
		t.Fatal(err)
	}
	if !occupied() || !occupied("a") || occupied("a", "a/b") {
		t.Fatal("unexpected result for nested mountpoint directories")
	}
	if err := os.WriteFile(filepath.Join(data, "a", ".hidden"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if !occupied("a", "a/b") {
		t.Fatal("missed hidden file")
	}
}
