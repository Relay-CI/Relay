package main

import (
	"net"
	"testing"
)

// After a host restart the reservations are rebuilt from container records.
// Each must bring back its network, or the state file no longer loads.
func TestRestoredReservationKeepsNetworkStateLoadable(t *testing.T) {
	t.Setenv("STATION_STATE_DIR", t.TempDir())
	t.Setenv("STATION_RUN_DIR", t.TempDir())
	s := &networkState{NextIdx: 2, Containers: map[string]*netRecord{}, Networks: map[string]*netDef{}}
	add := func(name, network, ip string) error {
		if err := restoreNetworkDef(s, &ContainerRecord{Network: network, IP: ip}, net.ParseIP(ip).To4()); err != nil {
			return err
		}
		s.Containers[name] = &netRecord{IP: ip, Owner: name, Network: network}
		return nil
	}
	for _, c := range [][3]string{{"a", "lane", "10.89.3.2"}, {"b", "lane", "10.89.3.3"}, {"c", "other", "10.90.0.2"}, {"d", "", "10.88.0.2"}} {
		if err := add(c[0], c[1], c[2]); err != nil {
			t.Fatal(err)
		}
	}
	if err := add("e", "third", "10.89.3.9"); err == nil {
		t.Fatal("two networks share a subnet")
	}
	if err := saveNetState(s); err != nil {
		t.Fatal(err)
	}
	if _, err := loadNetState(); err != nil {
		t.Fatal(err)
	}
}
