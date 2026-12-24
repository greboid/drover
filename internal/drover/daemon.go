package drover

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	cageid "g5d.dev/runcage/identity"
	"github.com/fsnotify/fsnotify"

	"g5d.dev/drover/internal"
)

// socketName is the daemon's control socket in the state directory; root and
// the stacks group may use it.
const socketName = "drover.sock"

var errNoDaemon = errors.New("daemon not reachable")

type request struct {
	Args   []string
	Client string       `json:",omitempty"`
	Node   *nodeRequest `json:",omitempty"`
	// Structured asks for output as messages the client renders.
	Structured bool `json:",omitempty"`
	// Upload says uploadChunks follow the request.
	Upload bool `json:",omitempty"`
	// Terminal sets up an interactive session instead of ordinary replies.
	Terminal *terminalSettings `json:",omitempty"`
}
type reply struct {
	// Out is rendered text, sent to clients that did not ask for messages.
	Out   string   `json:",omitempty"`
	Msg   *message `json:",omitempty"`
	Data  []byte   `json:",omitempty"`
	Done  bool     `json:",omitempty"`
	Error string   `json:",omitempty"`
}

// dialLocal connects to the daemon on sock; errNoDaemon means none listens.
func dialLocal(sock string) (net.Conn, error) {
	c, err := net.Dial("unix", sock)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ECONNREFUSED) {
		return nil, fmt.Errorf("%w: %w", errNoDaemon, err)
	}
	if errors.Is(err, fs.ErrPermission) {
		return nil, fmt.Errorf("%w; the daemon socket is limited to root and the %s group", err, stacksGroupName)
	}
	return c, err
}

func exchange(c net.Conn, r io.Reader, args []string, w io.Writer) error {
	if t, ok := w.(*terminalClient); ok {
		return exchangeTerminal(c, r, args, t)
	}
	stop := context.AfterFunc(commandContext(w), func() { c.Close() })
	defer stop()
	enc := json.NewEncoder(c)
	up := uploadOf(w)
	if err := enc.Encode(request{Args: args, Client: localName(), Structured: true, Upload: up != nil}); err != nil {
		return err
	}
	if up != nil {
		go sendUpload(enc, up)
	}
	dec := json.NewDecoder(r)
	for {
		var r reply
		if err := dec.Decode(&r); err != nil {
			return fmt.Errorf("daemon connection: %w", err)
		}
		if r.Done {
			if r.Error != "" {
				return errors.New(r.Error)
			}
			return nil
		}
		if r.Msg != nil {
			emit(w, *r.Msg)
		}
		if r.Data != nil {
			if _, err := dataWriter(w).Write(r.Data); err != nil {
				return err
			}
		}
		io.WriteString(w, r.Out)
	}
}

type daemon struct {
	// mu serializes every state operation, as the coordinator lock does for separate processes.
	mu sync.Mutex
	// op is the operation holding mu, guarded by opMu.
	opMu   sync.Mutex
	op     *operation
	ctx    context.Context
	dir    string
	stacks string
	cfg    internal.Config
	// name is reported to discovery. env, docker, identity and machineIDFile
	// describe this node to node operations; tests change them.
	name          string
	env           []string
	docker        string
	identity      func() cageid.Source
	machineIDFile string
	b             backend
	inventory     func(string) ([]string, error)
	kick          chan struct{}
	netKick       chan struct{}
	notify        *notifier
	// diverged holds the state copies the last lock found diverged, guarded by divergedMu.
	divergedMu sync.Mutex
	diverged   []stateCopy
	reports    reportCache
	// retry is the delay before a refresh that could not lock the state, or
	// could not start a stack, runs again.
	retry time.Duration
}

func newDaemon(dir string, b backend, inventory func(string) ([]string, error)) *daemon {
	return &daemon{name: localName(), ctx: context.Background(), dir: dir, stacks: filepath.Join(dir, stacksName), b: b, inventory: inventory, kick: make(chan struct{}, 1), netKick: make(chan struct{}, 1), retry: time.Minute}
}

