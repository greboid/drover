package drover

import (
	"context"
	"errors"
	"flag"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"time"

	"g5d.dev/drover/internal"
)

// runWebLocal serves the web UI on this host, sending each command to a
// daemon as the CLI does.
func runWebLocal(args []string, dir string) error {
	fs := flag.NewFlagSet("web", flag.ContinueOnError)
	listen := fs.String("listen", "127.0.0.1:7420", "address to serve on")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return errors.New(usage)
	}
	webAssets = os.Getenv("DROVER_WEB_ASSETS")
	s := &web{
		name:    localName(),
		local:   true,
		refresh: 5 * time.Second,
		changed: make(chan struct{}),
		creds:   webCreds(func() (internal.Config, error) { return internal.LoadConfig(dir) }, dir),
		run: func(args []string, _ string, w io.Writer) error {
			return dispatch(args, dir, w)
		},
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	l, err := net.Listen("tcp", *listen)
	if err != nil {
		return err
	}
	srv := &http.Server{Handler: s.handler(), ReadHeaderTimeout: 10 * time.Second, BaseContext: func(net.Listener) context.Context { return ctx }}
	go func() {
		<-ctx.Done()
		srv.Close()
	}()
	slog.Info("web", "url", "http://"+l.Addr().String()+"/")
	if err := srv.Serve(l); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
