package drover

import (
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"g5d.dev/drover/internal"
)

// Baseline operations remain available except for retired protocols.
func TestBaselineOpsServed(t *testing.T) {
	ours := advertisedOps()
	for _, op := range baselineOps {
		// The retired subprocess protocol requires both migration nodes to upgrade.
		// secrets.publish compared compose-sops provider files; the plugin now reads the checkout.
		// The other secrets ops took a compose-sops key file; their .v2 use the runcage identity.
		// compose took a rendered model; compose.v2 loads the stack's file from the checkout.
		if slices.Contains([]string{"rsync.version", "volume.receive", "volume.send", "secrets.publish", "secrets.check", "secrets.recipient", "secrets.rekey", "compose"}, op) {
			if slices.Contains(ours, op) {
				t.Errorf("advertising retired operation %s", op)
			}
			continue
		}
		if !slices.Contains(ours, op) {
			t.Errorf("%s is no longer served", op)
		}
	}
	if !slices.IsSorted(baselineOps) {
		t.Error("keep baselineOps sorted")
	}
}

func TestUnsupportedOperation(t *testing.T) {
	old := identity{Name: "n1"}
	if !old.supports("volume.send") || old.supports("future.op") || old.build() != "unknown" {
		t.Fatal("baseline identity")
	}
	client, server := net.Pipe()
	defer client.Close()
	defer server.Close()
	nc := &nodeConn{c: client, id: identity{Name: "n1", Build: "abc", Ops: []string{"sync"}}}
	if _, err := nc.request("future.op", nil, true); err == nil || err.Error() != "n1 (build abc) does not support future.op; upgrade it" {
		t.Fatal(err)
	}
}

func TestNewerStateFormat(t *testing.T) {
	dir := t.TempDir()
	if err := (&store{dir: dir}).save(database{"git": registered()}); err != nil {
		t.Fatal(err)
	}
	if s := mustState(t, dir); s.Format != oldestFormat {
		t.Fatalf("wrote format %d", s.Format)
	}
	raw, err := os.ReadFile(filepath.Join(dir, stateName))
	if err != nil {
		t.Fatal(err)
	}
	newer := strings.Replace(string(raw), fmt.Sprintf(`"Format":%d`, oldestFormat), fmt.Sprintf(`"Format":%d,"Future":true`, stateFormat+1), 1)
	if err := os.WriteFile(filepath.Join(dir, stateName), []byte(newer), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DROVER_LOCAL_NODE", "a")
	if err := runCommand(t.Context(), []string{"stack", "git", "apply"}, "", dir, internal.Config{}, &recorder{}); err == nil || !strings.Contains(err.Error(), fmt.Sprintf("state on a has format %d", stateFormat+1)) {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(filepath.Join(dir, stateName)); string(got) != newer {
		t.Fatal("rewrote newer state")
	}
	if err := runCommand(t.Context(), []string{"status"}, "", dir, internal.Config{}, &recorder{}); err != nil {
		t.Fatal("status refused newer state", err)
	}
}

func TestNewerPeerStateFormat(t *testing.T) {
	c := newCluster(t, "b")
	t.Setenv("DROVER_LOCAL_NODE", "a")
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(c.dirs["b"], stateName), fmt.Appendf(nil, `{"Format":%d,"ID":"x","Stacks":{}}`, stateFormat+1), 0600); err != nil {
		t.Fatal(err)
	}
	discover(t, "b")
	if _, err := openStore(t.Context(), dir, internal.Config{}, []string{"b"}, openOptions{}); err == nil || !strings.Contains(err.Error(), fmt.Sprintf("state on b has format %d", stateFormat+1)) {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, stateName)); !os.IsNotExist(err) {
		t.Fatal("copied newer state locally")
	}
}