func (d *daemon) run(args []string, client string, w io.Writer) error {
	if isTerminal(args) {
		if t, ok := w.(*terminalClient); ok {
			return d.runTerminal(args, t)
		}
		return errors.New("interactive terminal connection required")
	}
	if len(args) > 0 && args[0] == "daemon" {
		return errors.New("daemon already running")
	}
	// Read-only commands skip mu so they answer while an operation runs, and are served from reports.
	if isReadOnly(args) {
		if op := d.current(); op != nil {
			busy(w, *op)
		}
	}
	if key := reportKey(args, client); key != "" {
		return d.reports.serve(key, w, func(w io.Writer) error {
			_, err := readOnlyCommand(d.ctx, args, client, d.dir, d.cfg, d.lastDivergence(), w)
			return err
		})
	}
	if ok, err := unlockedCommand(args, d.dir, w); ok {
		return err
	}
	d.lock(args, client, w)
	defer d.unlock()
	defer redirect(w)()
	defer triggeredBy(args, client)()
	err := runCommand(d.ctx, args, client, d.dir, d.cfg, d.b)
	d.noteDivergence(err)
	return err
}

// noteDivergence records the copies err reports diverged, or clears them
// when err is nil, as the state was then locked and consistent. Other errors
// leave the record unchanged.
func (d *daemon) noteDivergence(err error) {
	var de *divergedError
	switch {
	case errors.As(err, &de):
	case err != nil:
		return
	}
	d.divergedMu.Lock()
	defer d.divergedMu.Unlock()
	if de != nil {
		d.diverged = de.Copies
	} else {
		d.diverged = nil
	}
}

func (d *daemon) lastDivergence() []stateCopy {
	d.divergedMu.Lock()
	defer d.divergedMu.Unlock()
	return slices.Clone(d.diverged)
}

// lock takes mu for args from client, first reporting to w any operation it waits for.
func (d *daemon) lock(args []string, client string, w io.Writer) {
	if !d.mu.TryLock() {
		if op := d.current(); op != nil && w != nil {
			busy(w, *op)
		}
		d.mu.Lock()
	}
	d.opMu.Lock()
	d.op = &operation{Args: args, Client: client, Started: time.Now()}
	d.opMu.Unlock()
}

func (d *daemon) unlock() {
	d.reports.invalidate()
	d.opMu.Lock()
	d.op = nil
	d.opMu.Unlock()
	d.mu.Unlock()
}

func (d *daemon) current() *operation {
	d.opMu.Lock()
	defer d.opMu.Unlock()
	return d.op
}

func redirect(w io.Writer) func() {
	previous := output
	output = w
	return func() { output = previous }
}

type replyWriter struct {
	enc *json.Encoder
	up  io.Reader
}

// A disconnected client must never interrupt a migration step.
func (r replyWriter) Write(p []byte) (int, error) {
	r.enc.Encode(reply{Out: string(p)})
	return len(p), nil
}

type messageWriter struct {
	enc *json.Encoder
	up  io.Reader
}

func (m messageWriter) Write(p []byte) (int, error) {
	m.send(message{Kind: msgText, Text: string(p)})
	return len(p), nil
}

func (m messageWriter) send(msg message) { m.enc.Encode(reply{Msg: &msg}) }

func (d *daemon) handle(c net.Conn) {
	defer c.Close()
	var req request
	dec := json.NewDecoder(c)
	if err := dec.Decode(&req); err != nil {
		return
	}
	// Local clients run on this node, whatever name their environment gives.
	req.Client = d.name
	slog.Info("local", "user", peerUser(c), "args", strings.Join(req.Args, " "))
	d.respond(c, req, dec)
}

func peerUser(c net.Conn) string {
	uc, ok := c.(*net.UnixConn)
	if !ok {
		return "unknown"
	}
	raw, err := uc.SyscallConn()
	if err != nil {
		return "unknown"
	}
	var cred *syscall.Ucred
	var credErr error
	if err = raw.Control(func(fd uintptr) {
		cred, credErr = syscall.GetsockoptUcred(int(fd), syscall.SOL_SOCKET, syscall.SO_PEERCRED)
	}); err != nil || credErr != nil {
		return "unknown"
	}
	uid := strconv.FormatUint(uint64(cred.Uid), 10)
	if u, err := user.LookupId(uid); err == nil {
		return fmt.Sprintf("%s (uid %s)", u.Username, uid)
	}
	return "uid " + uid
}

