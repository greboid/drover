package drover

import (
	"io"
	"net/http"
	"slices"
	"strings"

	"github.com/google/shlex"
)

func (s *web) execService(w http.ResponseWriter, r *http.Request) {
	stack, svc := r.PathValue("stack"), r.PathValue("service")
	cmd, err := shlex.Split(r.PostFormValue("command"))
	if err != nil || len(cmd) == 0 {
		http.Error(w, "enter a command to run", http.StatusBadRequest)
		return
	}
	args := withNode([]string{"stack", stack, "exec", svc}, r.PostFormValue("node"))
	if u := strings.TrimSpace(r.PostFormValue("user")); u != "" {
		args = append(args, "--user", u)
	}
	if d := strings.TrimSpace(r.PostFormValue("workdir")); d != "" {
		args = append(args, "--workdir", d)
	}
	args = append(append(args, "--"), cmd...)
	s.startForm(w, r, "exec "+cmd[0], stack+"/"+svc, args, nil)
}

// encryptSecret starts a job setting a key in a stack's secrets file. The
// value is encrypted here, as the CLI does, so only ciphertext is sent on.
func (s *web) encryptSecret(w http.ResponseWriter, r *http.Request) {
	c := callerOf(r)
	stack, key, value := r.PathValue("stack"), strings.TrimSpace(r.PostFormValue("key")), r.PostFormValue("value")
	if !secretName.MatchString(key) {
		http.Error(w, "the key must match "+secretName.String(), http.StatusBadRequest)
		return
	}
	if value == "" {
		http.Error(w, "enter a value", http.StatusBadRequest)
		return
	}
	var rest []string
	if sec := strings.TrimSpace(r.PostFormValue("secret")); sec != "" {
		rest = append(rest, "--secret", sec)
	}
	rest = append(rest, key)
	args := withoutPeer(r, append([]string{"stack", stack, "encrypt"}, rest...))
	s.startForm(w, r, "encrypt "+key, stack, args, func(out *webJob) error {
		return stackEncrypt(stack, rest, slices.Contains(args, withoutPeerFlag), func(string) (string, error) { return value, nil }, out, out, func(args []string, w io.Writer) error {
			return s.run(args, c.who, w)
		})
	})
}

// startForm checks args against the caller's grants and starts a job running
// run, or args when run is nil, then shows the job.
func (s *web) startForm(w http.ResponseWriter, r *http.Request, label, subject string, args []string, run func(*webJob) error) {
	c := callerOf(r)
	if err := s.allowed(c, args); err != nil {
		http.Error(w, err.Error(), http.StatusForbidden)
		return
	}
	if run == nil {
		run = func(j *webJob) error { return s.run(args, c.who, j) }
	}
	j := s.startWith(c, label, subject, args, nil, run)
	showJob(w, r, j)
}
