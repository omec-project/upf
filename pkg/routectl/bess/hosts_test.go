// SPDX-FileCopyrightText: 2026 The Linux Foundation
// SPDX-License-Identifier: Apache-2.0

package bess

import (
	"fmt"
	"net"
	"slices"
	"testing"

	"github.com/omec-project/upf-epc/pkg/fake_bess"
	"github.com/omec-project/upf-epc/pkg/routectl"
)

// hostRoutes returns n attached hosts' /32 routes on core, 10.2.0.1 up,
// each with its own MAC.
func hostRoutes(n int) []routectl.Route {
	routes := make([]routectl.Route, 0, n)

	for i := 1; i <= n; i++ {
		mac := net.HardwareAddr{0x02, 0, 0, 0, 0x01, byte(i)}
		routes = append(routes, route(core, fmt.Sprintf("10.2.0.%d/32", i), mac))
	}

	return routes
}

// applyCalls returns the indexes, among calls, of the apply commands on m
// and of the module creations whose name has the prefix.
func applyCalls(calls []fake_bess.Call, m, prefix string) (applies, creates []int) {
	for i, c := range calls {
		switch {
		case c.Method == fake_bess.MethodModuleCommand && c.Module == m && c.Cmd == cmdApply:
			applies = append(applies, i)
		case c.Method == fake_bess.MethodCreateModule && len(c.Module) >= len(prefix) && c.Module[:len(prefix)] == prefix:
			creates = append(creates, i)
		}
	}

	return applies, creates
}

// With many attached hosts to set up, the default route is set before any
// host's next-hop module is built, so it doesn't wait for them.
func TestManyHostsAreSetAfterTheOtherRoutes(t *testing.T) {
	b := newTestBESS(t)
	b.read(t)

	set := append([]routectl.Route{
		route(core, "0.0.0.0/0", macA),
		route(core, "10.0.1.1/32", macA), // the gateway's own /32
	}, hostRoutes(splitThreshold+4)...)

	mark := len(b.fake.Calls())

	result, err := b.a.Apply(t.Context(), set, nil)
	if err != nil {
		t.Fatal(err)
	}

	if len(result.Failed) > 0 || len(result.Errors) > 0 {
		t.Fatalf("failed %v, errors %v", result.Failed, result.Errors)
	}

	applies, creates := applyCalls(b.fake.Calls()[mark:], routesModule(core), "coreDstMAC0200000001")
	if len(applies) != 2 {
		t.Fatalf("%d applies on %s, want 2", len(applies), routesModule(core))
	}

	if len(creates) != splitThreshold+4 {
		t.Fatalf("%d host modules created, want %d", len(creates), splitThreshold+4)
	}

	if applies[0] > creates[0] {
		t.Errorf("the first apply (call %d) came after the first host module (call %d)", applies[0], creates[0])
	}

	if applies[1] < creates[len(creates)-1] {
		t.Errorf("the hosts' apply (call %d) came before the last host module (call %d)", applies[1], creates[len(creates)-1])
	}

	routes, broken := b.read(t)
	if len(broken) > 0 {
		t.Errorf("broken %v", broken)
	}

	// Every route is set, besides the pipeline's access default route.
	checkRoutes(t, routes, append(slices.Clone(set), route(acc, "0.0.0.0/0", nil))...)
}

// A few hosts are set with everything else, in one apply: one pause of the
// workers.
func TestAFewHostsAreSetInOneApply(t *testing.T) {
	b := newTestBESS(t)
	b.read(t)

	set := append([]routectl.Route{route(core, "0.0.0.0/0", macA)}, hostRoutes(3)...)
	mark := len(b.fake.Calls())

	if _, err := b.a.Apply(t.Context(), set, nil); err != nil {
		t.Fatal(err)
	}

	if applies, _ := applyCalls(b.fake.Calls()[mark:], routesModule(core), ""); len(applies) != 1 {
		t.Errorf("%d applies on %s, want 1", len(applies), routesModule(core))
	}
}

func TestHostsLast(t *testing.T) {
	gwMAC := macA
	known := net.HardwareAddr{0x02, 0, 0, 0, 0x02, 0x01}

	// The Read found known's module with its whole path.
	st := &ifaceState{
		nextHops:  map[string]net.HardwareAddr{dstMACModule(core, known): known},
		toMerge:   map[string]bool{dstMACModule(core, known): true},
		gateOf:    map[string]uint64{dstMACModule(core, known): 3},
		usedGates: map[uint64]bool{3: true},
	}

	hosts := hostRoutes(splitThreshold)
	others := []routectl.Route{
		route(core, "0.0.0.0/0", gwMAC),
		route(core, "10.0.1.1/32", gwMAC), // shares the gateway's module
		route(core, "10.3.0.1/32", known), // its path is whole
		route(core, "10.4.0.0/16", nil),   // to the drop gate
		route(core, "10.0.1.9/32", nil),   // a failed host, to the drop gate
	}

	first, last := hostsLast(core, st, append(slices.Clone(others), hosts...))
	if !slices.EqualFunc(first, others, sameRoute) {
		t.Errorf("first %v, want %v", first, others)
	}

	if !slices.EqualFunc(last, hosts, sameRoute) {
		t.Errorf("hosts %v, want %v", last, hosts)
	}

	// One host fewer than splitThreshold: no split.
	all := append(slices.Clone(others), hosts[1:]...)

	first, last = hostsLast(core, st, all)
	if !slices.EqualFunc(first, all, sameRoute) || len(last) > 0 {
		t.Errorf("below the threshold: first %v, hosts %v", first, last)
	}
}

func sameRoute(a, b routectl.Route) bool {
	return a.RouteKey == b.RouteKey && slices.Equal(a.MAC, b.MAC)
}
