// SPDX-FileCopyrightText: 2026 The Linux Foundation
// SPDX-License-Identifier: Apache-2.0

// Package routectl keeps the datapath's routes in step with the kernel's.
//
// Each reconcile reads the kernel's routes and neighbors and the datapath's
// routes afresh, computes the difference, and applies it. Nothing that a
// reconcile's result depends on is carried from one reconcile to the next,
// so the controller adopts whatever it finds, and a lost event or an
// uncertain operation only delays a change until the next reconcile.
//
// The package knows interfaces, prefixes and MACs. How the datapath turns a
// route into modules and gates is behind the Datapath interface, and how the
// kernel's tables are read is behind the Kernel interface. The design is in
// plans/route-control-go.md.
package routectl

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"net/netip"
)

// A RouteKey names a route: an interface and a prefix.
type RouteKey struct {
	Iface  string
	Prefix netip.Prefix
}

func (k RouteKey) String() string {
	return k.Iface + " " + k.Prefix.String()
}

// A Route sends a prefix out of an interface to a next hop's MAC, or, with a
// nil MAC, to the drop gate.
type Route struct {
	RouteKey
	MAC net.HardwareAddr
}

func (r Route) String() string {
	if r.MAC == nil {
		return r.RouteKey.String() + " drop"
	}

	return r.RouteKey.String() + " " + r.MAC.String()
}

// sameMAC reports whether a and b send traffic to the same place. Every
// empty MAC means the drop gate.
func sameMAC(a, b net.HardwareAddr) bool {
	return bytes.Equal(a, b)
}

// Datapath is the controller's view of the datapath: routes in, routes out.
// Module naming and gate wiring are the implementation's business.
type Datapath interface {
	// Read returns the routes the datapath forwards with on ifaces, and the
	// routes whose path through the datapath is broken, which the
	// controller sets again.
	Read(ctx context.Context, ifaces []string) (routes []Route, broken []RouteKey, err error)
	// Apply sets routes (adds, moves or repairs them) and removes others, in
	// one batch. Each reconcile calls it once after Read, even with nothing to
	// set or remove, so the datapath can also finish work that Read found,
	// such as removing modules no route uses. An error means the batch as a
	// whole failed; a route that failed on its own is reported in the Result.
	// Either way, the next Read, not the Result, is what the controller acts
	// on.
	Apply(ctx context.Context, set []Route, remove []RouteKey) (Result, error)
}

// Result is what an Apply reports, for logs and metrics.
type Result struct {
	// Failed lists the routes whose set or remove did not take effect.
	Failed []RouteError
	// Errors lists the failures not tied to one route, such as a module
	// no route uses that could not be removed.
	Errors []error
}

// A RouteError is a route that could not be set or removed.
type RouteError struct {
	RouteKey
	Err error
}

func (e RouteError) Error() string {
	return fmt.Sprintf("%s: %v", e.RouteKey, e.Err)
}

func (e RouteError) Unwrap() error {
	return e.Err
}

// Kernel is the controller's view of the kernel's tables.
type Kernel interface {
	// Dump returns the IPv4 routes in the main table, on every interface,
	// and the IPv4 neighbors on ifaces. Routes on other interfaces matter
	// because a more specific one decides where the kernel sends an address.
	// Routes are in the kernel's order, as a netlink dump lists them: of
	// two routes tied on prefix and metric, the kernel uses the first.
	Dump(ctx context.Context, ifaces []string) ([]KernelRoute, []Neighbor, error)
	// Probe makes the kernel resolve addr on iface, or check a neighbor entry
	// it already has, by sending one datagram to it out of iface.
	Probe(ctx context.Context, hop NextHop) error
}

// Values from the kernel's routing tables (linux/rtnetlink.h).
const (
	// MainTable is the routing table the controller follows (RT_TABLE_MAIN).
	MainTable = 254
	// RouteUnicast is the type of an ordinary route (RTN_UNICAST).
	RouteUnicast = 1
	// ScopeHost is the scope of a route to the host itself (RT_SCOPE_HOST).
	ScopeHost = 254
)

// A KernelRoute is a route from the kernel's routing table.
type KernelRoute struct {
	Table int
	Type  int
	Scope int
	// TOS is the type-of-service value the route is limited to, or zero for
	// a route that applies to every packet.
	TOS    int
	Prefix netip.Prefix
	Metric int
	// NextHops lists the route's paths: one for an ordinary route, several
	// for a multipath route.
	NextHops []NextHop
}

// A NextHop is where a route sends traffic: out of Iface, to Gateway, or,
// with no Gateway, directly to the destination on Iface's network.
type NextHop struct {
	Iface   string
	Gateway netip.Addr
}

func (h NextHop) String() string {
	if !h.Gateway.IsValid() {
		return h.Iface
	}

	return h.Iface + " " + h.Gateway.String()
}

// NeighState is a neighbor entry's state, as the kernel's NUD_* flags.
type NeighState uint16

// Neighbor states (linux/neighbour.h).
const (
	NeighIncomplete NeighState = 0x01
	NeighReachable  NeighState = 0x02
	NeighStale      NeighState = 0x04
	NeighDelay      NeighState = 0x08
	NeighProbe      NeighState = 0x10
	NeighFailed     NeighState = 0x20
	NeighNoARP      NeighState = 0x40
	NeighPermanent  NeighState = 0x80
)

// usableStates are the states whose MAC the controller forwards to. NOARP
// entries are never checked by the kernel; their MAC is used as it is.
const usableStates = NeighReachable | NeighStale | NeighDelay | NeighProbe | NeighPermanent | NeighNoARP

// uncheckedStates are the states the kernel never checks, so probing them
// does nothing.
const uncheckedStates = NeighPermanent | NeighNoARP

// A Neighbor is an entry from the kernel's neighbor table.
type Neighbor struct {
	Iface string
	Addr  netip.Addr
	MAC   net.HardwareAddr
	State NeighState
}

// usable reports whether the controller can forward to the neighbor's MAC:
// an Ethernet address other than zero, in a state the kernel trusts.
func (n Neighbor) usable() bool {
	if n.State&usableStates == 0 || len(n.MAC) != 6 {
		return false
	}

	return !bytes.Equal(n.MAC, make(net.HardwareAddr, 6))
}
