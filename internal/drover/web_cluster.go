package drover

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"g5d.dev/runcage/sops"

	"g5d.dev/drover/internal"
)

type webFile struct {
	name string
	data []byte
	// once drops the file after its first download.
	once bool
}

func (j *webJob) setFile(f webFile) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.file = f
}

func (s *web) jobFile(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.Atoi(r.PathValue("id"))
	j := s.job(id, callerOf(r).login)
	if j == nil {
		http.NotFound(w, r)
		return
	}
	j.mu.Lock()
	f := j.file
	if f.once {
		j.file = webFile{}
	}
	j.mu.Unlock()
	if f.name == "" {
		http.Error(w, "the file is no longer available", http.StatusGone)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": f.name}))
	w.Header().Set("Cache-Control", "no-store")
	w.Write(f.data)
}

type webCred struct {
	Name   string
	Hidden bool
}

type webCluster struct {
	Creds []webCred
	Nodes []string
}

func clusterOf(d *webData) *webCluster {
	c := &webCluster{}
	for _, n := range credNames {
		c.Creds = append(c.Creds, webCred{Name: n.name, Hidden: n.hidden})
	}
	for _, n := range nodesOf(d.cluster) {
		c.Nodes = append(c.Nodes, n.Name)
	}
	return c
}

// webCreds seals credentials as cluster creds does, reading the current
// values with this host's key; config loads the configuration in dir.
func webCreds(config func() (internal.Config, error), dir string) func(map[string]string) ([]byte, error) {
	return func(values map[string]string) ([]byte, error) {
		cfg, err := config()
		if err != nil {
			return nil, err
		}
		i := 0
		return promptCreds(cfg, dir, func(string, bool) (string, error) {
			v := values[credNames[i].name]
			i++
			return v, nil
		})
	}
}

// withoutPeer appends --without-peer when the form asks to run without unreachable members.
func withoutPeer(r *http.Request, args []string) []string {
	if r.PostFormValue("without_peer") != "" {
		args = append(args, withoutPeerFlag)
	}
	return args
}

// setCreds starts a job storing the posted credentials; blank ones keep their values.
func (s *web) setCreds(w http.ResponseWriter, r *http.Request) {
	c := callerOf(r)
	values := map[string]string{}
	for _, n := range credNames {
		if v := strings.TrimSpace(r.PostFormValue(n.name)); v != "" {
			values[n.name] = v
		}
	}
	shown := withoutPeer(r, []string{"cluster", "creds"})
	s.startForm(w, r, "set credentials", "cluster", shown, func(j *webJob) error {
		if s.creds == nil {
			return errors.New("this web UI cannot read the stored credentials")
		}
		raw, err := s.creds(values)
		if err != nil {
			return err
		}
		return s.run(withoutPeer(r, []string{"cluster", "creds", credsInstall, base64.StdEncoding.EncodeToString(raw)}), c.who, j)
	})
}

// newBackupKey starts a job generating a backup identity, offered once for
// download, and recording its public key.
func (s *web) newBackupKey(w http.ResponseWriter, r *http.Request) {
	c := callerOf(r)
	shown := withoutPeer(r, []string{"cluster", "backup-key"})
	s.startForm(w, r, "new backup key", "cluster", shown, func(j *webJob) error {
		now := time.Now()
		recipient, identity, err := newBackupIdentity(now)
		if err != nil {
			return err
		}
		j.setFile(webFile{name: "drover-backup-" + now.Format("20060102-150405") + ".txt", data: identity, once: true})
		err = s.run(withoutPeer(r, []string{"cluster", "backup-key", backupInstall, recipient}), c.who, j)
		if err != nil {
			return fmt.Errorf("%w; the backup key offered for download may not be in use, so generate another once this is fixed", err)
		}
		return nil
	})
}

// encryptDocument starts a job encrypting an uploaded plaintext secrets
// document to the chosen nodes and the backup key, as cluster encrypt does.
func (s *web) encryptDocument(w http.ResponseWriter, r *http.Request) {
	c := callerOf(r)
	if err := r.ParseMultipartForm(int64(sops.MaxDocumentSize) + 1<<16); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	nodes := slices.DeleteFunc(slices.Clone(r.PostForm["nodes"]), func(n string) bool { return strings.TrimSpace(n) == "" })
	if len(nodes) == 0 {
		http.Error(w, "choose the nodes to encrypt to", http.StatusBadRequest)
		return
	}
	f, h, err := r.FormFile("file")
	if err != nil {
		http.Error(w, "choose a document to encrypt", http.StatusBadRequest)
		return
	}
	defer f.Close()
	plain, err := io.ReadAll(io.LimitReader(f, int64(sops.MaxDocumentSize)+1))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if len(plain) > sops.MaxDocumentSize {
		http.Error(w, "the document is too large", http.StatusBadRequest)
		return
	}
	name := path.Base(h.Filename)
	if ext := path.Ext(name); ext != "" {
		name = strings.TrimSuffix(name, ext) + ".sops" + ext
	} else {
		name += ".sops.yaml"
	}
	nodeList := strings.Join(nodes, ",")
	args := withoutPeer(r, []string{"cluster", "encrypt", "--nodes", nodeList})
	query := withoutPeer(r, append([]string{recipientsCommand}, nodes...))
	if err := s.allowed(c, query); err != nil {
		http.Error(w, err.Error(), http.StatusForbidden)
		return
	}
	j := s.startWith(c, "encrypt "+path.Base(h.Filename), "cluster", args, nil, func(j *webJob) error {
		var doc bytes.Buffer
		err := encrypt([]string{"--nodes", nodeList}, slices.Contains(args, withoutPeerFlag), bytes.NewReader(plain), &doc, j, func(q []string, w io.Writer) error {
			return s.run(q, c.who, w)
		})
		if err != nil {
			return err
		}
		j.setFile(webFile{name: name, data: doc.Bytes()})
		say(j, "encrypted to the keys of ", strings.Join(nodes, ", "))
		return nil
	})
	showJob(w, r, j)
}
