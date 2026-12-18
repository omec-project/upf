// SPDX-FileCopyrightText: 2026 The Linux Foundation
// SPDX-License-Identifier: Apache-2.0

package kernel

import (
	"net"
	"net/netip"
	"runtime"
	"slices"
	"testing"
	"time"

	"github.com/omec-project/upf-epc/pkg/routectl"
	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netns"
	"golang.org/x/sys/unix"
)

// These tests run in a network namespace of their own, so they need the
// privilege to make one (CAP_SYS_ADMIN and CAP_NET_ADMIN); without it they
// are skipped. In a container: docker run --privileged.

const (
	acc  = "acc0"
	core = "core0"
)

var macA = net.HardwareAddr{2, 0, 0, 0, 0, 0x0a}

// inNetns moves the test's goroutine, locked to its thread, into a new
// network namespace, and back when the test ends.
func inNetns(t *testing.T) {
	t.Helper()
	runtime.LockOSThread()

	orig, err := netns.Get()
	if err != nil {
		runtime.UnlockOSThread()
		t.Fatal(err)
	}

	ns, err := netns.New()
	if err != nil {
		_ = orig.Close() //nolint:errcheck // skipping
		runtime.UnlockOSThread()
		t.Skip("needs a network namespace of its own:", err)
	}

	t.Cleanup(func() {
		if err := netns.Set(orig); err != nil {
			t.Error(err)
		}

		_ = ns.Close()   //nolint:errcheck // nothing to do
		_ = orig.Close() //nolint:errcheck // nothing to do
		runtime.UnlockOSThread()
	})
}

// veth adds a veth pair, name and name+"p", both up, with addr on name.
func veth(t *testing.T, name, addr string) netlink.Link {
	t.Helper()

	la := netlink.NewLinkAttrs()
	la.Name = name

	if err := netlink.LinkAdd(&netlink.Veth{LinkAttrs: la, PeerName: name + "p"}); err != nil {
		t.Fatal(err)
	}

	link, err := netlink.LinkByName(name)
	if err != nil {
		t.Fatal(err)
	}

	peer, err := netlink.LinkByName(name + "p")
	if err != nil {
		t.Fatal(err)
	}

	for _, l := range []netlink.Link{link, peer} {
		if err = netlink.LinkSetUp(l); err != nil {
			t.Fatal(err)
		}
	}

	a, err := netlink.ParseAddr(addr)
	if err != nil {
		t.Fatal(err)
	}

	if err := netlink.AddrAdd(link, a); err != nil {
		t.Fatal(err)
	}

	return link
}

func cidr(s string) *net.IPNet {
	_, n, err := net.ParseCIDR(s)
	if err != nil {
		panic(err)
	}

	return n
}

func addRoute(t *testing.T, r *netlink.Route) {
	t.Helper()

	if err := netlink.RouteAdd(r); err != nil {
		t.Fatalf("adding %v: %v", r, err)
	}
}

func findRoute(routes []routectl.KernelRoute, prefix string) *routectl.KernelRoute {
	for i := range routes {
		if routes[i].Prefix == netip.MustParsePrefix(prefix) {
			return &routes[i]
		}
	}

	return nil
}

func hop(iface, gw string) routectl.NextHop {
	return routectl.NextHop{Iface: iface, Gateway: netip.MustParseAddr(gw)}
}

func TestDump(t *testing.T) {
	inNetns(t)

	a := veth(t, acc, "10.0.0.2/24")
	c := veth(t, core, "10.0.1.2/24")

	addRoute(t, &netlink.Route{LinkIndex: c.Attrs().Index, Gw: net.ParseIP("10.0.1.1"), Priority: 100})
	addRoute(t, &netlink.Route{LinkIndex: a.Attrs().Index, Dst: cidr("192.168.0.0/16"), Gw: net.ParseIP("10.0.0.1")})
	addRoute(t, &netlink.Route{Dst: cidr("172.16.0.0/16"), MultiPath: []*netlink.NexthopInfo{
		{LinkIndex: a.Attrs().Index, Gw: net.ParseIP("10.0.0.1")},
		{LinkIndex: c.Attrs().Index, Gw: net.ParseIP("10.0.1.1")},
	}})
	addRoute(t, &netlink.Route{LinkIndex: c.Attrs().Index, Dst: cidr("10.99.0.0/16"), Gw: net.ParseIP("10.0.1.9"), Table: 100})

	if err := netlink.NeighAdd(&netlink.Neigh{
		LinkIndex: c.Attrs().Index, Family: netlink.FAMILY_V4, State: netlink.NUD_REACHABLE,
		IP: net.ParseIP("10.0.1.1"), HardwareAddr: macA,
	}); err != nil {
		t.Fatal(err)
	}

	routes, neighbors, err := New().Dump(t.Context(), []string{acc, core})
	if err != nil {
		t.Fatal(err)
	}

	def := findRoute(routes, "0.0.0.0/0")
	if def == nil || def.Table != routectl.MainTable || def.Type != routectl.RouteUnicast || def.Metric != 100 ||
		!slices.Equal(def.NextHops, []routectl.NextHop{hop(core, "10.0.1.1")}) {
		t.Errorf("default route %+v", def)
	}

	if r := findRoute(routes, "192.168.0.0/16"); r == nil || !slices.Equal(r.NextHops, []routectl.NextHop{hop(acc, "10.0.0.1")}) {
		t.Errorf("192.168.0.0/16: %+v", r)
	}

	if r := findRoute(routes, "172.16.0.0/16"); r == nil ||
		!slices.Equal(r.NextHops, []routectl.NextHop{hop(acc, "10.0.0.1"), hop(core, "10.0.1.1")}) {
		t.Errorf("multipath route %+v", r)
	}

	// The attached network: no gateway, link scope.
	if r := findRoute(routes, "10.0.0.0/24"); r == nil || r.Scope != unix.RT_SCOPE_LINK ||
		len(r.NextHops) != 1 || r.NextHops[0].Iface != acc || r.NextHops[0].Gateway.IsValid() {
		t.Errorf("attached network %+v", r)
	}

	if r := findRoute(routes, "10.99.0.0/16"); r != nil {
		t.Errorf("a route in table 100 was dumped: %+v", r)
	}

	if !slices.ContainsFunc(neighbors, func(n routectl.Neighbor) bool {
		return n.Iface == core && n.Addr == netip.MustParseAddr("10.0.1.1") &&
			slices.Equal(n.MAC, macA) && n.State == routectl.NeighReachable
	}) {
		t.Errorf("neighbors %+v; want 10.0.1.1 on %s", neighbors, core)
	}
}

