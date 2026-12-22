//go:build linux

package main

// Container networking.
//
// Each Relay network (one per app lane) gets its own Linux bridge and /24, so
// containers from different projects are not on the same L2 segment. The
// unnamed default network keeps the historical station0 bridge on
// 10.88.0.0/16.
//
// Isolation between networks: IPv4 forwarding is disabled on every Station
// bridge unless egress NAT could be installed. With forwarding off, the
// kernel never routes a packet that arrives from a container to another
// subnet. The host itself (the edge proxy, readiness probes) still reaches
// every container directly, and containers on the same network still talk at
// L2. Native nftables or an iptables fallback provide NAT. Forwarding between
// two Station bridges is then dropped by an explicit rule.
//
// All interface configuration uses netlink (netlink_linux.go); no ip(8),
// nsenter(1) or per-container iptables process is spawned on the run path.

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

const (
	bridgeName   = "station0"
	bridgeSubnet = "10.88.0.0/16"
	bridgeIP     = "10.88.0.1"
	containerGW  = "10.88.0.1"

	netBridgePrefix = "stn"
	maxNamedNets    = 39 * 256 // 10.89.0.0/24 … 10.127.255.0/24
)

// ─── state ────────────────────────────────────────────────────────────────────

type netRecord struct {
	Owner    string `json:"owner,omitempty"`
	IP       string `json:"ip"`
	VethHost string `json:"veth_host,omitempty"`
	VethPeer string `json:"veth_peer,omitempty"`
	Network  string `json:"network,omitempty"`
}

type netDef struct {
	Index  int    `json:"index"`
	Bridge string `json:"bridge"`
	Subnet string `json:"subnet"`
}

type networkState struct {
	NextIdx    int                   `json:"next_idx"` // legacy station0 sequential counter
	Containers map[string]*netRecord `json:"containers"`
	Networks   map[string]*netDef    `json:"networks,omitempty"`
}

var netMu sync.Mutex

func netStatePath() string { return filepath.Join(runBaseDir(), "network.json") }

// withNetState runs fn under an in-process mutex and a cross-process flock
// (the CLI and the daemon may both allocate), then persists atomically.
func withNetState(fn func(*networkState) error) error {
	netMu.Lock()
	defer netMu.Unlock()
	_ = os.MkdirAll(runBaseDir(), 0700)
	lf, err := os.OpenFile(netStatePath()+".lock", os.O_CREATE|os.O_RDWR|unix.O_CLOEXEC, 0600)
	if err != nil {
		return err
	}
	defer lf.Close()
	if err := unix.Flock(int(lf.Fd()), unix.LOCK_EX); err != nil {
		return err
	}
	s, err := loadNetState()
	if err != nil {
		return fmt.Errorf("network state: %w", err)
	}
	if err := fn(s); err != nil {
		return err
	}
	return saveNetState(s)
}

func loadNetState() (*networkState, error) {
	empty := &networkState{NextIdx: 2, Containers: map[string]*netRecord{}, Networks: map[string]*netDef{}}
	data, err := os.ReadFile(netStatePath())
	if os.IsNotExist(err) {
		return empty, nil
	}
	if err != nil {
		return nil, err
	}
	var s networkState
	if err := json.Unmarshal(data, &s); err != nil {
		return nil, err
	}
	if s.Containers == nil {
		return nil, fmt.Errorf("missing network reservations")
	}
	seen := map[int]bool{}
	bridges := map[string]bool{}
	for name, d := range s.Networks {
		if d == nil || bridges[d.Bridge] || name == "" || d.Index < 0 || d.Index >= maxNamedNets || seen[d.Index] || d.Bridge != bridgeForNetwork(name) || d.Subnet != fmt.Sprintf("10.%d.%d.0/24", 89+d.Index/256, d.Index%256) {
			return nil, fmt.Errorf("invalid network %q", name)
		}
		seen[d.Index] = true
		bridges[d.Bridge] = true
	}
	ips := make(map[string]bool, len(s.Containers))
	for key, r := range s.Containers {
		if r == nil || ips[r.IP] {
			return nil, fmt.Errorf("invalid reservation %q", key)
		}
		ips[r.IP] = true
		ip := net.ParseIP(r.IP).To4()
		if ip == nil || r.IP != ip.String() || ip[0] != 10 {
			return nil, fmt.Errorf("invalid IPv4 reservation %q", key)
		}
		if r.Network == "" || r.Network == "default" || r.Network == "bridge" {
			if ip[1] != 88 || (ip[2] == 0 && ip[3] < 2) || (ip[2] == 255 && ip[3] == 255) {
				return nil, fmt.Errorf("invalid default reservation %q", key)
			}
		} else if d := s.Networks[r.Network]; d == nil || int(ip[1]) != 89+d.Index/256 || int(ip[2]) != d.Index%256 || ip[3] < 2 || ip[3] == 255 {
			return nil, fmt.Errorf("reservation %q is outside network %q", key, r.Network)
		}
	}
	if s.Networks == nil {
		s.Networks = map[string]*netDef{}
	}
	if s.NextIdx < 2 {
		s.NextIdx = 2
	}
	return &s, nil
}

