package drover

import (
	"bufio"

	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"

	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"g5d.dev/drover/internal"
)

type nodeRequest struct {
	Op     string
	Params json.RawMessage `json:",omitempty"`
}

type nodeReply struct {
	Result json.RawMessage `json:",omitempty"`
	Error  string          `json:",omitempty"`
	Busy   bool            `json:",omitempty"`
}

func (r nodeReply) err() error {
	if r.Error != "" {
		return errors.New(r.Error)
	}
	return nil
}

func nodeResult(res json.RawMessage, err error) nodeReply {
	if err != nil {
		return nodeReply{Error: err.Error()}
	}
	return nodeReply{Result: res}
}

func remoteIP(c net.Conn) string {
	ip, _, err := net.SplitHostPort(c.RemoteAddr().String())
	if err != nil {
		return c.RemoteAddr().String()
	}
	return ip
}

// nodeGrant is the controlCapability command that allows node operations.
// It must be listed explicitly; "*" does not include it.
const nodeGrant = "node"

// authorizeNode accepts only tailnet nodes carrying tag that are granted nodeGrant.
func authorizeNode(ctx context.Context, ip, tag string) error {
	w, err := tailscaleWhoIs(ctx, ip)
	if err != nil {
		return err
	}
	if tag == "" || !slices.Contains(w.Node.Tags, tag) {
		return fmt.Errorf("%s (%s) does not carry %s", w.Node.Name, ip, tag)
	}
	if !granted(w, nodeGrant, false) {
		return fmt.Errorf("%s (%s) is not granted %q by %s", w.Node.Name, ip, nodeGrant, controlCapability)
	}
	return nil
}

func (d *daemon) nodeCtx() nodeCtx {
	n := nodeCtx{ctx: d.ctx, dir: d.dir, env: d.env, docker: d.docker, identity: d.identity, machineIDFile: d.machineIDFile}
	if n.machineIDFile == "" {
		n.machineIDFile = machineIDFile
	}
	return n
}

// handleNode runs a node operation for another coordinator. It never takes
// d.mu, because that coordinator's command may be running here too.
func (d *daemon) handleNode(c net.Conn, dec *json.Decoder, req nodeRequest) {
	enc := json.NewEncoder(c)
	if err := authorizeNode(d.ctx, remoteIP(c), d.cfg.Discovery.Tag); err != nil {
		slog.Warn("node: denied", "op", req.Op, "err", err)
		enc.Encode(nodeReply{Error: err.Error()})
		return
	}
	n := d.nodeCtx()
	switch req.Op {
	case "lock":
		serveLock(n, dec, enc)
	case "volume.receive.v2":
		serveReceive(n, c, dec, enc, req.Params)
	case "volume.export":
		serveExport(n, c, enc, req.Params)
	case "volume.import":
		serveImport(n, c, dec, enc, req.Params)
	case "volume.file-read":
		serveVolumeRead(n, c, enc, req.Params)
	case "volume.file-write":
		var p volumeUploadParams
		if err := json.Unmarshal(req.Params, &p); err != nil {
			enc.Encode(nodeReply{Error: err.Error()})
			return
		}
		serveUpload(n, c, dec, enc, func(r io.Reader) error { return writeVolumeFile(n, p, r) })
	case "container.copy-out":
		serveCopyOut(n, c, enc, req.Params)
	case "container.terminal":
		d.serveNodeTerminal(c, dec, enc, req.Params)
	case "container.logs":
		serveLogs(n, d.name, c, enc, req.Params)
	case "container.copy-in":
		serveCopyIn(n, c, dec, enc, req.Params)
	default:
		enc.Encode(nodeResult(runNodeOp(n, req.Op, req.Params)))
	}
}

