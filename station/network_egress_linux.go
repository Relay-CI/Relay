package main

import (
	"crypto/sha256"
	"fmt"
	"net"
	"os"
	"strings"

	"github.com/google/nftables"
	"github.com/google/nftables/binaryutil"
	"github.com/google/nftables/expr"
)

// A private table per bridge keeps the entire filter + NAT update atomic.
// No ACCEPT verdict bypasses an administrator's policy. The only verdict
// used for filtering is DROP. Never flush a table, chain or the ruleset.
func nftTableName(ni netInfo) string {
	id := sha256.Sum256([]byte(stateBaseDir() + "\x00" + ni.Bridge + "\x00" + ni.Subnet.String()))
	return fmt.Sprintf("station_%x", id[:12])
}

func nftMatchInterface(key expr.MetaKey, op expr.CmpOp, name string) []expr.Any {
	data := []byte(name + "\x00")
	if name == netBridgePrefix {
		data = []byte(name)
	} // nft wildcard suffix
	return []expr.Any{&expr.Meta{Key: key, Register: 1}, &expr.Cmp{Op: op, Register: 1, Data: data}}
}

func nftBridgeRules(table *nftables.Table, ni netInfo) []*nftables.Rule {
	fwd := &nftables.Chain{Name: "isolate", Table: table, Hooknum: nftables.ChainHookForward, Priority: nftables.ChainPriorityFilter, Type: nftables.ChainTypeFilter}
	nat := &nftables.Chain{Name: "egress", Table: table, Hooknum: nftables.ChainHookPostrouting, Priority: nftables.ChainPriorityNATSource, Type: nftables.ChainTypeNAT}
	var rules []*nftables.Rule
	add := func(chain *nftables.Chain, groups ...[]expr.Any) {
		r := &nftables.Rule{Table: table, Chain: chain, UserData: []byte(table.Name)}
		for _, g := range groups {
			r.Exprs = append(r.Exprs, g...)
		}
		rules = append(rules, r)
	}
	in := nftMatchInterface(expr.MetaKeyIIFNAME, expr.CmpOpEq, ni.Bridge)
	out := nftMatchInterface(expr.MetaKeyOIFNAME, expr.CmpOpEq, ni.Bridge)
	leaving := nftMatchInterface(expr.MetaKeyOIFNAME, expr.CmpOpNeq, ni.Bridge)
	entering := nftMatchInterface(expr.MetaKeyIIFNAME, expr.CmpOpNeq, ni.Bridge)
	drop := []expr.Any{&expr.Verdict{Kind: expr.VerdictDrop}}
	src := func(op expr.CmpOp) []expr.Any {
		return []expr.Any{
			&expr.Payload{DestRegister: 1, Base: expr.PayloadBaseNetworkHeader, Offset: 12, Len: 4},
			&expr.Bitwise{SourceRegister: 1, DestRegister: 1, Len: 4, Mask: ni.Subnet.Mask, Xor: make([]byte, 4)},
			&expr.Cmp{Op: op, Register: 1, Data: ni.Subnet.IP.To4()},
		}
	}
	add(fwd, in, leaving, src(expr.CmpOpNeq), drop)
	for _, other := range []string{netBridgePrefix, bridgeName} {
		add(fwd, in, leaving, nftMatchInterface(expr.MetaKeyOIFNAME, expr.CmpOpEq, other), drop)
	}
	// Only responses may be routed in. Same-bridge L2 and host-originated
	// connections (readiness, proxy and exec) never match this drop rule.
	add(fwd, out, entering, []expr.Any{
		&expr.Ct{Register: 1, Key: expr.CtKeySTATE},
		&expr.Bitwise{SourceRegister: 1, DestRegister: 1, Len: 4, Mask: binaryutil.NativeEndian.PutUint32(expr.CtStateBitESTABLISHED | expr.CtStateBitRELATED), Xor: make([]byte, 4)},
		&expr.Cmp{Op: expr.CmpOpEq, Register: 1, Data: make([]byte, 4)},
	}, drop)
	add(nat, in, leaving, src(expr.CmpOpEq), []expr.Any{&expr.Masq{}})
	return rules
}

