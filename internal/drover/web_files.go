package drover

import (
	"archive/tar"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"mime/multipart"
	"net/http"
	"os"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	archive "github.com/moby/go-archive"
)

// webDownload sends the raw data a command writes as an attachment named
// name, and keeps its messages.
type webDownload struct {
	w       http.ResponseWriter
	name    string
	msgs    collector
	started bool
	// info describes the data, when the command gave it.
	info *downloadInfo
	// inline is the media type to show the data as, rather than save it.
	inline string
	// part is the range of the file to send.
	part *byteRange
	// unwrap sends the only file of a copy's tar rather than the tar.
	unwrap  bool
	pipe    *io.PipeWriter
	piped   sync.WaitGroup
	pipeErr error
}

func (d *webDownload) Write(p []byte) (int, error) { return d.msgs.Write(p) }

func (d *webDownload) send(m message) {
	if m.Kind == msgFile {
		var info downloadInfo
		if json.Unmarshal(m.Data, &info) == nil {
			d.name, d.info = info.Name, &info
		}
		return
	}
	if m.Kind == msgCopyInfo {
		var info archive.CopyInfo
		if json.Unmarshal(m.Data, &info) == nil && !info.IsDir {
			d.unwrap = true
			d.name = path.Base(info.Path)
		}
		return
	}
	d.msgs.send(m)
}

func (d *webDownload) fileRange() *byteRange { return d.part }

func (d *webDownload) begin(size int64) {
	d.started = true
	h := d.w.Header()
	disposition, status := "attachment", http.StatusOK
	h.Set("Content-Type", "application/octet-stream")
	if d.inline != "" {
		disposition = "inline"
		h.Set("Content-Type", d.inline)
		h.Set("Accept-Ranges", "bytes")
		// An SVG opened by itself could otherwise run scripts as the dashboard.
		h.Set("Content-Security-Policy", "default-src 'none'; img-src data:; media-src 'self'; style-src 'unsafe-inline'; frame-ancestors 'none'; sandbox")
	}
	h.Set("Content-Disposition", mime.FormatMediaType(disposition, map[string]string{"filename": d.name}))
	if d.info != nil && d.info.Total > 0 {
		status = http.StatusPartialContent
		h.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", d.info.Offset, d.info.Offset+size-1, d.info.Total))
		if size == 0 {
			status = http.StatusRequestedRangeNotSatisfiable
			h.Set("Content-Range", fmt.Sprintf("bytes */%d", d.info.Total))
		}
	}
	if size >= 0 {
		h.Set("Content-Length", strconv.FormatInt(size, 10))
	}
	d.w.WriteHeader(status)
}

func (d *webDownload) length() int64 {
	if d.info == nil {
		return -1
	}
	return d.info.Size
}

func (d *webDownload) data() io.Writer {
	return writerFunc(func(b []byte) (int, error) {
		if d.unwrap && d.pipe == nil {
			pr, pw := io.Pipe()
			d.pipe = pw
			d.piped.Go(func() {
				err := d.copyFile(pr)
				pr.CloseWithError(err)
				d.pipeErr = err
			})
		}
		if d.pipe != nil {
			return d.pipe.Write(b)
		}
		if !d.started {
			d.begin(d.length())
		}
		return d.w.Write(b)
	})
}

// copyFile sends the first regular file of the tar r.
func (d *webDownload) copyFile(r io.Reader) error {
	tr := tar.NewReader(r)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return errors.New("the copy holds no regular file")
		}
		if err != nil {
			return err
		}
		if hdr.Typeflag == tar.TypeReg {
			d.begin(hdr.Size)
			if _, err := io.Copy(d.w, tr); err != nil {
				return err
			}
			_, err = io.Copy(io.Discard, r)
			return err
		}
	}
}

// finish completes the download after its command returned err.
func (d *webDownload) finish(err error) {
	if d.pipe != nil {
		d.pipe.CloseWithError(err)
		d.piped.Wait()
		if err == nil {
			err = d.pipeErr
		}
	}
	switch {
	case err == nil && !d.started && d.length() == 0:
		d.begin(0)
		return
	case err == nil && !d.started:
		err = errors.New("nothing was sent")
	case err == nil:
		return
	}
	if d.started {
		// Breaking the connection marks the download as failed.
		panic(http.ErrAbortHandler)
	}
	http.Error(d.w, err.Error(), http.StatusBadGateway)
}