// serveLock holds this host's cluster lock until the connection closes and
// serves the state of the locked directory meanwhile.
func serveLock(n nodeCtx, dec *json.Decoder, enc *json.Encoder) {
	f, err := internal.LockFile(n.dir, clusterLockName)
	if errors.Is(err, syscall.EWOULDBLOCK) {
		enc.Encode(nodeReply{Busy: true})
		return
	}
	if err != nil {
		enc.Encode(nodeReply{Error: err.Error()})
		return
	}
	defer f.Close()
	if enc.Encode(nodeReply{}) != nil {
		return
	}
	for {
		var req nodeRequest
		if dec.Decode(&req) != nil {
			return
		}
		var res any
		var err error
		switch req.Op {
		case "ping":
		case "state.read":
			res, err = readStateRaw(n.dir)
		case "state.write":
			var p struct{ Content []byte }
			if err = json.Unmarshal(req.Params, &p); err == nil {
				err = writeState(n.dir, p.Content)
			}
		case "state.backup":
			var p nameParams
			if err = json.Unmarshal(req.Params, &p); err == nil {
				if !strings.HasPrefix(p.Name, stateName+".") || filepath.Base(p.Name) != p.Name {
					err = fmt.Errorf("invalid backup name %q", p.Name)
				} else {
					err = backupState(n.dir, p.Name)
				}
			}
		default:
			err = fmt.Errorf("unknown lock operation %q", req.Op)
		}
		var out json.RawMessage
		if err == nil {
			out, err = json.Marshal(res)
		}
		if enc.Encode(nodeResult(out, err)) != nil {
			return
		}
	}
}

var nodeAddrs = struct {
	sync.Mutex
	m map[string]string
}{m: map[string]string{}}

func setNodeAddr(name, addr string) {
	nodeAddrs.Lock()
	defer nodeAddrs.Unlock()
	nodeAddrs.m[strings.ToLower(name)] = addr
}

func forgetNodeAddr(name string) {
	nodeAddrs.Lock()
	defer nodeAddrs.Unlock()
	delete(nodeAddrs.m, strings.ToLower(name))
}

func nodeAddr(name string) (string, bool) {
	nodeAddrs.Lock()
	defer nodeAddrs.Unlock()
	a, ok := nodeAddrs.m[strings.ToLower(name)]
	return a, ok
}

// nodeDiscovery is how resolveNode finds nodes it has not seen.
var nodeDiscovery = internal.DiscoveryConfig{Port: internal.DefaultDiscoveryPort, Tag: internal.DefaultDiscoveryTag}

func resolveNode(ctx context.Context, name string) (string, error) {
	if a, ok := nodeAddr(name); ok {
		return a, nil
	}
	if _, err := discoverPeers(ctx, stateDir(), nodeDiscovery); err != nil {
		return "", err
	}
	if a, ok := nodeAddr(name); ok {
		return a, nil
	}
	return "", fmt.Errorf("no drover daemon answers as %s on tailscale", name)
}

type nodeConn struct {
	c   net.Conn
	r   *bufio.Reader
	dec *json.Decoder
	id  identity
}

func dialIdentity(ctx context.Context, addr string) (*nodeConn, error) {
	d := net.Dialer{Timeout: discoveryTimeout}
	c, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, err
	}
	c.SetDeadline(time.Now().Add(discoveryTimeout))
	r := bufio.NewReader(c)
	line, err := r.ReadBytes('\n')
	var id identity
	if err == nil {
		err = json.Unmarshal(line, &id)
	}
	if err != nil {
		c.Close()
		return nil, err
	}
	c.SetDeadline(time.Time{})
	return &nodeConn{c: c, r: r, dec: json.NewDecoder(r), id: id}, nil
}

func dialAddr(ctx context.Context, addr, node string) (*nodeConn, error) {
	nc, err := dialIdentity(ctx, addr)
	if err == nil && !strings.EqualFold(nc.id.Name, node) {
		nc.c.Close()
		return nil, fmt.Errorf("%s answers as %s", addr, nc.id.Name)
	}
	return nc, err
}

func dialNode(ctx context.Context, node string) (*nodeConn, error) {
	addr, err := resolveNode(ctx, node)
	if err != nil {
		return nil, err
	}
	nc, err := dialAddr(ctx, addr, node)
	if err != nil {
		// The node may have a new address.
		forgetNodeAddr(node)
		if retry, rerr := resolveNode(ctx, node); rerr == nil && retry != addr {
			return dialAddr(ctx, retry, node)
		}
	}
	return nc, err
}

