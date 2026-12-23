// SPDX-FileCopyrightText: 2026 The Linux Foundation
// SPDX-License-Identifier: Apache-2.0

package routectl

import (
	"cmp"
	"net/netip"
	"slices"
)

// MaxNeighborsPerNetwork caps how many neighbors on one attached network get
// a route of their own, reachable ones first, and separately how many of its
// unresolved neighbors are probed. The route limit is shared because each
// /24 holding a /32 takes one of the 512 groups a BESS route table has for
// prefixes longer than /24 (MAX_ROUTE_TBL8S in conf/parser.py).
const MaxNeighborsPerNetwork = 512

// defaultRoute is the prefix of the default route, which every watched
// interface always has.
var defaultRoute = netip.PrefixFrom(netip.IPv4Unspecified(), 0)

// Desired is what the kernel's tables call for in the datapath.
type Desired struct {
	// Routes is every route the datapath should hold on the watched
	// interfaces, sorted by RouteKey.
	Routes []Route
	// Unresolved lists the routes on the drop gate because none of their
	// next hops has a usable MAC yet: a gateway, or a neighbor on an
	// attached network that the kernel lists as unresolved.
	Unresolved []RouteKey
	// Multipath lists the routes the kernel spreads over several next hops,
	// of which only one is programmed on each interface.
	Multipath []RouteKey
	// Probe lists the next hops the routes need whose neighbor entries the
	// kernel checks, sorted.
	Probe []NextHop
	// NoMAC lists the next hops in Probe that have no usable MAC, sorted.
	NoMAC []NextHop
}

// Desire computes the datapath routes that the kernel's routes and neighbors
// call for on ifaces. It is a pure function of its arguments; the rules are
// in section 1 of plans/route-control-go.md.
func Desire(ifaces []string, routes []KernelRoute, neighbors []Neighbor) Desired {
	// Access and core may share one interface; each interface counts once.
	ifaces = slices.Compact(slices.Sorted(slices.Values(ifaces)))
	watched := make(map[string]bool, len(ifaces))

	for _, iface := range ifaces {
		watched[iface] = true
	}

	main := mainRoutes(routes)
	neighs := make(map[NextHop]Neighbor, len(neighbors))

	for _, n := range neighbors {
		if watched[n.Iface] && n.Addr.Is4() {
			neighs[NextHop{Iface: n.Iface, Gateway: n.Addr}] = n
		}
	}

	b := builder{neighs: neighs, probe: map[NextHop]bool{}}
	chosen := chooseRoutes(watched, main)
	// attached maps each attached network the kernel uses for its prefix
	// to that kernel route.
	attached := map[RouteKey]*KernelRoute{}

	for _, iface := range ifaces {
		key := RouteKey{Iface: iface, Prefix: defaultRoute}
		if _, ok := chosen[key]; !ok {
			b.routes = append(b.routes, Route{RouteKey: key})
		}
	}

	winners := prefixWinners(main)

	for key, c := range chosen {
		// Of routes tied on the prefix, the kernel uses the first; an
		// attached network that comes after a gateway route is not used.
		if c.onLink && key.Prefix.Bits() > 0 {
			if r := winners[key.Prefix]; r.Type == RouteUnicast && reachesOnLink(r, key.Iface) {
				attached[key] = r
			}
		}
	}

	hosts := b.addAttachedHosts(attached, chosen, main)

	for key := range attached {
		// An attached /32 names its one host, so a host the kernel has no
		// entry for yet is probed, which makes the kernel resolve it. A
		// wider network's unseen hosts can't be listed; see the plan.
		hop := NextHop{Iface: key.Iface, Gateway: key.Prefix.Addr()}
		if _, ok := b.neighs[hop]; key.Prefix.IsSingleIP() && !ok {
			b.needs(hop, Neighbor{}, false)
		}
	}

	for key, c := range chosen {
		if hosts[key] {
			// An on-link /32 that the kernel uses ahead of a tied gateway
			// route: the neighbor's own route is the one for this key.
			continue
		}

		switch {
		case len(c.gateways) > 0:
			b.addGatewayRoute(key, c)
		case c.multipath:
			b.multipath = append(b.multipath, key)
		}

		if len(c.gateways) == 0 && key.Prefix == defaultRoute {
			// A default route with no gateway can't be followed: the
			// datapath has no MAC for "any address on this link".
			b.routes = append(b.routes, Route{RouteKey: key})
		}
	}

	return b.result()
}

