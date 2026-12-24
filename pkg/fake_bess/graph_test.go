// SPDX-FileCopyrightText: 2026 The Linux Foundation
// SPDX-License-Identifier: Apache-2.0

package fake_bess

import (
	"context"
	"net/netip"
	"testing"

	"github.com/omec-project/upf-epc/pfcpiface/bess_pb"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
)

// net10 is the network most cases use.
const net10 = "10.0.0.0"

// The graph answers as bessd does: these are the rules and errnos of
// bess/core/bessctl.cc, module.cc and modules/ip_lookup.cc.

// routesName is the IPLookup module of the interface newGraph sets up.
const routesName = "coreRoutes"

func newGraph(t *testing.T) (*FakeBESS, *fakeBessService) {
	t.Helper()

	b := NewFakeBESS()
	b.AddRoutePipeline("core")

	return b, b.service
}

func code(e *bess_pb.Error) int32 { return e.GetCode() }

// create, connect, disconnect and destroy run one graph RPC, failing the test
// on a gRPC error, and return the error BESS answered with.
func create(t *testing.T, s *fakeBessService, name, mclass string) *bess_pb.Error {
	t.Helper()

	resp, err := s.CreateModule(context.Background(), &bess_pb.CreateModuleRequest{Name: name, Mclass: mclass})
	if err != nil {
		t.Fatal(err)
	}

	return resp.Error
}

func connect(t *testing.T, s *fakeBessService, m1 string, ogate uint64, m2 string) *bess_pb.Error {
	t.Helper()

	resp, err := s.ConnectModules(context.Background(), &bess_pb.ConnectModulesRequest{M1: m1, M2: m2, Ogate: ogate})
	if err != nil {
		t.Fatal(err)
	}

	return resp.Error
}

func disconnect(t *testing.T, s *fakeBessService, name string, ogate uint64) *bess_pb.Error {
	t.Helper()

	resp, err := s.DisconnectModules(context.Background(), &bess_pb.DisconnectModulesRequest{Name: name, Ogate: ogate})
	if err != nil {
		t.Fatal(err)
	}

	return resp.Error
}

func destroy(t *testing.T, s *fakeBessService, name string) *bess_pb.Error {
	t.Helper()

	resp, err := s.DestroyModule(context.Background(), &bess_pb.DestroyModuleRequest{Name: name})
	if err != nil {
		t.Fatal(err)
	}

	return resp.Error
}

func TestGraphCreateAndConnect(t *testing.T) {
	_, s := newGraph(t)

	if e := create(t, s, "coreMerge", classUpdate); code(e) != errnoExists {
		t.Errorf("create of an existing name: %v", e)
	}

	if e := create(t, s, "x", "NoSuchClass"); code(e) != errnoNoEntry {
		t.Errorf("create of an unknown class: %v", e)
	}

	if e := create(t, s, "u", classUpdate); code(e) != 0 {
		t.Fatalf("create: %v", e)
	}

	if e := connect(t, s, routesName, 3, "u"); code(e) != 0 {
		t.Fatalf("connect: %v", e)
	}

	if e := connect(t, s, routesName, 3, "coreMerge"); code(e) != errnoBusy {
		t.Errorf("connect of a connected gate: %v", e)
	}

	if e := connect(t, s, "u", 1, "coreMerge"); code(e) != errnoInvalid {
		t.Errorf("connect of a gate Update doesn't have: %v", e)
	}

	if e := disconnect(t, s, "u", 0); code(e) != 0 {
		t.Errorf("disconnect of an unconnected gate: %v", e)
	}

	// Destroying a module disconnects the gates that led to it.
	if e := destroy(t, s, "u"); code(e) != 0 {
		t.Fatalf("destroy: %v", e)
	}

	info, err := s.GetModuleInfo(context.Background(), &bess_pb.GetModuleInfoRequest{Name: routesName})
	if err != nil {
		t.Fatal(err)
	}

	for _, g := range info.Ogates {
		if g.Name == "u" {
			t.Errorf("coreRoutes:%d still leads to a destroyed module", g.Ogate)
		}
	}
}

func command(t *testing.T, s *fakeBessService, cmd string, arg proto.Message) *bess_pb.CommandResponse {
	t.Helper()

	a, err := anypb.New(arg)
	if err != nil {
		t.Fatal(err)
	}

	resp, err := s.ModuleCommand(context.Background(), &bess_pb.CommandRequest{Name: routesName, Cmd: cmd, Arg: a})
	if err != nil {
		t.Fatal(err)
	}

	return resp
}

