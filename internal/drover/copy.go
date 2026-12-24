package drover

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/gob"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/docker/cli/cli/command"
	"github.com/docker/compose/v5/pkg/api"
	archive "github.com/moby/go-archive"
	dockercontainer "github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"

	"g5d.dev/drover/internal"
)

// msgCopyInfo carries the archive.CopyInfo of a copy's source ahead of its data.
const msgCopyInfo = "copyinfo"

// sourceFlag carries the client's archive.CopyInfo for a copy into a container.
const sourceFlag = "--source-info"

// serviceContainer returns the ID of the first container of a service, by
// name, preferring running ones; running requires one to be running.
func serviceContainer(ctx context.Context, d *command.DockerCli, project, service string, running bool) (string, error) {
	filters := make(client.Filters).
		Add("label", api.ProjectLabel+"="+project).
		Add("label", api.ServiceLabel+"="+service).
		Add("label", api.OneoffLabel+"=False")
	if running {
		filters.Add("status", "running")
	}
	r, err := d.Client().ContainerList(ctx, client.ContainerListOptions{All: !running, Filters: filters})
	if err != nil {
		return "", err
	}
	if len(r.Items) == 0 {
		if running {
			return "", fmt.Errorf("no running container for service %s", service)
		}
		return "", fmt.Errorf("no container for service %s", service)
	}
	slices.SortFunc(r.Items, func(a, b dockercontainer.Summary) int {
		if ar, br := a.State == "running", b.State == "running"; ar != br {
			if ar {
				return -1
			}
			return 1
		}
		return strings.Compare(firstName(a.Names), firstName(b.Names))
	})
	return r.Items[0].ID, nil
}

type copyParams struct {
	Project, Service, Path string
	// Source describes a local source for a copy in; nil means the upload
	// is a tar to extract into Path, which must be a directory.
	Source     *archive.CopyInfo `json:",omitempty"`
	CopyUIDGID bool              `json:",omitempty"`
}

func (p copyParams) check() error {
	switch {
	case !ident.MatchString(p.Project):
		return fmt.Errorf("invalid project %q", p.Project)
	case !serviceName.MatchString(p.Service):
		return fmt.Errorf("invalid service %q", p.Service)
	case !path.IsAbs(p.Path):
		return fmt.Errorf("container path %q must be absolute", p.Path)
	}
	return nil
}

func copyOut(n nodeCtx, p copyParams, info func(archive.CopyInfo), w io.Writer) error {
	if err := p.check(); err != nil {
		return err
	}
	_, err := withDocker(n, "cp", func(ctx context.Context, d *command.DockerCli) (none, error) {
		id, err := serviceContainer(ctx, d, p.Project, p.Service, false)
		if err != nil {
			return none{}, err
		}
		r, err := d.Client().CopyFromContainer(ctx, id, client.CopyFromContainerOptions{SourcePath: p.Path})
		if err != nil {
			return none{}, err
		}
		defer r.Content.Close()
		info(archive.CopyInfo{Path: p.Path, Exists: true, IsDir: r.Stat.Mode.IsDir()})
		_, err = io.Copy(w, r.Content)
		return none{}, err
	})
	return err
}

