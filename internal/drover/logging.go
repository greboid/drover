package drover

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"strings"
	"sync"

	slogjournal "github.com/systemd/slog-journal"
)

// setupLogging installs the default slog logger: the native journal under
// systemd, otherwise text on stderr.
func setupLogging() {
	if os.Getenv("JOURNAL_STREAM") != "" {
		if h, err := slogjournal.NewHandler(&slogjournal.Options{ReplaceAttr: journalKey}); err == nil {
			slog.SetDefault(slog.New(newJournalHandler(h)))
			return
		}
	}
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, nil)))
}

// journalKey upper-cases keys; the journal drops keys outside [A-Z0-9_].
func journalKey(_ []string, a slog.Attr) slog.Attr {
	a.Key = strings.Map(func(r rune) rune {
		switch {
		case r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_':
			return r
		case r >= 'a' && r <= 'z':
			return r - 'a' + 'A'
		}
		return '_'
	}, a.Key)
	return a
}

// journalHandler appends the attributes to MESSAGE, which is all journalctl
// shows by default, and still sends them as fields.
type journalHandler struct {
	mu    *sync.Mutex
	buf   *bytes.Buffer
	text  slog.Handler
	inner slog.Handler
}

func newJournalHandler(inner slog.Handler) *journalHandler {
	buf := &bytes.Buffer{}
	return &journalHandler{
		mu:  &sync.Mutex{},
		buf: buf,
		text: slog.NewTextHandler(buf, &slog.HandlerOptions{
			ReplaceAttr: func(groups []string, a slog.Attr) slog.Attr {
				if len(groups) == 0 && (a.Key == slog.TimeKey || a.Key == slog.LevelKey || a.Key == slog.MessageKey) {
					return slog.Attr{}
				}
				return a
			},
		}),
		inner: inner,
	}
}

func (h *journalHandler) Enabled(ctx context.Context, l slog.Level) bool {
	return h.inner.Enabled(ctx, l)
}

func (h *journalHandler) Handle(ctx context.Context, r slog.Record) error {
	h.mu.Lock()
	h.buf.Reset()
	err := h.text.Handle(ctx, r)
	attrs := strings.TrimSpace(h.buf.String())
	h.mu.Unlock()
	if err != nil {
		return err
	}
	if attrs == "" {
		return h.inner.Handle(ctx, r)
	}
	m := slog.NewRecord(r.Time, r.Level, r.Message+": "+attrs, r.PC)
	r.Attrs(func(a slog.Attr) bool {
		m.AddAttrs(a)
		return true
	})
	return h.inner.Handle(ctx, m)
}

func (h *journalHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	c := *h
	c.text = h.text.WithAttrs(attrs)
	c.inner = h.inner.WithAttrs(attrs)
	return &c
}

func (h *journalHandler) WithGroup(name string) slog.Handler {
	c := *h
	c.text = h.text.WithGroup(name)
	c.inner = h.inner.WithGroup(name)
	return &c
}
