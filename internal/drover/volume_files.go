package drover

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/moby/moby/client"

	"g5d.dev/drover/internal"
)

const (
	// volumeFilesLimit is how many entries of a directory are listed.
	volumeFilesLimit = 5000
	// volumePreviewSize is how much of a text file is shown.
	volumePreviewSize = 64 << 10
)

// msgFile carries the downloadInfo of the raw data that follows.
const msgFile = "file"

type downloadInfo struct {
	Name string
	// Size is the length of the data, or -1 when it is not known.
	Size int64
	// Total is the file's size when the data is only the range at Offset,
	// which is Total for a range past the end.
	Offset int64 `json:",omitempty"`
	Total  int64 `json:",omitempty"`
}

type volumeFileParams struct{ Volume, Path string }

type volumeReadParams struct {
	volumeFileParams
	// Range is ignored for a directory, and by nodes that predate it.
	Range *byteRange `json:",omitempty"`
}

// byteRange is Length bytes at Offset, which counts from the end when
// negative. A Length of 0 is everything from Offset.
type byteRange struct{ Offset, Length int64 }

func (r byteRange) within(size int64) (offset, length int64) {
	offset = min(r.Offset, size)
	if offset < 0 {
		offset = max(size+offset, 0)
	}
	length = size - offset
	if r.Length > 0 {
		length = min(length, r.Length)
	}
	return offset, length
}

type rangeSource interface{ fileRange() *byteRange }

type volumeUploadParams struct {
	volumeFileParams
	internal.VolumeWrite
}

type volumeFilesReport struct {
	Node, Volume, Path string
	// Link is set when Path is a symlink that was followed to Entry.
	Link bool `json:",omitempty"`
	// Entry is what is at Path, itself a symlink only when that cannot be followed.
	Entry internal.VolumeFile
	Files []internal.VolumeFile `json:",omitempty"`
	// More is set when the directory has entries that are not in Files.
	More bool `json:",omitempty"`
	// Text is the start of a text file, and Cut that the file has more.
	Text *string `json:",omitempty"`
	Cut  bool    `json:",omitempty"`
}

func volumeFilePath(p string) string { return path.Clean("/" + p) }

// inRoot returns a cleaned path as os.Root takes it.
func inRoot(p string) string {
	if p = strings.TrimPrefix(volumeFilePath(p), "/"); p == "" {
		return "."
	}
	return p
}

// filesVolume returns the volume name when its files are at its mountpoint.
func (n nodeCtx) filesVolume(name string) (volumeInfo, error) {
	v, err := n.volume(name)
	if err != nil || len(v.Options) == 0 {
		return v, err
	}
	ids, err := listContainers(n, make(client.Filters).Add("volume", name).Add("status", "running"), containerID)
	if err == nil && len(ids) == 0 {
		err = fmt.Errorf("volume %s has mount options, so its files are available only while a container uses it", name)
	}
	return v, err
}

// openVolume opens a volume for reading. It does not wait for the volume's
// lock, which a transfer may hold for a long time.
func (n nodeCtx) openVolume(name string) (*os.Root, error) {
	v, err := n.filesVolume(name)
	if err != nil {
		return nil, err
	}
	return os.OpenRoot(v.Mountpoint)
}

func opVolumeFiles(n nodeCtx, p volumeFileParams) (volumeFilesReport, error) {
	r := volumeFilesReport{Volume: p.Volume, Path: volumeFilePath(p.Path)}
	root, err := n.openVolume(p.Volume)
	if err != nil {
		return r, err
	}
	defer root.Close()
	name, entry, err := internal.ResolveVolumeFile(root, inRoot(p.Path))
	if err != nil {
		if e, lerr := internal.StatVolumeFile(root, inRoot(p.Path)); lerr == nil && e.Type == "symlink" {
			r.Entry = e
			return r, nil
		}
		return r, err
	}
	r.Entry, r.Link = entry, name != inRoot(p.Path)
	switch entry.Type {
	case "dir":
		r.Files, r.More, err = internal.ListVolumeDir(root, name, volumeFilesLimit)
	case "file":
		var f *os.File
		if f, err = internal.OpenVolumeFile(root, name); err != nil {
			return r, err
		}
		defer f.Close()
		var b []byte
		if b, err = io.ReadAll(io.LimitReader(f, volumePreviewSize+1)); err == nil {
			r.Text, r.Cut = previewText(b)
		}
	}
	return r, err
}

