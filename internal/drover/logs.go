package drover

import (
	"bytes"
	"context"
	"encoding/gob"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/docker/cli/cli/command"
	"github.com/docker/compose/v5/pkg/api"
	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/api/types/events"
	"github.com/moby/moby/client"
)

const defaultLogTail = "100"

type logsParams struct {
	Project, Service, Since, Tail string
	Follow, Timestamps            bool

	// restarted skips what the container wrote before it last stopped.
	restarted bool
}

// logContextWriter carries cancellation through the command dispatch without
// changing the lifetime of state-changing commands when clients disconnect.
type logContextWriter struct {
	io.Writer
	ctx context.Context
}

func commandContext(w io.Writer) context.Context {
	if t, ok := w.(*terminalClient); ok {
		return t.ctx
	}
	if out, ok := w.(logContextWriter); ok {
		return out.ctx
	}
	return context.Background()
}

func isLogs(args []string) bool {
	args, _ = stripWithoutPeer(args)
	c, err := parseCommand(args)
	return err == nil && c.group == "stack" && c.verb == "logs"
}

// logConnectionContext cancels a log request even if the containers are idle
// when the client disconnects. Log requests never upload data.
func logConnectionContext(ctx context.Context, c net.Conn) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(ctx)
	go func() {
		defer cancel()
		io.Copy(io.Discard, c)
	}()
	return ctx, cancel
}

func validLogTail(tail string) bool {
	if tail == "all" {
		return true
	}
	n, err := strconv.Atoi(tail)
	return err == nil && n >= 0
}

func logsCommand(c cliCommand, db database, w io.Writer) error {
	flags := newFlags("logs")
	node := flags.String("node", "", "only show logs on this node")
	p := logsParams{}
	flags.StringVar(&p.Tail, "tail", defaultLogTail, "lines per container, or all")
	flags.StringVar(&p.Since, "since", "", "show logs since a time or duration")
	flags.BoolVar(&p.Follow, "follow", false, "follow running containers")
	flags.BoolVar(&p.Follow, "f", false, "follow running containers")
	flags.BoolVar(&p.Timestamps, "timestamps", false, "show timestamps")
	pos, err := parseArgs(flags, c.args)
	if err != nil {
		return err
	}
	if len(pos) > 1 {
		return errors.New("logs takes at most one service or job")
	}
	if !validLogTail(p.Tail) {
		return errors.New("--tail must be a non-negative integer or all")
	}
	s, project, err := stackProject(db, c.target)
	if err != nil {
		return err
	}
	p.Project = project.Name
	if len(pos) == 1 {
		p.Service = pos[0]
		_, service := project.Services[p.Service]
		_, job := project.Jobs[p.Service]
		if !service && !job {
			return fmt.Errorf("%s has no service or job %q", c.target, p.Service)
		}
	}
	hosts := s.targets()
	if s.Move != nil {
		hosts = append(hosts, s.Move.From, s.Move.To)
		slices.Sort(hosts)
		hosts = slices.Compact(hosts)
	}
	if *node != "" {
		hosts = slices.DeleteFunc(hosts, func(h string) bool { return !strings.EqualFold(h, *node) })
	}
	if len(hosts) == 0 {
		return fmt.Errorf("%s has no target node for logs", c.target)
	}
	ctx, cancel := context.WithCancel(commandContext(w))
	defer cancel()
	out := &lockedLogWriter{w: dataWriter(w), cancel: cancel}
	return parallelLogs(hosts, func(host string) error {
		if err := fetchLogs(ctx, host, p, out); err != nil {
			err = fmt.Errorf("%s: %w", host, err)
			if p.Follow && ctx.Err() == nil {
				fmt.Fprintf(out, "Error: %v\n", err)
			}
			return err
		}
		return nil
	})
}

// Read streams concurrently because a followed stream may never end.
func parallelLogs[T any](items []T, run func(T) error) error {
	var wg sync.WaitGroup
	errs := make([]error, len(items))
	for i, item := range items {
		wg.Go(func() { errs[i] = run(item) })
	}
	wg.Wait()
	return errors.Join(errs...)
}

type lockedLogWriter struct {
	mu     sync.Mutex
	w      io.Writer
	cancel context.CancelFunc
}

func (w *lockedLogWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	n, err := w.w.Write(p)
	if err != nil {
		w.cancel()
	}
	return n, err
}

// logLineWriter prefixes each line with its node and container, buffering only
// a bounded partial line so output from separate containers cannot mix.
type logLineWriter struct {
	w       io.Writer
	prefix  string
	pending []byte
}

func (w *logLineWriter) flush() error {
	if len(w.pending) == 0 {
		return nil
	}
	line := append([]byte(w.prefix), w.pending...)
	if line[len(line)-1] != '\n' {
		line = append(line, '\n')
	}
	w.pending = w.pending[:0]
	_, err := w.w.Write(line)
	return err
}

func (w *logLineWriter) Write(p []byte) (int, error) {
	written := 0
	for len(p) > 0 {
		n := min(len(p), (64<<10)-len(w.pending))
		if i := bytes.IndexByte(p[:n], '\n'); i >= 0 {
			n = i + 1
		}
		w.pending = append(w.pending, p[:n]...)
		written += n
		p = p[n:]
		if w.pending[len(w.pending)-1] == '\n' || len(w.pending) == 64<<10 {
			if err := w.flush(); err != nil {
				return written, err
			}
		}
	}
	return written, nil
}

