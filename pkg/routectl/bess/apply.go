// SPDX-FileCopyrightText: 2026 The Linux Foundation
// SPDX-License-Identifier: Apache-2.0

package bess

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"slices"

	pb "github.com/omec-project/upf-epc/pfcpiface/bess_pb"
	"github.com/omec-project/upf-epc/pkg/routectl"
	"google.golang.org/protobuf/types/known/anypb"
)

var errNoRead = errors.New("Apply without a Read of the interface")

// splitThreshold is how many new next-hop modules an interface's attached
// hosts must need before Apply splits its batch into two rounds. Each new
// module costs a few BESS calls, about 17 ms on the upf-testbed, so with
// hundreds of hosts the routes behind them would wait seconds; below this
// the wait is short and one IPLookup apply, one pause of the workers, is
// better.
const splitThreshold = 16

// Apply sets and removes routes in three steps per interface, working from
// what the last Read found:
//
//  1. Build the paths the routes to set need: create each missing next-hop
//     module, connect it to <iface>Merge if it doesn't lead there, and give
//     it a free gate of <iface>Routes; connect the drop gate to
//     <iface>bad_route if it leads elsewhere.
//  2. Make one IPLookup apply call with the removes and the sets whose path
//     is whole. A set whose path could not be built is left as it is, still
//     forwarding on its old path, and reported as failed.
//  3. Destroy each next-hop module that the Read found no route using and
//     that no route to set needs. A module this batch has just emptied is
//     left for the next reconcile, which destroys it once its Read confirms
//     that nothing uses it.
//
// When an interface's attached hosts need splitThreshold or more new
// next-hop modules, steps 1 and 2 run twice: first for every other route
// and the removes, then for those hosts' routes. The routes that carry most
// traffic, such as the default route and the gNB route, then wait only for
// the modules they need, not for every host's (see hostsLast).
//
// Apply makes no BESS call if there is nothing to do. It never pauses the
// workers itself: apply pauses them for the length of the call. Each Read
// serves one Apply.
func (a *Adapter) Apply(ctx context.Context, set []routectl.Route, remove []routectl.RouteKey) (routectl.Result, error) {
	read := a.read
	a.read = nil

	sets := map[string][]routectl.Route{}
	for _, r := range set {
		sets[r.Iface] = append(sets[r.Iface], r)
	}

	removes := map[string][]routectl.RouteKey{}
	for _, k := range remove {
		removes[k.Iface] = append(removes[k.Iface], k)
	}

	for iface := range keysOf(sets, removes) {
		if read[iface] == nil {
			return routectl.Result{}, fmt.Errorf("%s: %w", iface, errNoRead)
		}
	}

	var result routectl.Result

	for _, iface := range slices.Sorted(maps.Keys(read)) {
		a.applyIface(ctx, iface, read[iface], sets[iface], removes[iface], &result)
	}

	return result, nil
}

func keysOf(sets map[string][]routectl.Route, removes map[string][]routectl.RouteKey) map[string]bool {
	ifaces := map[string]bool{}
	for iface := range sets {
		ifaces[iface] = true
	}

	for iface := range removes {
		ifaces[iface] = true
	}

	return ifaces
}

func (a *Adapter) applyIface(ctx context.Context, iface string, st *ifaceState,
	set []routectl.Route, remove []routectl.RouteKey, result *routectl.Result,
) {
	// needed holds every next-hop module a route to set needs, over both
	// rounds, so step 3 destroys none of them.
	needed := map[string]bool{}

	first, hosts := hostsLast(iface, st, set)
	a.setRoutes(ctx, iface, st, first, remove, needed, result)

	if len(hosts) > 0 {
		a.setRoutes(ctx, iface, st, hosts, nil, needed, result)
	}

	// Step 3: next-hop modules no route used at the Read and none needs.
	for _, name := range slices.Sorted(maps.Keys(st.nextHops)) {
		if st.inUse[name] || needed[name] {
			continue
		}

		resp, err := call(ctx, a, a.client.DestroyModule, &pb.DestroyModuleRequest{Name: name})
		if err == nil {
			err = check("DestroyModule "+name, resp.Error)
		}

		if err != nil && errnoOf(err) != errnoNoEntry {
			result.Errors = append(result.Errors, fmt.Errorf("DestroyModule %s: %w", name, err))
		}
	}
}

