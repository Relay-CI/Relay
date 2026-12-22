package main

import (
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// ResourceLimits are enforced through cgroup v2 on Linux.
type ResourceLimits struct {
	MemoryBytes     int64   `json:"memory_bytes,omitempty"`      // memory.max; 0 = unlimited
	MemorySwapBytes int64   `json:"memory_swap_bytes,omitempty"` // memory.swap.max; -1 = unlimited, 0 = default(no swap when memory set)
	MemoryLowBytes  int64   `json:"memory_low_bytes,omitempty"`  // memory.low reservation
	CPUs            float64 `json:"cpus,omitempty"`              // cpu.max quota in CPUs
	CPUWeight       int     `json:"cpu_weight,omitempty"`        // cpu.weight 1..10000
	PidsLimit       int     `json:"pids_limit,omitempty"`        // pids.max; 0 = default, -1 = unlimited
	IOWeight        int     `json:"io_weight,omitempty"`         // io.weight 1..10000
}

// parseCPUs accepts Docker's --cpus value, e.g. "0.5" or "2".
func parseCPUs(s string) (float64, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, nil
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
		return 0, fmt.Errorf("invalid cpu limit %q", s)
	}
	if v > float64(math.MaxInt64)/100000 {
		return 0, fmt.Errorf("cpu quota overflow")
	}
	if v > 0 && v < 0.01 {
		return 0, fmt.Errorf("cpu limit %q is below the 0.01 minimum", s)
	}
	return v, nil
}

// parseMemory accepts Docker-style sizes: 512m, 1g, 1048576, 256k, 1.5g.
func parseMemory(s string) (int64, error) {
	s = strings.TrimSpace(strings.ToLower(s))
	if s == "" {
		return 0, nil
	}
	if s == "-1" || s == "max" {
		return -1, nil
	}
	mult := float64(1)
	s = strings.TrimSuffix(s, "b")
	switch {
	case strings.HasSuffix(s, "k"):
		mult, s = 1<<10, strings.TrimSuffix(s, "k")
	case strings.HasSuffix(s, "m"):
		mult, s = 1<<20, strings.TrimSuffix(s, "m")
	case strings.HasSuffix(s, "g"):
		mult, s = 1<<30, strings.TrimSuffix(s, "g")
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
		return 0, fmt.Errorf("invalid memory size %q", s)
	}
	if v*mult >= float64(math.MaxInt64) || (v > 0 && v*mult < 1) {
		return 0, fmt.Errorf("memory size out of range")
	}
	n := int64(v * mult)
	if n > 0 && n < 6<<20 {
		return 0, fmt.Errorf("memory limit %d bytes is below the 6 MiB minimum", n)
	}
	return n, nil
}

// atomicWriteFile publishes data at path so readers see either the old or
// the new contents, never a partial write, even if Station crashes midway.
func atomicWriteFile(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	if _, err := f.Write(data); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Chmod(perm); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if os.Getenv("STATION_FSYNC") == "1" {
		if err := f.Sync(); err != nil {
			f.Close()
			os.Remove(tmp)
			return err
		}
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}
