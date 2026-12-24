package drover

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"g5d.dev/drover/internal"
)

// maxNotifyLength keeps a message within one IRC line.
const maxNotifyLength = 400

// notifier posts background failures to a webhook. Each source is reported
// when its error first appears or changes, and once when it clears.
type notifier struct {
	url, channel, node string
	creds              func() (map[string]string, error)
	client             *http.Client
	queue              chan string

	mu   sync.Mutex
	last map[string]string
}

// newNotifier returns nil when no webhook is configured; a nil notifier ignores reports.
func newNotifier(cfg internal.Config, dir, node string) *notifier {
	if cfg.Notify.URL == "" {
		return nil
	}
	return &notifier{
		url:     cfg.Notify.URL,
		channel: cfg.Notify.Channel,
		node:    node,
		creds: func() (map[string]string, error) {
			return credentials(cfg, dir, "NOTIFY_KEY", "NOTIFY_SECRET")
		},
		client: &http.Client{Timeout: 10 * time.Second},
		queue:  make(chan string, 32),
		last:   map[string]string{},
	}
}

func (n *notifier) report(source string, err error) {
	if n == nil {
		return
	}
	var text string
	if err != nil {
		text = strings.Join(strings.Fields(err.Error()), " ")
	}
	n.mu.Lock()
	if n.last[source] == text {
		n.mu.Unlock()
		return
	}
	n.last[source] = text
	n.mu.Unlock()
	msg := fmt.Sprintf("drover %s: %s failed: %s", n.node, source, text)
	if text == "" {
		msg = fmt.Sprintf("drover %s: %s recovered", n.node, source)
	}
	n.enqueue(msg)
}

// event posts a one-off message that has no recovery.
func (n *notifier) event(text string) {
	if n == nil {
		return
	}
	n.enqueue(fmt.Sprintf("drover %s: %s", n.node, strings.Join(strings.Fields(text), " ")))
}

func (n *notifier) enqueue(msg string) {
	if r := []rune(msg); len(r) > maxNotifyLength {
		msg = string(r[:maxNotifyLength-1]) + "…"
	}
	select {
	case n.queue <- msg:
	default:
		slog.Warn("notify: queue full, dropped", "msg", msg)
	}
}

func (n *notifier) run(ctx context.Context) {
	if n == nil {
		return
	}
	for {
		select {
		case <-ctx.Done():
			return
		case msg := <-n.queue:
			if err := n.send(ctx, msg); err != nil && ctx.Err() == nil {
				slog.Error("notify", "err", err)
			}
		}
	}
}

func (n *notifier) send(ctx context.Context, msg string) error {
	creds, err := n.creds()
	if err != nil {
		return err
	}
	body, err := json.Marshal(struct {
		Message string `json:"message"`
		Channel string `json:"channel,omitempty"`
	}{msg, n.channel})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, n.url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if key := creds["NOTIFY_KEY"]; key != "" {
		req.Header.Set("X-API-Key", key)
	}
	if secret := creds["NOTIFY_SECRET"]; secret != "" {
		mac := hmac.New(sha256.New, []byte(secret))
		mac.Write(body)
		req.Header.Set("X-Drover-Signature", "sha256="+hex.EncodeToString(mac.Sum(nil)))
	}
	resp, err := n.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 200))
		return fmt.Errorf("%s: %s", resp.Status, strings.TrimSpace(string(b)))
	}
	return nil
}
