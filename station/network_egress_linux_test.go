package main

import (
	"context"
	"fmt"
	"github.com/google/nftables"
	"net"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestNetworkRejectCorruptState(t *testing.T) {
	t.Setenv("STATION_RUN_DIR", t.TempDir())
	for _, raw := range []string{"{", "null", `{"containers":{"bad":null}}`, `{"containers":{},"networks":{"test":{"bridge":"eth0","subnet":"10.89.0.0/24"}}}`, `{"containers":{"a":{"ip":"10.88.0.2"},"b":{"ip":"10.88.0.2"}}}`} {
		if err := os.WriteFile(netStatePath(), []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
		if err := withNetState(func(*networkState) error { return nil }); err == nil {
			t.Fatal("corrupt network state overwritten", raw)
		}
		if b, _ := os.ReadFile(netStatePath()); string(b) != raw {
			t.Fatal("corrupt network state was mutated")
		}
	}
}

func TestNetworkLeaseOwnership(t *testing.T) {
	t.Setenv("STATION_RUN_DIR", t.TempDir())
	r := &ContainerRecord{App: "svc", ID: "first", IP: "10.88.0.2", NetMode: "bridge"}
	if err := withNetState(func(s *networkState) error { s.Containers[r.App] = &netRecord{IP: r.IP, Owner: r.ID}; return nil }); err != nil {
		t.Fatal(err)
	}
	stale := *r
	stale.ID = "previous"
	forgetContainerNetwork(&stale)
	teardownContainerNetwork(r)
	if s, e := loadNetState(); e != nil || s.Containers[r.App] == nil {
		t.Fatalf("reservation lost on restart: %v", e)
	}
	forgetContainerNetwork(r)
	if s, e := loadNetState(); e != nil || len(s.Containers) != 0 {
		t.Fatalf("reservation leaked on removal: %v", e)
	}
}

func TestPrivateNFT(t *testing.T) {
	if os.Getenv("STATION_NFT_TEST") != "1" {
		t.Skip("requires dedicated unshare -n network namespace")
	}
	self, e := os.Readlink("/proc/self/ns/net")
	init, err := os.Readlink("/proc/1/ns/net")
	if e != nil || err != nil || self == init {
		t.Fatal("refuse shared namespace")
	}
	ifs, err := net.Interfaces()
	if err != nil || len(ifs) != 1 || ifs[0].Name != "lo" {
		t.Fatal("refuse non-empty namespace")
	}
	if os.Getenv("STATION_IT") == "1" {
		itSetup(t)
	} else {
		t.Setenv("STATION_STATE_DIR", t.TempDir())
		t.Setenv("STATION_RUN_DIR", t.TempDir())
	}
	t.Setenv("STATION_EGRESS", "nftables")
	// This sysctl is local to the fresh, empty test network namespace.
	if err = os.WriteFile("/proc/sys/net/ipv4/ip_forward", []byte("1"), 0644); err != nil {
		t.Fatal(err)
	}
	var ni netInfo
	if err = withNetState(func(s *networkState) error { var e error; ni, e = lookupNetwork(s, "probe"); return e }); err != nil {
		t.Fatal(err)
	}
	if _, err = ensureBridge(ni); err != nil {
		t.Fatal(err)
	}
	bridgeMu.Lock()
	delete(bridgeReady, ni.Bridge)
	bridgeMu.Unlock()
	if _, err = ensureBridge(ni); err != nil {
		t.Fatal("re-adopt owned bridge:", err)
	}
	if err = configureNFT(ni, false); err != nil {
		t.Fatal("re-adoption", err)
	}
	if err = removeUnusedNetworkByName("probe"); err != nil {
		t.Fatal("prune", err)
	}
	if _, err = linkIndex(ni.Bridge); err == nil {
		t.Fatal("bridge survived prune")
	}
	if err = configureNFT(ni, true); err != nil {
		t.Fatal("idempotent cleanup", err)
	}

	if os.Getenv("STATION_IT") == "1" {
		testNFTRoutedPeer(t)
	}

	// Simulate the policy Docker sets on native hosts, last: it blocks all
	// routed traffic of this disposable namespace.
	if chain := forwardDropPolicy(); chain != "" {
		t.Fatal("false alarm", chain)
	}
	c := &nftables.Conn{}
	policy := nftables.ChainPolicyDrop
	table := c.AddTable(&nftables.Table{Family: nftables.TableFamilyIPv4, Name: "filter"})
	c.AddChain(&nftables.Chain{Name: "FORWARD", Table: table, Type: nftables.ChainTypeFilter, Hooknum: nftables.ChainHookForward, Priority: nftables.ChainPriorityFilter, Policy: &policy})
	if err = c.Flush(); err != nil {
		t.Fatal(err)
	}
	if chain := forwardDropPolicy(); chain != "filter/FORWARD" {
		t.Fatalf("drop policy not detected: %q", chain)
	}
}

// The simulated external server has no route back to a Station subnet.
// A successful exchange proves SNAT, return traffic and isolation using
// only disposable local network namespaces.
func testNFTRoutedPeer(t *testing.T) {
	run := func(binary string, args ...string) {
		t.Helper()
		out, err := exec.Command(binary, args...).CombinedOutput()
		if err != nil {
			t.Fatalf("%s %v: %v %s", binary, args, err, out)
		}
	}
	run("ip", "link", "set", "lo", "up")
	peer := exec.Command("unshare", "--net", "sleep", "60")
	if err := peer.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { peer.Process.Kill(); peer.Wait() }()
	pid := strconv.Itoa(peer.Process.Pid)
	deadline := time.Now().Add(time.Second)
	for {
		us, _ := os.Readlink("/proc/self/ns/net")
		them, _ := os.Readlink("/proc/" + pid + "/ns/net")
		if them != "" && us != them {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("peer namespace startup")
		}
		time.Sleep(time.Millisecond)
	}
	run("ip", "link", "add", "uplink", "type", "veth", "peer", "name", "wan", "netns", pid)
	run("ip", "address", "add", "192.0.2.1/24", "dev", "uplink")
	run("ip", "link", "set", "uplink", "up")
	run("nsenter", "-t", pid, "-n", "ip", "address", "add", "192.0.2.2/24", "dev", "wan")
	run("nsenter", "-t", pid, "-n", "ip", "link", "set", "wan", "up")
	server := exec.Command("nsenter", "-t", pid, "-n", snapshotPath("relay-bench")+"/app")
	server.Env = []string{"PORT=8080", "APP_VERSION=nft"}
	if err := server.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { server.Process.Kill(); server.Wait() }()
	for {
		conn, err := net.DialTimeout("tcp", "192.0.2.2:8080", time.Second)
		if err == nil {
			conn.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatal(err)
		}
		time.Sleep(time.Millisecond)
	}
	r := itRun(t, daemonRunContainerReq{Image: "alpine", Network: "private", StopGraceMS: 50, Command: sh("wget -T 2 -O - http://192.0.2.2:8080/; echo DONE; sleep 30")})
	out := waitLog(t, r.ID, "DONE", 5*time.Second)
	if !strings.Contains(out, "version=nft") {
		t.Fatal(out)
	}

	isolated := itRun(t, daemonRunContainerReq{Image: "relay-bench", Network: "other", Port: 8080, StopGraceMS: 50})
	if !waitReady(context.Background(), waitReadyReq{ID: isolated.ID, TimeoutMS: 4000}).Ready {
		t.Fatal("target not ready")
	}
	for _, network := range []string{"other", "private"} {
		probe := itRun(t, daemonRunContainerReq{Image: "alpine", Network: network, StopGraceMS: 50, Command: sh(fmt.Sprintf("wget -T 1 -O - http://%s:8080/ && echo REACHED; echo DONE; sleep 30", isolated.IP))})
		result := waitLog(t, probe.ID, "DONE", 4*time.Second)
		if strings.Contains(result, "REACHED") != (network == "other") {
			t.Fatalf("wrong connectivity from %s: %s", network, result)
		}
	}
}

func TestStableNetworkMAC(t *testing.T) {
	t.Setenv("STATION_STATE_DIR", t.TempDir())
	gateway := bridgeMAC("station0").String()
	first := peerMAC("station0", net.ParseIP("10.88.0.2")).String()
	second := peerMAC("station0", net.ParseIP("10.88.0.3")).String()
	if first == second || first == gateway || first != peerMAC("station0", net.ParseIP("10.88.0.2").To4()).String() {
		t.Fatal("peer identity conflict")
	}
	t.Setenv("STATION_STATE_DIR", t.TempDir())
	if gateway == bridgeMAC("station0").String() {
		t.Fatal("gateway identity reused across installations")
	}
}