// mainRoutes returns the IPv4 routes in the main table that apply to every
// packet, in the kernel's order, with their prefixes masked. A route in any
// other table is ignored.
func mainRoutes(routes []KernelRoute) []KernelRoute {
	var main []KernelRoute

	for _, r := range routes {
		// A route for one TOS value applies to only some packets, and the
		// datapath matches the destination alone, so it is left out; the
		// kernel's route for every other TOS value is followed.
		if r.Table != MainTable || r.TOS != 0 || !r.Prefix.IsValid() || !r.Prefix.Addr().Is4() {
			continue
		}

		r.Prefix = r.Prefix.Masked()
		main = append(main, r)
	}

	return main
}

// A choice is the route the kernel uses for one prefix on one interface:
// the next hops of its lowest-metric unicast routes there.
type choice struct {
	metric   int
	gateways []netip.Addr
	// onLink is set when a chosen route reaches the network directly on
	// this interface, with a scope other than host.
	onLink bool
	// multipath is set when a chosen route has several next hops, even if
	// only one of them is on this interface.
	multipath bool
}

// chooseRoutes picks, for each prefix on each watched interface, the next
// hops of the lowest-metric unicast routes, as the kernel does. Routes with
// equal metrics on one interface are merged into one multipath route.
func chooseRoutes(watched map[string]bool, main []KernelRoute) map[RouteKey]*choice {
	chosen := map[RouteKey]*choice{}

	for _, r := range main {
		if r.Type != RouteUnicast {
			continue
		}

		for _, hop := range r.NextHops {
			if !watched[hop.Iface] {
				continue
			}

			key := RouteKey{Iface: hop.Iface, Prefix: r.Prefix}
			c := chosen[key]

			if c == nil || r.Metric < c.metric {
				c = &choice{metric: r.Metric}
				chosen[key] = c
			} else if r.Metric > c.metric {
				continue
			}

			c.multipath = c.multipath || len(r.NextHops) > 1

			// A gateway the datapath can't resolve, such as an IPv6 one,
			// is kept: it is still the kernel's choice, and leaving it out
			// would promote a route the kernel did not choose.
			switch {
			case hop.Gateway.IsValid():
				c.gateways = append(c.gateways, hop.Gateway)
			case r.Scope != ScopeHost:
				c.onLink = true
			}
		}
	}

	return chosen
}

type builder struct {
	neighs     map[NextHop]Neighbor
	routes     []Route
	unresolved []RouteKey
	multipath  []RouteKey
	// probe holds the next hops to probe, and whether each has a usable MAC.
	probe map[NextHop]bool
}

// addGatewayRoute maps key to the lowest gateway address with a usable MAC,
// or to the drop gate if none has one.
func (b *builder) addGatewayRoute(key RouteKey, c *choice) {
	gateways := slices.Clone(c.gateways)
	slices.SortFunc(gateways, netip.Addr.Compare)
	gateways = slices.Compact(gateways)

	if len(gateways) > 1 || c.multipath {
		b.multipath = append(b.multipath, key)
	}

	route := Route{RouteKey: key}

	for _, gw := range gateways {
		if !gw.Is4() {
			continue // never usable, and nothing to probe
		}

		hop := NextHop{Iface: key.Iface, Gateway: gw}
		n, ok := b.neighs[hop]
		b.needs(hop, n, ok)

		if route.MAC == nil && ok && n.usable() {
			route.MAC = n.MAC
		}
	}

	if route.MAC == nil {
		b.unresolved = append(b.unresolved, key)
	}

	b.routes = append(b.routes, route)
}

