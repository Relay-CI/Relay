package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"
)

// Docker sets the host's FORWARD policy to DROP, which cuts every other bridge
// off from the network. Station admits its own bridges the way Docker admits
// Docker's: outgoing connections and their replies, nothing new from outside.
//
// The rules go to the end of the chain, so an administrator's rules, including
// those in DOCKER-USER, still decide first. STATION_FORWARD=off disables them.

var egressForwardMu sync.Mutex

func egressForwardTag(bridge string) string { return "station-egress-" + bridge }

func egressForwardRules(bridge, subnet string) [][]string {
	tag := []string{"-m", "comment", "--comment", egressForwardTag(bridge), "-j"}
	rule := func(verdict string, match ...string) []string { return append(append(match, tag...), verdict) }
	return [][]string{
		// Docker containers stay as unreachable as the DROP policy made them.
		rule("DROP", "-i", bridge, "-o", "docker0"),
		rule("DROP", "-i", bridge, "-o", "br-+"),
		// Other Station networks are dropped by the bridge's own isolation rules.
		rule("ACCEPT", "-i", bridge, "-s", subnet),
		rule("ACCEPT", "-o", bridge, "-d", subnet, "-m", "conntrack", "--ctstate", "ESTABLISHED,RELATED"),
	}
}

func egressForwardEnabled() bool {
	for _, key := range []string{"STATION_FORWARD", "STATION_EGRESS"} {
		if v := os.Getenv(key); v == "off" || v == "0" {
			return false
		}
	}
	return iptablesPath() != ""
}

func listForwardRules() (string, error) {
	out, err := exec.Command(iptablesPath(), "-w", "5", "-S", "FORWARD").Output()
	return string(out), err
}

// syncEgressForward makes the chain hold each rule of a bridge exactly once.
// listed is the current chain. It reports whether anything had to change.
func syncEgressForward(listed, bridge, subnet string, want bool, run func(...string) error) (bool, error) {
	rules := egressForwardRules(bridge, subnet)
	present, distinct := 0, map[string]bool{}
	for _, line := range strings.Split(listed, "\n") {
		for _, field := range strings.Fields(line) {
			if strings.Trim(field, `"`) == egressForwardTag(bridge) {
				present++
				distinct[line] = true
			}
		}
	}
	if want && present == len(rules) && len(distinct) == len(rules) || !want && present == 0 {
		return false, nil
	}
	remove := func() {
		for _, rule := range rules {
			for i := 0; i <= present+1 && run(append([]string{"-D", "FORWARD"}, rule...)...) == nil; i++ {
			}
		}
	}
	remove()
	if !want {
		return true, nil
	}
	for _, rule := range rules {
		if err := run(append([]string{"-A", "FORWARD"}, rule...)...); err != nil {
			remove()
			return true, err
		}
	}
	return true, nil
}

// allowEgressForward runs when a bridge is set up. It reports false when the
// host drops forwarded packets and Station did not change that.
func allowEgressForward(ni netInfo) bool {
	if !egressForwardEnabled() {
		return false
	}
	egressForwardMu.Lock()
	defer egressForwardMu.Unlock()
	listed, err := listForwardRules()
	if err != nil || !dockerForwardDrop(listed) {
		return false
	}
	if _, err := syncEgressForward(listed, ni.Bridge, ni.Subnet.String(), true, iptablesRun); err != nil {
		warnOnce("station: allow outbound traffic: " + err.Error())
		return false
	}
	return true
}

func removeEgressForward(bridge, subnet string) error {
	egressForwardMu.Lock()
	defer egressForwardMu.Unlock()
	listed, err := listForwardRules()
	if err != nil {
		return nil // no filter table, so no rules
	}
	_, err = syncEgressForward(listed, bridge, subnet, false, iptablesRun)
	return err
}

// keepEgressForward restores the rules after Docker is installed or started
// later than Station, a firewall reload, or an upgrade of a running host.
func keepEgressForward() {
	for {
		if err := refreshEgressForward(); err != nil {
			warnOnce("station: allow outbound traffic: " + err.Error())
		}
		time.Sleep(30 * time.Second)
	}
}

func refreshEgressForward() error {
	state, err := loadNetState()
	if err != nil {
		return nil // reported by the launch that needs it
	}
	bridges := map[string]string{bridgeName: bridgeSubnet}
	for name, def := range state.Networks {
		if !strings.HasPrefix(name, "station-build-") {
			bridges[def.Bridge] = def.Subnet
		}
	}
	for bridge := range bridges {
		if _, err := linkIndex(bridge); err != nil {
			delete(bridges, bridge)
		}
	}
	if len(bridges) == 0 {
		return nil
	}
	egressForwardMu.Lock()
	defer egressForwardMu.Unlock()
	listed, err := listForwardRules()
	if err != nil || !dockerForwardDrop(listed) {
		return nil
	}
	var result error
	for bridge, subnet := range bridges {
		changed, err := syncEgressForward(listed, bridge, subnet, true, iptablesRun)
		if err != nil {
			result = errors.Join(result, err)
		} else if changed {
			fmt.Printf("[station-daemon] Docker's firewall drops forwarded packets; allowed outbound traffic from %s\n", bridge)
		}
	}
	return result
}
