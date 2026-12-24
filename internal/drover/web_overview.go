package drover

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// summaryAge is how long the overview's slow figures are shown before they
// are gathered again, as sampling a node's containers takes several seconds.
const summaryAge = time.Minute

const lowDiskPercent = 90

// clusterSummary holds the overview's slow figures; a nil report could not be read.
type clusterSummary struct {
	at        time.Time
	volumes   *volumesReport
	backups   *backupsReport
	unmanaged *unmanagedReport
	// usage is by lower-case node name, and nil until it is first gathered.
	usage map[string]nodeUsage
}

// summarise sets d's summary, reusing prev's while it is recent. The figures
// that are quick to gather are passed to partial before the nodes are sampled.
func (s *web) summarise(c webCaller, d, prev *webData, partial func(*webData)) {
	if prev != nil && prev.summary != nil && time.Since(prev.summary.at) < summaryAge {
		d.summary = prev.summary
		return
	}
	sum := &clusterSummary{at: time.Now()}
	if prev != nil && prev.summary != nil {
		sum.usage = prev.summary.usage
	}
	fetch := func(args ...string) *webData {
		out := &webData{}
		if s.allowed(c, args) != nil {
			return nil
		}
		var col collector
		if s.run(args, s.name, &col) != nil {
			return nil
		}
		out.apply(col, true)
		return out
	}
	var wg sync.WaitGroup
	wg.Go(func() {
		if r := fetch("volumes"); r != nil {
			sum.volumes = &r.volumes
		}
	})
	wg.Go(func() {
		if r := fetch("backups"); r != nil {
			sum.backups = &r.backups
		}
	})
	wg.Go(func() {
		if r := fetch("unmanaged"); r != nil {
			sum.unmanaged = r.unmanaged
		}
	})
	wg.Wait()
	d.summary, d.updated = sum, time.Now()
	partial(d)

	usage := map[string]nodeUsage{}
	var mu sync.Mutex
	for _, n := range d.cluster.Nodes {
		wg.Go(func() {
			r := fetch("node", n.Name, "status")
			if r == nil {
				return
			}
			mu.Lock()
			defer mu.Unlock()
			for _, u := range r.nodeStatus.Usage {
				usage[strings.ToLower(u.Node)] = u
			}
		})
	}
	wg.Wait()
	full := *sum
	full.usage = usage
	d.summary = &full
}

type webTile struct {
	Label, Value, Note, Href, Tone string
}

type webNodeSummary struct {
	Name, Href, Tone, State, Build string
	Stacks                         int
	CPU, Memory                    string
	// Disk is the free space, or "" when it is not known, as DiskNote says.
	Disk, DiskNote string
	DiskUsed       int
	DiskLow        bool
}

type webSummary struct {
	Tiles []webTile
	Nodes []webNodeSummary
}

func summaryOf(d *webData) *webSummary {
	if d.err != nil {
		return nil
	}
	o := overviewOf(d)
	tile := func(label, href string, ok, total int, state string) webTile {
		t := webTile{Label: label, Href: href, Value: strconv.Itoa(total), Note: "All " + state}
		if ok < total {
			t.Note, t.Tone = fmt.Sprintf("%d not %s", total-ok, state), toneWarn
		}
		if total == 0 {
			t.Note = "None"
		}
		return t
	}
	w := &webSummary{Tiles: []webTile{
		tile("Stacks", "/stacks", o.StacksOK, o.Stacks, "running normally"),
		tile("Nodes", "/cluster", o.NodesUp, o.Nodes, "up"),
	}}
	volumes := webTile{Label: "Volumes", Href: "/volumes", Value: "…", Note: "Loading…"}
	backups := webTile{Label: "Latest backup", Href: "/backups", Value: "…", Note: "Loading…"}
	unmanaged := webTile{Label: "Unmanaged containers", Href: "/unmanaged", Value: "…", Note: "Loading…"}
	if sum := d.summary; sum != nil {
		for _, t := range []*webTile{&volumes, &backups, &unmanaged} {
			t.Value, t.Note = "—", "Not available"
		}
		if r := sum.volumes; r != nil {
			unused := 0
			for _, v := range r.Volumes {
				if v.State == volumeLeftover || v.State == volumeOrphan {
					unused++
				}
			}
			volumes.Value, volumes.Note = strconv.Itoa(len(r.Volumes)), "None left over"
			if unused > 0 {
				volumes.Note = fmt.Sprintf("%d left over or orphaned", unused)
			}
		}
		if r := sum.backups; r != nil {
			backups.Value, backups.Note = "None", "No snapshots"
			if len(r.Snapshots) > 0 {
				latest := slices.MaxFunc(r.Snapshots, func(a, b backupRow) int { return a.Time.Compare(b.Time) })
				backups.Value = latest.Time.Local().Format("2 Jan 15:04")
				backups.Note = fmt.Sprintf("%d snapshots", len(r.Snapshots))
			}
		}
		if r := sum.unmanaged; r != nil {
			unmanaged.Value, unmanaged.Note = strconv.Itoa(len(r.Containers)), "Outside any stack"
		}
	}
	w.Tiles = append(w.Tiles, volumes, backups, unmanaged)

	for _, n := range o.NodeRows {
		row := webNodeSummary{Name: n.Name, Href: n.Href, Tone: n.Tone, Build: n.Build, State: capitalize(n.problem()), CPU: "…", Memory: "…", DiskNote: "Loading…"}
		if row.State == "" {
			row.State = "Online"
		}
		for _, st := range d.status.Stacks {
			if slices.ContainsFunc(st.Nodes, func(r nodeRef) bool { return strings.EqualFold(r.Name, n.Name) }) {
				row.Stacks++
			}
		}
		if sum := d.summary; sum != nil {
			if sum.usage != nil {
				row.CPU, row.Memory = "—", "—"
				if u, ok := sum.usage[strings.ToLower(n.Name)]; ok && u.Error == "" {
					t := u.Total()
					row.CPU, row.Memory = t.CPUText(), t.MemoryText()
				}
			}
			row.DiskNote = "—"
			if sum.volumes != nil {
				for _, u := range sum.volumes.Disk {
					if strings.EqualFold(u.Node, n.Name) && u.Error == "" && u.FilesystemKnown && u.FilesystemBytes > 0 {
						row.Disk = u.Available() + " free of " + u.Capacity()
						row.DiskUsed = int(100 * (u.FilesystemBytes - u.AvailableBytes) / u.FilesystemBytes)
						row.DiskLow = row.DiskUsed >= lowDiskPercent
					}
				}
			}
		}
		w.Nodes = append(w.Nodes, row)
	}
	return w
}
