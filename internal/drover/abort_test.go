package drover

import (
	"net/http"
	"slices"
	"strings"
	"testing"
)

func TestAbortMove(t *testing.T) {
	for _, tc := range []struct {
		fail string
		want []string
	}{
		{"presync:a", []string{"start:a", "discard:b"}},
		{"stop:a", []string{"start:a", "discard:b"}},
		{"copy:a", []string{"start:a", "discard:b"}},
		{"start:b", []string{"down:b", "start:a", "discard:b"}},
	} {
		t.Run(tc.fail, func(t *testing.T) {
			dir := t.TempDir()
			db := database{"git": registered()}
			if cli([]string{"move", "git", "b"}, db, &store{dir: dir}, &recorder{fail: tc.fail}) == nil {
				t.Fatal("expected interruption")
			}
			r := &recorder{}
			if err := cli([]string{"abort", "git"}, db, &store{dir: dir}, r); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(r.calls, tc.want) {
				t.Fatalf("calls %v, want %v", r.calls, tc.want)
			}
			saved, err := loadDB(dir)
			if err != nil {
				t.Fatal(err)
			}
			if s := saved["git"]; s.Owner != "a" || s.Move != nil {
				t.Fatalf("after abort owner %s move %+v", s.Owner, s.Move)
			}
		})
	}
}

func TestAbortRetriesAfterFailure(t *testing.T) {
	dir := t.TempDir()
	db := database{"git": registered()}
	if cli([]string{"move", "git", "b"}, db, &store{dir: dir}, &recorder{fail: "start:b"}) == nil {
		t.Fatal("expected interruption")
	}
	r := &recorder{fail: "discard:b"}
	if err := cli([]string{"abort", "git"}, db, &store{dir: dir}, r); err == nil || !strings.Contains(err.Error(), "--force") {
		t.Fatal(err)
	}
	if s := db["git"]; s.Owner != "a" || s.Move == nil || s.Move.Phase != "abort" {
		t.Fatalf("owner %s move %+v", s.Owner, s.Move)
	}
	if err := cli([]string{"resume", "git"}, db, &store{dir: dir}, &recorder{}); err == nil || !strings.Contains(err.Error(), "use abort") {
		t.Fatal(err)
	}
	// The destination is already down; a retry only starts the source and discards.
	r = &recorder{fail: "discard:b"}
	if err := cli([]string{"abort", "git", "--force"}, db, &store{dir: dir}, r); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(r.calls, []string{"start:a", "discard:b"}) || db["git"].Move != nil {
		t.Fatalf("calls %v move %+v", r.calls, db["git"].Move)
	}
}

func TestAbortRefusesAfterStart(t *testing.T) {
	s := registered()
	s.Owner = "b"
	s.Move = &Migration{From: "a", To: "b", ID: "x", Phase: "dns"}
	r := &recorder{}
	if err := cli([]string{"abort", "git"}, database{"git": s}, &store{dir: t.TempDir()}, r); err == nil || len(r.calls) != 0 {
		t.Fatal(r.calls, err)
	}
	if err := cli([]string{"abort", "git"}, database{"git": registered()}, &store{dir: t.TempDir()}, r); err == nil || err.Error() != "no pending migration" {
		t.Fatal(err)
	}
}

func TestVolumeRemoveChecksTransaction(t *testing.T) {
	var removed []string
	fakeDocker(t, func(w http.ResponseWriter, r *http.Request, path string) {
		switch {
		case r.Method == http.MethodGet && path == "/volumes/git_data":
			replyJSON(w, map[string]any{"Name": "git_data", "Labels": map[string]string{transactionLabel: "tx"}})
		case r.Method == http.MethodGet && path == "/volumes/git_other":
			replyJSON(w, map[string]any{"Name": "git_other"})
		case r.Method == http.MethodGet:
			replyError(w, http.StatusNotFound, "no such volume")
		case r.Method == http.MethodDelete:
			removed = append(removed, strings.TrimPrefix(path, "/volumes/"))
			w.WriteHeader(http.StatusNoContent)
		default:
			unexpected(w, r)
		}
	})
	n := localCtx()
	if _, err := opVolumeRemove(n, volumeRemoveParams{Name: "git_other", Transaction: "tx"}); err == nil {
		t.Fatal("removed a volume of no move")
	}
	if _, err := opVolumeRemove(n, volumeRemoveParams{Name: "git_data", Transaction: "other"}); err == nil {
		t.Fatal("removed a volume of another move")
	}
	if _, err := opVolumeRemove(n, volumeRemoveParams{Name: "git_gone", Transaction: "tx"}); err != nil {
		t.Fatal(err)
	}
	if _, err := opVolumeRemove(n, volumeRemoveParams{Name: "git_data", Transaction: "tx"}); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(removed, []string{"git_data"}) {
		t.Fatalf("removed %v", removed)
	}
}