// previewText returns b, up to volumePreviewSize, if it is text.
func previewText(b []byte) (*string, bool) {
	cut := len(b) > volumePreviewSize
	if cut {
		b = b[:volumePreviewSize]
		// The cut may be within a character.
		for i := 1; i < utf8.UTFMax && i <= len(b); i++ {
			if c := b[len(b)-i]; utf8.RuneStart(c) {
				if !utf8.FullRune(b[len(b)-i:]) {
					b = b[:len(b)-i]
				}
				break
			}
		}
	}
	if !utf8.Valid(b) || bytes.IndexByte(b, 0) >= 0 {
		return nil, false
	}
	s := string(b)
	return &s, cut
}

// readVolumeFile writes a file, or a directory as a tar, to w after info.
func readVolumeFile(n nodeCtx, p volumeReadParams, info func(downloadInfo) error, w io.Writer) error {
	root, err := n.openVolume(p.Volume)
	if err != nil {
		return err
	}
	defer root.Close()
	name, entry, err := internal.ResolveVolumeFile(root, inRoot(p.Path))
	if err != nil {
		return err
	}
	base := path.Base(volumeFilePath(p.Path))
	if base == "/" {
		base = p.Volume
	}
	switch entry.Type {
	case "dir":
		sub, err := root.OpenRoot(name)
		if err != nil {
			return err
		}
		defer sub.Close()
		if err := info(downloadInfo{Name: base + ".tar", Size: -1}); err != nil {
			return err
		}
		return internal.TarVolume(sub, true, w)
	case "file":
		f, err := internal.OpenVolumeFile(root, name)
		if err != nil {
			return err
		}
		defer f.Close()
		st, err := f.Stat()
		if err != nil {
			return err
		}
		di := downloadInfo{Name: base, Size: st.Size()}
		if p.Range != nil && st.Size() > 0 {
			di.Total = st.Size()
			di.Offset, di.Size = p.Range.within(di.Total)
			if _, err := f.Seek(di.Offset, io.SeekStart); err != nil {
				return err
			}
		}
		if err := info(di); err != nil {
			return err
		}
		// A file that grows meanwhile, such as a log, is sent up to its size.
		if _, err = io.CopyN(w, f, di.Size); errors.Is(err, io.EOF) {
			err = fmt.Errorf("%s became shorter while it was read", volumeFilePath(p.Path))
		}
		return err
	}
	return fmt.Errorf("%s is a %s, not a file or directory", volumeFilePath(p.Path), entry.Type)
}

func serveVolumeRead(n nodeCtx, c net.Conn, enc *json.Encoder, raw json.RawMessage) {
	var p volumeReadParams
	if err := json.Unmarshal(raw, &p); err != nil {
		enc.Encode(nodeReply{Error: err.Error()})
		return
	}
	stop := context.AfterFunc(n.ctx, func() { c.Close() })
	defer stop()
	out := newChunkStream(c)
	started := false
	err := readVolumeFile(n, p, func(info downloadInfo) error {
		res, _ := json.Marshal(info)
		started = true
		return enc.Encode(nodeReply{Result: res})
	}, out)
	if !started {
		enc.Encode(nodeReply{Error: err.Error()})
		return
	}
	out.close(err)
}

func fetchVolumeFile(host string, p volumeReadParams, info func(downloadInfo) error, w io.Writer) error {
	if localNode(host) {
		return readVolumeFile(localCtx(), p, info, w)
	}
	nc, res, err := openStream(host, "volume.file-read", p)
	if err != nil {
		return err
	}
	defer nc.c.Close()
	var di downloadInfo
	if err = json.Unmarshal(res, &di); err != nil {
		return err
	}
	if err = info(di); err != nil {
		return err
	}
	return readStream(host, nc, w)
}

type volumeDeleteParams struct {
	volumeFileParams
	Recursive bool `json:",omitempty"`
}

type volumeRenameParams struct {
	volumeFileParams
	To string
}

func opVolumeFileDelete(n nodeCtx, p volumeDeleteParams) (none, error) {
	return none{}, changeVolumeFiles(n, p.Volume, func(root *os.Root) error {
		return internal.DeleteVolumeFile(root, inRoot(p.Path), p.Recursive)
	})
}

