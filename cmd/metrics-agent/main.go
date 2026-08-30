// Command metrics-agent is a tiny, dependency-light HTTP server that
// reports a box's own CPU/RAM/disk usage — deployed standalone to both
// ENTRY and EXIT (neither runs the main oxy binary in EXIT's case, and
// even on ENTRY this is kept separate so metrics collection has no
// dependency on the main app's own lifecycle/restarts). Polled by the
// admin package's monitoring goroutine every 60s (see admin/monitor.go).
package main

import (
	"crypto/subtle"
	"encoding/json"
	"flag"
	"log"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

type metrics struct {
	CPUPercent  float64 `json:"cpu_percent"`
	RAMPercent  float64 `json:"ram_percent"`
	DiskPercent float64 `json:"disk_percent"`
}

func main() {
	addr := flag.String("addr", ":9100", "listen address")
	token := flag.String("token", os.Getenv("METRICS_TOKEN"), "bearer token required on every request (defaults to $METRICS_TOKEN)")
	flag.Parse()

	if *token == "" {
		log.Fatal("metrics-agent: -token (or $METRICS_TOKEN) is required — refusing to run an unauthenticated metrics endpoint")
	}

	http.HandleFunc("/metrics", func(w http.ResponseWriter, r *http.Request) {
		handleMetrics(w, r, *token)
	})

	log.Printf("metrics-agent listening on %s", *addr)
	log.Fatal(http.ListenAndServe(*addr, nil))
}

func handleMetrics(w http.ResponseWriter, r *http.Request, token string) {
	got := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	if subtle.ConstantTimeCompare([]byte(got), []byte(token)) != 1 {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}

	cpu, err := cpuPercent()
	if err != nil {
		log.Printf("metrics-agent: read cpu: %v", err)
	}
	ram, err := ramPercent()
	if err != nil {
		log.Printf("metrics-agent: read ram: %v", err)
	}
	disk, err := diskPercent("/")
	if err != nil {
		log.Printf("metrics-agent: read disk: %v", err)
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(metrics{
		CPUPercent:  cpu,
		RAMPercent:  ram,
		DiskPercent: disk,
	})
}

// cpuPercent reads /proc/stat twice, 200ms apart, and returns the
// utilization over that window — a single read only gives cumulative
// counters since boot, not an instantaneous load, so this needs two
// samples. 200ms is a small, one-time cost per poll (this endpoint is hit
// once every 60s, not in any hot path).
func cpuPercent() (float64, error) {
	idle1, total1, err := readCPUStat()
	if err != nil {
		return 0, err
	}
	time.Sleep(200 * time.Millisecond)
	idle2, total2, err := readCPUStat()
	if err != nil {
		return 0, err
	}

	deltaIdle := float64(idle2 - idle1)
	deltaTotal := float64(total2 - total1)
	if deltaTotal <= 0 {
		return 0, nil
	}
	return (deltaTotal - deltaIdle) / deltaTotal * 100, nil
}

func readCPUStat() (idle, total uint64, err error) {
	data, err := os.ReadFile("/proc/stat")
	if err != nil {
		return 0, 0, err
	}
	// First line: "cpu  user nice system idle iowait irq softirq steal guest guest_nice"
	line, _, _ := strings.Cut(string(data), "\n")
	fields := strings.Fields(line)
	if len(fields) < 5 || fields[0] != "cpu" {
		return 0, 0, nil
	}
	values := make([]uint64, 0, len(fields)-1)
	for _, f := range fields[1:] {
		v, err := strconv.ParseUint(f, 10, 64)
		if err != nil {
			return 0, 0, err
		}
		values = append(values, v)
		total += v
	}
	idle = values[3] // "idle" field
	if len(values) > 4 {
		idle += values[4] // + "iowait"
	}
	return idle, total, nil
}

// ramPercent reads /proc/meminfo and returns used-memory percentage based
// on MemAvailable (accounts for reclaimable cache, unlike MemFree, which
// would over-report usage on a healthy box with lots of page cache).
func ramPercent() (float64, error) {
	data, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return 0, err
	}

	var total, available uint64
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		v, err := strconv.ParseUint(fields[1], 10, 64)
		if err != nil {
			continue
		}
		switch strings.TrimSuffix(fields[0], ":") {
		case "MemTotal":
			total = v
		case "MemAvailable":
			available = v
		}
	}
	if total == 0 {
		return 0, nil
	}
	return float64(total-available) / float64(total) * 100, nil
}

// diskPercent returns used-space percentage for the filesystem containing
// path, via statfs — golang.org/x/sys/unix rather than the standard
// library's syscall package, since Statfs_t's field names/types differ
// across GOOS (this needs to build cleanly on the dev machine too, not
// just the Linux boxes it actually runs on).
func diskPercent(path string) (float64, error) {
	var stat unix.Statfs_t
	if err := unix.Statfs(path, &stat); err != nil {
		return 0, err
	}
	total := stat.Blocks * uint64(stat.Bsize)
	free := stat.Bavail * uint64(stat.Bsize)
	if total == 0 {
		return 0, nil
	}
	return float64(total-free) / float64(total) * 100, nil
}
