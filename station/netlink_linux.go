//go:build linux

package main

// Minimal rtnetlink client.
//
// Station used to configure every container network by spawning ip(8) and
// nsenter(1) about fourteen times per container. Each spawn costs 1.7–5 ms on
// WSL2, and moving a veth peer between namespaces after creation cost a
// further ~42 ms. This file talks to the kernel directly instead. A veth pair
// is created with its peer already inside the container's namespace, and the
// container configures its own side, so no interface ever moves namespaces.
//
// Only the handful of messages Station needs are implemented: link
// create/delete/up, address add and default route add.

import (
	"encoding/binary"
	"fmt"
	"net"
	"sync/atomic"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

var nlSeq atomic.Uint32

type nlConn struct {
	fd int
}

func nlDial() (*nlConn, error) {
	fd, err := unix.Socket(unix.AF_NETLINK, unix.SOCK_RAW|unix.SOCK_CLOEXEC, unix.NETLINK_ROUTE)
	if err != nil {
		return nil, fmt.Errorf("netlink socket: %w", err)
	}
	if err := unix.Bind(fd, &unix.SockaddrNetlink{Family: unix.AF_NETLINK}); err != nil {
		unix.Close(fd)
		return nil, fmt.Errorf("netlink bind: %w", err)
	}
	return &nlConn{fd: fd}, nil
}

func (c *nlConn) Close() { unix.Close(c.fd) }

// request sends one message and waits for the kernel's ACK.
func (c *nlConn) request(typ uint16, flags uint16, body []byte) error {
	return c.exchange(typ, flags, body, nil)
}

// exchange also passes every data message received before the ACK to reply.
func (c *nlConn) exchange(typ uint16, flags uint16, body []byte, reply func(typ uint16, body []byte)) error {
	seq := nlSeq.Add(1)
	msg := make([]byte, unix.NLMSG_HDRLEN, unix.NLMSG_HDRLEN+len(body))
	msg = append(msg, body...)
	binary.NativeEndian.PutUint32(msg[0:4], uint32(len(msg)))
	binary.NativeEndian.PutUint16(msg[4:6], typ)
	binary.NativeEndian.PutUint16(msg[6:8], flags|unix.NLM_F_REQUEST|unix.NLM_F_ACK)
	binary.NativeEndian.PutUint32(msg[8:12], seq)
	if err := unix.Sendto(c.fd, msg, 0, &unix.SockaddrNetlink{Family: unix.AF_NETLINK}); err != nil {
		return fmt.Errorf("netlink send: %w", err)
	}
	buf := make([]byte, 8192)
	for {
		n, _, err := unix.Recvfrom(c.fd, buf, 0)
		if err != nil {
			if err == unix.EINTR {
				continue
			}
			return fmt.Errorf("netlink recv: %w", err)
		}
		b := buf[:n]
		for len(b) >= unix.NLMSG_HDRLEN {
			l := binary.NativeEndian.Uint32(b[0:4])
			t := binary.NativeEndian.Uint16(b[4:6])
			s := binary.NativeEndian.Uint32(b[8:12])
			if l < unix.NLMSG_HDRLEN || int(l) > len(b) {
				return fmt.Errorf("netlink: malformed reply")
			}
			if s == seq && t == unix.NLMSG_ERROR {
				code := int32(binary.NativeEndian.Uint32(b[unix.NLMSG_HDRLEN : unix.NLMSG_HDRLEN+4]))
				if code == 0 {
					return nil
				}
				return syscall.Errno(-code)
			}
			if s == seq && reply != nil {
				reply(t, b[unix.NLMSG_HDRLEN:l])
			}
			b = b[min(nlAlign(int(l)), len(b)):]
		}
	}
}

func nlAlign(n int) int { return (n + 3) &^ 3 }

// attrs builds a netlink attribute list.
type attrs struct{ b []byte }

func (a *attrs) add(typ uint16, data []byte) {
	l := unix.SizeofRtAttr + len(data)
	h := make([]byte, unix.SizeofRtAttr)
	binary.NativeEndian.PutUint16(h[0:2], uint16(l))
	binary.NativeEndian.PutUint16(h[2:4], typ)
	a.b = append(a.b, h...)
	a.b = append(a.b, data...)
	for len(a.b)%4 != 0 {
		a.b = append(a.b, 0)
	}
}

func (a *attrs) str(typ uint16, s string) { a.add(typ, append([]byte(s), 0)) }

func (a *attrs) u32(typ uint16, v uint32) {
	b := make([]byte, 4)
	binary.NativeEndian.PutUint32(b, v)
	a.add(typ, b)
}

func (a *attrs) nest(typ uint16, fn func(*attrs)) {
	var in attrs
	fn(&in)
	a.add(typ|unix.NLA_F_NESTED, in.b)
}

func ifinfo(index int32, flags, change uint32) []byte {
	m := unix.IfInfomsg{Family: unix.AF_UNSPEC, Index: index, Flags: flags, Change: change}
	return (*[unix.SizeofIfInfomsg]byte)(unsafe.Pointer(&m))[:]
}

// linkIndex resolves an interface name in the caller's network namespace
// without dumping every link (which would be O(n) in the container count).
func linkIndex(name string) (int32, error) {
	fd, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return 0, err
	}
	defer unix.Close(fd)
	ifr, err := unix.NewIfreq(name)
	if err != nil {
		return 0, err
	}
	if err := unix.IoctlIfreq(fd, unix.SIOCGIFINDEX, ifr); err != nil {
		return 0, err
	}
	return int32(ifr.Uint32()), nil
}

