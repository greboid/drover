package drover

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/docker/cli/cli/command"
	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/client"
)

const execOutputLimit = 1 << 20

type execParams struct {
	Project, Service, User, WorkingDir string
	Cmd                                []string
}

// opContainerExec runs a command in the first running container of a service
// and returns its exit code and the end of its output.
func opContainerExec(n nodeCtx, p execParams) (jobResult, error) {
	switch {
	case !ident.MatchString(p.Project):
		return jobResult{}, fmt.Errorf("invalid project %q", p.Project)
	case !serviceName.MatchString(p.Service):
		return jobResult{}, fmt.Errorf("invalid service %q", p.Service)
	case len(p.Cmd) == 0:
		return jobResult{}, errors.New("no command")
	}
	return withDocker(n, "exec", func(ctx context.Context, d *command.DockerCli) (jobResult, error) {
		id, err := serviceContainer(ctx, d, p.Project, p.Service, true)
		if err != nil {
			return jobResult{}, err
		}
		created, err := d.Client().ExecCreate(ctx, id, client.ExecCreateOptions{
			User:         p.User,
			WorkingDir:   p.WorkingDir,
			Cmd:          p.Cmd,
			AttachStdout: true,
			AttachStderr: true,
		})
		if err != nil {
			return jobResult{}, err
		}
		att, err := d.Client().ExecAttach(ctx, created.ID, client.ExecAttachOptions{})
		if err != nil {
			return jobResult{}, err
		}
		defer att.Close()
		out := &tailBuffer{limit: execOutputLimit}
		if _, err = stdcopy.StdCopy(out, out, att.Reader); err != nil && !errors.Is(err, io.EOF) {
			return jobResult{}, err
		}
		inspect, err := d.Client().ExecInspect(ctx, created.ID, client.ExecInspectOptions{})
		if err != nil {
			return jobResult{}, err
		}
		return jobResult{ExitCode: inspect.ExitCode, Output: out.String()}, nil
	})
}

func firstName(names []string) string {
	if len(names) == 0 {
		return ""
	}
	return names[0]
}

func execCommand(c cliCommand, db database, w io.Writer) error {
	opts, cmd, found := cutArgs(c.args, "--")
	if !found || len(cmd) == 0 {
		return errors.New(usage)
	}
	flags := newFlags("exec")
	node := flags.String("node", "", "each and global stacks: only run on this node")
	user := flags.String("user", "", "user to run the command as")
	workdir := flags.String("workdir", "", "working directory of the command")
	pos, err := parseArgs(flags, opts)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return errors.New(usage)
	}
	service := pos[0]
	s, p, err := stackProject(db, c.target)
	if err != nil {
		return err
	}
	if _, ok := p.Services[service]; !ok {
		return fmt.Errorf("%s has no service %q", c.target, service)
	}
	hosts, err := stackHosts(c.target, s, *node)
	if err != nil {
		return err
	}
	var errs []error
	for _, h := range hosts {
		if len(hosts) > 1 {
			step(w, c.target, "exec in "+service+" on ", nodeSpan(h))
		}
		r, err := call[jobResult](h, "container.exec", execParams{Project: p.Name, Service: service, User: *user, WorkingDir: *workdir, Cmd: cmd})
		if err != nil {
			errs = append(errs, err)
			continue
		}
		writeOutput(w, r.Output)
		if r.ExitCode != 0 {
			errs = append(errs, fmt.Errorf("%s on %s exited with code %d", service, h, r.ExitCode))
		}
	}
	return errors.Join(errs...)
}

func cutArgs(args []string, sep string) (before, after []string, found bool) {
	i := slices.Index(args, sep)
	if i < 0 {
		return args, nil, false
	}
	return args[:i], args[i+1:], true
}

func stackProject(db database, name string) (Stack, Project, error) {
	s, ok := db[name]
	if !ok {
		return s, Project{}, fmt.Errorf("unregistered stack %q", name)
	}
	p, err := s.project()
	return s, p, err
}

// stackHost returns the only node s runs on, or node when it is set.
func stackHost(name string, s Stack, node string) (string, error) {
	hosts, err := stackHosts(name, s, node)
	if err != nil {
		return "", err
	}
	if len(hosts) > 1 {
		return "", fmt.Errorf("%s runs on %s; choose one with --node", name, strings.Join(hosts, ", "))
	}
	return hosts[0], nil
}

// stackHosts lists the nodes s runs on, or only node when it is set.
func stackHosts(name string, s Stack, node string) ([]string, error) {
	if s.Move != nil {
		return nil, errMovePending
	}
	if s.Rename != nil {
		return nil, errRenamePending
	}
	hosts := slices.DeleteFunc(s.targets(), func(h string) bool { return node != "" && !strings.EqualFold(h, node) })
	if len(hosts) == 0 {
		if node != "" {
			return nil, fmt.Errorf("%s does not run on %s", name, node)
		}
		return nil, fmt.Errorf("%s has no node to run on", name)
	}
	return hosts, nil
}

func writeOutput(w io.Writer, out string) {
	io.WriteString(w, out)
	if out != "" && !strings.HasSuffix(out, "\n") {
		io.WriteString(w, "\n")
	}
}
