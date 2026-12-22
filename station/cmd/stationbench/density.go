package main

// density scenario: start N containers with P concurrent requests, wait
// until every one answers HTTP, measure per-container memory as the kernel
// accounts it (cgroup memory.current, via each engine's stats API), then stop
// them all concurrently.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// memReporter is implemented by engines that can report the cgroup memory
// of the instance they started with the given index.
type memReporter interface {
	memoryBytes(ctx context.Context, i int) (int64, error)
	engineOverheadBytes(ctx context.Context) (int64, string)
}

func runDensity(rep *report, e engine, n, parallel int, timeout time.Duration, p *prober) {
	type inst struct {
		target  string
		stop    func() error
		startMS float64
		readyMS float64
		err     error
	}
	insts := make([]inst, n)
	sem := make(chan struct{}, parallel)
	var wg sync.WaitGroup
	if names := engineProcNames[e.name()]; len(names) > 0 {
		rep.Config[e.name()+"_baseline"] = procMemory(names)
	}
	t0 := time.Now()
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			ctx, cancel := context.WithTimeout(context.Background(), timeout)
			defer cancel()
			ts := time.Now()
			target, stop, err := e.start(ctx, densityIndex(i), map[string]float64{})
			insts[i].stop = stop
			if err != nil {
				insts[i].err = err
				return
			}
			insts[i].startMS = ms(time.Since(ts))
			insts[i].target = target
			if _, err := p.wait(ctx, target); err != nil {
				insts[i].err = fmt.Errorf("readiness: %w", err)
				return
			}
			insts[i].readyMS = ms(time.Since(ts))
		}(i)
	}
	wg.Wait()
	allReady := ms(time.Since(t0))

	var readyLat, startLat []float64
	fails := 0
	for _, in := range insts {
		if in.err != nil {
			fails++
			fmt.Fprintf(os.Stderr, "%s density: %v\n", e.name(), in.err)
			continue
		}
		readyLat = append(readyLat, in.readyMS)
		startLat = append(startLat, in.startMS)
	}

	// Let start-up allocations settle before reading memory.
	time.Sleep(2 * time.Second)
	var mem []float64
	if mr, ok := e.(memReporter); ok {
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		for i := 0; i < n; i++ {
			if insts[i].err != nil {
				continue
			}
			if b, err := mr.memoryBytes(ctx, densityIndex(i)); err == nil {
				mem = append(mem, float64(b)/(1<<20))
			}
		}
		if ob, what := mr.engineOverheadBytes(ctx); ob > 0 {
			rep.Config[e.name()+"_engine_memory_mib"] = float64(ob) / (1 << 20)
			rep.Config[e.name()+"_engine_memory_source"] = what
		}
		if names := engineProcNames[e.name()]; len(names) > 0 {
			usage := procMemory(names)
			rep.Config[e.name()+"_loaded"] = usage
			pss, nproc := usage["Pss"], usage["processes"]
			if nproc > 0 {
				rep.Config[e.name()+"_engine_pss_mib"] = float64(pss) / (1 << 20)
				rep.Config[e.name()+"_engine_processes"] = nproc
				rep.Config[e.name()+"_engine_process_names"] = names
			}
		}
		cancel()
	}

	t1 := time.Now()
	var stopLat []float64
	var smu sync.Mutex
	stopFails := 0
	for i := range insts {
		if insts[i].stop == nil {
			continue
		}
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			ts := time.Now()
			if err := insts[i].stop(); err == nil {
				smu.Lock()
				stopLat = append(stopLat, ms(time.Since(ts)))
				smu.Unlock()
			} else {
				smu.Lock()
				stopFails++
				insts[i].err = errors.Join(insts[i].err, fmt.Errorf("stop: %w", err))
				smu.Unlock()
			}
		}(i)
	}
	wg.Wait()
	allStopped := ms(time.Since(t1))

	sc := fmt.Sprintf("density-%d", n)
	rep.Extra = append(rep.Extra,
		stats(e.name(), sc, "all_ready_wall", []float64{allReady}, fails),
		stats(e.name(), sc, "per_container_ready", readyLat, fails),
		stats(e.name(), sc, "per_container_start_call", startLat, fails),
		stats(e.name(), sc, "container_memory_mib", mem, 0),
		stats(e.name(), sc, "all_stopped_wall", []float64{allStopped}, stopFails),
		stats(e.name(), sc, "per_container_stop", stopLat, stopFails),
	)
	for i, in := range insts {
		item := sample{Engine: e.name(), Scenario: sc + "-instance", Iteration: i, OK: in.err == nil, TotalMS: in.readyMS, PhasesMS: map[string]float64{"start_call": in.startMS}}
		if in.err != nil {
			item.Error = in.err.Error()
		}
		rep.Samples = append(rep.Samples, item)
	}
}