func TestGraphIPLookup(t *testing.T) {
	b, s := newGraph(t)
	def := netip.MustParsePrefix("0.0.0.0/0")

	if got := b.RouteTable(routesName)[def]; got != MaxGates-1 {
		t.Errorf("the pipeline's default route is on gate %d", got)
	}

	for _, bad := range []*bess_pb.IPLookupCommandAddArg{
		{Prefix: "10.0.0.1", PrefixLen: 24, Gate: 1}, // host bits set
		{Prefix: net10, PrefixLen: 33, Gate: 1},      // too long
		{Prefix: net10, PrefixLen: 24, Gate: 8193},   // no such gate (#1480)
	} {
		if r := command(t, s, "add", bad); code(r.Error) != errnoInvalid {
			t.Errorf("add %v: %v", bad, r.Error)
		}
	}

	if r := command(t, s, "delete", &bess_pb.IPLookupCommandDeleteArg{Prefix: net10, PrefixLen: 8}); code(r.Error) != errnoNoEntry {
		t.Errorf("delete of a missing route: %v", r.Error)
	}

	r := command(t, s, "apply", &bess_pb.IPLookupCommandApplyArg{
		Deletes: []*bess_pb.IPLookupCommandDeleteArg{{Prefix: "10.9.0.0", PrefixLen: 16}},
		Adds: []*bess_pb.IPLookupCommandAddArg{
			{Prefix: net10, PrefixLen: 8, Gate: 2},
			{Prefix: "10.0.0.1", PrefixLen: 8, Gate: 2},
		},
	})

	res := &bess_pb.IPLookupCommandApplyResponse{}
	if err := r.Data.UnmarshalTo(res); err != nil {
		t.Fatal(err)
	}

	if len(res.Deletes) != 1 || code(res.Deletes[0]) != errnoNoEntry ||
		len(res.Adds) != 2 || code(res.Adds[0]) != 0 || code(res.Adds[1]) != errnoInvalid {
		t.Errorf("apply results %v", res)
	}

	r = command(t, s, "dump", &bess_pb.EmptyArg{})

	dump := &bess_pb.IPLookupCommandDumpResponse{}
	if err := r.Data.UnmarshalTo(dump); err != nil {
		t.Fatal(err)
	}

	if len(dump.Routes) != 2 || dump.Routes[0].PrefixLen != 0 || dump.Routes[1].Prefix != net10 {
		t.Errorf("dump %v; want the default first, then 10.0.0.0/8", dump.Routes)
	}

	// clear resets the default route to the built-in drop gate (#1480).
	command(t, s, "clear", &bess_pb.EmptyArg{})

	if table := b.RouteTable(routesName); len(table) != 1 || table[def] != BuiltinDropGate {
		t.Errorf("after clear: %v", table)
	}

	if r := command(t, s, "nosuch", &bess_pb.EmptyArg{}); code(r.Error) != errnoNotSupported {
		t.Errorf("unknown command: %v", r.Error)
	}

	// A command to a missing module that isn't a session module is ENOENT.
	data, err := anypb.New(&bess_pb.EmptyArg{})
	if err != nil {
		t.Fatal(err)
	}

	resp, err := s.ModuleCommand(context.Background(), &bess_pb.CommandRequest{Name: "n9Routes", Cmd: "dump", Arg: data})
	if err != nil || code(resp.Error) != errnoNoEntry {
		t.Errorf("command to a missing module: %v %v", err, resp.GetError())
	}
}

func TestGraphFaults(t *testing.T) {
	b, s := newGraph(t)
	ctx := context.Background()

	b.InjectFault(Fault{Method: MethodCreateModule, Mode: FaultLoseResponse})

	if _, err := s.CreateModule(ctx, &bess_pb.CreateModuleRequest{Name: "u", Mclass: classUpdate}); err == nil {
		t.Error("a lost response came back")
	}

	if _, ok := s.graph["u"]; !ok {
		t.Error("a lost response's change was not made")
	}

	b.InjectFault(Fault{Method: MethodCreateModule, Mode: FaultLoseRequest})

	if _, err := s.CreateModule(ctx, &bess_pb.CreateModuleRequest{Name: "v", Mclass: classUpdate}); err == nil {
		t.Error("a lost request came back")
	}

	if _, ok := s.graph["v"]; ok {
		t.Error("a lost request's change was made")
	}

	b.InjectFault(Fault{Method: MethodCreateModule, Code: errnoBusy})

	if e := create(t, s, "w", classUpdate); code(e) != errnoBusy {
		t.Errorf("a refusal: %v", e)
	}

	if calls := b.Calls(); len(calls) != 3 || calls[0].Method != MethodCreateModule {
		t.Errorf("calls %v", calls)
	}
}

func TestGraphRefusesOneRoute(t *testing.T) {
	b, s := newGraph(t)

	b.InjectFault(Fault{Module: routesName, Network: netip.MustParseAddr("10.0.0.0"), Code: errnoBusy})

	resp := &bess_pb.IPLookupCommandApplyResponse{}
	if err := command(t, s, "apply", &bess_pb.IPLookupCommandApplyArg{Adds: []*bess_pb.IPLookupCommandAddArg{
		{Prefix: "10.0.0.0", PrefixLen: 8, Gate: 1},
		{Prefix: "20.0.0.0", PrefixLen: 8, Gate: 1},
	}}).Data.UnmarshalTo(resp); err != nil {
		t.Fatal(err)
	}

	if len(resp.Adds) != 2 || code(resp.Adds[0]) != errnoBusy || code(resp.Adds[1]) != 0 {
		t.Errorf("the adds: %v", resp.Adds)
	}

	table := b.RouteTable(routesName)
	if _, ok := table[netip.MustParsePrefix("10.0.0.0/8")]; ok {
		t.Error("the refused route is in the table")
	}

	if _, ok := table[netip.MustParsePrefix("20.0.0.0/8")]; !ok {
		t.Error("the refusal affected another route")
	}

	if n := b.PendingFaults(); n != 0 {
		t.Errorf("%d faults pending after the refusal", n)
	}
}