func saveNetState(s *networkState) error {
	data, _ := json.Marshal(s)
	return atomicWriteFile(netStatePath(), data, 0600)
}

func idxToIP(idx int) string { return fmt.Sprintf("10.88.%d.%d", idx/256, idx%256) }

// ─── network definitions ─────────────────────────────────────────────────────

type netInfo struct {
	Name    string
	Bridge  string
	GW      net.IP
	Prefix  int
	Subnet  *net.IPNet
	Default bool
}

func defaultNet() netInfo {
	_, sn, _ := net.ParseCIDR(bridgeSubnet)
	return netInfo{Name: "", Bridge: bridgeName, GW: net.ParseIP(bridgeIP).To4(), Prefix: 16, Subnet: sn, Default: true}
}

// bridgeForNetwork names a network's bridge. The state directory is part of
// the hash so two Station installations (or a test run) on one host never
// share a bridge for networks that happen to have the same name.
func bridgeForNetwork(name string) string {
	sum := sha256.Sum256([]byte(stateBaseDir() + "\x00" + name))
	return netBridgePrefix + hex.EncodeToString(sum[:4])
}

// hostSubnetInUse reports whether sn overlaps an address or route already on
// the host (another Station install, Docker, a VPN or the LAN itself).
func hostSubnetInUse(sn *net.IPNet) bool {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return false
	}
	for _, a := range addrs {
		ipn, ok := a.(*net.IPNet)
		if !ok || ipn.IP.To4() == nil {
			continue
		}
		if sn.Contains(ipn.IP) || ipn.Contains(sn.IP) {
			return true
		}
	}
	return false
}

// lookupNetwork resolves (allocating on first use) the bridge and subnet of a
// named network. Must be called inside withNetState.
func lookupNetwork(s *networkState, name string) (netInfo, error) {
	name = strings.TrimSpace(name)
	if name == "" || name == "default" || name == "bridge" {
		return defaultNet(), nil
	}
	def, ok := s.Networks[name]
	if !ok {
		used := map[int]bool{}
		bridge := bridgeForNetwork(name)
		for _, d := range s.Networks {
			if d.Bridge == bridge {
				return netInfo{}, fmt.Errorf("bridge name collision on %s; choose another network", bridge)
			}
			used[d.Index] = true
		}
		idx := -1
		for i := 0; i < maxNamedNets; i++ {
			if used[i] {
				continue
			}
			_, cand, _ := net.ParseCIDR(fmt.Sprintf("10.%d.%d.0/24", 89+i/256, i%256))
			if hostSubnetInUse(cand) {
				continue
			}
			idx = i
			break
		}
		if idx < 0 {
			return netInfo{}, fmt.Errorf("network pool exhausted (%d networks)", maxNamedNets)
		}
		def = &netDef{Index: idx, Bridge: bridge, Subnet: fmt.Sprintf("10.%d.%d.0/24", 89+idx/256, idx%256)}
		s.Networks[name] = def
	}
	_, sn, err := net.ParseCIDR(def.Subnet)
	if err != nil {
		return netInfo{}, err
	}
	gw := append(net.IP(nil), sn.IP.To4()...)
	gw[3] = 1
	return netInfo{Name: name, Bridge: def.Bridge, GW: gw, Prefix: 24, Subnet: sn}, nil
}

