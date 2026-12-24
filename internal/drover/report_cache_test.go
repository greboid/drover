package drover

import (
	"errors"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestReportKey(t *testing.T) {
	for _, tc := range []struct {
		args   []string
		client string
		want   string
	}{
		{[]string{"status"}, "a", "status"},
		{[]string{"status", withoutPeerFlag}, "a", "status"},
		{[]string{"stack", "web"}, "a", "stack\x00web"},
		{[]string{"cluster", "status"}, "A", "cluster\x00status\x00client=a"},
		{[]string{"node", "list"}, "b", "node\x00list\x00client=b"},
		{[]string{"stack", "web", "apply"}, "a", ""},
	} {
		if got := reportKey(tc.args, tc.client); got != tc.want {
			t.Errorf("%v %s: got %q, want %q", tc.args, tc.client, got, tc.want)
		}
	}
}

func TestReportCacheShares(t *testing.T) {
	var c reportCache
	var calls atomic.Int32
	release := make(chan struct{})
	fetch := func(w io.Writer) error {
		calls.Add(1)
		<-release
		say(w, "report")
		return nil
	}
	var wg sync.WaitGroup
	outs := make([]collector, 5)
	for i := range outs {
		wg.Go(func() {
			if err := c.serve("k", &outs[i], fetch); err != nil {
				t.Error(err)
			}
		})
	}
	time.Sleep(20 * time.Millisecond)
	close(release)
	wg.Wait()
	if calls.Load() != 1 {
		t.Errorf("fetched %d times", calls.Load())
	}
	for i, out := range outs {
		if len(out) != 1 || out[0].Kind != msgLine {
			t.Errorf("caller %d got %v", i, out)
		}
	}
	var out collector
	c.serve("k", &out, fetch)
	if calls.Load() != 1 || len(out) != 1 {
		t.Errorf("recent copy not served: %d fetches, %v", calls.Load(), out)
	}
	c.invalidate()
	c.serve("k", &out, fetch)
	if calls.Load() != 2 {
		t.Errorf("invalidate kept the copy: %d fetches", calls.Load())
	}
	c.mu.Lock()
	c.entries["k"].at = time.Now().Add(-2 * reportTTL)
	c.mu.Unlock()
	c.serve("k", &out, fetch)
	if calls.Load() != 3 {
		t.Errorf("expired copy served: %d fetches", calls.Load())
	}
}

func TestReportCacheDropsStaleAndFailed(t *testing.T) {
	var c reportCache
	calls := 0
	fail := func(io.Writer) error { calls++; return errors.New("boom") }
	if err := c.serve("k", io.Discard, fail); err == nil {
		t.Error("error not returned")
	}
	c.serve("k", io.Discard, fail)
	if calls != 2 {
		t.Errorf("failure was cached: %d fetches", calls)
	}
	ok := func(io.Writer) error { calls++; c.invalidate(); return nil }
	c.serve("j", io.Discard, ok)
	c.serve("j", io.Discard, func(io.Writer) error { calls++; return nil })
	if calls != 4 {
		t.Errorf("fetch overtaken by invalidate was cached: %d fetches", calls)
	}
}