func (s *web) download(w http.ResponseWriter, r *http.Request, name string, args []string) {
	s.runDownload(r, &webDownload{w: w, name: name}, args)
}

func (s *web) runDownload(r *http.Request, d *webDownload, args []string) {
	c := callerOf(r)
	if err := s.allowed(c, args); err != nil {
		http.Error(d.w, err.Error(), http.StatusForbidden)
		return
	}
	slog.Info("web", "client", c.who, "args", strings.Join(args, " "))
	d.finish(s.run(args, c.who, d))
}

func withNode(args []string, node string) []string {
	if node != "" {
		args = append(args, "--node", node)
	}
	return args
}

func (s *web) exportVolume(w http.ResponseWriter, r *http.Request) {
	stack, key := r.PathValue("stack"), r.PathValue("key")
	args := withNode([]string{"stack", stack, "volume", key, "export"}, r.URL.Query().Get("node"))
	if r.URL.Query().Get("live") != "" {
		args = append(args, "--live")
	}
	s.download(w, r, stack+"-"+key+".tar", args)
}

// postedFile streams a file from a request's body to a job. It gives no more
// once the body ended or failed, so the job may outlive the request.
type postedFile struct {
	r   io.Reader
	mu  sync.Mutex
	err error
	// ended is closed when err is set.
	ended chan struct{}
}

func (p *postedFile) Read(b []byte) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.err != nil {
		return 0, p.err
	}
	n, err := p.r.Read(b)
	if err != nil {
		p.err = err
		close(p.ended)
	}
	return n, err
}

