package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// Station creates namespaces, mounts and network devices, so relayd has to run
// as root to use it. The drop-in changes only that and leaves the unit file as
// the operator wrote it. A relayd without root never held port 80; it must not
// start to compete with the TLS proxy for it now.
const stationServiceDropIn = `# Written by "relayd service enable-station". Delete this file, run
# "systemctl daemon-reload" and restart the service to undo it.
[Service]
User=root
Group=root
Environment=RELAY_ACME_ADDR=127.0.0.1:0
`

func enableStationService(name string) error {
	if name == "" || strings.ContainsAny(name, "/\x00") || strings.HasPrefix(name, "-") {
		return fmt.Errorf("invalid service name %q", name)
	}
	if os.Geteuid() != 0 {
		return errors.New("run this command with sudo")
	}
	show := func(property string) string {
		out, _ := exec.Command("systemctl", "show", "--property="+property, "--value", name+".service").Output()
		return strings.TrimSpace(string(out))
	}
	if state := show("LoadState"); state != "loaded" {
		return fmt.Errorf("systemd has no working service %q (state %q); create it with: relayd service install --data-dir /var/lib/relayd", name, state)
	}
	if user := show("User"); user == "" || user == "root" || user == "0" {
		fmt.Printf("%s already runs as root, Station can be used\n", name)
		return nil
	}
	dir := filepath.Join("/etc/systemd/system", name+".service.d")
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}
	file := filepath.Join(dir, "station.conf")
	if err := os.WriteFile(file, []byte(stationServiceDropIn), 0644); err != nil {
		return err
	}
	for _, args := range [][]string{{"daemon-reload"}, {"restart", name + ".service"}} {
		if out, err := exec.Command("systemctl", args...).CombinedOutput(); err != nil {
			return fmt.Errorf("systemctl %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
		}
	}
	fmt.Printf("%s now runs as root, which Station needs (%s)\n", name, file)
	fmt.Println("next: stop a lane, choose Station in its settings, deploy, then start it")
	return nil
}
