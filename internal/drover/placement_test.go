package drover

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const globalExample = `x-drover:
  placement: {mode: global}
  state: {type: local, migration: offline}
services:
  web: {image: test}
`

func writeCompose(t *testing.T, body string) string {
	t.Helper()
	file := filepath.Join(t.TempDir(), "proxy", "compose.yml")
	if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	return file
}

func TestPlacementModes(t *testing.T) {
	for _, tc := range []struct {
		name, body, mode, err string
		deprecated            bool
	}{
		{name: "each", body: strings.Replace(example, "mode: singleton", "mode: each", 1), mode: modeEach},
		{name: "global with nodes", body: strings.Replace(example, "mode: singleton", "mode: global", 1), mode: modeEach, deprecated: true},
		{name: "global", body: globalExample, mode: modeGlobal},
		{name: "each without nodes", body: strings.Replace(globalExample, "mode: global", "mode: each", 1), err: "needs nodes"},
		{name: "unknown", body: strings.Replace(example, "mode: singleton", "mode: spread", 1), err: "expected placement mode"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _, err := importFile(writeCompose(t, tc.body), "")
			if tc.err != "" {
				if err == nil || !strings.Contains(err.Error(), tc.err) {
					t.Fatalf("err %v, want %q", err, tc.err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if s.Meta.Placement.Mode != tc.mode || !s.multi() || (s.Meta.deprecation() != "") != tc.deprecated {
				t.Fatalf("mode %s, deprecation %q", s.Meta.Placement.Mode, s.Meta.deprecation())
			}
		})
	}
}

func TestStoredModes(t *testing.T) {
	each := each("a", "b")
	db, err := writeModes(eachFormat-1, database{"proxy": each})
	if err != nil || db["proxy"].Meta.Placement.Mode != modeGlobal {
		t.Fatal(db, err)
	}
	readModes(eachFormat-1, db)
	if db["proxy"].Meta.Placement.Mode != modeEach {
		t.Fatal(db)
	}
	g := each
	g.Meta.Placement.Mode = modeGlobal
	if _, err := writeModes(eachFormat-1, database{"proxy": g}); !errors.Is(err, errGlobalFormat) {
		t.Fatal(err)
	}
	db, err = writeModes(eachFormat, database{"proxy": g, "each": each})
	readModes(eachFormat, db)
	if err != nil || db["proxy"].Meta.Placement.Mode != modeGlobal || db["each"].Meta.Placement.Mode != modeEach {
		t.Fatal(db, err)
	}
}

func TestSaveStoresEachForOlderFormat(t *testing.T) {
	dir := t.TempDir()
	st := &store{dir: dir, format: eachFormat - 1}
	if err := st.save(database{"proxy": each("a")}); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, stateName))
	if err != nil {
		t.Fatal(err)
	}
	var stored struct{ Stacks map[string]Stack }
	if err := json.Unmarshal(raw, &stored); err != nil || stored.Stacks["proxy"].Meta.Placement.Mode != modeGlobal {
		t.Fatal(string(raw), err)
	}
	if got := mustState(t, dir).Stacks["proxy"].Meta.Placement.Mode; got != modeEach {
		t.Fatal(got)
	}
}

func TestRegisterGlobal(t *testing.T) {
	file := writeCompose(t, globalExample)
	members := []string{"a", "b", "c"}
	st := &store{dir: t.TempDir(), format: eachFormat - 1, state: stateFile{Coordinators: members}}
	db := database{}
	if err := registerPath(file, "", db, st, func(string) ([]string, error) { return nil, nil }); !errors.Is(err, errGlobalFormat) {
		t.Fatal(err)
	}
	st.format = eachFormat
	if err := registerPath(file, "", db, st, func(string) ([]string, error) { return nil, nil }); err != nil {
		t.Fatal(err)
	}
	s := db["proxy"]
	if s.Meta.Placement.Mode != modeGlobal || !slices.Equal(s.Meta.Placement.Nodes, members) || !slices.Equal(s.Pending, members) {
		t.Fatal(s.Meta.Placement, s.Pending)
	}
	if got := mustState(t, st.dir).Stacks["proxy"].Meta.Placement.Mode; got != modeGlobal {
		t.Fatal(got)
	}
	// A new member is added to the placement on the next registration.
	st.state.Coordinators = append(members, "d")
	if err := registerPath(file, "", db, st, func(string) ([]string, error) { return nil, nil }); err != nil {
		t.Fatal(err)
	}
	if s := db["proxy"]; !slices.Equal(s.Meta.Placement.Nodes, st.state.Coordinators) || len(s.Drain) != 0 {
		t.Fatal(s.Meta.Placement, s.Drain)
	}
}

func TestForgetLeavesGlobalPlacement(t *testing.T) {
	g := each("a", "gone")
	g.Meta.Placement.Mode = modeGlobal
	st := &store{state: stateFile{Stacks: database{"proxy": g, "each": each("a", "gone")}}}
	if !st.dropWork("gone") {
		t.Fatal("no change reported")
	}
	if s := st.state.Stacks; !slices.Equal(s["proxy"].Meta.Placement.Nodes, []string{"a"}) || !slices.Equal(s["each"].Meta.Placement.Nodes, []string{"a", "gone"}) {
		t.Fatal(s)
	}
}
