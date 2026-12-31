package main

import (
	"errors"
	"slices"
	"strings"
	"testing"
)

func TestEgressForward(t *testing.T) {
	const bridge, subnet = "stn12345678", "10.89.7.0/24"
	other := "-A FORWARD -i stn87654321 -m comment --comment station-egress-stn87654321 -j ACCEPT"
	for _, failAt := range []int{0, 1, 4} {
		chain, appends := []string{other}, 0
		run := func(args ...string) error {
			line := strings.Join(args[2:], " ")
			if args[1] != "FORWARD" || !strings.Contains(line, "station-egress-"+bridge) {
				t.Fatal("touched a foreign rule", args)
			}
			switch args[0] {
			case "-A":
				if appends++; appends == failAt {
					return errors.New("failed")
				}
				chain = append(chain, "-A FORWARD "+line)
			case "-D":
				i := slices.Index(chain, "-A FORWARD "+line)
				if i < 0 {
					return errors.New("no such rule")
				}
				chain = slices.Delete(chain, i, i+1)
			default:
				t.Fatal(args)
			}
			return nil
		}
		sync := func(want bool) (bool, error) {
			return syncEgressForward(strings.Join(chain, "\n"), bridge, subnet, want, run)
		}
		_, err := sync(true)
		if failAt > 0 {
			if err == nil || len(chain) != 1 {
				t.Fatal("partial rules left behind", err, chain)
			}
			continue
		}
		if err != nil || len(chain) != 5 {
			t.Fatal(err, chain)
		}
		if changed, err := sync(true); changed || err != nil {
			t.Fatal("not idempotent", err)
		}
		chain[1] = chain[2] // one lost, one doubled
		if _, err := sync(true); err != nil || len(chain) != 5 || !strings.HasSuffix(chain[1], "DROP") || !strings.HasSuffix(chain[2], "DROP") {
			t.Fatal("not repaired", err, chain)
		}
		if _, err := sync(false); err != nil || !slices.Equal(chain, []string{other}) {
			t.Fatal("not removed", err, chain)
		}
	}
}