// densityIndex keeps density names apart from fresh-start names.
func densityIndex(i int) int { return 1_000_000 + i }

// ─── Station ────────────────────────────────────────────────────────────────

func (e *stationEngine) memoryBytes(ctx context.Context, i int) (int64, error) {
	app := fmt.Sprintf("bench-%s-%d", runID, i)
	var st []struct {
		App    string `json:"app"`
		Cgroup *struct {
			MemoryCurrent int64 `json:"memory_current"`
		} `json:"cgroup"`
	}
	if err := e.c.do(ctx, http.MethodGet, "/container/stats?app="+app, nil, &st); err != nil {
		return 0, err
	}
	for _, s := range st {
		if s.App == app && s.Cgroup != nil {
			return s.Cgroup.MemoryCurrent, nil
		}
	}
	return 0, fmt.Errorf("no stats for %s", app)
}

func (e *stationEngine) engineOverheadBytes(ctx context.Context) (int64, string) {
	var st struct {
		Daemon struct {
			RSS int64 `json:"rss_bytes"`
		} `json:"daemon"`
	}
	if err := e.c.do(ctx, http.MethodGet, "/stats", nil, &st); err != nil {
		return 0, ""
	}
	return st.Daemon.RSS, "station daemon RSS (whole engine: no shim per container)"
}

// ─── Docker ─────────────────────────────────────────────────────────────────

func (e *dockerAPIEngine) memoryBytes(ctx context.Context, i int) (int64, error) {
	e.mu.Lock()
	id := e.ids[i]
	e.mu.Unlock()
	if id == "" {
		return 0, fmt.Errorf("unknown instance %d", i)
	}
	var st struct {
		MemoryStats struct {
			Usage int64 `json:"usage"`
		} `json:"memory_stats"`
	}
	if err := e.call(ctx, http.MethodGet, "/containers/"+id+"/stats?stream=false&one-shot=true", nil, &st); err != nil {
		return 0, err
	}
	return st.MemoryStats.Usage, nil
}

func (e *dockerAPIEngine) engineOverheadBytes(ctx context.Context) (int64, string) {
	return 0, "" // dockerd/containerd/shim RSS is not visible through the API
}

// engineProcNames lists the host processes that make up each engine. Their
// proportional set size (PSS: shared pages divided among sharers) is the
// engine's memory overhead outside the containers' own cgroups.
var engineProcNames = map[string][]string{
	"station": {"station", "station-after"},
	"docker":  {"dockerd", "containerd", "containerd-shim", "containerd-shim-runc-v2", "docker-proxy"},
}

func procMemory(names []string) map[string]int64 {
	want := map[string]bool{}
	for _, n := range names {
		want[n] = true
	}
	ents, _ := os.ReadDir("/proc")
	m := map[string]int64{}
	for _, e := range ents {
		pid := e.Name()
		if pid[0] < '0' || pid[0] > '9' {
			continue
		}
		comm, err := os.ReadFile("/proc/" + pid + "/comm")
		if err != nil || !want[strings.TrimSpace(string(comm))] {
			continue
		}
		b, err := os.ReadFile("/proc/" + pid + "/smaps_rollup")
		if err != nil {
			continue
		}
		for _, line := range strings.Split(string(b), "\n") {
			f := strings.Fields(line)
			if len(f) != 3 || f[2] != "kB" {
				continue
			}
			kb, err := strconv.ParseInt(f[1], 10, 64)
			if err != nil {
				continue
			}
			key := strings.TrimSuffix(f[0], ":")
			if key == "Pss" {
				m["processes"]++
			}
			m[key] += kb << 10
		}
	}
	m["USS"] = m["Private_Clean"] + m["Private_Dirty"]
	return m
}
