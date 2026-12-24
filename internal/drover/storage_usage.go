package drover

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/docker/cli/cli/command"
	"github.com/docker/go-units"
	"github.com/moby/moby/client"
)

type diskCategory struct {
	Name               string
	Bytes, Reclaimable int64
}

func diskSizeText(n int64) string {
	if n < 0 {
		return "—"
	}
	return units.BytesSize(float64(n))
}
func (c diskCategory) Size() string            { return diskSizeText(c.Bytes) }
func (c diskCategory) ReclaimableSize() string { return diskSizeText(c.Reclaimable) }

type diskImage struct {
	Name  string
	Bytes int64
}

func (i diskImage) Size() string { return diskSizeText(i.Bytes) }

type diskUsage struct {
	Node, Error                     string
	Sampled                         time.Time
	Categories                      []diskCategory
	VolumeSizes                     map[string]int64
	Images                          []diskImage
	FilesystemBytes, AvailableBytes int64
	FilesystemKnown                 bool
}

func (d diskUsage) Capacity() string  { return diskSizeText(d.FilesystemBytes) }
func (d diskUsage) Available() string { return diskSizeText(d.AvailableBytes) }
func (d diskUsage) LargestVolumes() []diskImage {
	rows := make([]diskImage, 0, len(d.VolumeSizes))
	for name, size := range d.VolumeSizes {
		rows = append(rows, diskImage{Name: name, Bytes: size})
	}
	slices.SortFunc(rows, func(a, b diskImage) int {
		return cmp.Or(cmp.Compare(b.Bytes, a.Bytes), strings.Compare(a.Name, b.Name))
	})
	return rows[:min(len(rows), 10)]
}
func (d diskUsage) When() string { return d.Sampled.Format(time.DateTime) }

// Docker's disk usage endpoint walks the volumes. Share a recent result
// between dashboards on the node to keep this work off the frequent status path.
var diskUsageCache = struct {
	sync.Mutex
	entries map[string]diskUsage
}{entries: map[string]diskUsage{}}

func opDiskUsage(n nodeCtx, _ none) (diskUsage, error) {
	diskUsageCache.Lock()
	defer diskUsageCache.Unlock()
	key := n.dockerHost()
	if d, ok := diskUsageCache.entries[key]; ok && time.Since(d.Sampled) < time.Minute {
		return d, nil
	}
	d, err := withDocker(n, "system df", func(ctx context.Context, c *command.DockerCli) (diskUsage, error) {
		ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
		defer cancel()
		du, err := c.Client().DiskUsage(ctx, client.DiskUsageOptions{Containers: true, Images: true, Volumes: true, BuildCache: true, Verbose: true})
		if err != nil {
			return diskUsage{}, err
		}
		d := diskUsage{Sampled: time.Now(), VolumeSizes: map[string]int64{}, Categories: []diskCategory{
			{"Images", du.Images.TotalSize, du.Images.Reclaimable},
			{"Containers", du.Containers.TotalSize, du.Containers.Reclaimable},
			{"Volumes", du.Volumes.TotalSize, du.Volumes.Reclaimable},
			{"Build cache", du.BuildCache.TotalSize, du.BuildCache.Reclaimable},
		}}
		for _, v := range du.Volumes.Items {
			if v.UsageData != nil && v.UsageData.Size >= 0 {
				d.VolumeSizes[v.Name] = v.UsageData.Size
			}
		}
		for _, i := range du.Images.Items {
			name := strings.Join(i.RepoTags, ", ")
			if name == "" || name == "<none>:<none>" {
				name = shortID(strings.TrimPrefix(i.ID, "sha256:"))
			}
			d.Images = append(d.Images, diskImage{Name: name, Bytes: i.Size})
		}
		slices.SortFunc(d.Images, func(a, b diskImage) int {
			return cmp.Or(cmp.Compare(b.Bytes, a.Bytes), strings.Compare(a.Name, b.Name))
		})
		if len(d.Images) > 10 {
			d.Images = d.Images[:10]
		}
		if info, err := c.Client().Info(ctx, client.InfoOptions{}); err == nil && info.Info.DockerRootDir != "" {
			var st syscall.Statfs_t
			if syscall.Statfs(info.Info.DockerRootDir, &st) == nil {
				d.FilesystemKnown = true
				d.FilesystemBytes = int64(st.Blocks) * st.Frsize
				d.AvailableBytes = int64(st.Bavail) * st.Frsize
			}
		}
		return d, nil
	})
	if err == nil {
		diskUsageCache.entries[key] = d
	}
	return d, err
}

func gatherDiskUsage(nodes []string, health func(string) string) []diskUsage {
	data, errs := gatherNodes(nodes, health, func(node string) (diskUsage, error) { return call[diskUsage](node, "storage.usage", nil) })
	var out []diskUsage
	for _, n := range nodes {
		d := data[n]
		d.Node = n
		d.Error = errs[n]
		out = append(out, d)
	}
	return out
}

func renderDiskUsage(b *strings.Builder, rows []diskUsage) {
	for _, d := range rows {
		if d.Error != "" {
			fmt.Fprintf(b, "%s storage: %s\n", d.Node, d.Error)
			continue
		}
		if d.FilesystemKnown {
			fmt.Fprintf(b, "%s Docker filesystem: %s available of %s\n", d.Node, d.Available(), d.Capacity())
		}
		var t table
		t.header("NODE", "TYPE", "SIZE", "RECLAIMABLE")
		for _, c := range d.Categories {
			t.row(d.Node, c.Name, c.Size(), c.ReclaimableSize())
		}
		t.write(b)
		if len(d.Images) > 0 {
			var images table
			images.header("NODE", "LARGEST IMAGES (SHARED LAYERS INCLUDED)", "SIZE")
			for _, i := range d.Images {
				images.row(d.Node, i.Name, i.Size())
			}
			images.write(b)
		}
	}
}