func (c *nlConn) linkUp(index int32) error {
	return c.request(unix.RTM_NEWLINK, 0, ifinfo(index, unix.IFF_UP, unix.IFF_UP))
}

func (c *nlConn) linkDel(name string) error {
	idx, err := linkIndex(name)
	if err != nil {
		return err
	}
	return c.request(unix.RTM_DELLINK, 0, ifinfo(idx, 0, 0))
}

func (c *nlConn) linkRename(index int32, name string) error {
	body := ifinfo(index, 0, 0)
	var a attrs
	a.str(unix.IFLA_IFNAME, name)
	return c.request(unix.RTM_NEWLINK, 0, append(body, a.b...))
}

func (c *nlConn) bridgeAdd(name string) error {
	var a attrs
	a.str(unix.IFLA_IFNAME, name)
	// Pin the gateway MAC so adding and removing veths cannot change it.
	a.add(unix.IFLA_ADDRESS, bridgeMAC(name))
	a.nest(unix.IFLA_LINKINFO, func(li *attrs) { li.str(unix.IFLA_INFO_KIND, "bridge") })
	return c.request(unix.RTM_NEWLINK, unix.NLM_F_CREATE|unix.NLM_F_EXCL, append(ifinfo(0, 0, 0), a.b...))
}

// vethAdd creates hostName attached to master (and up), with its peer named
// peerName created directly inside the network namespace of peerPID.
func (c *nlConn) vethAdd(hostName string, master int32, mtu uint32, peerName string, peerPID int, peerMAC net.HardwareAddr) error {
	var a attrs
	a.str(unix.IFLA_IFNAME, hostName)
	if master > 0 {
		a.u32(unix.IFLA_MASTER, uint32(master))
	}
	if mtu > 0 {
		a.u32(unix.IFLA_MTU, mtu)
	}
	a.nest(unix.IFLA_LINKINFO, func(li *attrs) {
		li.str(unix.IFLA_INFO_KIND, "veth")
		li.nest(unix.IFLA_INFO_DATA, func(d *attrs) {
			var peer attrs
			peer.str(unix.IFLA_IFNAME, peerName)
			peer.add(unix.IFLA_ADDRESS, peerMAC)
			peer.u32(unix.IFLA_NET_NS_PID, uint32(peerPID))
			if mtu > 0 {
				peer.u32(unix.IFLA_MTU, mtu)
			}
			d.add(1 /* VETH_INFO_PEER */, append(ifinfo(0, 0, 0), peer.b...))
		})
	})
	body := append(ifinfo(0, unix.IFF_UP, unix.IFF_UP), a.b...)
	return c.request(unix.RTM_NEWLINK, unix.NLM_F_CREATE|unix.NLM_F_EXCL, body)
}