// hostsLast splits the routes to set on an interface into those to set
// first and the attached hosts' routes to set after them. A host's route is
// a /32 whose next-hop module no shorter route needs and whose path the Read
// did not find whole, so setting it means building a module. The batch is
// split only if the hosts need splitThreshold or more modules; otherwise
// every route is set at once.
func hostsLast(iface string, st *ifaceState, set []routectl.Route) (first, hosts []routectl.Route) {
	// The modules a shorter route needs are built in the first round, so a
	// host behind the same MAC, such as a gateway's own /32, goes with it.
	shared := map[string]bool{}

	for _, r := range set {
		if r.MAC != nil && r.Prefix.Bits() < r.Prefix.Addr().BitLen() {
			shared[dstMACModule(iface, r.MAC)] = true
		}
	}

	modules := map[string]bool{}

	for _, r := range set {
		if r.MAC == nil || r.Prefix.Bits() < r.Prefix.Addr().BitLen() {
			first = append(first, r)
			continue
		}

		name := dstMACModule(iface, r.MAC)
		if shared[name] || st.pathWhole(name) {
			first = append(first, r)
			continue
		}

		hosts = append(hosts, r)
		modules[name] = true
	}

	if len(modules) < splitThreshold {
		return set, nil
	}

	return first, hosts
}

// setRoutes runs steps 1 and 2 of Apply for one round: it builds the paths
// set needs, then makes one IPLookup apply call with remove and the routes
// whose path is whole. It adds the next-hop modules set needs to needed.
func (a *Adapter) setRoutes(ctx context.Context, iface string, st *ifaceState,
	set []routectl.Route, remove []routectl.RouteKey, needed map[string]bool, result *routectl.Result,
) {
	// Step 1: the paths the routes to set need. A next hop with a nil path
	// error has a gate; any other failed to be built.
	gates := map[string]uint64{}
	pathErr := map[string]error{}

	var dropErr error

	dropNeeded := false

	for _, r := range set {
		if r.MAC == nil {
			dropNeeded = true
			continue
		}

		name := dstMACModule(iface, r.MAC)
		if _, ok := gates[name]; ok {
			continue
		}

		needed[name] = true
		gates[name], pathErr[name] = a.buildNextHop(ctx, iface, st, name, r.MAC)
	}

	if dropNeeded && !st.dropOK {
		dropErr = a.reconnect(ctx, routesModule(iface), dropGate, badRouteModule(iface))
	}

	// Step 2: one apply call.
	arg := &pb.IPLookupCommandApplyArg{}

	var adds []routectl.Route

	for _, k := range remove {
		arg.Deletes = append(arg.Deletes, &pb.IPLookupCommandDeleteArg{
			Prefix: k.Prefix.Addr().String(), PrefixLen: uint64(k.Prefix.Bits()),
		})
	}

	for _, r := range set {
		gate := uint64(dropGate)
		err := dropErr

		if r.MAC != nil {
			name := dstMACModule(iface, r.MAC)
			gate, err = gates[name], pathErr[name]
		}

		if err != nil {
			result.Failed = append(result.Failed, routectl.RouteError{RouteKey: r.RouteKey, Err: err})
			continue
		}

		adds = append(adds, r)
		arg.Adds = append(arg.Adds, &pb.IPLookupCommandAddArg{
			Prefix: r.Prefix.Addr().String(), PrefixLen: uint64(r.Prefix.Bits()), Gate: gate,
		})
	}

	if len(arg.Deletes) > 0 || len(arg.Adds) > 0 {
		a.applyRoutes(ctx, iface, arg, remove, adds, result)
	}
}

// buildNextHop makes the path from <iface>Routes through the next-hop module
// name to <iface>Merge whole, and returns its gate.
func (a *Adapter) buildNextHop(ctx context.Context, iface string, st *ifaceState, name string, mac net.HardwareAddr) (uint64, error) {
	if _, ok := st.nextHops[name]; !ok {
		if err := a.createNextHop(ctx, name, mac); err != nil {
			return 0, err
		}
	}

	if !st.toMerge[name] {
		if err := a.reconnect(ctx, name, 0, mergeModule(iface)); err != nil {
			return 0, err
		}
	}

	if gate, ok := st.gateOf[name]; ok {
		return gate, nil
	}

	gate, ok := freeGate(st.usedGates)
	if !ok {
		return 0, fmt.Errorf("%s: no free gate for %s", routesModule(iface), name)
	}

	// Taken whether or not the connection succeeds: its outcome may be
	// unknown, and no other next hop should be given the same gate.
	st.usedGates[gate] = true

	if err := a.connect(ctx, routesModule(iface), gate, name); err != nil {
		return 0, err
	}

	return gate, nil
}

