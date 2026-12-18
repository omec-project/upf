// SPDX-FileCopyrightText: 2026 The Linux Foundation
// SPDX-License-Identifier: Apache-2.0

package kernel

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"sync"
	"syscall"

	"github.com/omec-project/upf-epc/pkg/routectl"
	"github.com/vishvananda/netlink"
	"golang.org/x/net/ipv4"
	"golang.org/x/sys/unix"
)

// discardPort is the port probes are sent to (RFC 863): nothing listens
// there, and a host that answers at all answers the ARP request first.
const discardPort = 9

// Kernel implements routectl.Kernel on the current network namespace.
type Kernel struct {
	mu    sync.Mutex
	probe *ipv4.PacketConn
}

var _ routectl.Kernel = (*Kernel)(nil)

// New returns the kernel of the current network namespace.
func New() *Kernel {
	return &Kernel{}
}

// Close releases the probe socket.
func (k *Kernel) Close() error {
	k.mu.Lock()
	defer k.mu.Unlock()

	if k.probe == nil {
		return nil
	}

	err := k.probe.Close()
	k.probe = nil

	return err
}

// Dump returns the IPv4 routes in the main table, on every interface, and
// the IPv4 neighbors on ifaces. A dump the kernel changed while it was
// being read fails, and the reconcile that asked for it is retried.
func (k *Kernel) Dump(_ context.Context, ifaces []string) ([]routectl.KernelRoute, []routectl.Neighbor, error) {
	links, err := netlink.LinkList()
	if err != nil {
		return nil, nil, fmt.Errorf("listing links: %w", err)
	}

	names := make(map[int]string, len(links))
	indexes := make(map[string]int, len(links))

	for _, l := range links {
		names[l.Attrs().Index] = l.Attrs().Name
		indexes[l.Attrs().Name] = l.Attrs().Index
	}

	// Routes come in the kernel's order, which decides ties.
	nlRoutes, err := netlink.RouteListFiltered(netlink.FAMILY_V4,
		&netlink.Route{Table: unix.RT_TABLE_MAIN}, netlink.RT_FILTER_TABLE)
	if err != nil {
		return nil, nil, fmt.Errorf("dumping routes: %w", err)
	}

	routes := make([]routectl.KernelRoute, 0, len(nlRoutes))

	for _, r := range nlRoutes {
		if kr, ok := convertRoute(r, names); ok {
			routes = append(routes, kr)
		}
	}

	var neighbors []routectl.Neighbor

	for _, iface := range slices.Compact(slices.Sorted(slices.Values(ifaces))) {
		index, ok := indexes[iface]
		if !ok {
			// An interface that doesn't exist has no routes either; the
			// controller puts its default on the drop gate.
			continue
		}

		nlNeighs, err := netlink.NeighList(index, netlink.FAMILY_V4)
		if err != nil {
			return nil, nil, fmt.Errorf("dumping neighbors on %s: %w", iface, err)
		}

		for _, n := range nlNeighs {
			if nb, ok := convertNeigh(n, iface); ok {
				neighbors = append(neighbors, nb)
			}
		}
	}

	return routes, neighbors, nil
}

// convertRoute turns a netlink route into the controller's, naming its next
// hops' interfaces. It returns false for a route that isn't IPv4.
func convertRoute(r netlink.Route, names map[int]string) (routectl.KernelRoute, bool) {
	kr := routectl.KernelRoute{
		Table:  r.Table,
		Type:   r.Type,
		Scope:  int(r.Scope),
		TOS:    r.Tos,
		Metric: r.Priority,
	}

	if r.Dst == nil {
		kr.Prefix = netip.PrefixFrom(netip.IPv4Unspecified(), 0)
	} else {
		addr, ok := netip.AddrFromSlice(r.Dst.IP)
		bits, _ := r.Dst.Mask.Size()

		if !ok || !addr.Unmap().Is4() {
			return routectl.KernelRoute{}, false
		}

		kr.Prefix = netip.PrefixFrom(addr.Unmap(), bits)
	}

	if len(r.MultiPath) > 0 {
		for _, nh := range r.MultiPath {
			kr.NextHops = append(kr.NextHops, routectl.NextHop{
				Iface: names[nh.LinkIndex], Gateway: gateway(nh.Gw, nh.Via),
			})
		}
	} else if r.LinkIndex != 0 {
		kr.NextHops = []routectl.NextHop{{Iface: names[r.LinkIndex], Gateway: gateway(r.Gw, r.Via)}}
	}

	return kr, true
}