func opVolumeFileRename(n nodeCtx, p volumeRenameParams) (none, error) {
	return none{}, changeVolumeFiles(n, p.Volume, func(root *os.Root) error {
		return internal.RenameVolumeFile(root, inRoot(p.Path), inRoot(p.To))
	})
}

func writeVolumeFile(n nodeCtx, p volumeUploadParams, r io.Reader) error {
	return changeVolumeFiles(n, p.Volume, func(root *os.Root) error {
		_, err := internal.WriteVolumeFile(root, inRoot(p.Path), r, p.VolumeWrite)
		return err
	})
}

// changeVolumeFiles runs change on a volume's root while holding its lock.
func changeVolumeFiles(n nodeCtx, volume string, change func(*os.Root) error) error {
	v, err := n.filesVolume(volume)
	if err != nil {
		return err
	}
	root, lock, err := lockVolumeRoot(n.ctx, v.Mountpoint)
	if err != nil {
		return err
	}
	defer lock.Close()
	defer root.Close()
	return change(root)
}

func sendVolumeFile(host string, p volumeUploadParams, r io.Reader) error {
	if localNode(host) {
		return writeVolumeFile(localCtx(), p, r)
	}
	return sendStream(host, "volume.file-write", p, r)
}

// volumeFileVerb returns the action of a `node NODE volume NAME ...` command
// on the volume's files, or "" for any other command.
func volumeFileVerb(c cliCommand) string {
	if c.group == "node" && c.verb == "volume" && len(c.args) > 1 {
		switch v := c.args[1]; v {
		case "files", "download", "upload", "delete", "rename":
			return v
		}
	}
	return ""
}

func volumeFilesArgs(node, volume, p string) []string {
	return []string{"node", node, "volume", volume, "files", volumeFilePath(p)}
}

// File listings and downloads run without the cluster lock.
func readVolumeCommand(c cliCommand, w io.Writer) error {
	pos, err := parseArgs(newFlags(c.args[1]), c.args[2:])
	if err != nil {
		return err
	}
	p := volumeFileParams{Volume: c.args[0], Path: "/"}
	switch {
	case strings.HasPrefix(p.Volume, "-"), len(pos) > 1, c.args[1] == "download" && len(pos) == 0:
		return errors.New(usage)
	case len(pos) == 1:
		p.Path = volumeFilePath(pos[0])
	}
	if c.args[1] == "files" {
		r, err := call[volumeFilesReport](c.target, "volume.files", p)
		if err != nil {
			return err
		}
		r.Node = c.target
		report(w, msgVolumeFiles, r)
		return nil
	}
	bw := bufio.NewWriterSize(dataWriter(w), exportChunkSize)
	read := volumeReadParams{volumeFileParams: p}
	if s, ok := w.(rangeSource); ok {
		read.Range = s.fileRange()
	}
	err = fetchVolumeFile(c.target, read, func(info downloadInfo) error {
		raw, _ := json.Marshal(info)
		emit(w, message{Kind: msgFile, Data: raw})
		return nil
	}, bw)
	if err != nil {
		return err
	}
	return bw.Flush()
}

// volumeFileAction parses an upload, delete or rename in volume and returns
// what runs it.
func volumeFileAction(node, volume, verb string, args []string) (func() error, error) {
	done := func(err error, text string) error {
		if err == nil {
			step(output, volume, text+" on ", nodeSpan(node))
		}
		return err
	}
	if verb == "upload" {
		p, err := parseVolumeUpload(volume, args)
		if err != nil {
			return nil, err
		}
		up := uploadOf(output)
		if up == nil {
			return nil, errors.New("uploading to a volume needs a client that uploads; upgrade the CLI")
		}
		return func() error { return done(sendVolumeFile(node, p, up), "uploaded "+p.Path) }, nil
	}
	flags, recursive, want := newFlags(verb), false, 2
	if verb == "delete" {
		want = 1
		flags.BoolVar(&recursive, "recursive", false, "delete a directory and everything in it")
	}
	pos, err := parseArgs(flags, args)
	if err != nil {
		return nil, err
	}
	if len(pos) != want || slices.Contains(pos, "") {
		return nil, errors.New(usage)
	}
	p := volumeFileParams{Volume: volume, Path: volumeFilePath(pos[0])}
	if verb == "delete" {
		return func() error {
			_, err := call[none](node, "volume.file-delete", volumeDeleteParams{p, recursive})
			return done(err, "deleted "+p.Path)
		}, nil
	}
	to := pos[1]
	if !path.IsAbs(to) {
		to = path.Join(path.Dir(p.Path), to)
	}
	to = volumeFilePath(to)
	return func() error {
		_, err := call[none](node, "volume.file-rename", volumeRenameParams{p, to})
		return done(err, "renamed "+p.Path+" to "+to)
	}, nil
}

