package drover

import (
	"log/slog"
	"net"
	"os"
)

// notifyReady tells systemd that a Type=notify service is serving.
func notifyReady() {
	addr := os.Getenv("NOTIFY_SOCKET")
	if addr == "" {
		return
	}
	// Not for child processes.
	os.Unsetenv("NOTIFY_SOCKET")
	c, err := net.Dial("unixgram", addr)
	if err == nil {
		defer c.Close()
		_, err = c.Write([]byte("READY=1"))
	}
	if err != nil {
		slog.Error("notify systemd", "err", err)
	}
}