func TestStateFormatWaitsForMembers(t *testing.T) {
	const older, newer = oldestFormat, oldestFormat + 1
	long := int64(formatSettle.Seconds())
	for name, tc := range map[string]struct {
		b, c        identity
		self        time.Duration
		withoutPeer bool
		want        int
	}{
		"all support it":        {identity{Format: newer, Uptime: long}, identity{Format: newer, Uptime: long}, formatSettle, false, newer},
		"newer peer":            {identity{Format: newer + 1, Uptime: long}, identity{Format: newer, Uptime: long}, formatSettle, false, newer},
		"one does not":          {identity{Format: newer, Uptime: long}, identity{Format: older, Uptime: long}, formatSettle, false, older},
		"one does not say":      {identity{Format: newer, Uptime: long}, identity{}, formatSettle, false, older},
		"peer just started":     {identity{Format: newer, Uptime: long}, identity{Format: newer, Uptime: long - 1}, formatSettle, false, older},
		"this one just started": {identity{Format: newer, Uptime: long}, identity{Format: newer, Uptime: long}, 0, false, older},
		"without peer":          {identity{Format: newer, Uptime: long}, identity{Format: newer, Uptime: long}, formatSettle, true, older},
	} {
		t.Run(name, func(t *testing.T) {
			c := newCluster(t, "a", "b", "c")
			c.ids["b"], c.ids["c"] = tc.b, tc.c
			t.Setenv("DROVER_LOCAL_NODE", "a")
			raw := fmt.Appendf(nil, `{"Format":%d,"Version":1,"ID":"x","Coordinators":["a","b","c"],"Stacks":{}}`, older)
			for _, dir := range c.dirs {
				if err := os.WriteFile(filepath.Join(dir, stateName), raw, 0600); err != nil {
					t.Fatal(err)
				}
			}
			setFormat(t, newer, tc.self)
			st, err := openStore(t.Context(), c.dirs["a"], internal.Config{}, nil, openOptions{withoutPeer: tc.withoutPeer})
			if err != nil {
				t.Fatal(err)
			}
			defer st.close()
			if err := st.save(st.state.Stacks); err != nil {
				t.Fatal(err)
			}
			for n, dir := range c.dirs {
				if got := mustState(t, dir).Format; got != tc.want {
					t.Errorf("%s has format %d, want %d", n, got, tc.want)
				}
			}
		})
	}
}

func TestStateFormatIsNotLowered(t *testing.T) {
	c := newCluster(t, "a", "b")
	t.Setenv("DROVER_LOCAL_NODE", "a")
	setFormat(t, oldestFormat+1, 0)
	if err := os.WriteFile(filepath.Join(c.dirs["a"], stateName), fmt.Appendf(nil, `{"Format":%d,"ID":"x","Stacks":{}}`, oldestFormat+1), 0600); err != nil {
		t.Fatal(err)
	}
	st, err := c.on(t, "a", "b", false)
	if err != nil {
		t.Fatal(err)
	}
	defer st.close()
	if got := mustState(t, c.dirs["a"]).Format; got != oldestFormat+1 {
		t.Fatalf("format %d", got)
	}
}

func TestNewStateUsesNewestFormat(t *testing.T) {
	dir := t.TempDir()
	setFormat(t, oldestFormat+1, 0)
	st, err := openStore(t.Context(), dir, internal.Config{}, nil, openOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer st.close()
	if err := st.save(database{}); err != nil {
		t.Fatal(err)
	}
	if got := mustState(t, dir).Format; got != oldestFormat+1 {
		t.Fatalf("format %d", got)
	}
}

func setFormat(t *testing.T, format int, up time.Duration) {
	previousFormat, previousUptime := supportedFormat, uptime
	supportedFormat, uptime = format, func() time.Duration { return up }
	t.Cleanup(func() { supportedFormat, uptime = previousFormat, previousUptime })
}

func TestVersionOf(t *testing.T) {
	vcs := func(modified string) []debug.BuildSetting {
		return []debug.BuildSetting{{Key: "vcs.revision", Value: "630b7a22de888580549923ed1b28f87beb7ca111"}, {Key: "vcs.modified", Value: modified}}
	}
	for _, tc := range []struct {
		version, modified, want string
	}{
		{"v0.0.9", "false", "v0.0.9"},
		{"v0.0.9+dirty", "true", "630b7a22de88-dirty"},
		{"v0.0.10-0.20261122232157-630b7a22de88", "false", "630b7a22de88"},
		{"v0.0.0-20261122232157-630b7a22de88+dirty", "true", "630b7a22de88-dirty"},
		{"(devel)", "false", "630b7a22de88"},
	} {
		info := &debug.BuildInfo{Main: debug.Module{Version: tc.version}, Settings: vcs(tc.modified)}
		if got := versionOf(info, true); got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.version, got, tc.want)
		}
	}
	if got := versionOf(nil, false); got != "unknown" {
		t.Errorf("no build info: got %q", got)
	}
}