func copyIn(n nodeCtx, p copyParams, content io.Reader) error {
	if err := p.check(); err != nil {
		return err
	}
	_, err := withDocker(n, "cp", func(ctx context.Context, d *command.DockerCli) (none, error) {
		id, err := serviceContainer(ctx, d, p.Project, p.Service, false)
		if err != nil {
			return none{}, err
		}
		dst := archive.CopyInfo{Path: p.Path}
		st, err := d.Client().ContainerStatPath(ctx, id, client.ContainerStatPathOptions{Path: p.Path})
		if err == nil && st.Stat.Mode&fs.ModeSymlink != 0 {
			target := st.Stat.LinkTarget
			if !path.IsAbs(target) {
				target = path.Join(path.Dir(p.Path), target)
			}
			dst.Path = target
			st, err = d.Client().ContainerStatPath(ctx, id, client.ContainerStatPathOptions{Path: target})
		}
		switch {
		case err == nil:
			if !st.Stat.Mode.IsDir() && !st.Stat.Mode.IsRegular() {
				return none{}, fmt.Errorf("destination %s must be a directory or a regular file", p.Path)
			}
			dst.Exists, dst.IsDir = true, st.Stat.Mode.IsDir()
		case !cerrdefs.IsNotFound(err):
			return none{}, err
		}
		dir := dst.Path
		if p.Source == nil {
			if !dst.IsDir {
				return none{}, fmt.Errorf("destination %s must be a directory to extract a tar into", p.Path)
			}
		} else {
			var prepared io.ReadCloser
			if dir, prepared, err = archive.PrepareArchiveCopy(content, *p.Source, dst); err != nil {
				return none{}, err
			}
			defer prepared.Close()
			content = prepared
		}
		_, err = d.Client().CopyToContainer(ctx, id, client.CopyToContainerOptions{DestinationPath: dir, Content: content, CopyUIDGID: p.CopyUIDGID})
		return none{}, err
	})
	return err
}

func serveCopyOut(n nodeCtx, c net.Conn, enc *json.Encoder, raw json.RawMessage) {
	var p copyParams
	if err := json.Unmarshal(raw, &p); err != nil {
		enc.Encode(nodeReply{Error: err.Error()})
		return
	}
	stop := context.AfterFunc(n.ctx, func() { c.Close() })
	defer stop()
	out := newChunkStream(c)
	started := false
	err := copyOut(n, p, func(info archive.CopyInfo) {
		res, _ := json.Marshal(info)
		started = enc.Encode(nodeReply{Result: res}) == nil
	}, writerFunc(func(b []byte) (int, error) {
		if !started {
			return 0, errors.New("copy started without its info")
		}
		return out.Write(b)
	}))
	if !started {
		if err == nil {
			err = errors.New("nothing copied")
		}
		enc.Encode(nodeReply{Error: err.Error()})
		return
	}
	out.close(err)
}

func serveCopyIn(n nodeCtx, c net.Conn, dec *json.Decoder, enc *json.Encoder, raw json.RawMessage) {
	var p copyParams
	err := json.Unmarshal(raw, &p)
	if err == nil {
		err = p.check()
	}
	if err != nil {
		enc.Encode(nodeReply{Error: err.Error()})
		return
	}
	serveUpload(n, c, dec, enc, func(r io.Reader) error { return copyIn(n, p, r) })
}