func (d *daemon) respond(c net.Conn, req request, dec *json.Decoder) {
	enc := json.NewEncoder(c)
	if isTerminal(req.Args) {
		if req.Terminal == nil || req.Upload || !req.Terminal.valid() {
			enc.Encode(terminalFrame{Done: true, Error: "interactive terminal connection required"})
			return
		}
		serveTerminalFrames(d.ctx, c, dec, enc, *req.Terminal, func(t *terminalClient) error { return d.runTerminal(req.Args, t) })
		return
	}
	r := reply{Done: true}
	client := req.Client
	if client == "" {
		client = d.name
	}
	var up io.Reader
	if req.Upload {
		up = &uploadReader{dec: dec}
	}
	var w io.Writer = replyWriter{enc, up}
	if req.Structured {
		w = messageWriter{enc, up}
	}
	if isLogs(req.Args) {
		if req.Upload {
			r.Error = "logs does not accept uploads"
			enc.Encode(r)
			return
		}
		ctx, cancel := logConnectionContext(d.ctx, c)
		defer cancel()
		w = logContextWriter{Writer: dataWriter(w), ctx: ctx}
	}
	if err := d.run(req.Args, client, w); err != nil {
		r.Error = err.Error()
	}
	enc.Encode(r)
	if req.Upload {
		drainUpload(c)
	}
}

// drainUpload discards what a client still uploads until it has read the
// reply and hung up. Closing with data unread would reset the connection,
// which can lose the reply.
func drainUpload(c net.Conn) {
	c.SetReadDeadline(time.Now().Add(10 * time.Second))
	io.Copy(io.Discard, c)
}

func (d *daemon) serve(l net.Listener) {
	for {
		c, err := l.Accept()
		if err != nil {
			return
		}
		go d.handle(c)
	}
}

func (d *daemon) refresh() {
	if notCloned(d.cfg, d.stacks) {
		return
	}
	d.lock([]string{"refresh"}, "daemon", nil)
	defer d.unlock()
	defer redirect(logWriter{})()
	defer triggeredBy([]string{"refresh"}, "daemon")()
	known, _ := readState(d.dir)
	st, err := openStore(d.ctx, d.dir, d.cfg, findPeers(d.ctx, d.dir, d.cfg.Discovery), openOptions{})
	d.noteDivergence(err)
	if err != nil {
		if d.ctx.Err() == nil {
			d.notify.report("register", err)
			slog.Error("register", "err", err, "retry", d.retry)
			time.AfterFunc(d.retry, d.queue)
		}
		return
	}
	defer st.close()
	d.notify.report("register", nil)
	if !slices.Equal(known.Coordinators, st.state.Coordinators) {
		slog.Info("members", "nodes", strings.Join(st.state.Coordinators, ", "))
	}
	if err := removeStaleImports(localCtx()); err != nil {
		slog.Warn("import: clean up", "err", err)
	}
	if err := removeStaleUpgrades(localCtx(), ""); err != nil {
		slog.Warn("postgres upgrade: clean up", "err", err)
	}
	err = st.refresh(d.ctx, st.state.Stacks, d.stacks, d.b, d.inventory, selection{})
	if err != nil {
		slog.Error("refresh", "err", err)
	}
	select {
	case d.netKick <- struct{}{}:
	default:
	}
	if pending(st.state) && d.ctx.Err() == nil {
		time.AfterFunc(d.retry, d.queue)
	}
	if d.ctx.Err() == nil {
		d.notify.report("refresh", err)
	}
}

type logWriter struct{}

func (logWriter) Write(p []byte) (int, error) {
	for line := range strings.Lines(string(p)) {
		slog.Info(strings.TrimRight(line, "\n"))
	}
	return len(p), nil
}

// pending reports whether a stack still has to start or drain somewhere that
// is not in maintenance.
func pending(st stateFile) bool {
	for name, s := range st.Stacks {
		nodes := slices.Concat(s.Pending, s.Drain)
		if s.Rename != nil {
			nodes = append(nodes, s.Rename.Nodes...)
		}
		if slices.ContainsFunc(nodes, func(h string) bool { return !st.maintained(name, h) }) {
			return true
		}
	}
	return false
}

// Stored configs are compacted by the JSON round trip, so compare encoded forms.
func sameStack(a, b Stack) bool {
	x, errA := json.Marshal(a)
	y, errB := json.Marshal(b)
	return errA == nil && errB == nil && bytes.Equal(x, y)
}

func (d *daemon) queue() {
	select {
	case d.kick <- struct{}{}:
	default:
	}
}

// refresher runs queued registrations outside the event loop, so a long
// operation holding mu cannot stall fsnotify.
func (d *daemon) refresher(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-d.kick:
			d.refresh()
		}
	}
}

// watchSecrets queues a refresh when cached secrets lack a recorded node key
// or hold a retired one, as happens after another coordinator's change, or
// when this host's identity no longer matches its recorded keys.
func (d *daemon) watchSecrets(ctx context.Context) {
	t := time.NewTicker(d.retry)
	defer t.Stop()
	var keys identityWatch
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if s, err := readState(d.dir); err == nil && (s.staleSecrets() || keys.changed(d.nodeCtx(), s)) {
				d.queue()
			}
		}
	}
}