// The same address on both interfaces is probed on each: every probe
// leaves by the interface it names, so both get a neighbor entry.
func TestProbeNamesItsInterface(t *testing.T) {
	inNetns(t)

	veth(t, acc, "10.9.0.2/24")
	veth(t, core, "10.9.0.3/24")

	k := New()
	t.Cleanup(func() { _ = k.Close() }) //nolint:errcheck // nothing to do

	for _, iface := range []string{acc, core} {
		if err := k.Probe(t.Context(), hop(iface, "10.9.0.1")); err != nil {
			t.Fatalf("probe on %s: %v", iface, err)
		}
	}

	for _, iface := range []string{acc, core} {
		link, err := netlink.LinkByName(iface)
		if err != nil {
			t.Fatal(err)
		}

		neighs, err := netlink.NeighList(link.Attrs().Index, netlink.FAMILY_V4)
		if err != nil {
			t.Fatal(err)
		}

		if !slices.ContainsFunc(neighs, func(n netlink.Neigh) bool { return n.IP.Equal(net.ParseIP("10.9.0.1")) }) {
			t.Errorf("no neighbor entry for 10.9.0.1 on %s: the probe left by another interface", iface)
		}
	}
}

// TestProbeReachesAnOnlinkGateway probes a gateway outside the interface's
// subnet, reachable only because its route says onlink, on an interface
// whose default route has another gateway. The probe must ask for the
// gateway itself, not go out through the default route.
func TestProbeReachesAnOnlinkGateway(t *testing.T) {
	inNetns(t)

	c := veth(t, core, "10.0.1.2/24")

	addRoute(t, &netlink.Route{LinkIndex: c.Attrs().Index, Gw: net.ParseIP("10.0.1.1")})
	addRoute(t, &netlink.Route{
		LinkIndex: c.Attrs().Index, Dst: cidr("192.0.2.0/24"), Gw: net.ParseIP("198.51.100.1"),
		Flags: int(netlink.FLAG_ONLINK),
	})

	k := New()
	t.Cleanup(func() { _ = k.Close() }) //nolint:errcheck // nothing to do

	if err := k.Probe(t.Context(), hop(core, "198.51.100.1")); err != nil {
		t.Fatal(err)
	}

	neighs, err := netlink.NeighList(c.Attrs().Index, netlink.FAMILY_V4)
	if err != nil {
		t.Fatal(err)
	}

	if !slices.ContainsFunc(neighs, func(n netlink.Neigh) bool { return n.IP.Equal(net.ParseIP("198.51.100.1")) }) {
		t.Errorf("no neighbor entry for 198.51.100.1 on %s, have %v: the probe took the default route", core, neighs)
	}
}

func TestWatchSignalsChanges(t *testing.T) {
	inNetns(t)

	c := veth(t, core, "10.0.1.2/24")

	changed, err := New().Watch(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	wait := func(what string) {
		t.Helper()

		select {
		case <-changed:
		case <-time.After(2 * time.Second):
			t.Fatalf("no signal for %s", what)
		}
	}

	wait("the subscription opening")

	addRoute(t, &netlink.Route{LinkIndex: c.Attrs().Index, Dst: cidr("192.168.0.0/16"), Gw: net.ParseIP("10.0.1.1")})
	wait("a route added")

	if err := netlink.NeighAdd(&netlink.Neigh{
		LinkIndex: c.Attrs().Index, Family: netlink.FAMILY_V4, State: netlink.NUD_REACHABLE,
		IP: net.ParseIP("10.0.1.1"), HardwareAddr: macA,
	}); err != nil {
		t.Fatal(err)
	}

	wait("a neighbor added")
}