// allocIP returns key's address on network ni, reusing a stable assignment
// and filling holes left by released containers.
func allocIP(s *networkState, ni netInfo, key string) (string, error) {
	ip, err := allocIPOnce(s, ni, key)
	if err == nil {
		return ip, nil
	}
	// The pool is full. Detached entries (no veth) are only stable-IP
	// reservations for apps that are not running; reclaim them and retry.
	reclaimed := 0
	for k, r := range s.Containers {
		if k != key && r.VethHost == "" && r.Owner == "" && ni.Subnet.Contains(net.ParseIP(r.IP)) {
			delete(s.Containers, k)
			reclaimed++
		}
	}
	if reclaimed == 0 {
		return "", err
	}
	return allocIPOnce(s, ni, key)
}

func allocIPOnce(s *networkState, ni netInfo, key string) (string, error) {
	if rec, ok := s.Containers[key]; ok && rec.IP != "" && ni.Subnet.Contains(net.ParseIP(rec.IP)) {
		return rec.IP, nil
	}
	if ni.Default {
		// Legacy station0: sequential, as before, so upgraded hosts keep IPs.
		inUse := map[string]bool{}
		for _, r := range s.Containers {
			inUse[r.IP] = true
		}
		for tries := 0; tries < 65533; tries++ {
			if s.NextIdx > 65534 {
				s.NextIdx = 2
			}
			ip := idxToIP(s.NextIdx)
			s.NextIdx++
			if !inUse[ip] {
				s.Containers[key] = &netRecord{IP: ip}
				return ip, nil
			}
		}
		return "", fmt.Errorf("IP pool exhausted (10.88.0.0/16 full)")
	}
	inUse := map[string]bool{}
	for _, r := range s.Containers {
		inUse[r.IP] = true
	}
	base := ni.Subnet.IP.To4()
	for host := 2; host < 255; host++ {
		ip := net.IPv4(base[0], base[1], base[2], byte(host)).String()
		if !inUse[ip] {
			s.Containers[key] = &netRecord{IP: ip, Network: ni.Name}
			return ip, nil
		}
	}
	return "", fmt.Errorf("network %q is full (253 addresses)", ni.Name)
}

// allocOrReuseContainerIP is kept for the hidden _net-alloc command.
func allocOrReuseContainerIP(key string) (string, error) {
	var ip string
	err := withNetState(func(s *networkState) error {
		var err error
		ip, err = allocIP(s, defaultNet(), key)
		return err
	})
	return ip, err
}

// ─── public API ───────────────────────────────────────────────────────────────

// prepareNetworkEnv allocates the container address. Root defaults to bridge
// networking. Rootless callers default to loopback-only isolation.
func prepareNetworkEnv(rec *ContainerRecord) error {
	if rec.NetMode == "" {
		rec.NetMode = "bridge"
		if os.Getuid() != 0 {
			rec.NetMode = "none"
		}
	}
	switch rec.NetMode {
	case "none", "host":
		return nil
	case "bridge":
		if os.Getuid() != 0 {
			return fmt.Errorf("bridge requires root; use --net none for rootless isolation")
		}
	default:
		return fmt.Errorf("unsupported network mode %q", rec.NetMode)
	}
	rec.NetworkKey = containerNetworkKey(rec.App, rec.ID)
	var ni netInfo
	err := withNetState(func(s *networkState) error {
		var err error
		ni, err = lookupNetwork(s, rec.Network)
		if err != nil {
			return err
		}
		if r := s.Containers[rec.NetworkKey]; r != nil && ((r.Owner != "" && r.Owner != rec.ID) || r.VethHost != "") {
			return fmt.Errorf("network address for %q already reserved", rec.NetworkKey)
		}
		rec.IP, err = allocIP(s, ni, rec.NetworkKey)
		if err == nil {
			s.Containers[rec.NetworkKey].Owner = rec.ID
			rec.Network = ni.Name
		}
		return err
	})
	if err != nil {
		return err
	}
	rec.Gateway = ni.GW.String()
	rec.PrefixLen = ni.Prefix
	rec.Bridge = ni.Bridge
	return nil
}

// vethHostName derives a host-side interface name (≤15 bytes) that is unique
// per spawn, so an asynchronous delete of a previous run's pair can never
// remove a restarted container's new interface.
func vethHostName(id string) string {
	short := id
	if len(short) > 8 {
		short = short[:8]
	}
	return "vs" + short + randHex(2)
}