// addAttachedHosts gives each neighbor on an attached network a route to
// itself, if the network is the route the kernel would use for the
// neighbor's address: to its MAC if usable, otherwise to the drop gate while
// the kernel resolves it, probing it so a host that comes back is noticed.
// If the network's route on that interface also has gateways, an unresolved
// neighbor gets no route and its traffic takes the gateway, as the multipath
// rule picks a usable next hop over a failed one.
// It returns the keys of the routes it added.
func (b *builder) addAttachedHosts(
	attached map[RouteKey]*KernelRoute, chosen map[RouteKey]*choice, main []KernelRoute,
) map[RouteKey]bool {
	hosts := map[RouteKey][]Neighbor{}
	added := map[RouteKey]bool{}

	for _, n := range b.neighs {
		r := kernelRouteFor(main, netip.PrefixFrom(n.Addr, 32))
		if r == nil {
			continue
		}

		network := RouteKey{Iface: n.Iface, Prefix: r.Prefix}
		if attached[network] == r {
			hosts[network] = append(hosts[network], n)
		}
	}

	for network, ns := range hosts {
		// Reachable hosts first, so failed ones never take their routes.
		slices.SortFunc(ns, func(a, b Neighbor) int {
			return cmp.Or(-compareBool(a.usable(), b.usable()), a.Addr.Compare(b.Addr))
		})

		var routes, probes int

		for _, n := range ns {
			hop := NextHop{Iface: n.Iface, Gateway: n.Addr}
			key := RouteKey{Iface: n.Iface, Prefix: netip.PrefixFrom(n.Addr, 32)}

			switch {
			case n.usable():
				if routes == MaxNeighborsPerNetwork {
					continue
				}

				routes++
				b.routes = append(b.routes, Route{RouteKey: key, MAC: n.MAC})
				b.needs(hop, n, true)
			case n.State&uncheckedStates == 0:
				// A host that failed may come back without sending the
				// kernel anything; probing it is what notices.
				if probes == MaxNeighborsPerNetwork {
					continue
				}

				probes++
				b.needs(hop, n, true)

				if routes == MaxNeighborsPerNetwork || len(chosen[network].gateways) > 0 {
					continue
				}

				// The kernel drops traffic to a host it is resolving, or
				// that failed, rather than sending it by another route. An
				// address it has never resolved has no entry and takes the
				// next route the datapath holds, usually the default, whose
				// reply path lets the kernel learn it.
				routes++
				b.routes = append(b.routes, Route{RouteKey: key})
				b.unresolved = append(b.unresolved, key)
			default:
				continue
			}

			added[key] = true

			// An on-link /32 stands in for the network's own route, so it
			// carries the marker of the kernel route it came from.
			if key == network && len(attached[network].NextHops) > 1 {
				b.multipath = append(b.multipath, key)
			}
		}
	}

	return added
}

// prefixWinners maps each prefix in main to the route the kernel uses for
// it among the routes with exactly that prefix: the lowest metric, and the
// first in the kernel's order among those tied.
func prefixWinners(main []KernelRoute) map[netip.Prefix]*KernelRoute {
	winners := make(map[netip.Prefix]*KernelRoute, len(main))

	for i := range main {
		r := &main[i]
		if best := winners[r.Prefix]; best == nil || r.Metric < best.Metric {
			winners[r.Prefix] = r
		}
	}

	return winners
}

// kernelRouteFor returns the route the kernel would use for the addresses
// in p: the most specific main-table route that covers p, the lowest metric
// among those, and the first in the kernel's order among routes still tied.
func kernelRouteFor(main []KernelRoute, p netip.Prefix) *KernelRoute {
	var best *KernelRoute

	for i := range main {
		r := &main[i]
		if r.Prefix.Bits() > p.Bits() || !r.Prefix.Contains(p.Addr()) {
			continue
		}

		if best == nil || r.Prefix.Bits() > best.Prefix.Bits() ||
			(r.Prefix.Bits() == best.Prefix.Bits() && r.Metric < best.Metric) {
			best = r
		}
	}

	return best
}

// reachesOnLink reports whether r reaches its network directly on iface:
// with a scope other than host and a next hop there without a gateway.
func reachesOnLink(r *KernelRoute, iface string) bool {
	return r.Scope != ScopeHost && slices.ContainsFunc(r.NextHops, func(h NextHop) bool {
		return h.Iface == iface && !h.Gateway.IsValid()
	})
}

// needs records that a route needs hop, so it is probed unless the kernel
// never checks its entry.
func (b *builder) needs(hop NextHop, n Neighbor, ok bool) {
	if !ok || n.State&uncheckedStates == 0 {
		b.probe[hop] = ok && n.usable()
	}
}

func (b *builder) result() Desired {
	d := Desired{
		Routes:     b.routes,
		Unresolved: b.unresolved,
		Multipath:  b.multipath,
	}

	for hop, usable := range b.probe {
		d.Probe = append(d.Probe, hop)

		if !usable {
			d.NoMAC = append(d.NoMAC, hop)
		}
	}

	slices.SortFunc(d.Routes, func(a, b Route) int { return compareKeys(a.RouteKey, b.RouteKey) })
	slices.SortFunc(d.Unresolved, compareKeys)
	slices.SortFunc(d.Multipath, compareKeys)
	slices.SortFunc(d.Probe, compareHops)
	slices.SortFunc(d.NoMAC, compareHops)

	return d
}

func compareKeys(a, b RouteKey) int {
	return cmp.Or(
		cmp.Compare(a.Iface, b.Iface),
		a.Prefix.Addr().Compare(b.Prefix.Addr()),
		cmp.Compare(a.Prefix.Bits(), b.Prefix.Bits()),
	)
}

func compareBool(a, b bool) int {
	switch {
	case a == b:
		return 0
	case a:
		return 1
	default:
		return -1
	}
}

func compareHops(a, b NextHop) int {
	return cmp.Or(cmp.Compare(a.Iface, b.Iface), a.Gateway.Compare(b.Gateway))
}
