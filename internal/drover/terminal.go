package drover

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"

	"github.com/docker/cli/cli/command"
	"github.com/moby/moby/client"
)

// terminalSettings describes the initial TTY, independently of the command.
type terminalSettings struct {
	Rows, Cols uint
	Term       string
}

func (s terminalSettings) valid() bool {
	return s.Rows > 0 && s.Cols > 0 && s.Rows <= 65535 && s.Cols <= 65535
}

// terminalFrame carries input, a resize, or output across either hop of an
// interactive connection. Done and Error are only sent by the server.
type terminalFrame struct {
	Data   []byte            `json:",omitempty"`
	Resize *terminalSettings `json:",omitempty"`
	Done   bool              `json:",omitempty"`
	Error  string            `json:",omitempty"`
}

type terminalParams struct {
	execParams
	Settings terminalSettings
}

// terminalClient is passed through the normal command dispatcher, carrying the
// bidirectional session instead of the usual request/reply output writer.
type terminalClient struct {
	io.Writer
	ctx      context.Context
	settings terminalSettings
	input    <-chan terminalFrame
}

func isTerminal(args []string) bool {
	args, _ = stripWithoutPeer(args)
	c, err := parseCommand(args)
	return err == nil && c.group == "stack" && c.verb == "terminal"
}

func terminalCommand(c cliCommand, db database, t *terminalClient) error {
	opts, cmd, found := cutArgs(c.args, "--")
	if found && len(cmd) == 0 {
		return errors.New("enter a command after --")
	}
	if !found {
		cmd = []string{"/bin/sh"}
	}
	flags := newFlags("terminal")
	node := flags.String("node", "", "node to open the terminal on")
	user := flags.String("user", "", "user to run the shell as")
	workdir := flags.String("workdir", "", "working directory")
	pos, err := parseArgs(flags, opts)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return errors.New(usage)
	}
	service := pos[0]
	s, project, err := stackProject(db, c.target)
	if err != nil {
		return err
	}
	if _, ok := project.Services[service]; !ok {
		return fmt.Errorf("%s has no service %q", c.target, service)
	}
	host, err := stackHost(c.target, s, *node)
	if err != nil {
		return err
	}
	p := terminalParams{Project: project.Name, Service: service, User: *user, WorkingDir: *workdir, Cmd: cmd, Settings: t.settings}
	if !p.Settings.valid() {
		return errors.New("invalid terminal size")
	}
	if localNode(host) {
		n := localCtx()
		n.ctx = t.ctx
		return containerTerminal(n, p, t)
	}
	nc, err := dialNode(t.ctx, host)
	if err != nil {
		return err
	}
	defer nc.c.Close()
	stop := context.AfterFunc(t.ctx, func() { nc.c.Close() })
	defer stop()
	if _, err := nc.call("container.terminal", p); err != nil {
		return fmt.Errorf("%s: %w", host, err)
	}
	return exchangeTerminalFrames(nc.c, nc.dec, json.NewEncoder(nc.c), t)
}

func (d *daemon) runTerminal(args []string, t *terminalClient) error {
	args, _ = stripWithoutPeer(args)
	c, err := parseCommand(args)
	if err != nil {
		return err
	}
	db, err := loadDB(d.dir)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(t.ctx)
	defer cancel()
	stop := context.AfterFunc(d.ctx, cancel)
	defer stop()
	local := *t
	local.ctx = ctx
	return terminalCommand(c, db, &local)
}

// exchangeTerminalFrames sends input and resize frames independently of output.
// Closing either end releases the connection even if the TTY has no output.
func exchangeTerminalFrames(c net.Conn, dec *json.Decoder, enc *json.Encoder, t *terminalClient) error {
	ctx, cancel := context.WithCancel(t.ctx)
	defer cancel()
	stop := context.AfterFunc(ctx, func() { c.Close() })
	defer stop()
	inputDone := make(chan struct{})
	go func() {
		defer close(inputDone)
		for {
			select {
			case <-ctx.Done():
				return
			case frame, ok := <-t.input:
				if !ok {
					c.Close()
					return
				}
				if err := enc.Encode(frame); err != nil {
					c.Close()
					return
				}
			}
		}
	}()
	defer func() { cancel(); c.Close(); <-inputDone }()
	for {
		var frame terminalFrame
		if err := dec.Decode(&frame); err != nil {
			return fmt.Errorf("terminal connection: %w", err)
		}
		if frame.Done {
			if frame.Error != "" {
				return errors.New(frame.Error)
			}
			return nil
		}
		if len(frame.Data) != 0 {
			if _, err := t.Write(frame.Data); err != nil {
				return err
			}
		}
	}
}

func exchangeTerminal(c net.Conn, r io.Reader, args []string, t *terminalClient) error {
	stop := context.AfterFunc(t.ctx, func() { c.Close() })
	defer stop()
	enc := json.NewEncoder(c)
	if err := enc.Encode(request{Args: args, Client: localName(), Terminal: &t.settings}); err != nil {
		return err
	}
	return exchangeTerminalFrames(c, json.NewDecoder(r), enc, t)
}

