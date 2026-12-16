// SPDX-FileCopyrightText: 2026 The Linux Foundation
// SPDX-License-Identifier: Apache-2.0

package routectl

import (
	"cmp"
	"net/netip"
	"slices"
)

// MaxNeighborsPerNetwork caps how many neighbors on one attached network get
// a route of their own.
const MaxNeighborsPerNetwork = 512

// DefaultRoute is the prefix of the default route, which every watched
// interface always has.
var DefaultRoute = netip.PrefixFrom(netip.IPv4Unspecified(), 0)

// Desired is what the kernel's tables call for in the datapath.
type Desired struct {
	// Routes is every route the datapath should hold on the watched
	// interfaces, sorted by RouteKey.
	Routes []Route
	// Unresolved lists the routes on the drop gate because none of their
	// gateways has a usable MAC yet.
	Unresolved []RouteKey
	// Multipath lists the routes with several gateways, of which only one
	// is programmed.
	Multipath []RouteKey
	// Probe lists the next hops the routes need whose neighbor entries the
	// kernel checks, sorted.
	Probe []NextHop
}

// Desire computes the datapath routes that the kernel's routes and neighbors
// call for on ifaces. It is a pure function of its arguments; the rules are
// in section 1 of plans/route-control-go.md.
func Desire(ifaces []string, routes []KernelRoute, neighbors []Neighbor) Desired {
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

	for _, iface := range ifaces {
		key := RouteKey{Iface: iface, Prefix: DefaultRoute}
		if _, ok := chosen[key]; !ok {
			b.routes = append(b.routes, Route{RouteKey: key})
		}
	}

	for key, c := range chosen {
		switch {
		case len(c.gateways) > 0:
			b.addGatewayRoute(key, c.gateways)
		case key.Prefix.Bits() > 0 && c.scope != ScopeHost:
			b.addAttachedNetwork(key, main)
		case key.Prefix == DefaultRoute:
			// A default route with no gateway can't be followed: the
			// datapath has no MAC for "any address on this link".
			b.routes = append(b.routes, Route{RouteKey: key})
		}
	}

	return b.result()
}

// mainRoutes returns the IPv4 routes in the main table, with their prefixes
// masked. A route in any other table is ignored.
func mainRoutes(routes []KernelRoute) []KernelRoute {
	var main []KernelRoute

	for _, r := range routes {
		if r.Table != MainTable || !r.Prefix.IsValid() || !r.Prefix.Addr().Is4() {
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
	scope    int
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
			// An IPv4 route through an IPv6 gateway has no IPv4 neighbor to
			// resolve, so it is skipped.
			if !watched[hop.Iface] || (hop.Gateway.IsValid() && !hop.Gateway.Is4()) {
				continue
			}

			key := RouteKey{Iface: hop.Iface, Prefix: r.Prefix}
			c := chosen[key]

			if c == nil || r.Metric < c.metric {
				c = &choice{metric: r.Metric, scope: r.Scope}
				chosen[key] = c
			} else if r.Metric > c.metric {
				continue
			}

			if hop.Gateway.IsValid() {
				c.gateways = append(c.gateways, hop.Gateway)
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
	probe      map[NextHop]bool
}

// addGatewayRoute maps key to the lowest gateway address with a usable MAC,
// or to the drop gate if none has one.
func (b *builder) addGatewayRoute(key RouteKey, gateways []netip.Addr) {
	slices.SortFunc(gateways, netip.Addr.Compare)
	gateways = slices.Compact(gateways)

	if len(gateways) > 1 {
		b.multipath = append(b.multipath, key)
	}

	route := Route{RouteKey: key}

	for _, gw := range gateways {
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

// addAttachedNetwork gives each neighbor on an attached network a route to
// itself, if the network is the route the kernel would use for it.
func (b *builder) addAttachedNetwork(network RouteKey, main []KernelRoute) {
	var hosts []Neighbor

	for hop, n := range b.neighs {
		if hop.Iface == network.Iface && network.Prefix.Contains(n.Addr) && n.usable() &&
			kernelSendsOnLink(main, n.Addr, network) {
			hosts = append(hosts, n)
		}
	}

	slices.SortFunc(hosts, func(a, b Neighbor) int { return a.Addr.Compare(b.Addr) })

	for _, n := range hosts[:min(len(hosts), MaxNeighborsPerNetwork)] {
		key := RouteKey{Iface: n.Iface, Prefix: netip.PrefixFrom(n.Addr, 32)}
		b.routes = append(b.routes, Route{RouteKey: key, MAC: n.MAC})
		b.needs(NextHop{Iface: n.Iface, Gateway: n.Addr}, n, true)
	}
}

// kernelSendsOnLink reports whether the route the kernel would use for addr
// (the most specific main-table route containing it, lowest metric first) is
// the attached network. Otherwise a more specific route, say a gateway route
// inside the network, decides where addr's traffic goes.
func kernelSendsOnLink(main []KernelRoute, addr netip.Addr, network RouteKey) bool {
	bits, metric := -1, 0

	for _, r := range main {
		if !r.Prefix.Contains(addr) {
			continue
		}

		if r.Prefix.Bits() > bits || (r.Prefix.Bits() == bits && r.Metric < metric) {
			bits, metric = r.Prefix.Bits(), r.Metric
		}
	}

	if bits != network.Prefix.Bits() {
		return false
	}

	for _, r := range main {
		if r.Prefix != network.Prefix || r.Metric != metric || r.Type != RouteUnicast {
			continue
		}

		for _, hop := range r.NextHops {
			if hop.Iface == network.Iface && !hop.Gateway.IsValid() {
				return true
			}
		}
	}

	return false
}

// needs records that a route needs hop, so it is probed unless the kernel
// never checks its entry.
func (b *builder) needs(hop NextHop, n Neighbor, ok bool) {
	if !ok || n.State&uncheckedStates == 0 {
		b.probe[hop] = true
	}
}

func (b *builder) result() Desired {
	d := Desired{
		Routes:     b.routes,
		Unresolved: b.unresolved,
		Multipath:  b.multipath,
	}

	for hop := range b.probe {
		d.Probe = append(d.Probe, hop)
	}

	slices.SortFunc(d.Routes, func(a, b Route) int { return compareKeys(a.RouteKey, b.RouteKey) })
	slices.SortFunc(d.Unresolved, compareKeys)
	slices.SortFunc(d.Multipath, compareKeys)
	slices.SortFunc(d.Probe, compareHops)

	return d
}

func compareKeys(a, b RouteKey) int {
	return cmp.Or(
		cmp.Compare(a.Iface, b.Iface),
		a.Prefix.Addr().Compare(b.Prefix.Addr()),
		cmp.Compare(a.Prefix.Bits(), b.Prefix.Bits()),
	)
}

func compareHops(a, b NextHop) int {
	return cmp.Or(cmp.Compare(a.Iface, b.Iface), a.Gateway.Compare(b.Gateway))
}
