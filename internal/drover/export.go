package drover

import (
	"bufio"
	"context"
	"encoding/gob"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"

	"g5d.dev/drover/internal"
)

const exportChunkSize = 256 << 10

type exportParams struct {
	Volume string
	Live   bool
}

// exportChunk is one piece of an export stream; the last has Done set.
type exportChunk struct {
	Data  []byte
	Done  bool
	Error string
}

func exportVolume(n nodeCtx, p exportParams, w io.Writer) error {
	v, err := n.volume(p.Volume)
	if err != nil {
		return err
	}
	if !p.Live {
		if err := notRunning(n, p.Volume); err != nil {
			return fmt.Errorf("%w; stop the stack or use --live", err)
		}
	}
	root, lock, err := lockVolumeRoot(n.ctx, v.Mountpoint)
	if err != nil {
		return err
	}
	defer lock.Close()
	defer root.Close()
	return internal.TarVolume(root, p.Live, w)
}

type chunkWriter struct{ enc *gob.Encoder }

func (c chunkWriter) Write(p []byte) (int, error) {
	if err := c.enc.Encode(exportChunk{Data: p}); err != nil {
		return 0, err
	}
	return len(p), nil
}

type chunkStream struct {
	*bufio.Writer
	enc *gob.Encoder
}

func newChunkStream(w io.Writer) chunkStream {
	enc := gob.NewEncoder(w)
	return chunkStream{bufio.NewWriterSize(chunkWriter{enc}, exportChunkSize), enc}
}

// close flushes the stream and sends its final chunk, carrying err or the
// first failure to send.
func (s chunkStream) close(err error) error {
	if err == nil {
		err = s.Flush()
	}
	final := exportChunk{Done: true}
	if err != nil {
		final.Error = err.Error()
	}
	if e := s.enc.Encode(final); err == nil {
		err = e
	}
	return err
}

func serveExport(n nodeCtx, c net.Conn, enc *json.Encoder, raw json.RawMessage) {
	var p exportParams
	if err := json.Unmarshal(raw, &p); err != nil {
		enc.Encode(nodeReply{Error: err.Error()})
		return
	}
	if enc.Encode(nodeReply{}) != nil {
		return
	}
	stop := context.AfterFunc(n.ctx, func() { c.Close() })
	defer stop()
	out := newChunkStream(c)
	out.close(exportVolume(n, p, out))
}

// openStream connects to host and sends op as the connection's first
// request, returning the connection and result once host accepts it.
func openStream(host, op string, params any) (*nodeConn, json.RawMessage, error) {
	nc, err := dialNode(context.Background(), host)
	if err != nil {
		return nil, nil, err
	}
	res, err := nc.call(op, params)
	if err != nil {
		nc.c.Close()
		return nil, nil, fmt.Errorf("%s: %w", host, err)
	}
	return nc, res, nil
}

func readStream(host string, nc *nodeConn, w io.Writer) error {
	dec, err := internal.VolumeStream(nc.dec, nc.r)
	if err != nil {
		return err
	}
	if err = readExport(dec, w); err != nil {
		return fmt.Errorf("%s: %w", host, err)
	}
	return nil
}

func fetchExport(host string, p exportParams, w io.Writer) error {
	if localNode(host) {
		return exportVolume(localCtx(), p, w)
	}
	nc, _, err := openStream(host, "volume.export", p)
	if err != nil {
		return err
	}
	defer nc.c.Close()
	return readStream(host, nc, w)
}

func readExport(dec *gob.Decoder, w io.Writer) error {
	for {
		var ch exportChunk
		if err := dec.Decode(&ch); err != nil {
			return fmt.Errorf("export stream: %w", err)
		}
		if ch.Done {
			if ch.Error != "" {
				return errors.New(ch.Error)
			}
			return nil
		}
		if _, err := w.Write(ch.Data); err != nil {
			return err
		}
	}
}

func volumeCommand(c cliCommand, db database, w io.Writer) error {
	if len(c.args) < 2 || c.args[1] != "export" || strings.HasPrefix(c.args[0], "-") {
		return errors.New(usage)
	}
	key := c.args[0]
	flags := newFlags("volume")
	node := flags.String("node", "", "each and global stacks: the node to export from")
	live := flags.Bool("live", false, "export while running containers use the volume")
	if err := parseFlags(flags, c.args[2:]); err != nil {
		return err
	}
	s, p, err := stackProject(db, c.target)
	if err != nil {
		return err
	}
	vol, ok := p.ownVolumes()[key]
	if !ok {
		return fmt.Errorf("%s has no volume %q of its own", c.target, key)
	}
	host, err := stackHost(c.target, s, *node)
	if err != nil {
		return err
	}
	step(w, c.target, "exporting "+vol.Name+" from ", nodeSpan(host))
	bw := bufio.NewWriterSize(dataWriter(w), exportChunkSize)
	if err := fetchExport(host, exportParams{Volume: vol.Name, Live: *live}, bw); err != nil {
		return err
	}
	return bw.Flush()
}

// dataSink is a reply stream that carries raw bytes apart from messages.
type dataSink interface{ data() io.Writer }

// dataWriter returns where raw bytes for w go: the client's data stream when
// w is a reply stream, otherwise w itself.
func dataWriter(w io.Writer) io.Writer {
	if d, ok := w.(dataSink); ok {
		return d.data()
	}
	return w
}

type replyData struct{ enc *json.Encoder }

func (r replyData) Write(p []byte) (int, error) {
	if err := r.enc.Encode(reply{Data: p}); err != nil {
		return 0, err
	}
	return len(p), nil
}

func (r replyWriter) data() io.Writer   { return replyData{r.enc} }
func (m messageWriter) data() io.Writer { return replyData{m.enc} }

func (r replyWriter) upload() io.Reader   { return r.up }
func (m messageWriter) upload() io.Reader { return m.up }

// splitWriter renders messages to its Writer and writes raw data to out.
type splitWriter struct {
	io.Writer
	out io.Writer
}

func (s splitWriter) data() io.Writer { return s.out }
