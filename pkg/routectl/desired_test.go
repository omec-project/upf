// SPDX-FileCopyrightText: 2026 The Linux Foundation
// SPDX-License-Identifier: Apache-2.0

package routectl

import (
	"fmt"
	"net/netip"
	"testing"
)

func TestDesire(t *testing.T) {
	cases := []struct {
		name       string
		routes     []KernelRoute
		neighbors  []Neighbor
		want       []Route
		unresolved []RouteKey
		multipath  []RouteKey
		probe      []NextHop
	}{
		{
			name: "no routes: each interface's default goes to the drop gate",
			want: defaults(),
		},
		{
			name:      "default route through a resolved gateway",
			routes:    []KernelRoute{via("0.0.0.0/0", core, "10.0.1.1")},
			neighbors: []Neighbor{neigh(core, "10.0.1.1", macA, NeighReachable)},
			want:      []Route{rt(acc, "0.0.0.0/0", ""), rt(core, "0.0.0.0/0", macA)},
			probe:     []NextHop{hop(core, "10.0.1.1")},
		},
		{
			// From the #1292 review: a default route in another table
			// deleted the main one.
			name: "a route in another table is ignored",
			routes: []KernelRoute{
				via("0.0.0.0/0", core, "10.0.1.1"),
				func() KernelRoute { r := via("0.0.0.0/0", core, "10.0.9.9"); r.Table = 100; return r }(),
			},
			neighbors: []Neighbor{
				neigh(core, "10.0.1.1", macA, NeighReachable),
				neigh(core, "10.0.9.9", macB, NeighReachable),
			},
			want:  []Route{rt(acc, "0.0.0.0/0", ""), rt(core, "0.0.0.0/0", macA)},
			probe: []NextHop{hop(core, "10.0.1.1")},
		},
		{
			name:       "a gateway with no neighbor entry: drop gate, reported, probed",
			routes:     []KernelRoute{via("192.168.0.0/16", core, "10.0.1.1")},
			want:       append(defaults(), rt(core, "192.168.0.0/16", "")),
			unresolved: []RouteKey{key(core, "192.168.0.0/16")},
			probe:      []NextHop{hop(core, "10.0.1.1")},
		},
		{
			name:       "a failed gateway: drop gate, not the last MAC",
			routes:     []KernelRoute{via("192.168.0.0/16", core, "10.0.1.1")},
			neighbors:  []Neighbor{neigh(core, "10.0.1.1", macA, NeighFailed)},
			want:       append(defaults(), rt(core, "192.168.0.0/16", "")),
			unresolved: []RouteKey{key(core, "192.168.0.0/16")},
			probe:      []NextHop{hop(core, "10.0.1.1")},
		},
		{
			name:      "a stale gateway is usable and probed",
			routes:    []KernelRoute{via("192.168.0.0/16", core, "10.0.1.1")},
			neighbors: []Neighbor{neigh(core, "10.0.1.1", macA, NeighStale)},
			want:      append(defaults(), rt(core, "192.168.0.0/16", macA)),
			probe:     []NextHop{hop(core, "10.0.1.1")},
		},
		{
			name: "permanent and NOARP gateways are usable and never probed",
			routes: []KernelRoute{
				via("192.168.0.0/16", core, "10.0.1.1"),
				via("172.16.0.0/12", acc, "10.0.0.1"),
			},
			neighbors: []Neighbor{
				neigh(core, "10.0.1.1", macA, NeighPermanent),
				neigh(acc, "10.0.0.1", macB, NeighNoARP),
			},
			want: append(defaults(), rt(core, "192.168.0.0/16", macA), rt(acc, "172.16.0.0/12", macB)),
		},
		{
			name:       "a NOARP entry with a zero MAC is not usable",
			routes:     []KernelRoute{via("192.168.0.0/16", core, "10.0.1.1")},
			neighbors:  []Neighbor{neigh(core, "10.0.1.1", "00:00:00:00:00:00", NeighNoARP)},
			want:       append(defaults(), rt(core, "192.168.0.0/16", "")),
			unresolved: []RouteKey{key(core, "192.168.0.0/16")},
		},
		{
			// From the #1292 review: the same gateway on both interfaces
			// landed on an empty gate.
			name: "the same gateway address on both interfaces resolves on each",
			routes: []KernelRoute{
				via("0.0.0.0/0", core, "10.0.0.1"),
				via("192.168.0.0/16", acc, "10.0.0.1"),
			},
			neighbors: []Neighbor{
				neigh(core, "10.0.0.1", macA, NeighReachable),
				neigh(acc, "10.0.0.1", macB, NeighReachable),
			},
			want: []Route{
				rt(acc, "0.0.0.0/0", ""), rt(acc, "192.168.0.0/16", macB),
				rt(core, "0.0.0.0/0", macA),
			},
			probe: []NextHop{hop(acc, "10.0.0.1"), hop(core, "10.0.0.1")},
		},
		{
			name: "the lowest metric wins; the backup route is not programmed",
			routes: []KernelRoute{
				metric(via("0.0.0.0/0", core, "10.0.1.2"), 200),
				metric(via("0.0.0.0/0", core, "10.0.1.1"), 100),
			},
			neighbors: []Neighbor{
				neigh(core, "10.0.1.1", macA, NeighReachable),
				neigh(core, "10.0.1.2", macB, NeighReachable),
			},
			want:  []Route{rt(acc, "0.0.0.0/0", ""), rt(core, "0.0.0.0/0", macA)},
			probe: []NextHop{hop(core, "10.0.1.1")},
		},
		{
			name: "multipath from equal metrics: the lowest gateway address",
			routes: []KernelRoute{
				via("0.0.0.0/0", core, "10.0.1.2"),
				via("0.0.0.0/0", core, "10.0.1.1"),
			},
			neighbors: []Neighbor{
				neigh(core, "10.0.1.1", macA, NeighReachable),
				neigh(core, "10.0.1.2", macB, NeighReachable),
			},
			want:      []Route{rt(acc, "0.0.0.0/0", ""), rt(core, "0.0.0.0/0", macA)},
			multipath: []RouteKey{key(core, "0.0.0.0/0")},
			probe:     []NextHop{hop(core, "10.0.1.1"), hop(core, "10.0.1.2")},
		},
		{
			name:   "multipath from next hops: the lowest gateway with a usable MAC",
			routes: []KernelRoute{via("0.0.0.0/0", core, "10.0.1.2", "10.0.1.1")},
			neighbors: []Neighbor{
				neigh(core, "10.0.1.1", macA, NeighFailed),
				neigh(core, "10.0.1.2", macB, NeighReachable),
			},
			want:      []Route{rt(acc, "0.0.0.0/0", ""), rt(core, "0.0.0.0/0", macB)},
			multipath: []RouteKey{key(core, "0.0.0.0/0")},
			probe:     []NextHop{hop(core, "10.0.1.1"), hop(core, "10.0.1.2")},
		},
		{
			name:       "multipath with no usable gateway goes to the drop gate",
			routes:     []KernelRoute{via("0.0.0.0/0", core, "10.0.1.2", "10.0.1.1")},
			want:       defaults(),
			unresolved: []RouteKey{key(core, "0.0.0.0/0")},
			multipath:  []RouteKey{key(core, "0.0.0.0/0")},
			probe:      []NextHop{hop(core, "10.0.1.1"), hop(core, "10.0.1.2")},
		},
		{
			name:   "an attached network: a route per neighbor, unresolved ones on the drop gate and probed",
			routes: []KernelRoute{onLink("10.0.0.0/24", acc)},
			neighbors: []Neighbor{
				neigh(acc, "10.0.0.5", macA, NeighReachable),
				neigh(acc, "10.0.0.6", macB, NeighFailed),
				neigh(acc, "10.0.0.7", macC, NeighIncomplete),
				neigh(acc, "10.0.1.5", macC, NeighReachable), // outside the network
			},
			want: append(defaults(),
				rt(acc, "10.0.0.5/32", macA), rt(acc, "10.0.0.6/32", ""), rt(acc, "10.0.0.7/32", "")),
			unresolved: []RouteKey{key(acc, "10.0.0.6/32"), key(acc, "10.0.0.7/32")},
			probe:      []NextHop{hop(acc, "10.0.0.5"), hop(acc, "10.0.0.6"), hop(acc, "10.0.0.7")},
		},
		{
			name: "no /32 for a neighbor under a more specific gateway route",
			routes: []KernelRoute{
				onLink("10.0.0.0/24", acc),
				via("10.0.0.128/25", acc, "10.0.0.1"),
			},
			neighbors: []Neighbor{
				neigh(acc, "10.0.0.1", macA, NeighReachable),
				neigh(acc, "10.0.0.200", macB, NeighReachable),
			},
			want: append(defaults(),
				rt(acc, "10.0.0.1/32", macA),
				rt(acc, "10.0.0.128/25", macA)),
			probe: []NextHop{hop(acc, "10.0.0.1")},
		},
		{
			name: "no /32 when a more specific route is on another interface",
			routes: []KernelRoute{
				onLink("10.0.0.0/24", acc),
				onLink("10.0.0.0/28", "eth9"),
			},
			neighbors: []Neighbor{neigh(acc, "10.0.0.5", macA, NeighReachable)},
			want:      defaults(),
		},
		{
			name: "no /32 when the kernel would drop the address",
			routes: []KernelRoute{
				onLink("10.0.0.0/24", acc),
				func() KernelRoute { r := onLink("10.0.0.0/28", acc); r.Type = 6; return r }(), // blackhole
			},
			neighbors: []Neighbor{neigh(acc, "10.0.0.5", macA, NeighReachable)},
			want:      defaults(),
		},
		{
			name: "host-scope, unwatched-interface and IPv6 routes are ignored",
			routes: []KernelRoute{
				func() KernelRoute { r := onLink("10.9.0.0/16", acc); r.Scope = ScopeHost; return r }(),
				via("10.8.0.0/16", "eth9", "10.0.9.1"),
				{
					Table: MainTable, Type: RouteUnicast, Prefix: netip.MustParsePrefix("2001:db8::/32"),
					NextHops: []NextHop{hop(core, "2001:db8::1")},
				},
			},
			neighbors: []Neighbor{neigh(acc, "10.9.0.5", macA, NeighReachable)},
			want:      defaults(),
		},
		{
			// The kernel would use the IPv6 gateway, which the datapath
			// can't resolve, so the backup must not be programmed instead.
			name: "a winning route through an IPv6 gateway is unresolved, not replaced by its backup",
			routes: []KernelRoute{
				metric(via("10.7.0.0/16", core, "10.0.1.1"), 200),
				metric(via("10.7.0.0/16", core, "fe80::1"), 100),
			},
			neighbors:  []Neighbor{neigh(core, "10.0.1.1", macA, NeighReachable)},
			want:       append(defaults(), rt(core, "10.7.0.0/16", "")),
			unresolved: []RouteKey{key(core, "10.7.0.0/16")},
		},
		{
			name: "a kernel multipath route split across interfaces is reported on each",
			routes: []KernelRoute{{
				Table: MainTable, Type: RouteUnicast, Prefix: netip.MustParsePrefix("0.0.0.0/0"),
				NextHops: []NextHop{hop(acc, "10.0.0.1"), hop(core, "10.0.1.1")},
			}},
			neighbors: []Neighbor{
				neigh(acc, "10.0.0.1", macA, NeighReachable),
				neigh(core, "10.0.1.1", macB, NeighReachable),
			},
			want:      []Route{rt(acc, "0.0.0.0/0", macA), rt(core, "0.0.0.0/0", macB)},
			multipath: []RouteKey{key(acc, "0.0.0.0/0"), key(core, "0.0.0.0/0")},
			probe:     []NextHop{hop(acc, "10.0.0.1"), hop(core, "10.0.1.1")},
		},
		{
			// Linux uses the first of two routes tied on prefix and metric.
			name: "no /32 when a tied gateway route comes first in the kernel's order",
			routes: []KernelRoute{
				via("10.0.0.0/24", core, "10.0.1.1"),
				onLink("10.0.0.0/24", acc),
			},
			neighbors: []Neighbor{
				neigh(acc, "10.0.0.5", macA, NeighReachable),
				neigh(core, "10.0.1.1", macB, NeighReachable),
			},
			want:  append(defaults(), rt(core, "10.0.0.0/24", macB)),
			probe: []NextHop{hop(core, "10.0.1.1")},
		},
		{
			name: "a /32 when the attached network comes first among tied routes",
			routes: []KernelRoute{
				onLink("10.0.0.0/24", acc),
				via("10.0.0.0/24", core, "10.0.1.1"),
			},
			neighbors: []Neighbor{
				neigh(acc, "10.0.0.5", macA, NeighReachable),
				neigh(core, "10.0.1.1", macB, NeighReachable),
			},
			want:  append(defaults(), rt(acc, "10.0.0.5/32", macA), rt(core, "10.0.0.0/24", macB)),
			probe: []NextHop{hop(acc, "10.0.0.5"), hop(core, "10.0.1.1")},
		},
		{
			// Linux uses the first of two routes tied on prefix and metric,
			// even on one interface.
			name: "an attached network first among tied routes on one interface gets /32s",
			routes: []KernelRoute{
				onLink("10.0.0.0/24", acc),
				via("10.0.0.0/24", acc, "10.0.0.1"),
			},
			neighbors: []Neighbor{
				neigh(acc, "10.0.0.1", macA, NeighReachable),
				neigh(acc, "10.0.0.5", macB, NeighReachable),
			},
			want: append(defaults(),
				rt(acc, "10.0.0.0/24", macA), rt(acc, "10.0.0.1/32", macA), rt(acc, "10.0.0.5/32", macB)),
			probe: []NextHop{hop(acc, "10.0.0.1"), hop(acc, "10.0.0.5")},
		},
		{
			name: "a gateway route first among tied routes on one interface: no /32s",
			routes: []KernelRoute{
				via("10.0.0.0/24", acc, "10.0.0.1"),
				onLink("10.0.0.0/24", acc),
			},
			neighbors: []Neighbor{
				neigh(acc, "10.0.0.1", macA, NeighReachable),
				neigh(acc, "10.0.0.5", macB, NeighReachable),
			},
			want:  append(defaults(), rt(acc, "10.0.0.0/24", macA)),
			probe: []NextHop{hop(acc, "10.0.0.1")},
		},
		{
			// The kernel uses the first of the tied routes, and a host-scoped
			// route doesn't make the network attached.
			name: "no /32 when a tied host-scoped route comes first",
			routes: []KernelRoute{
				{
					Table: MainTable, Type: RouteUnicast, Scope: ScopeHost,
					Prefix:   netip.MustParsePrefix("10.0.0.0/24"),
					NextHops: []NextHop{{Iface: acc}},
				},
				onLink("10.0.0.0/24", acc),
			},
			neighbors: []Neighbor{neigh(acc, "10.0.0.5", macA, NeighReachable)},
			want:      defaults(),
		},
		{
			// One route per key: the neighbor's own, not the gateway's.
			name: "an on-link /32 first among tied routes wins over the gateway",
			routes: []KernelRoute{
				onLink("10.0.0.5/32", acc),
				via("10.0.0.5/32", acc, "10.0.0.1"),
			},
			neighbors: []Neighbor{
				neigh(acc, "10.0.0.1", macA, NeighReachable),
				neigh(acc, "10.0.0.5", macB, NeighReachable),
			},
			want:  append(defaults(), rt(acc, "10.0.0.5/32", macB)),
			probe: []NextHop{hop(acc, "10.0.0.5")},
		},
		{
			name: "an on-link multipath /32 that wins is reported",
			routes: []KernelRoute{
				{
					Table: MainTable, Type: RouteUnicast, Scope: 253,
					Prefix:   netip.MustParsePrefix("10.0.0.5/32"),
					NextHops: []NextHop{{Iface: acc}, {Iface: core}},
				},
				via("10.0.0.5/32", acc, "10.0.0.1"),
			},
			neighbors: []Neighbor{
				neigh(acc, "10.0.0.1", macA, NeighReachable),
				neigh(acc, "10.0.0.5", macB, NeighReachable),
			},
			want:      append(defaults(), rt(acc, "10.0.0.5/32", macB)),
			multipath: []RouteKey{key(acc, "10.0.0.5/32"), key(core, "10.0.0.5/32")},
			// core has no entry for the host; probing makes the kernel
			// resolve it.
			probe: []NextHop{hop(acc, "10.0.0.5"), hop(core, "10.0.0.5")},
		},
		{
			// Tied routes on one interface form a multipath route, and a
			// usable gateway is chosen over a failed direct hop.
			name: "an on-link /32 first among tied routes, unresolved: the gateway",
			routes: []KernelRoute{
				onLink("10.0.0.5/32", acc),
				via("10.0.0.5/32", acc, "10.0.0.1"),
			},
			neighbors: []Neighbor{
				neigh(acc, "10.0.0.1", macA, NeighReachable),
				neigh(acc, "10.0.0.5", "", NeighFailed),
			},
			want:  append(defaults(), rt(acc, "10.0.0.5/32", macA)),
			probe: []NextHop{hop(acc, "10.0.0.1"), hop(acc, "10.0.0.5")},
		},
		{
			// One route with a direct hop and a gateway: a failed host's
			// traffic takes the gateway, and the host is still probed.
			name: "a failed host under a direct hop and a gateway takes the gateway",
			routes: []KernelRoute{{
				Table: MainTable, Type: RouteUnicast, Prefix: netip.MustParsePrefix("10.0.0.0/24"),
				NextHops: []NextHop{{Iface: acc}, hop(acc, "10.0.0.1")},
			}},
			neighbors: []Neighbor{
				neigh(acc, "10.0.0.1", macA, NeighReachable),
				neigh(acc, "10.0.0.5", "", NeighFailed),
			},
			want:      append(defaults(), rt(acc, "10.0.0.0/24", macA), rt(acc, "10.0.0.1/32", macA)),
			multipath: []RouteKey{key(acc, "10.0.0.0/24")},
			probe:     []NextHop{hop(acc, "10.0.0.1"), hop(acc, "10.0.0.5")},
		},
		{
			name: "a gateway route first among tied /32 routes wins over the neighbor",
			routes: []KernelRoute{
				via("10.0.0.5/32", acc, "10.0.0.1"),
				onLink("10.0.0.5/32", acc),
			},
			neighbors: []Neighbor{
				neigh(acc, "10.0.0.1", macA, NeighReachable),
				neigh(acc, "10.0.0.5", macB, NeighReachable),
			},
			want:  append(defaults(), rt(acc, "10.0.0.5/32", macA)),
			probe: []NextHop{hop(acc, "10.0.0.1")},
		},
		{
			// The kernel drops while it resolves 10.0.0.5, or after it
			// failed; it never sends that traffic to the default gateway.
			name: "a failed attached host drops rather than taking a working default",
			routes: []KernelRoute{
				via("0.0.0.0/0", core, "10.0.1.1"),
				onLink("10.0.0.0/24", core),
			},
			neighbors: []Neighbor{
				neigh(core, "10.0.1.1", macA, NeighReachable),
				neigh(core, "10.0.0.5", "", NeighFailed),
			},
			want: []Route{
				rt(acc, "0.0.0.0/0", ""), rt(core, "0.0.0.0/0", macA), rt(core, "10.0.0.5/32", ""),
			},
			unresolved: []RouteKey{key(core, "10.0.0.5/32")},
			probe:      []NextHop{hop(core, "10.0.0.5"), hop(core, "10.0.1.1")},
		},
		{
			// An address the kernel has never resolved takes the default;
			// the reply path through the router lets the kernel learn it.
			name: "an address never resolved on an attached network takes a working default",
			routes: []KernelRoute{
				via("0.0.0.0/0", core, "10.0.1.1"),
				{
					Table: MainTable, Type: RouteUnicast, Scope: 253, Prefix: netip.MustParsePrefix("10.0.0.0/24"),
					NextHops: []NextHop{{Iface: acc}, {Iface: core}},
				},
			},
			neighbors: []Neighbor{neigh(core, "10.0.1.1", macA, NeighReachable)},
			want: []Route{
				rt(acc, "0.0.0.0/0", ""), rt(core, "0.0.0.0/0", macA),
			},
			multipath: []RouteKey{key(acc, "10.0.0.0/24"), key(core, "10.0.0.0/24")},
			probe:     []NextHop{hop(core, "10.0.1.1")},
		},
		{
			// One route with a direct hop and a gateway on one interface:
			// resolved hosts get /32s, and every other address takes the
			// gateway, as the multipath rule picks it.
			name: "a multipath route with a direct hop and a gateway keeps the gateway",
			routes: []KernelRoute{{
				Table: MainTable, Type: RouteUnicast, Prefix: netip.MustParsePrefix("10.0.0.0/24"),
				NextHops: []NextHop{{Iface: acc}, hop(acc, "10.0.0.1")},
			}},
			neighbors: []Neighbor{
				neigh(acc, "10.0.0.1", macA, NeighReachable),
				neigh(acc, "10.0.0.5", macB, NeighReachable),
			},
			want: append(defaults(),
				rt(acc, "10.0.0.0/24", macA), rt(acc, "10.0.0.1/32", macA), rt(acc, "10.0.0.5/32", macB)),
			multipath: []RouteKey{key(acc, "10.0.0.0/24")},
			probe:     []NextHop{hop(acc, "10.0.0.1"), hop(acc, "10.0.0.5")},
		},
		{
			name: "a multipath route with only on-link next hops is reported",
			routes: []KernelRoute{{
				Table: MainTable, Type: RouteUnicast, Scope: 253, Prefix: netip.MustParsePrefix("10.0.0.0/24"),
				NextHops: []NextHop{{Iface: acc}, {Iface: core}},
			}},
			want:      defaults(),
			multipath: []RouteKey{key(acc, "10.0.0.0/24"), key(core, "10.0.0.0/24")},
		},
		{
			// The datapath matches destinations only, so it follows the
			// route that applies to every packet.
			name: "a route limited to one TOS value is ignored",
			routes: []KernelRoute{
				metric(via("10.7.0.0/16", core, "10.0.1.1"), 200),
				func() KernelRoute { r := metric(via("10.7.0.0/16", core, "10.0.1.2"), 100); r.TOS = 0x10; return r }(),
			},
			neighbors: []Neighbor{
				neigh(core, "10.0.1.1", macA, NeighReachable),
				neigh(core, "10.0.1.2", macB, NeighReachable),
			},
			want:  append(defaults(), rt(core, "10.7.0.0/16", macA)),
			probe: []NextHop{hop(core, "10.0.1.1")},
		},
		{
			name:   "a default route with no gateway goes to the drop gate",
			routes: []KernelRoute{onLink("0.0.0.0/0", core)},
			want:   defaults(),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := Desire(ifaces, tc.routes, tc.neighbors)
			checkRoutes(t, "routes", d.Routes, sortedRoutes(tc.want...))
			checkKeys(t, "unresolved", d.Unresolved, tc.unresolved)
			checkKeys(t, "multipath", d.Multipath, tc.multipath)
			checkHops(t, "probe", d.Probe, tc.probe)
		})
	}
}

