// SPDX-FileCopyrightText: 2026 The Linux Foundation
// SPDX-License-Identifier: Apache-2.0

package routectl

import (
	"net"
	"net/netip"
	"slices"
	"testing"
)

const (
	acc  = "access"
	core = "core"

	macA = "02:00:00:00:00:0a"
	macB = "02:00:00:00:00:0b"
	macC = "02:00:00:00:00:0c"
)

var ifaces = []string{acc, core}

func mac(s string) net.HardwareAddr {
	if s == "" {
		return nil
	}

	m, err := net.ParseMAC(s)
	if err != nil {
		panic(err)
	}

	return m
}

func key(iface, prefix string) RouteKey {
	return RouteKey{Iface: iface, Prefix: netip.MustParsePrefix(prefix)}
}

// rt is a datapath route; an empty mac is the drop gate.
func rt(iface, prefix, m string) Route {
	return Route{RouteKey: key(iface, prefix), MAC: mac(m)}
}

func hop(iface, addr string) NextHop {
	return NextHop{Iface: iface, Gateway: netip.MustParseAddr(addr)}
}

// via is a main-table unicast route through gateways on iface.
func via(prefix, iface string, gateways ...string) KernelRoute {
	r := KernelRoute{Table: MainTable, Type: RouteUnicast, Prefix: netip.MustParsePrefix(prefix)}
	for _, gw := range gateways {
		r.NextHops = append(r.NextHops, hop(iface, gw))
	}

	return r
}

// onLink is a main-table route to a network attached to iface.
func onLink(prefix, iface string) KernelRoute {
	return KernelRoute{
		Table: MainTable, Type: RouteUnicast, Scope: 253,
		Prefix:   netip.MustParsePrefix(prefix),
		NextHops: []NextHop{{Iface: iface}},
	}
}

func metric(r KernelRoute, m int) KernelRoute {
	r.Metric = m
	return r
}

func neigh(iface, addr, m string, state NeighState) Neighbor {
	return Neighbor{Iface: iface, Addr: netip.MustParseAddr(addr), MAC: mac(m), State: state}
}

// defaults are the default routes on the drop gate, on both interfaces.
func defaults() []Route {
	return []Route{rt(acc, "0.0.0.0/0", ""), rt(core, "0.0.0.0/0", "")}
}

func sortedRoutes(routes ...Route) []Route {
	routes = slices.Clone(routes)
	slices.SortFunc(routes, func(a, b Route) int { return compareKeys(a.RouteKey, b.RouteKey) })

	return routes
}

func equalRoutes(a, b []Route) bool {
	return slices.EqualFunc(a, b, func(x, y Route) bool {
		return x.RouteKey == y.RouteKey && sameMAC(x.MAC, y.MAC)
	})
}

func checkRoutes(t *testing.T, what string, got, want []Route) {
	t.Helper()

	if !equalRoutes(got, want) {
		t.Errorf("%s:\n got  %v\n want %v", what, got, want)
	}
}

func checkKeys(t *testing.T, what string, got, want []RouteKey) {
	t.Helper()

	if !slices.Equal(got, want) {
		t.Errorf("%s:\n got  %v\n want %v", what, got, want)
	}
}

func checkHops(t *testing.T, what string, got, want []NextHop) {
	t.Helper()

	if !slices.Equal(got, want) {
		t.Errorf("%s:\n got  %v\n want %v", what, got, want)
	}
}
