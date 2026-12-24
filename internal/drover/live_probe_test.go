package drover

import (
	"net"
	"net/http"
	"path/filepath"
	"testing"
)

func TestProbePlugin(t *testing.T) {
	dir := t.TempDir()
	old := pluginDir
	pluginDir = dir
	t.Cleanup(func() { pluginDir = old })
	if probePlugin() == nil {
		t.Fatal("probe succeeded without a plugin")
	}
	l, err := net.Listen("unix", filepath.Join(dir, networkDriver+".sock"))
	if err != nil {
		t.Fatal(err)
	}
	implements := `{"Implements":["NetworkDriver"]}`
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(implements))
	})}
	go srv.Serve(l)
	t.Cleanup(func() { srv.Close() })
	if err := probePlugin(); err != nil {
		t.Fatal(err)
	}
	implements = `{"Implements":["IpamDriver"]}`
	if probePlugin() == nil {
		t.Fatal("probe accepted a plugin without NetworkDriver")
	}
}

func TestLiveProbeRejectsOtherProcesses(t *testing.T) {
	if liveProbe([]string{"x.service"}) == nil {
		t.Fatal("accepted missing PID")
	}
	if liveProbe([]string{"x.service", "self"}) == nil {
		t.Fatal("accepted the test process")
	}
}