func TestDesireCapsNeighborsPerNetwork(t *testing.T) {
	var neighbors []Neighbor

	for i := range MaxNeighborsPerNetwork + 1 {
		addr := fmt.Sprintf("10.1.%d.%d", (i+1)/256, (i+1)%256)
		neighbors = append(neighbors, neigh(acc, addr, macA, NeighReachable))
	}

	d := Desire(ifaces, []KernelRoute{onLink("10.1.0.0/16", acc)}, neighbors)

	if got := len(d.Routes) - 2; got != MaxNeighborsPerNetwork {
		t.Fatalf("got %d neighbor routes, want %d", got, MaxNeighborsPerNetwork)
	}

	// The lowest addresses are kept: the last one, 10.1.2.1, is left out.
	for _, r := range d.Routes {
		if r.Prefix == netip.MustParsePrefix("10.1.2.1/32") {
			t.Errorf("kept %v, the highest address", r)
		}
	}
}

// Access and core may be one interface; it gets one default route.
// Failed neighbors never take a reachable one's place under the route limit,
// and are probed up to their own limit.
func TestDesireCapsPreferReachableNeighbors(t *testing.T) {
	const failed, reachable = MaxNeighborsPerNetwork + 100, 10

	var neighbors []Neighbor

	// The failed hosts have the lower addresses.
	for i := range failed + reachable {
		addr := fmt.Sprintf("10.1.%d.%d", (i+1)/256, (i+1)%256)
		if i < failed {
			neighbors = append(neighbors, neigh(acc, addr, "", NeighFailed))
		} else {
			neighbors = append(neighbors, neigh(acc, addr, macA, NeighReachable))
		}
	}

	d := Desire(ifaces, []KernelRoute{onLink("10.1.0.0/16", acc)}, neighbors)

	var fwd, drop int

	for _, r := range d.Routes {
		switch {
		case r.Prefix.Bits() != 32:
		case r.MAC != nil:
			fwd++
		default:
			drop++
		}
	}

	if fwd != reachable || drop != MaxNeighborsPerNetwork-reachable {
		t.Errorf("got %d forwarding and %d drop routes; want %d and %d",
			fwd, drop, reachable, MaxNeighborsPerNetwork-reachable)
	}

	if got, want := len(d.Unresolved), MaxNeighborsPerNetwork-reachable; got != want {
		t.Errorf("got %d unresolved; want %d", got, want)
	}

	if got, want := len(d.Probe), MaxNeighborsPerNetwork+reachable; got != want {
		t.Errorf("got %d probes; want %d (failed up to the limit, and every reachable host)", got, want)
	}
}

func TestDesireSharedInterface(t *testing.T) {
	d := Desire([]string{"eth1", "eth1"}, nil, nil)
	checkRoutes(t, "routes", d.Routes, []Route{rt("eth1", "0.0.0.0/0", "")})
}

// Entries the kernel never checks don't use up a network's probes, so a
// failed host after many of them is still probed.
func TestDesireProbeBudgetSkipsUncheckedEntries(t *testing.T) {
	var neighbors []Neighbor

	for i := range MaxNeighborsPerNetwork {
		addr := fmt.Sprintf("10.1.%d.%d", (i+1)/256, (i+1)%256)
		neighbors = append(neighbors, neigh(acc, addr, "00:00:00:00:00:00", NeighNoARP))
	}

	neighbors = append(neighbors, neigh(acc, "10.1.200.1", macA, NeighFailed))

	d := Desire(ifaces, []KernelRoute{onLink("10.1.0.0/16", acc)}, neighbors)
	checkHops(t, "probe", d.Probe, []NextHop{hop(acc, "10.1.200.1")})
}
