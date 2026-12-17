// SPDX-FileCopyrightText: 2026 The Linux Foundation
// SPDX-License-Identifier: Apache-2.0

package routectl

import (
	"context"
	"net"
	"slices"
)

// FakeDatapath is a Datapath held in memory, for tests.
type FakeDatapath struct {
	// Routes is what the datapath forwards with; a nil MAC is the drop gate.
	Routes map[RouteKey]net.HardwareAddr
	// Broken marks routes whose path is broken. Setting or removing a route
	// repairs it.
	Broken map[RouteKey]bool
	// Fail makes setting or removing a route fail with its error.
	Fail map[RouteKey]error
	// ReadErr and ApplyErr make every Read or Apply fail.
	ReadErr  error
	ApplyErr error
	// Applies records each Apply call.
	Applies []FakeApply
}

// FakeApply is one Apply call to a FakeDatapath.
type FakeApply struct {
	Set    []Route
	Remove []RouteKey
}

// NewFakeDatapath returns a FakeDatapath that holds routes.
func NewFakeDatapath(routes ...Route) *FakeDatapath {
	d := &FakeDatapath{
		Routes: map[RouteKey]net.HardwareAddr{},
		Broken: map[RouteKey]bool{},
		Fail:   map[RouteKey]error{},
	}

	for _, r := range routes {
		d.Routes[r.RouteKey] = r.MAC
	}

	return d
}

// Read returns the routes and broken routes on ifaces, sorted.
func (d *FakeDatapath) Read(_ context.Context, ifaces []string) ([]Route, []RouteKey, error) {
	if d.ReadErr != nil {
		return nil, nil, d.ReadErr
	}

	var (
		routes []Route
		broken []RouteKey
	)

	for k, mac := range d.Routes {
		if slices.Contains(ifaces, k.Iface) {
			routes = append(routes, Route{RouteKey: k, MAC: mac})
		}
	}

	for k := range d.Broken {
		if slices.Contains(ifaces, k.Iface) {
			broken = append(broken, k)
		}
	}

	slices.SortFunc(routes, func(a, b Route) int { return compareKeys(a.RouteKey, b.RouteKey) })
	slices.SortFunc(broken, compareKeys)

	return routes, broken, nil
}

// Apply removes and then sets routes, except those Fail names.
func (d *FakeDatapath) Apply(_ context.Context, set []Route, remove []RouteKey) (Result, error) {
	d.Applies = append(d.Applies, FakeApply{Set: slices.Clone(set), Remove: slices.Clone(remove)})

	if d.ApplyErr != nil {
		return Result{}, d.ApplyErr
	}

	var res Result

	for _, k := range remove {
		if err := d.Fail[k]; err != nil {
			res.Failed = append(res.Failed, RouteError{RouteKey: k, Err: err})
			continue
		}

		delete(d.Routes, k)
		delete(d.Broken, k)
	}

	for _, r := range set {
		if err := d.Fail[r.RouteKey]; err != nil {
			res.Failed = append(res.Failed, RouteError{RouteKey: r.RouteKey, Err: err})
			continue
		}

		d.Routes[r.RouteKey] = slices.Clone(r.MAC)
		delete(d.Broken, r.RouteKey)
	}

	return res, nil
}

// FakeKernel is a Kernel held in memory, for tests.
type FakeKernel struct {
	Routes    []KernelRoute
	Neighbors []Neighbor
	// DumpErr makes every Dump fail, and ProbeErr every Probe.
	DumpErr  error
	ProbeErr error
	// Probes records each probed next hop.
	Probes []NextHop
	// OnProbe, if set, is called with each probed next hop.
	OnProbe func(NextHop)
}

// Dump returns every route and the neighbors on ifaces.
func (k *FakeKernel) Dump(_ context.Context, ifaces []string) ([]KernelRoute, []Neighbor, error) {
	if k.DumpErr != nil {
		return nil, nil, k.DumpErr
	}

	var neighbors []Neighbor

	for _, n := range k.Neighbors {
		if slices.Contains(ifaces, n.Iface) {
			neighbors = append(neighbors, n)
		}
	}

	return slices.Clone(k.Routes), neighbors, nil
}

// Probe records hop.
func (k *FakeKernel) Probe(_ context.Context, hop NextHop) error {
	k.Probes = append(k.Probes, hop)

	if k.OnProbe != nil {
		k.OnProbe(hop)
	}

	return k.ProbeErr
}
