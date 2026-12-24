package drover

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/docker/cli/cli/command"
	"github.com/docker/go-units"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
)

type resourceUsage struct {
	CPU                                                float64
	Memory, MemoryLimit, Received, Sent, Read, Written uint64
}

func (u *resourceUsage) add(v resourceUsage) {
	u.CPU += v.CPU
	u.Memory += v.Memory
	u.MemoryLimit += v.MemoryLimit
	u.Received += v.Received
	u.Sent += v.Sent
	u.Read += v.Read
	u.Written += v.Written
}
func (u resourceUsage) CPUText() string    { return fmt.Sprintf("%.1f%%", u.CPU) }
func (u resourceUsage) MemoryText() string { return units.BytesSize(float64(u.Memory)) }
func (u resourceUsage) LimitText() string  { return units.BytesSize(float64(u.MemoryLimit)) }
func (u resourceUsage) Network() uint64    { return u.Received + u.Sent }
func (u resourceUsage) IO() uint64         { return u.Read + u.Written }
func (u resourceUsage) NetworkText() string {
	return units.BytesSize(float64(u.Received)) + " / " + units.BytesSize(float64(u.Sent))
}
func (u resourceUsage) IOText() string {
	return units.BytesSize(float64(u.Read)) + " / " + units.BytesSize(float64(u.Written))
}

type containerUsage struct {
	Project, Service, Name, ID, Error string
	resourceUsage
}
type stackUsage struct {
	Name                    string
	Containers, Unavailable int
	resourceUsage
}
type nodeUsage struct {
	Node, Error string
	Containers  []containerUsage
}

func (n nodeUsage) Totals() []stackUsage {
	byStack := map[string]*stackUsage{}
	for _, c := range n.Containers {
		name := c.Project
		if name == "" {
			name = "(unmanaged)"
		}
		if byStack[name] == nil {
			byStack[name] = &stackUsage{Name: name}
		}
		s := byStack[name]
		s.Containers++
		if c.Error != "" {
			s.Unavailable++
			continue
		}
		s.add(c.resourceUsage)
	}
	var out []stackUsage
	for _, k := range slices.Sorted(maps.Keys(byStack)) {
		out = append(out, *byStack[k])
	}
	return out
}
func (n nodeUsage) Total() stackUsage {
	total := stackUsage{Name: "Total"}
	for _, s := range n.Totals() {
		total.Containers += s.Containers
		total.Unavailable += s.Unavailable
		total.add(s.resourceUsage)
	}
	return total
}

func usageOf(s container.StatsResponse) resourceUsage {
	m := s.MemoryStats
	cache, ok := m.Stats["total_inactive_file"]
	if !ok {
		cache = m.Stats["inactive_file"]
	}
	u := resourceUsage{Memory: m.Usage, MemoryLimit: m.Limit}
	if cache <= u.Memory {
		u.Memory -= cache
	}
	cpu, previous := s.CPUStats, s.PreCPUStats
	if cpu.CPUUsage.TotalUsage >= previous.CPUUsage.TotalUsage && cpu.SystemUsage > previous.SystemUsage && previous.SystemUsage > 0 {
		cpus := cpu.OnlineCPUs
		if cpus == 0 {
			cpus = uint32(len(cpu.CPUUsage.PercpuUsage))
		}
		u.CPU = float64(cpu.CPUUsage.TotalUsage-previous.CPUUsage.TotalUsage) / float64(cpu.SystemUsage-previous.SystemUsage) * float64(cpus) * 100
	}
	for _, net := range s.Networks {
		u.Received += net.RxBytes
		u.Sent += net.TxBytes
	}
	for _, io := range s.BlkioStats.IoServiceBytesRecursive {
		switch strings.ToLower(io.Op) {
		case "read":
			u.Read += io.Value
		case "write":
			u.Written += io.Value
		}
	}
	return u
}

func opResourceUsage(n nodeCtx, p nameParams) ([]containerUsage, error) {
	return withDocker(n, "stats", func(ctx context.Context, d *command.DockerCli) ([]containerUsage, error) {
		ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		filters := make(client.Filters).Add("status", "running")
		if p.Name != "" {
			filters = filters.Add("label", "com.docker.compose.project="+p.Name)
		}
		cs, err := d.Client().ContainerList(ctx, client.ContainerListOptions{Filters: filters})
		if err != nil {
			return nil, err
		}
		rows := make([]containerUsage, len(cs.Items))
		var wg sync.WaitGroup
		slots := make(chan struct{}, 12)
		for i, c := range cs.Items {
			wg.Go(func() {
				r := containerUsage{Project: c.Labels["com.docker.compose.project"], Service: c.Labels["com.docker.compose.service"], Name: strings.TrimPrefix(firstName(c.Names), "/"), ID: shortID(c.ID)}
				defer func() { rows[i] = r }()
				slots <- struct{}{}
				defer func() { <-slots }()
				stats, err := d.Client().ContainerStats(ctx, c.ID, client.ContainerStatsOptions{IncludePreviousSample: true})
				if err != nil {
					r.Error = err.Error()
					return
				}
				defer stats.Body.Close()
				var sample container.StatsResponse
				if err = json.NewDecoder(stats.Body).Decode(&sample); err != nil {
					r.Error = err.Error()
					return
				}
				r.resourceUsage = usageOf(sample)
			})
		}
		wg.Wait()
		slices.SortFunc(rows, func(a, b containerUsage) int { return strings.Compare(a.Name, b.Name) })
		return rows, nil
	})
}

var resourceStatuses = func(node, project string) ([]containerUsage, error) {
	return call[[]containerUsage](node, "resource.usage", nameParams{project})
}

func gatherResourceUsage(nodes []string, project string, health func(string) string) []nodeUsage {
	rows, errs := gatherNodes(nodes, health, func(node string) ([]containerUsage, error) {
		return resourceStatuses(node, project)
	})
	var out []nodeUsage
	for _, node := range nodes {
		out = append(out, nodeUsage{Node: node, Containers: rows[node], Error: errs[node]})
	}
	return out
}

func resourceSummary(u stackUsage) string {
	if u.Containers == 0 {
		return "no running containers"
	}
	if u.Unavailable == u.Containers {
		return "unavailable"
	}
	text := u.CPUText() + " CPU, " + u.MemoryText() + " memory, " + u.NetworkText() + " network RX/TX, " + u.IOText() + " block read/write"
	if u.Unavailable > 0 {
		text += fmt.Sprintf(" (%d of %d unavailable)", u.Unavailable, u.Containers)
	}
	return text
}

func renderUsage(b *strings.Builder, rows []nodeUsage) {
	for _, n := range rows {
		if n.Error != "" {
			fmt.Fprintf(b, "%s resources: %s\n", n.Node, n.Error)
			continue
		}
		fmt.Fprintf(b, "%s resources: %s\n", n.Node, resourceSummary(n.Total()))
		if len(n.Containers) == 0 {
			continue
		}
		if len(n.Totals()) > 1 {
			for _, s := range n.Totals() {
				fmt.Fprintf(b, "  %s: %s\n", s.Name, resourceSummary(s))
			}
		}
		var t table
		t.header("CONTAINER", "CPU", "MEMORY", "NET RX/TX", "BLOCK R/W")
		for _, c := range n.Containers {
			if c.Error != "" {
				t.row(c.Name, "—", "—", "—", c.Error)
				continue
			}
			t.row(c.Name, c.CPUText(), c.MemoryText()+" / "+c.LimitText(), c.NetworkText(), c.IOText())
		}
		t.write(b)
	}
}
