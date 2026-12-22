// SPDX-FileCopyrightText: 2026 The Linux Foundation
// SPDX-License-Identifier: Apache-2.0

package bess

import (
	"context"
	"fmt"
	"net"
	"net/netip"

	pb "github.com/omec-project/upf-epc/pfcpiface/bess_pb"
	"github.com/omec-project/upf-epc/pkg/routectl"
)

// ifaceState is what a Read found on one interface, which the next Apply
// works from.
type ifaceState struct {
	// gates maps each connected output gate of <iface>Routes to the module
	// it leads to.
	gates map[uint64]string
	// usedGates holds every gate a route names or that is connected: no
	// new next hop may have one.
	usedGates map[uint64]bool
	// nextHops maps each next-hop module on the interface, connected or
	// not, to its MAC.
	nextHops map[string]net.HardwareAddr
	// toMerge holds the next-hop modules whose output leads to <iface>Merge.
	toMerge map[string]bool
	// gateOf maps a next-hop module to the lowest gate of <iface>Routes
	// that leads to it.
	gateOf map[string]uint64
	// inUse holds the next-hop modules a route's gate leads to, whether or
	// not the route's path is whole.
	inUse map[string]bool
	// dropOK is set if the drop gate leads to <iface>bad_route.
	dropOK bool
}

// pathWhole reports whether the Read found the next-hop module name with
// its whole path, from a gate of <iface>Routes to <iface>Merge, so a route
// can use it with no other BESS call.
func (st *ifaceState) pathWhole(name string) bool {
	_, exists := st.nextHops[name]
	_, hasGate := st.gateOf[name]

	return exists && st.toMerge[name] && hasGate
}

// Read returns the routes BESS forwards with on ifaces, and the routes whose
// path is broken. A route has a MAC only if its gate leads to a next-hop
// module that leads to <iface>Merge, and is on the drop gate only if that
// gate leads to <iface>bad_route; any other route is broken.
func (a *Adapter) Read(ctx context.Context, ifaces []string) ([]routectl.Route, []routectl.RouteKey, error) {
	a.read = nil

	list, err := call(ctx, a, a.client.ListModules, &pb.EmptyRequest{})
	if err != nil {
		return nil, nil, fmt.Errorf("ListModules: %w", err)
	}

	if err := check("ListModules", list.Error); err != nil {
		return nil, nil, err
	}

	read := map[string]*ifaceState{}

	var (
		routes []routectl.Route
		broken []routectl.RouteKey
	)

	for _, iface := range ifaces {
		st, r, b, err := a.readIface(ctx, iface, list.Modules)
		if err != nil {
			return nil, nil, err
		}

		read[iface] = st
		routes = append(routes, r...)
		broken = append(broken, b...)
	}

	a.read = read

	return routes, broken, nil
}

func (a *Adapter) readIface(ctx context.Context, iface string, modules []*pb.ListModulesResponse_Module) (
	*ifaceState, []routectl.Route, []routectl.RouteKey, error,
) {
	st := &ifaceState{
		gates:     map[uint64]string{},
		usedGates: map[uint64]bool{},
		nextHops:  map[string]net.HardwareAddr{},
		toMerge:   map[string]bool{},
		gateOf:    map[string]uint64{},
		inUse:     map[string]bool{},
	}

	for _, m := range modules {
		if mac, ok := parseDstMACModule(iface, m.Name); ok {
			st.nextHops[m.Name] = mac
		}
	}

	dump := &pb.IPLookupCommandDumpResponse{}
	if err := a.command(ctx, routesModule(iface), cmdDump, &pb.EmptyArg{}, dump); err != nil {
		return nil, nil, nil, err
	}

	info, err := a.moduleInfo(ctx, routesModule(iface))
	if err != nil {
		return nil, nil, nil, err
	}

	for _, g := range info.Ogates {
		st.gates[g.Ogate] = g.Name
		st.usedGates[g.Ogate] = true

		// Only a next-hop gate counts: a module behind the drop gate, or
		// BESS's, gets a gate of its own.
		if _, ok := st.nextHops[g.Name]; ok && g.Ogate <= lastNextHopGate {
			if old, seen := st.gateOf[g.Name]; !seen || g.Ogate < old {
				st.gateOf[g.Name] = g.Ogate
			}
		}
	}

	st.dropOK = st.gates[dropGate] == badRouteModule(iface)

	merge, err := a.moduleInfo(ctx, mergeModule(iface))
	if err != nil {
		return nil, nil, nil, err
	}

	for _, ig := range merge.Igates {
		for _, up := range ig.Ogates {
			if up.Ogate == 0 {
				st.toMerge[up.Name] = true
			}
		}
	}

	var (
		routes []routectl.Route
		broken []routectl.RouteKey
	)

	for _, r := range dump.Routes {
		addr, err := netip.ParseAddr(r.Prefix)
		if err != nil || r.PrefixLen > 32 {
			return nil, nil, nil, fmt.Errorf("%s dump: bad route %s/%d", routesModule(iface), r.Prefix, r.PrefixLen)
		}

		key := routectl.RouteKey{Iface: iface, Prefix: netip.PrefixFrom(addr, int(r.PrefixLen))}
		st.usedGates[r.Gate] = true

		next := st.gates[r.Gate]
		mac, isNextHop := st.nextHops[next]

		if isNextHop {
			st.inUse[next] = true
		}

		switch {
		case r.Gate == dropGate && st.dropOK:
			routes = append(routes, routectl.Route{RouteKey: key})
		case r.Gate < dropGate && isNextHop && st.toMerge[next]:
			routes = append(routes, routectl.Route{RouteKey: key, MAC: mac})
		default:
			// On BESS's built-in drop gate, a gate with nothing behind it,
			// or a path that doesn't reach <iface>Merge.
			broken = append(broken, key)
		}
	}

	return st, routes, broken, nil
}

func (a *Adapter) moduleInfo(ctx context.Context, name string) (*pb.GetModuleInfoResponse, error) {
	info, err := call(ctx, a, a.client.GetModuleInfo, &pb.GetModuleInfoRequest{Name: name})
	if err != nil {
		return nil, fmt.Errorf("GetModuleInfo %s: %w", name, err)
	}

	if err := check("GetModuleInfo "+name, info.Error); err != nil {
		return nil, err
	}

	return info, nil
}
