package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
)

// Use the lowest-metric IPv4 default route, never a wildcard egress device.
func buildUplink(routes string) string {
	best := ""
	metric := int64(1 << 62)
	for _, line := range strings.Split(routes, "\n") {
		f := strings.Fields(line)
		if len(f) < 8 || f[1] != "00000000" || f[7] != "00000000" {
			continue
		}
		flags, err := strconv.ParseUint(f[3], 16, 32)
		if err != nil || flags&1 == 0 || flags&0x200 != 0 {
			continue
		}
		n, err := strconv.ParseInt(f[6], 10, 32)
		if err == nil && n < metric && !strings.HasSuffix(f[0], "+") {
			best, metric = f[0], n
		}
	}
	return best
}

// Append after host filtering so explicit administrator drops still win.
// Limit the exception to one RUN's source address, interface and uplink.
func buildForwardRules(rec *ContainerRecord, wan string) [][]string {
	out := []string{"-i", rec.Bridge, "-o", wan, "-s", rec.IP + "/32"}
	return [][]string{
		{"-i", wan, "-o", rec.Bridge, "-d", rec.IP + "/32", "-m", "conntrack", "--ctstate", "ESTABLISHED,RELATED"},
		append(out, "-p", "udp", "--dport", "53"),
		append(out, "-p", "tcp", "-m", "multiport", "--dports", "53,80,443"),
	}
}

func addBuildRules(rec *ContainerRecord, wan string, run func(...string) error) (func() error, error) {
	var installed [][]string
	cleanup := func() error {
		var result error
		for i := len(installed) - 1; i >= 0; i-- {
			result = errors.Join(result, run(append([]string{"-D", "FORWARD"}, installed[i]...)...))
		}
		return result
	}
	for _, rule := range buildForwardRules(rec, wan) {
		args := append(rule, "-m", "comment", "--comment", "station-build-"+rec.ID, "-j", "ACCEPT")
		if err := run(append([]string{"-A", "FORWARD"}, args...)...); err != nil {
			return nil, errors.Join(err, cleanup())
		}
		installed = append(installed, args)
	}
	return cleanup, nil
}

func allowBuildForwarding(rec *ContainerRecord, logw io.Writer) (func() error, error) {
	if os.Getenv("STATION_BUILD_FORWARD") != "auto" || os.Getenv("STATION_EGRESS") == "0" || os.Getenv("STATION_EGRESS") == "off" || iptablesPath() == "" {
		return nil, nil
	}
	rules, err := exec.Command(iptablesPath(), "-w", "5", "-S", "FORWARD").Output()
	if err != nil || !dockerForwardDrop(string(rules)) {
		return nil, nil
	}
	routes, err := os.ReadFile("/proc/net/route")
	if err != nil {
		return nil, err
	}
	wan := buildUplink(string(routes))
	if wan == "" {
		return nil, fmt.Errorf("Station build needs an IPv4 default route")
	}
	fmt.Fprintf(logw, "[build] Docker forwarding policy DROP; allowing DNS and HTTP(S) from %s via %s for this RUN\n", rec.Bridge, wan)
	return addBuildRules(rec, wan, iptablesRun)
}

func dockerForwardDrop(rules string) bool {
	return strings.HasPrefix(rules, "-P FORWARD DROP\n") && strings.Contains(rules, "\n-A FORWARD -j DOCKER-USER\n")
}
