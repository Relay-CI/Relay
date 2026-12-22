package main

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// Linux exposes per-process user and system time in clock ticks. Sample all
// Station PIDs in a single window, independent of the number of lanes.
func stationClockTicks() int64 {
	data, err := os.ReadFile("/proc/self/auxv")
	if err != nil {
		return 0
	}
	n := strconv.IntSize / 8
	word := func(b []byte) uint64 {
		if n == 4 {
			return uint64(binary.NativeEndian.Uint32(b))
		}
		return binary.NativeEndian.Uint64(b)
	}
	for len(data) >= 2*n {
		if word(data) == 17 {
			return int64(word(data[n:]))
		} // AT_CLKTCK
		data = data[2*n:]
	}
	return 0
}

type stationSample struct {
	start      string
	ticks, rss int64
	at         time.Time
}

func parseStationSample(line string) (stationSample, bool) {
	end := strings.LastIndexByte(line, ')')
	if end < 0 {
		return stationSample{}, false
	}
	fields := strings.Fields(line[end+1:]) // starts with field 3 (state)
	if len(fields) < 22 || fields[0] == "Z" {
		return stationSample{}, false
	}
	user, e1 := strconv.ParseInt(fields[11], 10, 64)
	system, e2 := strconv.ParseInt(fields[12], 10, 64)
	pages, e3 := strconv.ParseInt(fields[21], 10, 64)
	if e1 != nil || e2 != nil || e3 != nil || pages < 0 {
		return stationSample{}, false
	}
	return stationSample{fields[19], user + system, pages * int64(os.Getpagesize()), time.Now()}, true
}

func collectStationStats(names []string) map[string]dockerStatsRow {
	out := map[string]dockerStatsRow{}
	if runtime.GOOS != "linux" || len(names) == 0 {
		return out
	}
	hz := stationClockTicks()
	if hz <= 0 {
		return out
	}
	read := func(pid int) (stationSample, bool) {
		b, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat"))
		if err != nil {
			return stationSample{}, false
		}
		return parseStationSample(string(b))
	}
	type observation struct {
		pid    int
		sample stationSample
	}
	first := map[string]observation{}
	for _, name := range names {
		rec, err := latestStationContainerByApp(name)
		if err != nil || rec == nil || rec.PID <= 0 {
			continue
		}
		if sample, ok := read(rec.PID); ok {
			first[name] = observation{rec.PID, sample}
		}
	}
	if len(first) == 0 {
		return out
	}
	time.Sleep(200 * time.Millisecond)
	for name, obs := range first {
		next, ok := read(obs.pid)
		prev := obs.sample
		if !ok || prev.start != next.start || next.ticks < prev.ticks {
			continue
		}
		out[name] = dockerStatsRow{CPUPercent: 100 * float64(next.ticks-prev.ticks) / float64(hz) / next.at.Sub(prev.at).Seconds(), MemUsage: next.rss}
	}
	return out
}

type stationOverview struct {
	Online     bool    `json:"online"`
	Version    string  `json:"version,omitempty"`
	RSS        int64   `json:"rss_bytes"`
	Supervised int     `json:"supervised"`
	Uptime     float64 `json:"uptime_seconds"`
	Warning    string  `json:"storage_warning,omitempty"` // data still in a temporary directory
}

type stationDetail struct {
	Restarts int     `json:"restarts"`
	CPUs     float64 `json:"cpus"`
	Pids     int64   `json:"pids"`
	OOM      int64   `json:"oom_kills"`
	Peak     int64   `json:"peak_bytes"`
}

type stationObservation struct {
	daemon  *stationOverview
	rows    map[string]dockerStatsRow
	details map[string]*stationDetail
}

func observeStation(enabled bool, names []string) stationObservation {
	var result stationObservation
	if !enabled {
		return result
	}
	result.daemon = &stationOverview{}
	if a := stationMonitorClient(); a != nil {
		if first, err := a.Stats(); err == nil && first.Daemon.PID > 0 {
			start := time.Now()
			d := first.Daemon
			result.daemon = &stationOverview{Online: true, Version: d.Version, RSS: d.RSSBytes, Supervised: d.Supervised, Uptime: d.Uptime}
			if warning := a.storageWarning.Load(); warning != nil {
				result.daemon.Warning = *warning
			}
			if len(names) == 0 {
				return result
			}
			time.Sleep(200 * time.Millisecond)
			if next, err := a.Stats(); err == nil && next.Daemon.PID == d.PID {
				result.rows, result.details = stationCgroupDelta(first, next, time.Since(start))
				return result
			}
		}
	}
	result.rows = collectStationStats(names)
	return result
}

// Join on the immutable container ID and PID. Do not combine CPU counters
// across restarts or report an arbitrary instance for ambiguous slot names.
func stationCgroupDelta(first, next *agentStatsResp, elapsed time.Duration) (map[string]dockerStatsRow, map[string]*stationDetail) {
	rows := map[string]dockerStatsRow{}
	details := map[string]*stationDetail{}
	if elapsed <= 0 {
		return rows, details
	}
	old := map[string]int{}
	counts := map[string]int{}
	for i, c := range first.Containers {
		if c.Running && c.Cgroup != nil {
			old[c.ID] = i
		}
	}
	for _, c := range next.Containers {
		if c.Running {
			counts[c.App]++
		}
	}
	for _, c := range next.Containers {
		i, ok := old[c.ID]
		g := c.Cgroup
		if !ok || !c.Running || g == nil || counts[c.App] != 1 {
			continue
		}
		p := first.Containers[i]
		delta := g.CPUUsageUSec - p.Cgroup.CPUUsageUSec
		if p.PID != c.PID || c.Restarts != p.Restarts || p.App != c.App || delta < 0 {
			continue
		}
		r := dockerStatsRow{CPUPercent: float64(delta) / 1e4 / elapsed.Seconds(), MemUsage: g.MemoryCurrent, MemLimit: g.MemoryMax}
		if r.MemLimit > 0 {
			r.MemPercent = 100 * float64(r.MemUsage) / float64(r.MemLimit)
		}
		rows[c.App] = r
		details[c.App] = &stationDetail{Restarts: c.Restarts, CPUs: c.Limits.CPUs, Pids: g.PidsCurrent, OOM: g.OOMKills, Peak: g.MemoryPeak}
	}
	return rows, details
}
