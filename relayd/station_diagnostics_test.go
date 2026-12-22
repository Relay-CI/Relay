package main

import (
	"encoding/json"
	"testing"
	"time"
)

func TestStationCgroupDelta(t *testing.T) {
	var before, after agentStatsResp
	for _, snapshot := range []*agentStatsResp{&before, &after} {
		if err := json.Unmarshal([]byte(`{"containers":[{"id":"a","app":"blue","running":true,"pid":101,"limits":{"cpus":0.5},"cgroup":{"memory_current":90,"memory_max":100,"oom_kills":2,"cpu_usage_usec":1000}}]}`), snapshot); err != nil {
			t.Fatal(err)
		}
	}
	c := &after.Containers[0]
	c.Cgroup.CPUUsageUSec += 50000
	rows, details := stationCgroupDelta(&before, &after, 200*time.Millisecond)
	if rows["blue"].CPUPercent != 25 || rows["blue"].MemPercent != 90 || details["blue"].OOM != 2 || details["blue"].CPUs != 0.5 {
		t.Fatal(rows, details)
	}
	c.Restarts++
	if r, _ := stationCgroupDelta(&before, &after, time.Second); len(r) != 0 {
		t.Fatal("crossed restart")
	}
	c.Restarts--
	after.Containers = append(after.Containers, *c)
	if r, _ := stationCgroupDelta(&before, &after, time.Second); len(r) != 0 {
		t.Fatal("ambiguous app")
	}
}
