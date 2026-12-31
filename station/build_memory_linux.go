package main

import (
	"fmt"
	"os"
	"strings"

	"golang.org/x/sys/unix"
)

const minBuildMemory = 2 << 30

// buildMemoryLimits caps one RUN step so that a build cannot take the memory
// of the apps on the same host. STATION_BUILD_MEMORY_LIMIT overrides the
// automatic size; 0 removes the cap. A build may use swap: slow beats killed.
func buildMemoryLimits(configured string, totalBytes int64) (ResourceLimits, error) {
	lim := ResourceLimits{PidsLimit: 512, CPUWeight: 20}
	if strings.TrimSpace(configured) == "" {
		// Three quarters of the host, but never below the former fixed 2 GB.
		lim.MemoryBytes = max(totalBytes/4*3, minBuildMemory)
	} else {
		n, err := parseMemory(configured)
		if err != nil {
			return lim, fmt.Errorf("STATION_BUILD_MEMORY_LIMIT: %w", err)
		}
		lim.MemoryBytes = max(n, 0)
	}
	lim.MemorySwapBytes = -1
	return lim, nil
}

func buildLimits() (ResourceLimits, error) {
	var total int64
	var si unix.Sysinfo_t
	if unix.Sysinfo(&si) == nil {
		total = int64(uint64(si.Totalram) * uint64(si.Unit))
	}
	return buildMemoryLimits(os.Getenv("STATION_BUILD_MEMORY_LIMIT"), total)
}

// buildOOMError explains a RUN step the kernel killed for lack of memory.
func buildOOMError(limitBytes int64) error {
	limit := "no limit was set, so the host itself ran out"
	if limitBytes > 0 {
		limit = fmt.Sprintf("limit %d MB", limitBytes>>20)
	}
	return fmt.Errorf("killed, out of memory (%s); lower the memory the build uses, add RAM or swap, or raise RELAY_BUILD_MEMORY_LIMIT on relayd", limit)
}