// request sends one operation and returns the reply; a transport failure is
// the returned error, an operation failure is in the reply.
func (nc *nodeConn) request(op string, params any, first bool) (nodeReply, error) {
	raw, err := json.Marshal(params)
	if err != nil {
		return nodeReply{}, err
	}
	var msg any = nodeRequest{Op: op, Params: raw}
	if first {
		if !nc.id.supports(op) {
			return nodeReply{}, fmt.Errorf("%s (build %s) does not support %s; upgrade it", nc.id.Name, nc.id.build(), op)
		}
		msg = request{Node: &nodeRequest{Op: op, Params: raw}}
	}
	if err = json.NewEncoder(nc.c).Encode(msg); err != nil {
		return nodeReply{}, err
	}
	var rep nodeReply
	if err = nc.dec.Decode(&rep); err != nil {
		return nodeReply{}, fmt.Errorf("connection: %w", err)
	}
	return rep, nil
}

func remoteCall(host, op string, params json.RawMessage) (json.RawMessage, error) {
	nc, err := dialNode(context.Background(), host)
	if err != nil {
		return nil, err
	}
	defer nc.c.Close()
	return nc.call(op, params)
}

// call sends the connection's first operation and returns its result, with
// an operation failure as the error.
func (nc *nodeConn) call(op string, params any) (json.RawMessage, error) {
	rep, err := nc.request(op, params, true)
	if err == nil {
		err = rep.err()
	}
	return rep.Result, err
}

// call runs a node operation on host, in-process when host is this node.
func call[R any](host, op string, params any) (R, error) {
	var r R
	raw, err := json.Marshal(params)
	if err != nil {
		return r, err
	}
	var res json.RawMessage
	if localNode(host) {
		res, err = runNodeOp(localCtx(), op, raw)
	} else {
		res, err = remoteCall(host, op, raw)
	}
	if err != nil {
		return r, fmt.Errorf("%s: %w", host, err)
	}
	if len(res) > 0 {
		err = json.Unmarshal(res, &r)
	}
	return r, err
}

// nodePeer holds a peer's cluster lock for the life of one connection.
type nodePeer struct {
	host string
	mu   sync.Mutex
	nc   *nodeConn
	lost error
}

func lockNodePeer(host string) (*nodePeer, error) {
	nc, err := dialNode(context.Background(), host)
	if err != nil {
		return nil, err
	}
	rep, err := nc.request("lock", nil, true)
	switch {
	case err != nil:
	case rep.Busy:
		err = errPeerBusy
	case rep.err() != nil:
		err = rep.err()
	default:
		return &nodePeer{host: host, nc: nc}, nil
	}
	nc.c.Close()
	return nil, err
}

func (p *nodePeer) do(op string, params any) (json.RawMessage, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.lost != nil {
		return nil, p.lost
	}
	rep, err := p.nc.request(op, params, false)
	if err != nil {
		p.lost = fmt.Errorf("lost cluster lock on peer %s: %w", p.host, err)
		p.nc.c.Close()
		return nil, p.lost
	}
	return rep.Result, rep.err()
}

func (p *nodePeer) identity() identity { return p.nc.id }

func (p *nodePeer) alive() error {
	_, err := p.do("ping", nil)
	return err
}

func (p *nodePeer) read() ([]byte, error) {
	res, err := p.do("state.read", nil)
	if err != nil {
		return nil, err
	}
	var raw []byte
	return raw, json.Unmarshal(res, &raw)
}

func (p *nodePeer) write(raw []byte) error {
	_, err := p.do("state.write", struct{ Content []byte }{raw})
	return err
}

func (p *nodePeer) backup(name string) error {
	_, err := p.do("state.backup", nameParams{name})
	return err
}

// release waits for the peer to close its side, which it does only after
// dropping the lock, so a lock taken straight after cannot find it busy.
func (p *nodePeer) release() {
	defer p.nc.c.Close()
	cw, ok := p.nc.c.(interface{ CloseWrite() error })
	if !ok || cw.CloseWrite() != nil {
		return
	}
	p.nc.c.SetReadDeadline(time.Now().Add(discoveryTimeout))
	io.Copy(io.Discard, p.nc.c)
}