// identityWatch compares this host's identity with its recorded keys,
// loading the identity only when its file changes, as a credential needs
// a TPM unseal.
type identityWatch struct {
	path     string
	modTime  time.Time
	size     int64
	mismatch bool
}

func (w *identityWatch) changed(n nodeCtx, s stateFile) bool {
	src := identitySource
	if n.identity != nil {
		src = n.identity
	}
	path := src().Path
	info, err := os.Stat(path)
	if err != nil {
		return false
	}
	if path != w.path || !info.ModTime().Equal(w.modTime) || info.Size() != w.size {
		ids, err := n.identities()
		if err != nil {
			return false
		}
		w.path, w.modTime, w.size = path, info.ModTime(), info.Size()
		held := slices.DeleteFunc(cageid.Recipients(ids), func(r string) bool { return slices.Contains(s.Retired, r) })
		w.mismatch = false
		for node, recorded := range s.NodeKeys {
			if localNode(node) && !slices.Equal(held, recorded) {
				w.mismatch = true
			}
		}
	}
	if !w.mismatch {
		return false
	}
	// A refresh records the new keys; report the mismatch once.
	w.mismatch = false
	return true
}

func watchTree(w *fsnotify.Watcher, root string) {
	filepath.WalkDir(root, func(p string, e fs.DirEntry, err error) error {
		if err != nil {
			slog.Warn("watch", "path", p, "err", err)
			return nil
		}
		if !e.IsDir() {
			return nil
		}
		if e.Name() == ".git" {
			return filepath.SkipDir
		}
		if err := w.Add(p); err != nil {
			slog.Warn("watch", "path", p, "err", err)
		}
		return nil
	})
}

func (d *daemon) watch(ctx context.Context, w *fsnotify.Watcher, debounce time.Duration) {
	timer := time.NewTimer(debounce)
	timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case ev, ok := <-w.Events:
			if !ok {
				return
			}
			if slices.Contains(strings.Split(ev.Name, string(filepath.Separator)), ".git") {
				continue
			}
			if ev.Has(fsnotify.Create) {
				if info, err := os.Lstat(ev.Name); err == nil && info.IsDir() {
					watchTree(w, ev.Name)
				}
			}
			timer.Reset(debounce)
		case err, ok := <-w.Errors:
			if !ok {
				return
			}
			slog.Error("watch", "err", err)
			if errors.Is(err, fsnotify.ErrEventOverflow) {
				timer.Reset(debounce)
			}
		case <-timer.C:
			d.queue()
		}
	}
}

// Pulled changes reach the working tree and trigger the watcher.
func (d *daemon) pull() {
	if notCloned(d.cfg, d.stacks) {
		return
	}
	d.lock([]string{"git", "pull"}, "daemon", nil)
	defer d.unlock()
	err := pullStacks(d.ctx, d.stacks)
	if d.ctx.Err() != nil {
		return
	}
	if err != nil {
		slog.Error("git pull", "err", err)
	}
	d.notify.report("git pull", err)
}

func notCloned(cfg internal.Config, stacks string) bool {
	_, err := os.Stat(stacks)
	return cfg.Git.URL != "" && errors.Is(err, fs.ErrNotExist)
}

// clone retries the first clone until it succeeds, as this cluster may run
// the git server itself.
func (d *daemon) clone(w *fsnotify.Watcher) {
	for {
		err := checkout(d.ctx, d.dir, d.cfg)
		if d.ctx.Err() != nil {
			return
		}
		d.notify.report("git clone", err)
		if err == nil {
			break
		}
		slog.Error("git clone", "err", err, "retry", d.retry)
		select {
		case <-d.ctx.Done():
			return
		case <-time.After(d.retry):
		}
	}
	watchTree(w, d.stacks)
	d.queue()
}