// The peer keeps its MAC when a service restarts on the same address.
// Different addresses on a bridge must never collide. First octet 02/06
// denotes local unicast, with disjoint gateway and endpoint spaces.
func bridgeMAC(bridge string) net.HardwareAddr {
	h := sha256.Sum256([]byte(stateBaseDir() + "\x00" + bridge))
	return net.HardwareAddr{0x06, h[0], h[1], h[2], h[3], h[4]}
}
func peerMAC(bridge string, ip net.IP) net.HardwareAddr {
	ip = ip.To4()
	h := sha256.Sum256([]byte(bridge))
	return net.HardwareAddr{0x02, h[0], ip[0], ip[1], ip[2], ip[3]}
}

// setupContainerNetwork creates the veth pair with its peer named eth0 already
// inside the container's network namespace. The container configures its own
// address and route (see configureContainerNet), so this is one netlink
// round trip on the host side.
func setupContainerNetwork(rec *ContainerRecord, pid int) (string, error) {
	ni := netInfo{Name: rec.Network, Bridge: firstNonEmptyStr(rec.Bridge, bridgeName)}
	if rec.Gateway != "" {
		ni.GW = net.ParseIP(rec.Gateway).To4()
		ni.Prefix = rec.PrefixLen
		_, ni.Subnet, _ = net.ParseCIDR(fmt.Sprintf("%s/%d", rec.Gateway, rec.PrefixLen))
	} else {
		ni = defaultNet()
		rec.Gateway, rec.PrefixLen, rec.Bridge = ni.GW.String(), ni.Prefix, ni.Bridge
	}
	expectedBridge := bridgeForNetwork(strings.TrimSpace(rec.Network))
	if rec.Network == "" || rec.Network == "bridge" || rec.Network == "default" {
		expectedBridge = bridgeName
	}
	// Bridge names derive from the state directory. A record that moved with a
	// storage migration still has the name from its old location.
	ni.Bridge, rec.Bridge = expectedBridge, expectedBridge
	if ni.Subnet == nil || ni.GW == nil {
		return "", fmt.Errorf("invalid network record for %s", rec.ID)
	}
	ip := net.ParseIP(rec.IP).To4()
	if ip == nil || !ni.Subnet.Contains(ip) {
		return "", fmt.Errorf("invalid container address for %s", rec.ID)
	}
	mac := peerMAC(ni.Bridge, ip)
	brIdx, err := ensureBridge(ni)
	if err != nil {
		return "", err
	}
	nl, err := nlDial()
	if err != nil {
		return "", err
	}
	defer nl.Close()
	host := vethHostName(rec.ID)
	err = nl.vethAdd(host, brIdx, 0, "eth0", pid, mac)
	if err == unix.EEXIST {
		host = vethHostName(rec.ID) // Never delete an interface merely because its name collides.
		err = nl.vethAdd(host, brIdx, 0, "eth0", pid, mac)
	}
	if err != nil {
		return "", fmt.Errorf("create veth pair: %w", err)
	}
	return host, withNetState(func(s *networkState) error {
		key := containerNetworkKey(rec.App, rec.ID)
		if r, ok := s.Containers[key]; ok {
			if r.IP != rec.IP || (r.Owner != "" && r.Owner != rec.ID) {
				return fmt.Errorf("reservation for %q changed", key)
			}
			r.Owner = rec.ID
			r.VethHost, r.VethPeer = host, "eth0"
		} else {
			// The run directory was lost, for example in a host restart.
			for other, r := range s.Containers {
				if r.IP == rec.IP {
					return fmt.Errorf("address %s now belongs to %q", rec.IP, other)
				}
			}
			if err := restoreNetworkDef(s, rec, ip); err != nil {
				return err
			}
			s.Containers[key] = &netRecord{IP: rec.IP, Owner: rec.ID, VethHost: host, VethPeer: "eth0", Network: rec.Network}
		}
		return nil
	})
}

// restoreNetworkDef recreates the definition of a container's named network
// after the run directory was lost. A reservation without its definition makes
// the whole state file invalid, and every later launch would fail.
func restoreNetworkDef(s *networkState, rec *ContainerRecord, ip net.IP) error {
	if rec.Network == "" || rec.Network == "default" || rec.Network == "bridge" {
		return nil
	}
	index := (int(ip[1])-89)*256 + int(ip[2])
	if ip[0] != 10 || index < 0 || index >= maxNamedNets {
		return fmt.Errorf("address %s is outside the named network range", rec.IP)
	}
	if d := s.Networks[rec.Network]; d != nil {
		if d.Index != index {
			return fmt.Errorf("network %q now uses another subnet than %s", rec.Network, rec.IP)
		}
		return nil
	}
	for name, d := range s.Networks {
		if d.Index == index {
			return fmt.Errorf("subnet of %s now belongs to network %q", rec.IP, name)
		}
	}
	s.Networks[rec.Network] = &netDef{Index: index, Bridge: bridgeForNetwork(rec.Network), Subnet: fmt.Sprintf("10.%d.%d.0/24", 89+index/256, index%256)}
	return nil
}