func configureNFT(ni netInfo, remove bool) error {
	c := &nftables.Conn{}
	name := nftTableName(ni)
	tables, err := c.ListTablesOfFamily(nftables.TableFamilyIPv4)
	if err != nil {
		return err
	}
	for _, table := range tables {
		if table.Name != name {
			continue
		}
		if err := verifyNFT(c, table, ni); err != nil {
			return err
		}
		if remove {
			c.DelTable(table)
			return c.Flush()
		}
		return nil
	}
	if remove {
		return nil
	}
	table := c.CreateTable(&nftables.Table{Family: nftables.TableFamilyIPv4, Name: name})
	var last *nftables.Chain
	for _, r := range nftBridgeRules(table, ni) {
		if r.Chain != last {
			c.AddChain(r.Chain)
			last = r.Chain
		}
		c.AddRule(r)
	}
	return c.Flush()
}

// Refuse to adopt or delete a table somebody else owns or has modified.
func verifyNFT(c *nftables.Conn, table *nftables.Table, ni netInfo) error {
	chains, err := c.ListChainsOfTableFamily(table.Family)
	if err != nil {
		return err
	}
	expected := nftBridgeRules(table, ni)
	n := 0
	for _, ch := range chains {
		if ch.Table.Name != table.Name {
			continue
		}
		n++
		rules, err := c.GetRules(table, ch)
		if err != nil {
			return err
		}
		count := 0
		for _, r := range expected {
			if r.Chain.Name == ch.Name {
				count++
			}
		}
		if count == 0 || len(rules) != count {
			return fmt.Errorf("unexpected chain or rule count in %s", table.Name)
		}
		for _, r := range rules {
			if string(r.UserData) != table.Name {
				return fmt.Errorf("foreign rule in %s", table.Name)
			}
		}
	}
	if n != 2 {
		return fmt.Errorf("invalid Station chain count in %s", table.Name)
	}
	return nil
}

// forwardDropPolicy returns the host chain that drops forwarded packets by
// default, or "". Docker sets this policy on native Linux hosts. A drop is
// final in nftables, so no rule in Station's own table can undo it.
func forwardDropPolicy() string {
	chains, err := (&nftables.Conn{}).ListChainsOfTableFamily(nftables.TableFamilyIPv4)
	if err != nil {
		return ""
	}
	for _, ch := range chains {
		if ch.Hooknum != nil && *ch.Hooknum == *nftables.ChainHookForward && ch.Policy != nil && *ch.Policy == nftables.ChainPolicyDrop {
			return ch.Table.Name + "/" + ch.Name
		}
	}
	return ""
}

// Relay-managed builds handle Docker's default policy in allowBuildForwarding.
func warnForwardDrop(ni netInfo) {
	if strings.HasPrefix(ni.Name, "station-build-") && os.Getenv("STATION_BUILD_FORWARD") == "auto" {
		return
	}
	chain := forwardDropPolicy()
	if chain == "" {
		return
	}
	target := "FORWARD"
	if _, err := net.InterfaceByName("docker0"); err == nil {
		target = "DOCKER-USER"
	}
	warnOnce(fmt.Sprintf("station: host firewall chain %s drops forwarded packets by default, so containers on %s may have no outbound or container-to-container traffic. "+
		"Unless a rule already admits it, run: iptables -I %s -i %s -j ACCEPT; iptables -I %s -o %s -m conntrack --ctstate RELATED,ESTABLISHED -j ACCEPT",
		chain, ni.Bridge, target, ni.Bridge, target, ni.Bridge))
}

func setBridgeForwarding(ni netInfo, enabled bool) error {
	path := "/proc/sys/net/ipv4/conf/" + ni.Bridge + "/forwarding"
	value := "0"
	if enabled {
		value = "1"
	}
	return os.WriteFile(path, []byte(value), 0644)
}