func (c *nlConn) addrAdd(index int32, ip net.IP, prefix int) error {
	ip4 := ip.To4()
	if ip4 == nil {
		return fmt.Errorf("only IPv4 addresses are supported: %s", ip)
	}
	m := unix.IfAddrmsg{Family: unix.AF_INET, Prefixlen: uint8(prefix), Index: uint32(index)}
	body := append([]byte(nil), (*[unix.SizeofIfAddrmsg]byte)(unsafe.Pointer(&m))[:]...)
	var a attrs
	a.add(unix.IFA_LOCAL, ip4)
	a.add(unix.IFA_ADDRESS, ip4)
	err := c.request(unix.RTM_NEWADDR, unix.NLM_F_CREATE|unix.NLM_F_EXCL, append(body, a.b...))
	if err == unix.EEXIST {
		return nil
	}
	return err
}

func (c *nlConn) defaultRoute(index int32, gw net.IP) error {
	m := unix.RtMsg{
		Family:   unix.AF_INET,
		Table:    unix.RT_TABLE_MAIN,
		Protocol: unix.RTPROT_BOOT,
		Scope:    unix.RT_SCOPE_UNIVERSE,
		Type:     unix.RTN_UNICAST,
	}
	body := append([]byte(nil), (*[unix.SizeofRtMsg]byte)(unsafe.Pointer(&m))[:]...)
	var a attrs
	a.add(unix.RTA_GATEWAY, gw.To4())
	a.u32(unix.RTA_OIF, uint32(index))
	err := c.request(unix.RTM_NEWROUTE, unix.NLM_F_CREATE|unix.NLM_F_EXCL, append(body, a.b...))
	if err == unix.EEXIST {
		return nil
	}
	return err
}

const brStateForwarding = 3

// bridgePortState returns the forwarding state of a bridge port. ENODEV means
// the interface no longer exists.
func (c *nlConn) bridgePortState(name string) (uint8, error) {
	var a attrs
	a.str(unix.IFLA_IFNAME, name)
	var slave []byte
	err := c.exchange(unix.RTM_GETLINK, 0, append(ifinfo(0, 0, 0), a.b...), func(typ uint16, body []byte) {
		if typ == unix.RTM_NEWLINK && len(body) >= unix.SizeofIfInfomsg {
			info := findAttr(body[unix.SizeofIfInfomsg:], unix.IFLA_LINKINFO)
			slave = findAttr(findAttr(info, unix.IFLA_INFO_SLAVE_DATA), 1 /* IFLA_BRPORT_STATE */)
		}
	})
	if err != nil {
		return 0, err
	}
	if len(slave) < 1 {
		return 0, fmt.Errorf("%s is not a bridge port", name)
	}
	return slave[0], nil
}

// findAttr returns the payload of the first attribute of the given type.
func findAttr(b []byte, typ uint16) []byte {
	for len(b) >= unix.SizeofRtAttr {
		n := int(binary.NativeEndian.Uint16(b))
		if n < unix.SizeofRtAttr || n > len(b) {
			return nil
		}
		if binary.NativeEndian.Uint16(b[2:])&^(unix.NLA_F_NESTED|unix.NLA_F_NET_BYTEORDER) == typ {
			return b[unix.SizeofRtAttr:n]
		}
		b = b[min(nlAlign(n), len(b)):]
	}
	return nil
}