// waitPortForwarding returns once the bridge forwards frames to the container.
// The kernel enables a port from deferred link-state work that needs the
// global RTNL lock, so under parallel launches it can lag behind the
// container's exec. A frame sent before then is dropped: the first ARP request
// is lost and is only retried a full second later. The state is read over
// netlink, not sysfs, because /sys may show another network namespace.
func waitPortForwarding(host string, timeout time.Duration) error {
	nl, err := nlDial()
	if err != nil {
		return err
	}
	defer nl.Close()
	deadline := time.Now().Add(timeout)
	delay := 50 * time.Microsecond
	for {
		state, err := nl.bridgePortState(host)
		if err != nil {
			return fmt.Errorf("bridge port %s: %w", host, err)
		}
		if state == brStateForwarding {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("bridge port %s is not forwarding (state %d)", host, state)
		}
		time.Sleep(delay)
		delay = min(delay*2, time.Millisecond)
	}
}

// configureContainerNet runs inside the container's network namespace (in
// container init, before pivot_root) and brings up lo and eth0.
func configureContainerNet(ip string, prefix int, gw string) error {
	nl, err := nlDial()
	if err != nil {
		return err
	}
	defer nl.Close()
	if lo, err := linkIndex("lo"); err == nil {
		if err := nl.linkUp(lo); err != nil {
			return fmt.Errorf("lo up: %w", err)
		}
	}
	if ip == "" {
		return nil // net=none: loopback only
	}
	eth, err := linkIndex("eth0")
	if err != nil {
		// Some kernels ignore the requested peer name. Find the only other link.
		ifs, _ := net.Interfaces()
		for _, i := range ifs {
			if i.Flags&net.FlagLoopback == 0 {
				eth = int32(i.Index)
				_ = nl.linkRename(eth, "eth0")
				err = nil
				break
			}
		}
		if err != nil {
			return fmt.Errorf("container interface not found: %w", err)
		}
	}
	if err := nl.addrAdd(eth, net.ParseIP(ip), prefix); err != nil {
		return fmt.Errorf("addr add: %w", err)
	}
	if err := nl.linkUp(eth); err != nil {
		return fmt.Errorf("eth0 up: %w", err)
	}
	if gw != "" {
		if err := nl.defaultRoute(eth, net.ParseIP(gw)); err != nil {
			return fmt.Errorf("default route: %w", err)
		}
	}
	return nil
}

// teardownContainerNetwork releases the address. The veth pair disappears
// with the container's namespace; deleting the host side is only needed when
// a namespace is still pinned, and is idempotent.
func teardownContainerNetwork(rec *ContainerRecord) {
	detachNetwork(rec, containerNetworkKey(rec.App, rec.ID) == strings.TrimSpace(rec.ID))
}

// pauseContainerNetwork precedes an automatic restart. The address stays
// reserved, or another container could take it before the restart finishes.
func pauseContainerNetwork(rec *ContainerRecord) { detachNetwork(rec, false) }

// forgetContainerNetwork is for permanent removal. Automatic restarts retain
// the reservation so that a running proxy keeps reaching its upstream.
func forgetContainerNetwork(rec *ContainerRecord) { detachNetwork(rec, true) }

func detachNetwork(rec *ContainerRecord, forget bool) {
	if rec == nil || rec.NetMode != "bridge" || rec.IP == "" {
		return
	}
	key := containerNetworkKey(rec.App, rec.ID)
	if err := withNetState(func(s *networkState) error {
		if r := s.Containers[key]; r != nil && r.IP == rec.IP && (r.Owner == "" || r.Owner == rec.ID) {
			if forget {
				delete(s.Containers, key)
			} else {
				r.VethHost, r.VethPeer = "", ""
			}
		}
		return nil
	}); err != nil {
		warnOnce("station: release network: " + err.Error())
	}
	// The kernel destroys the peer when the isolated network namespace
	// exits. Never asynchronously delete a link by name after reuse.
	if rec.PortForward {
		removePortForward(rec.Port, rec.IP)
	}
}