// Never change ip_forward, route_localnet or a host interface. Return
// an explicit error when the operator required a particular backend.
func configureBridgeEgress(ni netInfo) error {
	if err := setBridgeForwarding(ni, false); err != nil {
		return fmt.Errorf("disable bridge forwarding: %w", err)
	}
	if err := os.WriteFile("/proc/sys/net/ipv6/conf/"+ni.Bridge+"/forwarding", []byte("0"), 0644); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("disable bridge IPv6 forwarding: %w", err)
	}
	mode := strings.TrimSpace(os.Getenv("STATION_EGRESS"))
	switch mode {
	case "0", "off":
		return nil
	case "", "auto", "1", "nftables", "iptables":
	default:
		return fmt.Errorf("invalid STATION_EGRESS %q (auto, nftables, iptables, 1, 0)", mode)
	}
	auto := mode == "" || mode == "auto"
	failure := func(err error) error {
		if !auto {
			return err
		}
		warnOnce("station: egress unavailable, bridge isolated: " + err.Error())
		return nil
	}
	if b, err := os.ReadFile("/proc/sys/net/ipv4/ip_forward"); err != nil || strings.TrimSpace(string(b)) != "1" {
		return failure(fmt.Errorf("IPv4 routing disabled on host; ask the host administrator to provision forwarding or set STATION_EGRESS=0 for offline networks"))
	}
	var err error
	if mode != "iptables" {
		err = configureNFT(ni, false)
	}
	if mode == "iptables" || (mode != "nftables" && err != nil && iptablesPath() != "") {
		err = configureIPTables(ni, false)
	}
	if err != nil {
		return failure(fmt.Errorf("install bridge NAT/isolation: %w", err))
	}
	if strings.HasPrefix(ni.Name, "station-build-") || !allowEgressForward(ni) {
		warnForwardDrop(ni)
	}
	return setBridgeForwarding(ni, true)
}

// Legacy fallback installs only bridge-scoped, tagged rules. A failed
// installation never enables forwarding on the bridge.
func configureIPTables(ni netInfo, remove bool) error {
	b := ni.Bridge
	subnet := ni.Subnet.String()
	rules := [][]string{
		{"-i", b, "!", "-s", subnet, "-j", "DROP"},
		{"-i", b, "-o", netBridgePrefix + "+", "!", "-d", subnet, "-j", "DROP"},
		{"-i", b, "-o", bridgeName, "-j", "DROP"},
		{"!", "-i", b, "-o", b, "-m", "conntrack", "!", "--ctstate", "ESTABLISHED,RELATED", "-j", "DROP"},
		{"-s", subnet, "!", "-o", b, "-j", "MASQUERADE"},
	}
	// Match other Station subnets, never same-bridge L2 traffic.
	if b == bridgeName {
		rules = append(rules[:2], rules[3:]...)
	}
	for i, r := range rules {
		table, chain := "filter", "FORWARD"
		if i == len(rules)-1 {
			table, chain = "nat", "POSTROUTING"
		}
		args := append([]string{"-m", "comment", "--comment", nftTableName(ni)}, r...)
		run := func(op string) error { return iptablesRun(append([]string{"-t", table, op, chain}, args...)...) }
		exists := run("-C") == nil
		if remove && exists {
			if err := run("-D"); err != nil {
				return err
			}
		}
		if !remove && !exists {
			if err := run("-I"); err != nil {
				return err
			}
		}
	}
	return nil
}

func pruneBridgeRules(bridge, subnet string) error {
	_, sn, err := net.ParseCIDR(subnet)
	if err != nil {
		return err
	}
	ni := netInfo{Bridge: bridge, Subnet: sn}
	if os.Getenv("STATION_EGRESS") == "0" || os.Getenv("STATION_EGRESS") == "off" {
		return nil
	}
	if err := configureNFT(ni, true); err != nil {
		warnOnce("station: nft cleanup: " + err.Error())
	}
	if iptablesPath() != "" {
		if err := removeEgressForward(bridge, subnet); err != nil {
			warnOnce("station: forward rule cleanup: " + err.Error())
		}
		return configureIPTables(ni, true)
	}
	return nil
}
