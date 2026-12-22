package main

import (
	"errors"
	"reflect"
	"strings"
	"testing"
)

func TestBuildForwarding(t *testing.T) {
	if !dockerForwardDrop("-P FORWARD DROP\n-A FORWARD -j DOCKER-USER\n") || dockerForwardDrop("-P FORWARD DROP\n") || dockerForwardDrop("-P FORWARD ACCEPT\n-A FORWARD -j DOCKER-USER\n") {
		t.Fatal("incorrect Docker detection")
	}
	routes := "eth2 00000000 01 0003 0 0 50 00000000\neth0 00000000 02 0003 0 0 10 00000000\nlan0 00000000 01 0003 0 0 0 00FFFFFF"
	if buildUplink(routes) != "eth0" || buildUplink("") != "" {
		t.Fatal("uplink selection")
	}
	rec := &ContainerRecord{Bridge: "stn12345678", ID: "test", IP: "10.89.7.2"}
	for _, failAt := range []int{0, 1, 2, 3} {
		var installed [][]string
		cleanup, err := addBuildRules(rec, "eth0", func(args ...string) error {
			line := strings.Join(args, " ")
			for _, want := range []string{"FORWARD", "eth0", rec.Bridge, rec.IP + "/32", "station-build-test"} {
				if !strings.Contains(line, want) {
					t.Fatal(line)
				}
			}
			switch args[0] {
			case "-A":
				if len(installed)+1 == failAt {
					return errors.New("failed")
				}
				installed = append(installed, args[1:])
			case "-D":
				if !reflect.DeepEqual(args[1:], installed[len(installed)-1]) {
					t.Fatal(line)
				}
				installed = installed[:len(installed)-1]
			default:
				t.Fatal(line)
			}
			return nil
		})
		if failAt == 0 {
			if err != nil || len(installed) != 3 {
				t.Fatal(err, installed)
			}
			if err := cleanup(); err != nil {
				t.Fatal(err)
			}
		} else if err == nil {
			t.Fatal("missing error")
		}
		if len(installed) != 0 {
			t.Fatal("leaked rules", installed)
		}
	}
}

func TestBridgeResolvers(t *testing.T) {
	got := bridgeResolvers("nameserver 127.0.0.53\nsearch local\n", func() string { return "nameserver 10.1.2.3\nnameserver ::1\n" })
	if got != "search local\nnameserver 10.1.2.3\n" {
		t.Fatal(got)
	}
	got = bridgeResolvers("nameserver 8.8.4.4", func() string { t.Fatal("overrode host DNS"); return "" })
	if got != "nameserver 8.8.4.4\n" {
		t.Fatal(got)
	}
}