// freeGate returns the lowest gate a next hop may have that is not in use.
func freeGate(used map[uint64]bool) (uint64, bool) {
	for g := range uint64(lastNextHopGate + 1) {
		if !used[g] {
			return g, true
		}
	}

	return 0, false
}

func (a *Adapter) createNextHop(ctx context.Context, name string, mac net.HardwareAddr) error {
	arg, err := anypb.New(&pb.UpdateArg{Fields: []*pb.UpdateArg_Field{
		{Offset: 0, Size: 6, Value: macValue(mac)},
	}})
	if err != nil {
		return fmt.Errorf("CreateModule %s: %w", name, err)
	}

	resp, err := call(ctx, a, a.client.CreateModule, &pb.CreateModuleRequest{Name: name, Mclass: "Update", Arg: arg})
	if err != nil {
		return fmt.Errorf("CreateModule %s: %w", name, err)
	}

	// A module of that name that the Read didn't see is adopted: its MAC is
	// in its name, which is why the name is all the adapter checks.
	if err := check("CreateModule "+name, resp.Error); err != nil && errnoOf(err) != errnoExists {
		return err
	}

	return nil
}

// reconnect connects from's output gate to the module to, first
// disconnecting it from whatever it leads to, since BESS refuses to connect
// a gate that is connected.
func (a *Adapter) reconnect(ctx context.Context, from string, gate uint64, to string) error {
	resp, err := call(ctx, a, a.client.DisconnectModules, &pb.DisconnectModulesRequest{Name: from, Ogate: gate})
	if err == nil {
		err = check(fmt.Sprintf("DisconnectModules %s:%d", from, gate), resp.Error)
	}

	if err != nil {
		return err
	}

	return a.connect(ctx, from, gate, to)
}

func (a *Adapter) connect(ctx context.Context, from string, gate uint64, to string) error {
	op := fmt.Sprintf("ConnectModules %s:%d->%s", from, gate, to)

	resp, err := call(ctx, a, a.client.ConnectModules, &pb.ConnectModulesRequest{M1: from, M2: to, Ogate: gate})
	if err != nil {
		return fmt.Errorf("%s: %w", op, err)
	}

	return check(op, resp.Error)
}

// applyRoutes makes the apply call and reports each entry that failed. A
// delete of a route BESS doesn't hold is done.
func (a *Adapter) applyRoutes(ctx context.Context, iface string, arg *pb.IPLookupCommandApplyArg,
	remove []routectl.RouteKey, adds []routectl.Route, result *routectl.Result,
) {
	resp := &pb.IPLookupCommandApplyResponse{}

	err := a.command(ctx, routesModule(iface), cmdApply, arg, resp)
	if err == nil && (len(resp.Deletes) != len(remove) || len(resp.Adds) != len(adds)) {
		err = fmt.Errorf("%s apply: %d results for %d deletes and %d adds",
			routesModule(iface), len(resp.Deletes)+len(resp.Adds), len(remove), len(adds))
	}

	if err != nil {
		// The whole call failed, or its outcome is unknown.
		for _, k := range remove {
			result.Failed = append(result.Failed, routectl.RouteError{RouteKey: k, Err: err})
		}

		for _, r := range adds {
			result.Failed = append(result.Failed, routectl.RouteError{RouteKey: r.RouteKey, Err: err})
		}

		return
	}

	for i, k := range remove {
		if err := check(routesModule(iface)+" delete "+k.Prefix.String(), resp.Deletes[i]); err != nil && errnoOf(err) != errnoNoEntry {
			result.Failed = append(result.Failed, routectl.RouteError{RouteKey: k, Err: err})
		}
	}

	for i, r := range adds {
		if err := check(routesModule(iface)+" add "+r.Prefix.String(), resp.Adds[i]); err != nil {
			result.Failed = append(result.Failed, routectl.RouteError{RouteKey: r.RouteKey, Err: err})
		}
	}
}
