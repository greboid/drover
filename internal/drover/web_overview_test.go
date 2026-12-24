package drover

import (
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestWebOverviewSummary(t *testing.T) {
	s, ran := testWeb(t, grantWhoIs("*"), nil)
	events := liveEvents(t, s.handler(), "/", 2)
	// The first update has what is quick to gather, the second the nodes' usage.
	for _, want := range []string{"3 snapshots", "1 left over or orphaned", "Outside any stack"} {
		if !strings.Contains(events[0], want) {
			t.Errorf("first update lacks %q:\n%s", want, events[0])
		}
	}
	if strings.Contains(events[0], "12.5%") || !strings.Contains(events[1], "12.5%") || strings.Contains(events[1], "Loading…") {
		t.Errorf("usage is not in the second update alone:\n%s", events[1])
	}

	c, prev := webCaller{w: grantWhoIs("*")}, &webData{summary: &clusterSummary{at: time.Now()}}
	d := &webData{}
	*ran = nil
	s.summarise(c, d, prev, func(*webData) { t.Error("recent figures were sent again") })
	if d.summary != prev.summary || len(*ran) != 0 {
		t.Errorf("recent figures were gathered again: %v", *ran)
	}
	prev.summary.at = time.Now().Add(-summaryAge)
	s.summarise(c, d, prev, func(*webData) {})
	if d.summary == prev.summary || !slices.ContainsFunc(*ran, func(a []string) bool { return a[0] == "volumes" }) {
		t.Error("old figures were not gathered again")
	}
}

func TestWebOverviewUnavailable(t *testing.T) {
	s, _ := testWeb(t, grantWhoIs("*"), nil)
	run := s.run
	s.run = func(args []string, client string, w io.Writer) error {
		if args[0] == "backups" {
			return errors.New("no repository")
		}
		return run(args, client, w)
	}
	if last := liveEvents(t, s.handler(), "/", 2)[1]; !strings.Contains(last, "Not available") {
		t.Errorf("failed backups are not shown:\n%s", last)
	}
	s, _ = testWeb(t, grantWhoIs(), nil)
	if w := get(s.handler(), "/"); w.Code != http.StatusOK || strings.Contains(w.Body.String(), "Nothing needs attention") {
		t.Errorf("denied overview: %d\n%s", w.Code, w.Body.String())
	}
}

func TestOverviewDisk(t *testing.T) {
	d := &webData{cluster: clusterReport{Coordinators: []nodeRef{{Name: "a"}, {Name: "b"}}, Nodes: []nodeInfo{{Name: "a"}, {Name: "b"}}},
		summary: &clusterSummary{volumes: &volumesReport{Disk: []diskUsage{
			{Node: "a", FilesystemKnown: true, FilesystemBytes: 1000, AvailableBytes: 50}, {Node: "b", Error: "offline"}}}}}
	got := summaryOf(d).Nodes
	if len(got) != 2 || got[0].DiskUsed != 95 || !got[0].DiskLow || got[1].Disk != "" {
		t.Errorf("got %+v", got)
	}
}