// importVolume starts a job replacing a volume's data with the posted tar,
// which is streamed as it may be larger than this host's temporary space.
func (s *web) importVolume(w http.ResponseWriter, r *http.Request) {
	stack, key := r.PathValue("stack"), r.PathValue("key")
	fields, file, err := uploadForm(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	args := withNode([]string{"stack", stack, "volume", key, "import"}, fields["node"])
	if n := fields["strip"]; n != "" {
		if _, err := strconv.ParseUint(n, 10, 8); err != nil {
			http.Error(w, "strip components must be a number up to 255", http.StatusBadRequest)
			return
		}
		args = append(args, "--strip-components", n)
	}
	if fields["without_peer"] != "" {
		args = append(args, withoutPeerFlag)
	}
	s.startUpload(w, r, "import "+path.Base(file.FileName()), stack+"/"+key, args, file)
}

// uploadForm reads a form up to its file, which the caller streams.
func uploadForm(r *http.Request) (map[string]string, *multipart.Part, error) {
	mr, err := r.MultipartReader()
	if err != nil {
		return nil, nil, err
	}
	fields := map[string]string{}
	for {
		part, err := mr.NextPart()
		if err != nil {
			return nil, nil, errors.New("no file was uploaded")
		}
		if part.FormName() == "file" {
			if part.FileName() == "" {
				return nil, nil, errors.New("choose a file to upload")
			}
			return fields, part, nil
		}
		v, _ := io.ReadAll(io.LimitReader(part, 4096))
		fields[part.FormName()] = strings.TrimSpace(string(v))
	}
}

// startUpload starts a job running args with file as its upload, and shows
// the job once the file was read.
func (s *web) startUpload(w http.ResponseWriter, r *http.Request, label, subject string, args []string, file io.Reader) {
	c := callerOf(r)
	if err := s.allowed(c, args); err != nil {
		http.Error(w, err.Error(), http.StatusForbidden)
		return
	}
	up := &postedFile{r: file, ended: make(chan struct{})}
	done := make(chan struct{})
	j := s.startWith(c, label, subject, args, up, func(j *webJob) error {
		defer close(done)
		return s.run(args, c.who, j)
	})
	select {
	case <-up.ended:
	case <-done:
		// A browser shows the redirect only once its upload was read.
		io.Copy(io.Discard, up)
	}
	showJob(w, r, j)
}

func (s *web) copyOut(w http.ResponseWriter, r *http.Request) {
	stack, svc, p := r.PathValue("stack"), r.PathValue("service"), r.URL.Query().Get("path")
	if !path.IsAbs(p) {
		http.Error(w, "the container path must be absolute", http.StatusBadRequest)
		return
	}
	name := path.Base(p)
	if name == "/" {
		name = svc
	}
	args := withNode([]string{"stack", stack, "cp"}, r.URL.Query().Get("node"))
	s.download(w, r, name+".tar", append(args, svc+":"+p, "-"))
}

func (s *web) copyIn(w http.ResponseWriter, r *http.Request) {
	c := callerOf(r)
	stack, svc := r.PathValue("stack"), r.PathValue("service")
	mr, err := r.MultipartReader()
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	var node, dst, name, owner, mode string
	var file *os.File
	defer func() {
		if file != nil {
			file.Close()
			os.Remove(file.Name())
		}
	}()
	for file == nil {
		part, err := mr.NextPart()
		if err != nil {
			http.Error(w, "no file was uploaded", http.StatusBadRequest)
			return
		}
		switch part.FormName() {
		case "node", "path", "owner", "mode":
			v, _ := io.ReadAll(io.LimitReader(part, 4096))
			*map[string]*string{"node": &node, "path": &dst, "owner": &owner, "mode": &mode}[part.FormName()] = strings.TrimSpace(string(v))
		case "file":
			name = path.Base(part.FileName())
			if name == "." || name == "/" || name == ".." {
				http.Error(w, "choose a file to upload", http.StatusBadRequest)
				return
			}
			if file, err = os.CreateTemp("", "drover-upload-"); err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			if _, err := io.Copy(file, part); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
		}
		part.Close()
	}
	if !path.IsAbs(dst) {
		http.Error(w, "the container path must be absolute", http.StatusBadRequest)
		return
	}
	hdr, err := uploadHeader(name, owner, mode)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	info, _ := json.Marshal(archive.CopyInfo{Path: "/" + name, Exists: true})
	args := withNode([]string{"stack", stack, "cp"}, node)
	if owner != "" {
		args = append(args, "--archive")
	}
	args = append(args, sourceFlag, base64.StdEncoding.EncodeToString(info), "-", svc+":"+dst)
	if err := s.allowed(c, args); err != nil {
		http.Error(w, err.Error(), http.StatusForbidden)
		return
	}
	size, err := file.Seek(0, io.SeekCurrent)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	f := file
	file = nil
	hdr.Size = size
	up := tarOne(f, hdr)
	j := s.startWith(c, "upload "+name, stack+"/"+svc+":"+dst, args, up, func(j *webJob) error {
		defer os.Remove(f.Name())
		defer f.Close()
		defer up.Close()
		return s.run(args, c.who, j)
	})
	showJob(w, r, j)
}

// uploadHeader is the tar header of an uploaded file: mode is octal, 0644
// when empty, and owner is UID[:GID], the GID defaulting to the UID.
func uploadHeader(name, owner, mode string) (*tar.Header, error) {
	h := &tar.Header{Typeflag: tar.TypeReg, Name: name, Mode: 0o644, ModTime: time.Now()}
	if mode != "" {
		m, err := strconv.ParseUint(mode, 8, 32)
		if err != nil || m > 0o7777 {
			return nil, fmt.Errorf("mode %q must be octal, such as 0644", mode)
		}
		h.Mode = int64(m)
	}
	if owner != "" {
		u, g, hasGroup := strings.Cut(owner, ":")
		uid, err := strconv.ParseUint(u, 10, 31)
		gid := uid
		if err == nil && hasGroup {
			gid, err = strconv.ParseUint(g, 10, 31)
		}
		if err != nil {
			return nil, fmt.Errorf("owner %q must be UID or UID:GID, as numbers", owner)
		}
		h.Uid, h.Gid = int(uid), int(gid)
	}
	return h, nil
}

// tarOne streams a tar holding f's first hdr.Size bytes under hdr.
func tarOne(f *os.File, hdr *tar.Header) *io.PipeReader {
	pr, pw := io.Pipe()
	go func() {
		tw := tar.NewWriter(pw)
		err := tw.WriteHeader(hdr)
		if err == nil {
			_, err = io.Copy(tw, io.NewSectionReader(f, 0, hdr.Size))
		}
		if err == nil {
			err = tw.Close()
		}
		pw.CloseWithError(err)
	}()
	return pr
}

func (s *web) downloadVolumeFile(w http.ResponseWriter, r *http.Request) {
	node, volume := r.PathValue("node"), r.PathValue("volume")
	p := volumeFilePath(r.URL.Query().Get("path"))
	s.download(w, r, volume, []string{"node", node, "volume", volume, "download", p})
}

// mediaTypes are the files browsers show, by extension. The browser decides
// whether it has the codecs.
var mediaTypes = map[string]string{
	".apng": "image/apng", ".avif": "image/avif", ".bmp": "image/bmp", ".gif": "image/gif", ".ico": "image/x-icon",
	".jpeg": "image/jpeg", ".jpg": "image/jpeg", ".png": "image/png", ".svg": svgType, ".webp": "image/webp",
	".m4v": "video/mp4", ".mkv": "video/x-matroska", ".mov": "video/quicktime", ".mp4": "video/mp4", ".ogv": "video/ogg", ".webm": "video/webm",
	".aac": "audio/aac", ".flac": "audio/flac", ".m4a": "audio/mp4", ".mp3": "audio/mpeg", ".oga": "audio/ogg", ".ogg": "audio/ogg", ".opus": "audio/ogg", ".wav": "audio/wav",
}

const svgType = "image/svg+xml"

func mediaType(name string) string { return mediaTypes[strings.ToLower(path.Ext(name))] }

// viewVolumeFile sends an image, video or audio file for the browser to show.
func (s *web) viewVolumeFile(w http.ResponseWriter, r *http.Request) {
	node, volume := r.PathValue("node"), r.PathValue("volume")
	p := volumeFilePath(r.URL.Query().Get("path"))
	d := &webDownload{w: w, name: volume, inline: mediaType(p)}
	if d.inline == "" {
		http.Error(w, "not an image, video or audio file", http.StatusUnsupportedMediaType)
		return
	}
	// Responses have no validator for If-Range to match.
	if r.Header.Get("If-Range") == "" {
		d.part = parseRange(r.Header.Get("Range"))
	}
	s.runDownload(r, d, []string{"node", node, "volume", volume, "download", p})
}

// parseRange returns the range of a Range header, or nil to send the whole
// file, as is allowed for a header that is invalid or has several ranges.
func parseRange(h string) *byteRange {
	spec, ok := strings.CutPrefix(h, "bytes=")
	first, last, dash := strings.Cut(strings.TrimSpace(spec), "-")
	if !ok || !dash {
		return nil
	}
	num := func(s string) (int64, bool) {
		n, err := strconv.ParseUint(s, 10, 62)
		return int64(n), err == nil
	}
	if first == "" {
		if n, ok := num(last); ok && n > 0 {
			return &byteRange{Offset: -n}
		}
		return nil
	}
	from, ok := num(first)
	if !ok {
		return nil
	}
	if last == "" {
		return &byteRange{Offset: from}
	}
	to, ok := num(last)
	if !ok || to < from {
		return nil
	}
	return &byteRange{Offset: from, Length: to - from + 1}
}

func (s *web) uploadVolumeFile(w http.ResponseWriter, r *http.Request) {
	node, volume := r.PathValue("node"), r.PathValue("volume")
	fields, file, err := uploadForm(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	p := path.Join(volumeFilePath(fields["path"]), path.Base(file.FileName()))
	args := []string{"node", node, "volume", volume, "upload", p}
	for _, f := range []string{"owner", "mode"} {
		if v := fields[f]; v != "" {
			args = append(args, "--"+f, v)
		}
	}
	if fields["replace"] != "" {
		args = append(args, "--replace")
	}
	if fields["without_peer"] != "" {
		args = append(args, withoutPeerFlag)
	}
	s.startUpload(w, r, "upload "+path.Base(p), volume+" on "+node, args, file)
}