// volumeFileActions are the changes offered for the entry at p, which has
// the type kind; that of a symlink is not its target's.
func volumeFileActions(node, volume, p, kind string) []action {
	cmd := func(verb string, extra ...string) []string {
		return append([]string{"node", node, "volume", volume, verb, p}, extra...)
	}
	del, what := cmd("delete"), "Delete "+p
	switch kind {
	case "dir":
		del, what = cmd("delete", "--recursive"), "Delete "+p+" and everything in it"
	case "symlink":
		what = "Delete the symlink " + p
	}
	return []action{
		act("rename", "rename", cmd("rename")...).input("New name or path for " + p),
		act("delete", "delete", del...).confirm(what + " in " + volume + " on " + node + "? This cannot be undone."),
	}
}

func parseVolumeUpload(volume string, args []string) (volumeUploadParams, error) {
	p := volumeUploadParams{volumeFileParams{Volume: volume}, internal.VolumeWrite{UID: -1, GID: -1, Mode: -1}}
	flags := newFlags("upload")
	owner := flags.String("owner", "", "numeric uid[:gid] of the file")
	mode := flags.String("mode", "", "octal mode of the file")
	flags.BoolVar(&p.Replace, "replace", false, "replace an existing file")
	pos, err := parseArgs(flags, args)
	if err != nil {
		return p, err
	}
	if len(pos) != 1 {
		return p, errors.New(usage)
	}
	p.Path = volumeFilePath(pos[0])
	if *owner != "" {
		if p.UID, p.GID, err = parseOwner(*owner); err != nil {
			return p, err
		}
	}
	if *mode != "" {
		m, err := parseMode(*mode)
		if err != nil {
			return p, err
		}
		p.Mode = int(m)
	}
	return p, nil
}

func parseMode(s string) (uint32, error) {
	mode, err := strconv.ParseUint(s, 8, 32)
	if err != nil || mode > 0o7777 {
		return 0, fmt.Errorf("invalid mode %q; give octal digits such as 755", s)
	}
	return uint32(mode), nil
}

func volumeFileRow(t *table, f internal.VolumeFile) {
	name, size := diagnosticText(f.Name), diskSizeText(f.Size)
	if f.Type != "file" {
		size = "-"
	}
	switch f.Type {
	case "dir":
		name += "/"
	case "symlink":
		name += dimStyle.render(" -> " + diagnosticText(f.Target))
	}
	t.row(f.Mode.String(), fmt.Sprintf("%d:%d", f.UID, f.GID), size, f.Mtime.Local().Format(time.DateTime), name)
}

func renderVolumeFiles(b *strings.Builder, r volumeFilesReport) {
	fmt.Fprintf(b, "%s %s\n", boldStyle.render(r.Volume+" on "+r.Node), diagnosticText(r.Path))
	var t table
	if r.Entry.Type != "dir" {
		volumeFileRow(&t, r.Entry)
		t.write(b)
		if r.Text != nil && *r.Text != "" {
			b.WriteString("\n" + strings.TrimSuffix(diagnosticText(*r.Text), "\n") + "\n")
		}
		if r.Cut {
			b.WriteString(dimStyle.render(fmt.Sprintf("first %s shown", diskSizeText(volumePreviewSize))) + "\n")
		}
		return
	}
	if len(r.Files) == 0 {
		b.WriteString("empty\n")
		return
	}
	for _, f := range r.Files {
		volumeFileRow(&t, f)
	}
	t.write(b)
	if r.More {
		b.WriteString(warnStyle.bold().render("warning:") + fmt.Sprintf(" only %d entries are listed\n", len(r.Files)))
	}
}
