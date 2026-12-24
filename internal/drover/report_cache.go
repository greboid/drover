package drover

import (
	"io"
	"strings"
	"sync"
	"time"
)

// reportTTL is how long a read-only command's output is served to later callers.
const reportTTL = 5 * time.Second

// reportCache shares the output of read-only commands between clients, so
// any number of dashboards and CLI calls cost one fetch per reportTTL.
// The zero value is ready to use.
type reportCache struct {
	mu      sync.Mutex
	entries map[string]*reportEntry
	// gen is bumped by invalidate so fetches begun before it are not stored.
	gen int
}

type reportEntry struct {
	// done is closed when msgs and err are set.
	done chan struct{}
	msgs collector
	err  error
	at   time.Time
}

// reportKey names the output args produce, or "" when it must not be cached.
// Discovery marks the client's own host, so those reports differ per client.
func reportKey(args []string, client string) string {
	if !isReadOnly(args) {
		return ""
	}
	args, _ = stripWithoutPeer(args)
	key := strings.Join(args, "\x00")
	if len(args) > 0 && (args[0] == "cluster" || len(args) > 1 && args[0] == "node" && args[1] == "list") {
		key += "\x00client=" + strings.ToLower(client)
	}
	return key
}

// serve writes the output of fetch for key to w, fetching it only when no
// recent or in-flight copy exists.
func (c *reportCache) serve(key string, w io.Writer, fetch func(io.Writer) error) error {
	c.mu.Lock()
	if c.entries == nil {
		c.entries = map[string]*reportEntry{}
	}
	e, ok := c.entries[key]
	if ok {
		select {
		case <-e.done:
			if time.Since(e.at) > reportTTL {
				ok = false
			}
		default:
		}
	}
	if !ok {
		e = &reportEntry{done: make(chan struct{})}
		c.entries[key] = e
		gen := c.gen
		c.mu.Unlock()
		e.err = fetch(&e.msgs)
		e.at = time.Now()
		close(e.done)
		c.mu.Lock()
		if e.err != nil || gen != c.gen {
			if c.entries[key] == e {
				delete(c.entries, key)
			}
		}
	}
	c.mu.Unlock()
	<-e.done
	for _, m := range e.msgs {
		emit(w, m)
	}
	return e.err
}

// invalidate drops every copy, for after an operation changed the state.
func (c *reportCache) invalidate() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.gen++
	clear(c.entries)
}