// releaseContainerAddress frees a stable per-app address (used when an app is
// removed entirely, not when a container restarts).
func releaseContainerAddress(key string) {
	_ = withNetState(func(s *networkState) error {
		delete(s.Containers, key)
		return nil
	})
}

// ─── bridge setup ─────────────────────────────────────────────────────────────

var (
	bridgeMu    sync.Mutex
	bridgeReady = map[string]int32{}
)

// Re-adopt only a bridge this installation marked at creation. A name
// match alone is insufficient, especially for station0 and stale records.
func verifyBridge(name string, index int32) error {
	link, err := net.InterfaceByIndex(int(index))
	if err != nil {
		return err
	}
	if link.Name != name || !bytes.Equal(link.HardwareAddr, bridgeMAC(name)) {
		return fmt.Errorf("bridge %s belongs to another installation or is unmarked; use a separate named network or migrate the old bridge while offline", name)
	}
	return nil
}

// ensureBridge creates the bridge on first use. Later calls cost one ioctl.
func ensureBridge(ni netInfo) (int32, error) {
	bridgeMu.Lock()
	defer bridgeMu.Unlock()
	if idx, ok := bridgeReady[ni.Bridge]; ok {
		if cur, err := linkIndex(ni.Bridge); err == nil && cur == idx {
			return idx, nil
		}
		delete(bridgeReady, ni.Bridge)
	}
	nl, err := nlDial()
	if err != nil {
		return 0, err
	}
	defer nl.Close()
	idx, err := linkIndex(ni.Bridge)
	if err != nil {
		if err := nl.bridgeAdd(ni.Bridge); err != nil {
			return 0, fmt.Errorf("create bridge %s: %w", ni.Bridge, err)
		}
		if idx, err = linkIndex(ni.Bridge); err != nil {
			return 0, fmt.Errorf("bridge %s: %w", ni.Bridge, err)
		}
	} else if err := verifyBridge(ni.Bridge, idx); err != nil {
		return 0, err
	}
	if err := nl.addrAdd(idx, ni.GW, ni.Prefix); err != nil {
		return 0, fmt.Errorf("assign %s/%d to %s: %w", ni.GW, ni.Prefix, ni.Bridge, err)
	}
	if err := nl.linkUp(idx); err != nil {
		return 0, fmt.Errorf("bring up %s: %w", ni.Bridge, err)
	}
	if err := configureBridgeEgress(ni); err != nil {
		return 0, err
	}
	bridgeReady[ni.Bridge] = idx
	return idx, nil
}

var warned sync.Map

func warnOnce(msg string) {
	if _, loaded := warned.LoadOrStore(msg, true); !loaded {
		fmt.Fprintln(os.Stderr, msg)
	}
}

// ─── helpers ──────────────────────────────────────────────────────────────────

var (
	iptablesOnce sync.Once
	iptablesBin  string
)

// iptablesPath resolves iptables from fixed system locations only. Searching
// $PATH on WSL walks ~50 Windows directories over 9P and cost 60 ms per
// missing lookup.
func iptablesPath() string {
	iptablesOnce.Do(func() {
		for _, p := range []string{"/usr/sbin/iptables", "/sbin/iptables", "/usr/bin/iptables", "/bin/iptables"} {
			if fi, err := os.Stat(p); err == nil && !fi.IsDir() {
				iptablesBin = p
				return
			}
		}
	})
	return iptablesBin
}

