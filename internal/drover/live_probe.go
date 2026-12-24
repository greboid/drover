package drover

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// liveProbe reports whether the daemon or plugin process PID is serving. It
// is the readiness check osimage-upgrade runs after a live update.
func liveProbe(args []string) error {
	if len(args) != 2 {
		return errors.New("usage: drover live-probe UNIT PID")
	}
	pid := args[1]
	cmdline, err := os.ReadFile("/proc/" + pid + "/cmdline")
	if err != nil {
		return err
	}
	argv := strings.Split(string(cmdline), "\x00")
	if len(argv) < 2 {
		return fmt.Errorf("process %s is not a drover service", pid)
	}
	switch argv[1] {
	case "daemon":
		return probeDaemon(pid)
	case "plugin":
		return probePlugin()
	}
	return fmt.Errorf("process %s runs %q, not daemon or plugin", pid, argv[1])
}

// probeDaemon uses the state directory from the daemon's environment, which
// may come from a unit EnvironmentFile this process does not see.
func probeDaemon(pid string) error {
	dir := "/var/drover"
	b, err := os.ReadFile("/proc/" + pid + "/environ")
	if err != nil {
		return err
	}
	for entry := range strings.SplitSeq(string(b), "\x00") {
		if v, ok := strings.CutPrefix(entry, "DROVER_STATE_DIR="); ok && v != "" {
			dir = v
		}
	}
	c, err := net.DialTimeout("unix", filepath.Join(dir, socketName), time.Second)
	if err != nil {
		return err
	}
	defer c.Close()
	if err := c.SetDeadline(time.Now().Add(2 * time.Second)); err != nil {
		return err
	}
	// The daemon answers this before taking its operation mutex.
	err = exchange(c, c, []string{"daemon"}, io.Discard)
	if err == nil || err.Error() != "daemon already running" {
		return fmt.Errorf("unexpected daemon response: %v", err)
	}
	return nil
}

func probePlugin() error {
	c, err := net.DialTimeout("unix", filepath.Join(pluginDir, networkDriver+".sock"), time.Second)
	if err != nil {
		return err
	}
	defer c.Close()
	if err := c.SetDeadline(time.Now().Add(2 * time.Second)); err != nil {
		return err
	}
	req, err := http.NewRequest("POST", "http://localhost/Plugin.Activate", nil)
	if err != nil {
		return err
	}
	if err = req.Write(c); err != nil {
		return err
	}
	res, err := http.ReadResponse(bufio.NewReader(c), req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	var body struct{ Implements []string }
	if res.StatusCode == http.StatusOK && json.NewDecoder(res.Body).Decode(&body) == nil && slices.Contains(body.Implements, "NetworkDriver") {
		return nil
	}
	return errors.New("network plugin handshake failed")
}