// An older build keeps fields it does not know when it writes state back.
func TestSaveKeepsUnknownState(t *testing.T) {
	dir := t.TempDir()
	s := registered()
	s.Pending = []string{"a"}
	if err := (&store{dir: dir}).save(database{"git": s}); err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	raw, _ := os.ReadFile(filepath.Join(dir, stateName))
	json.Unmarshal(raw, &doc)
	doc["Future"] = "top"
	git := doc["Stacks"].(map[string]any)["git"].(map[string]any)
	git["Future"] = "stack"
	git["Meta"].(map[string]any)["Future"] = "meta"
	raw, _ = json.Marshal(doc)
	if err := os.WriteFile(filepath.Join(dir, stateName), raw, 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DROVER_LOCAL_NODE", "a")
	st, err := openStore(t.Context(), dir, internal.Config{}, nil, openOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer st.close()
	db := st.state.Stacks
	g := db["git"]
	g.Pending = nil
	db["git"] = g
	if err := st.save(db); err != nil {
		t.Fatal(err)
	}
	raw, _ = os.ReadFile(filepath.Join(dir, stateName))
	doc = nil
	json.Unmarshal(raw, &doc)
	git = doc["Stacks"].(map[string]any)["git"].(map[string]any)
	if doc["Future"] != "top" || git["Future"] != "stack" || git["Meta"].(map[string]any)["Future"] != "meta" {
		t.Fatalf("lost unknown fields: %s", raw)
	}
	if _, ok := git["Pending"]; ok {
		t.Fatalf("restored a cleared field: %s", raw)
	}
}

func TestNewerMetadata(t *testing.T) {
	file := filepath.Join(t.TempDir(), "compose.yml")
	os.WriteFile(file, []byte("x-drover:\n  placement: {mode: singleton, nodes: [a]}\n  later: {x: 1}\nservices: {}\n"), 0600)
	if _, _, err := readMeta(file); err == nil || !strings.Contains(err.Error(), "does not know later; upgrade this host") {
		t.Fatal(err)
	}
}

// The format line names what holds back a newer format.
func TestFormatOf(t *testing.T) {
	now := time.Now()
	state := stateFile{Format: oldestFormat, ID: "x"}
	members := []string{"a", "b"}
	settled := int64(formatSettle.Seconds())
	local := nodeInfo{Name: "a", Local: true, Format: stateFormat, Uptime: settled}

	old := formatOf(state, []nodeInfo{local, {Name: "b", Uptime: settled}}, members, now)
	if !slices.Equal(old.Waiting, []string{"b"}) || old.Next != 0 || !strings.Contains(old.String(), "newer build on b") {
		t.Fatalf("old member: %+v %q", old, old.String())
	}

	young := formatOf(state, []nodeInfo{local, {Name: "b", Format: stateFormat, Uptime: 60}}, members, now)
	if young.Next != stateFormat || !young.Settles.Equal(now.Add(formatSettle-time.Minute)) || !strings.Contains(young.String(), "once every daemon has run") {
		t.Fatalf("unsettled: %+v %q", young, young.String())
	}

	ready := formatOf(state, []nodeInfo{local, {Name: "b", Format: stateFormat, Uptime: settled}, {Name: "c", Uptime: 1}}, members, now)
	if ready.Next != stateFormat || !ready.Settles.IsZero() || !strings.Contains(ready.String(), "on the next change") {
		t.Fatalf("settled, non-member ignored: %+v %q", ready, ready.String())
	}

	current := formatOf(stateFile{Format: stateFormat, ID: "x"}, []nodeInfo{local}, members, now)
	if current.String() != strconv.Itoa(stateFormat) {
		t.Fatalf("current: %q", current.String())
	}
}
