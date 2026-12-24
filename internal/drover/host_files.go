package drover

import "fmt"

func fileHash(host, path string) (string, error) {
	r, err := call[fileHashResult](host, "file.hash", pathParams{path})
	if err != nil {
		return "", err
	}
	if r.Irregular {
		return "", fmt.Errorf("host file %s on %s is not a regular file", path, host)
	}
	return r.Hash, nil
}

// checkHostFile returns the source hash. A missing destination is copied by the move.
func checkHostFile(from, src, to, dst string, dryRun bool) (string, error) {
	want, err := fileHash(from, src)
	if err != nil {
		return "", err
	}
	if want == "" {
		return "", fmt.Errorf("expected host file %s on %s", src, from)
	}
	have, err := fileHash(to, dst)
	if err != nil {
		return "", err
	}
	switch {
	case have == "" && dryRun:
		stepf(output, to, "would copy host file %s from %s:%s", dst, from, src)
	case have != "" && have != want:
		return "", fmt.Errorf("host file %s on %s differs from %s on %s", dst, to, src, from)
	}
	return want, nil
}

func (remote) installHostFiles(s Stack, to string) error {
	if _, err := s.project(); err != nil {
		return err
	}
	_, files, err := s.hostBinds()
	if err != nil {
		return err
	}
	for _, path := range files {
		if err = copyHostFile(s.Owner, path, to, path); err != nil {
			return err
		}
	}
	return nil
}

// copyHostFile copies src on from to dst on to, keeping its mode and owner.
func copyHostFile(from, src, to, dst string) error {
	want, err := checkHostFile(from, src, to, dst, false)
	if err != nil {
		return err
	}
	f, err := call[fileContent](from, "file.read", pathParams{src})
	if err != nil {
		return err
	}
	if sha256Hex(f.Content) != want {
		return fmt.Errorf("host file %s on %s changed during copy", src, from)
	}
	return publish(to, f.Content, dst, want, true, "host file", f.Mode, f.Owner)
}

// publish installs content at path on host unless install is false, when
// it only checks an existing file. Without mode and owner the file inherits
// them from its directory.
func publish(host string, content []byte, path, hash string, install bool, label string, attrs ...string) error {
	p := publishParams{Path: path, Hash: hash, Label: label, Install: install, Content: content}
	if len(attrs) == 2 {
		p.Mode, p.Owner = attrs[0], attrs[1]
	}
	if _, err := call[none](host, "file.publish", p); err != nil {
		return fmt.Errorf("cannot publish %s %s: %w", label, path, err)
	}
	return nil
}
