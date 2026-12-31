package drover

import (
	"context"
	"encoding/base64"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"codeberg.org/miekg/dns"
	"codeberg.org/miekg/dns/dnsutil"
	"github.com/varlink/go/varlink"
)

// hookSocket is where systemd-resolved finds the hook. Docker's embedded DNS
// forwards from the host to resolved's stub, so every container on the node
// resolves drover names, however it was created.
var hookSocket = "/run/systemd/resolve.hook/drover"

const hookRetry = 30 * time.Second

// resolveHook implements systemd-resolved's io.systemd.Resolve.Hook.
type resolveHook struct{ r *resolver }

func (resolveHook) VarlinkGetName() string { return "io.systemd.Resolve.Hook" }

func (resolveHook) VarlinkGetDescription() string {
	return `interface io.systemd.Resolve.Hook
type ResourceKey(class: ?int, type: int, name: string)
type Question(key: ResourceKey)
type Answer(raw: string)
method QueryFilter() -> (filterDomains: ?[]string, filterLabelsMin: ?int, filterLabelsMax: ?int)
method ResolveRecord(question: []Question) -> (rcode: ?int, answer: ?[]Answer)
`
}

type hookQuestion struct {
	Key struct {
		Type uint16 `json:"type"`
		Name string `json:"name"`
	} `json:"key"`
}

type hookAnswer struct {
	Raw string `json:"raw"`
}

type hookReply struct {
	Rcode  *int         `json:"rcode,omitempty"`
	Answer []hookAnswer `json:"answer,omitempty"`
}

func (h resolveHook) VarlinkDispatch(ctx context.Context, c varlink.Call, method string) error {
	switch method {
	case "QueryFilter":
		filter := map[string]any{"filterDomains": []string{strings.TrimSuffix(dnsSuffix, ".")}}
		if !c.WantsMore() {
			return c.Reply(ctx, filter)
		}
		c.Continues = true
		if err := c.Reply(ctx, filter); err != nil {
			return err
		}
		// resolved keeps the filter while the call is open; wait for it to hang up.
		_, err := c.Conn.Read(ctx, make([]byte, 1))
		if err == nil {
			err = errors.New("unexpected message during QueryFilter")
		}
		return err
	case "ResolveRecord":
		var p struct {
			Question []hookQuestion `json:"question"`
		}
		if err := c.GetParameters(&p); err != nil {
			return c.ReplyInvalidParameter(ctx, "question")
		}
		return c.Reply(ctx, h.resolve(p.Question))
	}
	return c.ReplyMethodNotFound(ctx, method)
}

func (h resolveHook) resolve(questions []hookQuestion) hookReply {
	rcode := func(c int) hookReply { return hookReply{Rcode: &c} }
	var reply hookReply
	answered := false
	for _, q := range questions {
		name := strings.ToLower(dnsutil.Fqdn(q.Key.Name))
		if name != dnsSuffix && !strings.HasSuffix(name, "."+dnsSuffix) {
			continue
		}
		answered = true
		addrs, err := h.r.lookup(name)
		switch {
		case errors.Is(err, errNoName):
			return rcode(dns.RcodeNameError)
		case err != nil:
			slog.Error("resolver", "name", name, "err", err)
			return rcode(dns.RcodeServerFailure)
		}
		if q.Key.Type != dns.TypeA && q.Key.Type != dns.TypeANY {
			continue
		}
		for _, a := range addrs {
			// Only whole messages can be packed; the record is all that follows the header.
			m := dns.Msg{Answer: []dns.RR{addressRecord(dnsutil.Fqdn(q.Key.Name), a)}}
			if err := m.Pack(); err != nil {
				slog.Error("resolver", "name", name, "err", err)
				return rcode(dns.RcodeServerFailure)
			}
			reply.Answer = append(reply.Answer, hookAnswer{base64.StdEncoding.EncodeToString(m.Data[dns.MsgPrefixSize+dns.MsgHeaderSize:])})
		}
	}
	if !answered {
		return hookReply{}
	}
	reply.Rcode = new(dns.RcodeSuccess)
	return reply
}

// serveHook serves the hook until ctx ends, retrying while it cannot listen.
func (r *resolver) serveHook(ctx context.Context) {
	for {
		err := r.listenHook(ctx)
		if ctx.Err() != nil {
			return
		}
		slog.Error("resolve hook", "err", err)
		select {
		case <-ctx.Done():
			return
		case <-time.After(hookRetry):
		}
	}
}

func (r *resolver) listenHook(ctx context.Context) error {
	s, err := varlink.NewService("drover", "drover", "", "")
	if err != nil {
		return err
	}
	if err = s.RegisterInterface(resolveHook{r}); err != nil {
		return err
	}
	if err = os.MkdirAll(filepath.Dir(hookSocket), 0755); err != nil {
		return err
	}
	// resolved connects as its own user, and does not retry a socket that refuses
	// it, so the socket is moved into place once accessible.
	tmp, err := os.MkdirTemp(filepath.Dir(filepath.Dir(hookSocket)), ".drover-hook-")
	if err != nil {
		return err
	}
	sock := filepath.Join(tmp, "s")
	if err = s.Bind(ctx, "unix:"+sock); err == nil {
		err = os.Chmod(sock, 0666)
	}
	if err == nil {
		err = os.Rename(sock, hookSocket)
	}
	os.RemoveAll(tmp)
	if err != nil {
		s.Shutdown()
		return err
	}
	defer os.Remove(hookSocket)
	l, err := s.GetListener()
	if err != nil {
		return err
	}
	// Shutdown races with DoListen, which returns once the listener is closed.
	stop := context.AfterFunc(ctx, func() { l.Close() })
	defer stop()
	slog.Info("resolve hook listening", "socket", hookSocket)
	return s.DoListen(ctx, 0)
}