func nodeLogs(n nodeCtx, host string, p logsParams, w io.Writer) error {
	if !ident.MatchString(p.Project) || p.Service != "" && !serviceName.MatchString(p.Service) || !validLogTail(p.Tail) {
		return errors.New("invalid log selection")
	}
	_, err := withDocker(n, "logs", func(ctx context.Context, d *command.DockerCli) (none, error) {
		filters := make(client.Filters).Add("label", api.ProjectLabel+"="+p.Project)
		if p.Service != "" {
			filters = filters.Add("label", api.ServiceLabel+"="+p.Service)
		}
		if p.Follow {
			return none{}, followLogs(ctx, d, host, p, filters, w)
		}
		cs, err := d.Client().ContainerList(ctx, client.ContainerListOptions{All: true, Filters: filters})
		if err != nil {
			return none{}, err
		}
		if len(cs.Items) == 0 {
			return none{}, errors.New("no matching containers")
		}
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		out := &lockedLogWriter{w: w, cancel: cancel}
		ids := make([]string, 0, len(cs.Items))
		for _, c := range cs.Items {
			ids = append(ids, c.ID)
		}
		return none{}, parallelLogs(ids, func(id string) error {
			return readContainerLogs(ctx, d, host, id, p, out)
		})
	})
	return err
}

// followLogs also reads containers that start later, until ctx is cancelled.
func followLogs(ctx context.Context, d *command.DockerCli, host string, p logsParams, filters client.Filters, w io.Writer) error {
	ctx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	defer wg.Wait()
	defer cancel()
	// Watching from before the list leaves no gap for a container to start in.
	watch := filters.Clone().Add("type", string(events.ContainerEventType)).Add("event", string(events.ActionStart))
	started := d.Client().Events(ctx, client.EventsListOptions{Since: time.Now().Format(time.RFC3339Nano), Filters: watch})
	cs, err := d.Client().ContainerList(ctx, client.ContainerListOptions{All: true, Filters: filters})
	if err != nil {
		return err
	}

	out := &lockedLogWriter{w: w, cancel: cancel}
	done := make(chan string)
	reading := map[string]bool{}
	again := map[string]bool{}
	read := map[string]bool{}
	start := func(id string, p logsParams) {
		reading[id] = true
		wg.Go(func() {
			err := readContainerLogs(ctx, d, host, id, p, out)
			// A replaced container can be removed before it is read.
			if err != nil && ctx.Err() == nil && !cerrdefs.IsNotFound(err) {
				fmt.Fprintf(out, "Error: %s/%s: %v\n", host, shortID(id), err)
			}
			select {
			case done <- id:
			case <-ctx.Done():
			}
		})
	}
	readStarted := func(id string) {
		next := p
		next.Tail = "all"
		next.Since = ""
		next.restarted = read[id]
		start(id, next)
	}
	for _, c := range cs.Items {
		start(c.ID, p)
	}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-started.Err:
			return fmt.Errorf("watching for started containers: %w", err)
		case e := <-started.Messages:
			if reading[e.Actor.ID] {
				again[e.Actor.ID] = true
			} else {
				readStarted(e.Actor.ID)
			}
		case id := <-done:
			delete(reading, id)
			read[id] = true
			if again[id] {
				delete(again, id)
				readStarted(id)
			}
		}
	}
}

func readContainerLogs(ctx context.Context, d *command.DockerCli, host, id string, p logsParams, out io.Writer) error {
	inspect, err := d.Client().ContainerInspect(ctx, id, client.ContainerInspectOptions{})
	if err != nil {
		return fmt.Errorf("%s: %w", shortID(id), err)
	}
	name := strings.TrimPrefix(inspect.Container.Name, "/")
	if name == "" {
		name = shortID(id)
	}
	if state := inspect.Container.State; p.restarted && state != nil && !strings.HasPrefix(state.FinishedAt, "0001-") {
		p.Since = state.FinishedAt
	}
	logs, err := d.Client().ContainerLogs(ctx, id, client.ContainerLogsOptions{
		ShowStdout: true, ShowStderr: true, Tail: p.Tail, Since: p.Since,
		Follow: p.Follow, Timestamps: p.Timestamps,
	})
	if err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	defer logs.Close()
	line := &logLineWriter{w: out, prefix: host + "/" + name + " | "}
	if inspect.Container.Config != nil && inspect.Container.Config.Tty {
		_, err = io.Copy(line, logs)
	} else {
		_, err = stdcopy.StdCopy(line, line, logs)
	}
	return errors.Join(err, line.flush())
}

func serveLogs(n nodeCtx, host string, c net.Conn, enc *json.Encoder, raw json.RawMessage) {
	var p logsParams
	if err := json.Unmarshal(raw, &p); err != nil {
		enc.Encode(nodeReply{Error: err.Error()})
		return
	}
	if enc.Encode(nodeReply{}) != nil {
		return
	}
	ctx, cancel := logConnectionContext(n.ctx, c)
	defer cancel()
	n.ctx = ctx
	stream := gob.NewEncoder(c)
	err := nodeLogs(n, host, p, chunkWriter{stream})
	final := exportChunk{Done: true}
	if err != nil {
		final.Error = err.Error()
	}
	stream.Encode(final)
}

func fetchLogs(ctx context.Context, host string, p logsParams, w io.Writer) error {
	if localNode(host) {
		n := localCtx()
		n.ctx = ctx
		return nodeLogs(n, host, p, w)
	}
	nc, err := dialNode(ctx, host)
	if err != nil {
		return err
	}
	defer nc.c.Close()
	stop := context.AfterFunc(ctx, func() { nc.c.Close() })
	defer stop()
	if _, err := nc.call("container.logs", p); err != nil {
		return err
	}
	return readStream(host, nc, w)
}
