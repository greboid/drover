package drover

import (
	"encoding/json"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
)

func TestResourceUsage(t *testing.T) {
	fakeDocker(t, func(w http.ResponseWriter, r *http.Request, path string) {
		switch path {
		case "/containers/json":
			if !strings.Contains(r.URL.Query().Get("filters"), "com.docker.compose.project=web") {
				t.Errorf("filters %v", r.URL.Query())
			}
			replyJSON(w, []map[string]any{{"Id": "1234567890123456", "Names": []string{"/web-app-1"}, "Labels": map[string]string{"com.docker.compose.project": "web", "com.docker.compose.service": "app"}}})
		case "/containers/1234567890123456/stats":
			if r.URL.Query().Get("stream") != "false" || r.URL.Query().Get("one-shot") != "" {
				t.Errorf("stats query %v", r.URL.Query())
			}
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(`{"cpu_stats":{"cpu_usage":{"total_usage":200},"system_cpu_usage":2000,"online_cpus":2},"precpu_stats":{"cpu_usage":{"total_usage":100},"system_cpu_usage":1000},"memory_stats":{"usage":1024,"limit":4096,"stats":{"inactive_file":256}},"networks":{"eth0":{"rx_bytes":15,"tx_bytes":20}},"blkio_stats":{"io_service_bytes_recursive":[{"op":"Read","value":30},{"op":"Write","value":40}]}}`))
		default:
			unexpected(w, r)
		}
	})
	rows, err := opResourceUsage(localCtx(), nameParams{"web"})
	if err != nil || len(rows) != 1 {
		t.Fatalf("rows %+v: %v", rows, err)
	}
	want := resourceUsage{CPU: 20, Memory: 768, MemoryLimit: 4096, Received: 15, Sent: 20, Read: 30, Written: 40}
	if got := rows[0]; got.resourceUsage != want || got.Project != "web" || got.Error != "" {
		t.Fatalf("usage %+v", got)
	}
	raw, err := json.Marshal(rows)
	if err != nil {
		t.Fatal(err)
	}
	var roundTrip []containerUsage
	if err = json.Unmarshal(raw, &roundTrip); err != nil || roundTrip[0].resourceUsage != want {
		t.Fatalf("round trip %s %+v %v", raw, roundTrip, err)
	}
	n := nodeUsage{Containers: append(rows, containerUsage{Project: "web", Error: "gone"})}
	if total := n.Total(); total.Unavailable != 1 || total.Containers != 2 || total.resourceUsage != want {
		t.Fatalf("total %+v", total)
	}
}

func TestStorageUsage(t *testing.T) {
	root := t.TempDir()
	var calls atomic.Int32
	fakeDocker(t, func(w http.ResponseWriter, r *http.Request, path string) {
		switch path {
		case "/system/df":
			calls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(`{"ImageUsage":{"TotalSize":10000,"Reclaimable":1000,"Items":[{"Id":"sha256:aaa","RepoTags":["small"],"Size":2000},{"Id":"sha256:bbb","RepoTags":["big"],"Size":8000}]},"VolumeUsage":{"TotalSize":5000,"Reclaimable":100,"Items":[{"Name":"web_data","UsageData":{"Size":5000,"RefCount":1}},{"Name":"empty","UsageData":{"Size":0,"RefCount":0}},{"Name":"unknown","UsageData":{"Size":-1,"RefCount":-1}}]}}`))
		case "/info":
			replyJSON(w, map[string]any{"DockerRootDir": root})
		default:
			unexpected(w, r)
		}
	})
	d, err := opDiskUsage(localCtx(), none{})
	if err != nil {
		t.Fatal(err)
	}
	if len(d.Images) != 2 || d.Images[0].Name != "big" || len(d.VolumeSizes) != 2 || d.VolumeSizes["web_data"] != 5000 || !d.FilesystemKnown {
		t.Fatalf("disk %+v", d)
	}
	if got := d.LargestVolumes(); len(got) != 2 || got[0].Name != "web_data" {
		t.Fatalf("largest %+v", got)
	}
	if _, err := opDiskUsage(localCtx(), none{}); err != nil || calls.Load() != 1 {
		t.Fatalf("cache calls %d: %v", calls.Load(), err)
	}
}