// gateway returns a next hop's gateway: an IPv4 one, or an IPv6 one given
// with RTA_VIA (RFC 8950), which the controller keeps as the kernel's choice
// though the datapath can't use it.
func gateway(gw net.IP, via netlink.Destination) netip.Addr {
	if addr, ok := netip.AddrFromSlice(gw); ok {
		return addr.Unmap()
	}

	if v, ok := via.(*netlink.Via); ok && v != nil {
		if addr, ok := netip.AddrFromSlice(v.Addr); ok {
			return addr.Unmap()
		}
	}

	return netip.Addr{}
}

// convertNeigh turns a netlink neighbor into the controller's. It returns
// false for one with no IPv4 address.
func convertNeigh(n netlink.Neigh, iface string) (routectl.Neighbor, bool) {
	addr, ok := netip.AddrFromSlice(n.IP)
	if !ok || !addr.Unmap().Is4() {
		return routectl.Neighbor{}, false
	}

	return routectl.Neighbor{
		Iface: iface,
		Addr:  addr.Unmap(),
		MAC:   slices.Clone(n.HardwareAddr),
		State: routectl.NeighState(n.State),
	}, true
}

// Probe sends one UDP datagram to hop's gateway out of hop's interface, so
// the kernel resolves the address there, or checks the entry it has. The
// interface is set per datagram with IP_PKTINFO, which needs no capability.
// The socket is SO_DONTROUTE, so the datagram goes to the gateway on that
// link even when the gateway is outside the interface's subnet (an onlink
// route) and the interface has another default gateway.
func (k *Kernel) Probe(_ context.Context, hop routectl.NextHop) error {
	if !hop.Gateway.Is4() {
		return fmt.Errorf("probe %s on %s: not an IPv4 address", hop.Gateway, hop.Iface)
	}

	ifi, err := net.InterfaceByName(hop.Iface)
	if err != nil {
		return fmt.Errorf("probe %s: %w", hop.Gateway, err)
	}

	conn, err := k.socket()
	if err != nil {
		return err
	}

	dst := &net.UDPAddr{IP: hop.Gateway.AsSlice(), Port: discardPort}

	_, err = conn.WriteTo(nil, &ipv4.ControlMessage{IfIndex: ifi.Index}, dst)
	if err != nil && !errors.Is(err, unix.EHOSTUNREACH) {
		// A neighbor the kernel has given up on fails the send at once;
		// that is what the probe is for, not an error in sending it.
		return fmt.Errorf("probe %s on %s: %w", hop.Gateway, hop.Iface, err)
	}

	return nil
}

func (k *Kernel) socket() (*ipv4.PacketConn, error) {
	k.mu.Lock()
	defer k.mu.Unlock()

	if k.probe != nil {
		return k.probe, nil
	}

	lc := net.ListenConfig{Control: dontRoute}

	c, err := lc.ListenPacket(context.Background(), "udp4", "0.0.0.0:0")
	if err != nil {
		return nil, fmt.Errorf("opening the probe socket: %w", err)
	}

	k.probe = ipv4.NewPacketConn(c)

	return k.probe, nil
}

// dontRoute sets SO_DONTROUTE on the probe socket. The kernel then looks up
// a probe's route with link scope, skipping routes through a gateway; with
// no link-scope route for the address on the interface IP_PKTINFO names, it
// takes the address to be on that link. Without it, a probe for an onlink
// gateway outside the interface's subnet would leave by the default route.
func dontRoute(_, _ string, c syscall.RawConn) error {
	var serr error

	if err := c.Control(func(fd uintptr) {
		serr = unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_DONTROUTE, 1)
	}); err != nil {
		return err
	}

	if serr != nil {
		return fmt.Errorf("setting SO_DONTROUTE: %w", serr)
	}

	return nil
}