func iptablesRun(args ...string) error {
	bin := iptablesPath()
	if bin == "" {
		return fmt.Errorf("iptables not installed")
	}
	out, err := exec.Command(bin, append([]string{"-w", "5"}, args...)...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("iptables %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return nil
}

// ─── localhost port forwarding (opt-in) ──────────────────────────────────────

// addPortForward makes 127.0.0.1:port reach a bridge container. The edge
// proxy dials container IPs directly, so this is only needed for clients
// that insist on localhost; it is off the default run path.
func addPortForward(port int, containerIP string) error {
	if port < 1 || port > 65535 || net.ParseIP(containerIP).To4() == nil {
		return fmt.Errorf("invalid localhost forward")
	}
	if iptablesPath() == "" {
		return fmt.Errorf("iptables not installed; use Station publish instead")
	}
	if b, err := os.ReadFile("/proc/sys/net/ipv4/conf/all/route_localnet"); err != nil || strings.TrimSpace(string(b)) != "1" {
		return fmt.Errorf("route_localnet disabled; use Station publish instead")
	}
	return applyPortForward(port, containerIP, false)
}

// Tag both rules so cleanup never removes a pre-existing administrator rule.
func applyPortForward(port int, ip string, remove bool) error {
	dport := strconv.Itoa(port)
	tag := fmt.Sprintf("station-forward-%x", sha256.Sum256([]byte(stateBaseDir()+"\x00"+ip+":"+dport)))
	rules := [][]string{
		{"POSTROUTING", "-p", "tcp", "-s", "127.0.0.1", "-d", ip, "--dport", dport, "-j", "MASQUERADE"},
		{"OUTPUT", "-p", "tcp", "-d", "127.0.0.1", "--dport", dport, "-j", "DNAT", "--to-destination", ip + ":" + dport},
	}
	run := func(op string, r []string) error {
		return iptablesRun(append([]string{"-t", "nat", op, r[0], "-m", "comment", "--comment", tag}, r[1:]...)...)
	}
	if remove {
		for i := len(rules) - 1; i >= 0; i-- {
			if run("-C", rules[i]) == nil {
				if err := run("-D", rules[i]); err != nil {
					return err
				}
			}
		}
		return nil
	}
	var added [][]string
	for _, r := range rules {
		if run("-C", r) == nil {
			continue
		}
		if err := run("-A", r); err != nil {
			for _, a := range added {
				_ = run("-D", a)
			}
			return err
		}
		added = append(added, r)
	}
	return nil
}

func removePortForward(port int, containerIP string) {
	if port < 1 || port > 65535 || net.ParseIP(containerIP).To4() == nil || iptablesPath() == "" {
		return
	}
	if err := applyPortForward(port, containerIP, true); err != nil {
		warnOnce("station: localhost forwarding cleanup: " + err.Error())
	}
}

// removeUnusedNetworks deletes named-network bridges that no container uses
// and forgets their subnets. The default station0 bridge is kept. Returns
// the names removed.
func removeUnusedNetworks() ([]string, error) { return pruneNetworks("") }

func removeUnusedNetworkByName(name string) error {
	name = strings.TrimSpace(name)
	if name == "" || name == "default" || name == "bridge" {
		return fmt.Errorf("explicit named bridge required")
	}
	_, err := pruneNetworks(name)
	return err
}

func pruneNetworks(only string) ([]string, error) {
	var removed []string
	err := withNetState(func(s *networkState) error {
		// Drop stable-IP reservations of apps that no longer have any
		// container record. A network is in use while a container is
		// attached (has a veth); other entries go away with the network.
		known := map[string]bool{}
		for _, rec := range allRecords() {
			known[rec.ID] = true
			known[containerNetworkKey(rec.App, rec.ID)] = true
		}
		for key, c := range s.Containers {
			if (only == "" || only == c.Network) && c.VethHost == "" && c.Owner == "" && !known[key] {
				delete(s.Containers, key)
			}
		}
		inUse := map[string]bool{}
		for _, c := range s.Containers {
			if c.VethHost != "" || c.Owner != "" {
				inUse[c.Network] = true
			}
		}
		nl, err := nlDial()
		if err != nil {
			return err
		}
		defer nl.Close()
		for name, def := range s.Networks {
			if only != "" && only != name {
				continue
			}
			if inUse[name] {
				if only != "" {
					return fmt.Errorf("network %q still in use", only)
				}
				continue
			}
			if idx, err := linkIndex(def.Bridge); err == nil {
				if err := verifyBridge(def.Bridge, idx); err != nil {
					return err
				}
				if err := nl.linkDel(def.Bridge); err != nil {
					return fmt.Errorf("delete bridge %s: %w", def.Bridge, err)
				}
			}
			if err := pruneBridgeRules(def.Bridge, def.Subnet); err != nil {
				return err
			}
			bridgeMu.Lock()
			delete(bridgeReady, def.Bridge)
			bridgeMu.Unlock()
			delete(s.Networks, name)
			for key, c := range s.Containers {
				if c.Network == name {
					delete(s.Containers, key)
				}
			}
			removed = append(removed, name)
		}
		return nil
	})
	sort.Strings(removed)
	return removed, err
}

func netAllocCmd(key string) {
	ip, err := allocOrReuseContainerIP(strings.TrimSpace(key))
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	fmt.Print(ip)
}