// serveUpload accepts a request, passes the data that follows it to write
// and replies with the result.
func serveUpload(n nodeCtx, c net.Conn, dec *json.Decoder, enc *json.Encoder, write func(io.Reader) error) {
	if enc.Encode(nodeReply{}) != nil {
		return
	}
	stop := context.AfterFunc(n.ctx, func() { c.Close() })
	defer stop()
	in, err := internal.VolumeStream(dec, c)
	result := exportChunk{Done: true}
	if err == nil {
		pr, pw := io.Pipe()
		go func() { pw.CloseWithError(readExport(in, pw)) }()
		err = write(pr)
		// Drain an upload write stopped reading, so the sender gets the result.
		io.Copy(io.Discard, pr)
	}
	if err != nil {
		result.Error = err.Error()
	}
	gob.NewEncoder(c).Encode(result)
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(b []byte) (int, error) { return f(b) }

func fetchCopy(host string, p copyParams, info func(archive.CopyInfo), w io.Writer) error {
	if localNode(host) {
		return copyOut(localCtx(), p, info, w)
	}
	nc, res, err := openStream(host, "container.copy-out", p)
	if err != nil {
		return err
	}
	defer nc.c.Close()
	var ci archive.CopyInfo
	if err = json.Unmarshal(res, &ci); err != nil {
		return err
	}
	info(ci)
	return readStream(host, nc, w)
}

func sendCopy(host string, p copyParams, content io.Reader) error {
	if localNode(host) {
		return copyIn(localCtx(), p, content)
	}
	return sendStream(host, "container.copy-in", p, content)
}

func sendStream(host, op string, params any, content io.Reader) error {
	nc, _, err := openStream(host, op, params)
	if err != nil {
		return err
	}
	defer nc.c.Close()
	out := newChunkStream(nc.c)
	_, err = io.Copy(out, content)
	err = out.close(err)
	dec, derr := internal.VolumeStream(nc.dec, nc.r)
	if derr != nil {
		return derr
	}
	var result exportChunk
	if e := dec.Decode(&result); e != nil {
		return fmt.Errorf("%s: upload result: %w", host, e)
	}
	if result.Error != "" {
		return fmt.Errorf("%s: %s", host, result.Error)
	}
	return err
}

// containerRef splits SERVICE:PATH; ok is false for a local path.
func containerRef(arg string) (service, p string, ok bool) {
	service, p, ok = strings.Cut(arg, ":")
	if !ok || !serviceName.MatchString(service) || strings.ContainsAny(service, "/") {
		return "", "", false
	}
	return service, p, true
}

func copyCommand(c cliCommand, db database, w io.Writer) error {
	flags := newFlags("cp")
	node := flags.String("node", "", "each and global stacks: the node to copy on")
	keepOwner := flags.Bool("archive", false, "keep the uploaded ownership")
	source := flags.String(strings.TrimPrefix(sourceFlag, "--"), "", "")
	pos, err := parseArgs(flags, c.args)
	if err != nil {
		return err
	}
	if len(pos) != 2 {
		return errors.New(usage)
	}
	srcSvc, srcPath, out := containerRef(pos[0])
	dstSvc, dstPath, in := containerRef(pos[1])
	if out == in {
		return errors.New("give exactly one of the source and destination as SERVICE:PATH")
	}
	s, pr, err := stackProject(db, c.target)
	if err != nil {
		return err
	}
	svc, cpath := srcSvc, srcPath
	if in {
		svc, cpath = dstSvc, dstPath
	}
	if _, ok := pr.Services[svc]; !ok {
		return fmt.Errorf("%s has no service %q", c.target, svc)
	}
	host, err := stackHost(c.target, s, *node)
	if err != nil {
		return err
	}
	p := copyParams{Project: pr.Name, Service: svc, Path: cpath, CopyUIDGID: *keepOwner}
	if out {
		bw := bufio.NewWriterSize(dataWriter(w), exportChunkSize)
		err := fetchCopy(host, p, func(info archive.CopyInfo) {
			raw, _ := json.Marshal(info)
			emit(w, message{Kind: msgCopyInfo, Data: raw})
		}, bw)
		if err != nil {
			return err
		}
		return bw.Flush()
	}
	up := uploadOf(w)
	if up == nil {
		return errors.New("copying into a container needs a client that uploads; upgrade the CLI")
	}
	if *source != "" {
		raw, err := base64.StdEncoding.DecodeString(*source)
		if err != nil {
			return err
		}
		p.Source = &archive.CopyInfo{}
		if err = json.Unmarshal(raw, p.Source); err != nil {
			return err
		}
	}
	if err := sendCopy(host, p, up); err != nil {
		return err
	}
	step(w, c.target, "copied to "+svc+":"+cpath+" on ", nodeSpan(host))
	return nil
}

// uploadSource is a reply stream with data the client uploads after its request.
type uploadSource interface{ upload() io.Reader }

func uploadOf(w io.Writer) io.Reader {
	if u, ok := w.(uploadSource); ok {
		return u.upload()
	}
	return nil
}

// uploadChunk is one piece of a client upload; the last has Done set.
type uploadChunk struct {
	Data  []byte `json:",omitempty"`
	Done  bool   `json:",omitempty"`
	Error string `json:",omitempty"`
}

type uploadReader struct {
	dec  *json.Decoder
	buf  []byte
	err  error
	read bool
}

func (u *uploadReader) Read(p []byte) (int, error) {
	u.read = true
	for len(u.buf) == 0 {
		if u.err != nil {
			return 0, u.err
		}
		var ch uploadChunk
		switch err := u.dec.Decode(&ch); {
		case err != nil:
			u.err = fmt.Errorf("upload: %w", err)
		case ch.Error != "":
			u.err = errors.New(ch.Error)
		case ch.Done:
			u.err = io.EOF
		}
		u.buf = ch.Data
	}
	n := copy(p, u.buf)
	u.buf = u.buf[n:]
	return n, nil
}

func sendUpload(enc *json.Encoder, r io.Reader) {
	buf := make([]byte, exportChunkSize)
	for {
		n, err := r.Read(buf)
		if n > 0 && enc.Encode(uploadChunk{Data: buf[:n]}) != nil {
			return
		}
		if errors.Is(err, io.EOF) {
			enc.Encode(uploadChunk{Done: true})
			return
		}
		if err != nil {
			enc.Encode(uploadChunk{Error: err.Error()})
			return
		}
	}
}

// copyClient renders messages to stderr and extracts a copied-out tar at dst.
type copyClient struct {
	io.Writer
	dst  string
	pw   *io.PipeWriter
	done chan error
}

func (c *copyClient) send(m message) {
	if m.Kind != msgCopyInfo {
		render(c.Writer, m)
		return
	}
	var info archive.CopyInfo
	if err := json.Unmarshal(m.Data, &info); err != nil || c.pw != nil {
		return
	}
	pr, pw := io.Pipe()
	c.pw, c.done = pw, make(chan error, 1)
	go func() {
		err := archive.CopyTo(pr, info, c.dst)
		pr.CloseWithError(err)
		c.done <- err
	}()
}

func (c *copyClient) data() io.Writer {
	return writerFunc(func(b []byte) (int, error) {
		if c.pw == nil {
			return 0, errors.New("copy data arrived without its info")
		}
		return c.pw.Write(b)
	})
}

// wait finishes the extraction after the exchange ended with err.
func (c *copyClient) wait(err error) error {
	if c.pw == nil {
		return err
	}
	c.pw.CloseWithError(err)
	return errors.Join(err, <-c.done)
}

type uploadClient struct {
	io.Writer
	up io.Reader
}

func (u uploadClient) upload() io.Reader { return u.up }

// copyArgs prepares a `stack STACK cp` command line on the client: it returns
// the args to send and the writer that handles its output.
func copyArgs(c cliCommand, args []string) ([]string, io.Writer, func(error) error, error) {
	flags := newFlags("cp")
	flags.String("node", "", "")
	flags.Bool("archive", false, "")
	pos, err := parseArgs(flags, c.args)
	if err != nil {
		return nil, nil, nil, err
	}
	if len(pos) != 2 {
		return nil, nil, nil, errors.New(usage)
	}
	_, _, out := containerRef(pos[0])
	_, _, in := containerRef(pos[1])
	switch {
	case out == in:
		return nil, nil, nil, errors.New("give exactly one of the source and destination as SERVICE:PATH")
	case out && pos[1] == "-":
		return args, splitWriter{Writer: os.Stderr, out: os.Stdout}, func(err error) error { return err }, nil
	case out:
		dst, err := filepath.Abs(pos[1])
		if err != nil {
			return nil, nil, nil, err
		}
		cc := &copyClient{Writer: os.Stderr, dst: dst}
		return args, cc, cc.wait, nil
	case pos[0] == "-":
		return args, uploadClient{Writer: os.Stderr, up: os.Stdin}, func(err error) error { return err }, nil
	}
	src, err := filepath.Abs(pos[0])
	if err != nil {
		return nil, nil, nil, err
	}
	info, err := archive.CopyInfoSourcePath(src, false)
	if err != nil {
		return nil, nil, nil, err
	}
	content, err := archive.TarResource(info)
	if err != nil {
		return nil, nil, nil, err
	}
	raw, err := json.Marshal(info)
	if err != nil {
		return nil, nil, nil, err
	}
	verb := slices.Index(args, "cp") + 1
	i := verb + slices.Index(args[verb:], pos[0])
	sent := slices.Concat(args[:i], []string{sourceFlag, base64.StdEncoding.EncodeToString(raw), "-"}, args[i+1:])
	return sent, uploadClient{Writer: os.Stderr, up: content}, func(err error) error { content.Close(); return err }, nil
}