// checkout clones the configured repository when the stacks directory is
// missing, and otherwise requires its origin to match the configured URL.
func checkout(ctx context.Context, dir string, cfg internal.Config) error {
	stacks := filepath.Join(dir, stacksName)
	info, err := os.Stat(stacks)
	switch {
	case err == nil && !info.IsDir():
		return fmt.Errorf("%s is not a directory", stacks)
	case err == nil && cfg.Git.URL != "":
		got, err := gitOrigin(stacks)
		if err != nil {
			return fmt.Errorf("%s: read origin: %w", stacks, err)
		}
		if got != cfg.Git.URL {
			return fmt.Errorf("%s has origin %s, config expects %s", stacks, got, cfg.Git.URL)
		}
		return nil
	case err == nil:
		return nil
	case !errors.Is(err, fs.ErrNotExist):
		return err
	case cfg.Git.URL == "":
		return fmt.Errorf("%s does not exist and no git url is configured", stacks)
	}
	// Clone beside the target so an interrupted clone never looks complete.
	tmp := filepath.Join(dir, ".stacks-clone")
	if err := os.RemoveAll(tmp); err != nil {
		return err
	}
	if err := cloneStacks(ctx, tmp, cfg); err != nil {
		os.RemoveAll(tmp)
		return err
	}
	slog.Info("cloned", "url", cfg.Git.URL, "path", stacks)
	return os.Rename(tmp, stacks)
}

func lockState(dir string) (*os.File, error) {
	f, e := internal.LockFile(dir, coordinatorLockName)
	if e != nil {
		return nil, fmt.Errorf("coordinator lock: %w", e)
	}
	return f, nil
}

// shareGroup gives path to the stacks group with mode, or mode with group
// access removed when it cannot.
func shareGroup(path string, mode os.FileMode) error {
	gid, ok := stacksGroup()
	if !ok {
		slog.Warn("limited to root: no group", "path", path, "group", stacksGroupName)
		mode &^= 0o070
	} else if err := os.Chown(path, -1, gid); err != nil {
		slog.Warn("limited to root", "path", path, "err", err)
		mode &^= 0o070
	}
	return os.Chmod(path, mode)
}

// listenControl opens the control socket in the state directory dir, which
// the caller has locked, and lets the stacks group reach both.
func listenControl(dir string) (net.Listener, error) {
	if err := shareGroup(dir, 0o750); err != nil {
		return nil, err
	}
	// Holding the lock means any existing socket is stale.
	sock := filepath.Join(dir, socketName)
	if err := os.Remove(sock); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	l, err := net.Listen("unix", sock)
	if err != nil {
		return nil, err
	}
	if err = shareGroup(sock, 0o660); err != nil {
		l.Close()
		return nil, err
	}
	return l, nil
}

func runDaemon(args []string, dir string) error {
	if len(args) != 0 {
		return errors.New(usage)
	}
	setupLogging()
	cfg, err := internal.LoadConfig(dir)
	if err != nil {
		return err
	}
	lock, err := lockState(dir)
	if err != nil {
		return err
	}
	defer lock.Close()
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	cloning := notCloned(cfg, filepath.Join(dir, stacksName))
	if !cloning {
		if err = checkout(ctx, dir, cfg); err != nil {
			return err
		}
	}
	l, err := listenControl(dir)
	if err != nil {
		return err
	}
	defer l.Close()
	w, err := fsnotify.NewWatcher()
	if err != nil {
		return err
	}
	defer w.Close()
	d := newDaemon(dir, remote{cfg}, hostProjects)
	d.ctx = ctx
	d.cfg = cfg
	d.notify = newNotifier(cfg, dir, d.name)
	go d.notify.run(ctx)
	nodeDiscovery = cfg.Discovery
	meshConfig = cfg.Wireguard
	if !cloning {
		watchTree(w, d.stacks)
	}

	go d.serve(l)
	go announce(ctx, d)
	if cfg.Web.Port > 0 || cfg.Web.Serve {
		h := newWeb(d).handler()
		if cfg.Web.Port > 0 {
			go serveWeb(ctx, h, cfg.Web.Port)
		}
		if cfg.Web.Serve {
			withdraw, err := serveWebTailscale(ctx, h, dir, cfg.Web.Service)
			if err != nil {
				return err
			}
			defer withdraw()
		}
	}
	notifyReady()
	if cloning {
		go d.clone(w)
	}
	go d.refresher(ctx)
	go d.watchSecrets(ctx)
	go d.monitor(ctx, time.Minute)
	go newOverlay(d).run(ctx, d.netKick)
	if cfg.Git.Pull > 0 {
		d.pull()
		go func() {
			t := time.NewTicker(time.Duration(cfg.Git.Pull))
			defer t.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-t.C:
					d.pull()
				}
			}
		}()
	}
	d.queue()
	slog.Info("watching", "path", d.stacks, "socket", filepath.Join(dir, socketName))
	d.watch(ctx, w, time.Duration(cfg.Debounce))
	l.Close()
	// Let an in-flight operation reach its checkpoint before exiting.
	d.mu.Lock()
	return nil
}