// serveTerminalFrames is used for both a CLI request and a node operation.
// Input reading detects disconnects while idle; output is streamed as bytes.
func serveTerminalFrames(ctx context.Context, c net.Conn, dec *json.Decoder, enc *json.Encoder, settings terminalSettings, run func(*terminalClient) error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(ctx, func() { c.Close() })
	defer stop()
	input := make(chan terminalFrame, 16)
	go func() {
		defer cancel()
		for {
			var frame terminalFrame
			if err := dec.Decode(&frame); err != nil {
				return
			}
			if frame.Done || frame.Error != "" || frame.Resize != nil && !frame.Resize.valid() {
				return
			}
			select {
			case input <- frame:
			case <-ctx.Done():
				return
			}
		}
	}()
	out := writerFunc(func(p []byte) (int, error) {
		if err := enc.Encode(terminalFrame{Data: p}); err != nil {
			cancel()
			return 0, err
		}
		return len(p), nil
	})
	err := run(&terminalClient{Writer: out, ctx: ctx, settings: settings, input: input})
	final := terminalFrame{Done: true}
	if err != nil {
		final.Error = err.Error()
	}
	enc.Encode(final)
}

func (d *daemon) serveNodeTerminal(c net.Conn, dec *json.Decoder, enc *json.Encoder, raw json.RawMessage) {
	var p terminalParams
	if err := json.Unmarshal(raw, &p); err != nil {
		enc.Encode(nodeReply{Error: err.Error()})
		return
	}
	if enc.Encode(nodeReply{}) != nil {
		return
	}
	serveTerminalFrames(d.ctx, c, dec, enc, p.Settings, func(t *terminalClient) error {
		n := d.nodeCtx()
		n.ctx = t.ctx
		return containerTerminal(n, p, t)
	})
}

func containerTerminal(n nodeCtx, p terminalParams, t *terminalClient) error {
	if !ident.MatchString(p.Project) || !serviceName.MatchString(p.Service) || len(p.Cmd) == 0 || !p.Settings.valid() {
		return errors.New("invalid terminal selection")
	}
	_, err := withDocker(n, "terminal", func(ctx context.Context, d *command.DockerCli) (none, error) {
		id, err := serviceContainer(ctx, d, p.Project, p.Service, true)
		if err != nil {
			return none{}, err
		}
		size := client.ConsoleSize{Height: p.Settings.Rows, Width: p.Settings.Cols}
		term := p.Settings.Term
		if term == "" || strings.ContainsAny(term, "\x00\r\n") {
			term = "xterm-256color"
		}
		created, err := d.Client().ExecCreate(ctx, id, client.ExecCreateOptions{
			User: p.User, WorkingDir: p.WorkingDir, Cmd: p.Cmd,
			AttachStdin: true, AttachStdout: true, AttachStderr: true,
			TTY: true, ConsoleSize: size, Env: []string{"TERM=" + term},
		})
		if err != nil {
			return none{}, err
		}
		att, err := d.Client().ExecAttach(ctx, created.ID, client.ExecAttachOptions{TTY: true, ConsoleSize: size})
		if err != nil {
			return none{}, err
		}
		defer att.Close()
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		stop := context.AfterFunc(ctx, func() { att.Close() })
		defer stop()
		inputDone := make(chan error, 1)
		go func() {
			err := terminalInput(ctx, t.input, att.Conn, func(s terminalSettings) error {
				_, err := d.Client().ExecResize(ctx, created.ID, client.ExecResizeOptions{Height: s.Rows, Width: s.Cols})
				return err
			})
			inputDone <- err
			if err != nil && ctx.Err() == nil {
				att.Close()
			}
		}()
		_, readErr := io.Copy(t, att.Reader)
		// Wait for input to stop before closing the Docker client or inspecting
		// the final exit status. The attach socket may be blocked on a write.
		cancel()
		att.Close()
		inputErr := <-inputDone
		if n.ctx.Err() != nil {
			return none{}, n.ctx.Err()
		}
		if inputErr != nil && !errors.Is(inputErr, context.Canceled) && !errors.Is(inputErr, net.ErrClosed) {
			return none{}, inputErr
		}
		if readErr != nil {
			return none{}, readErr
		}
		inspect, err := d.Client().ExecInspect(n.ctx, created.ID, client.ExecInspectOptions{})
		if err != nil {
			return none{}, err
		}
		if inspect.ExitCode != 0 {
			return none{}, fmt.Errorf("command exited with code %d", inspect.ExitCode)
		}
		return none{}, nil
	})
	return err
}

func terminalInput(ctx context.Context, frames <-chan terminalFrame, w io.Writer, resize func(terminalSettings) error) error {
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case f, ok := <-frames:
			if !ok {
				return context.Canceled
			}
			if f.Resize != nil {
				if !f.Resize.valid() {
					return errors.New("invalid terminal size")
				}
				if err := resize(*f.Resize); err != nil && ctx.Err() == nil {
					return err
				}
			}
			if len(f.Data) != 0 {
				if _, err := w.Write(f.Data); err != nil {
					return err
				}
			}
		}
	}
}
