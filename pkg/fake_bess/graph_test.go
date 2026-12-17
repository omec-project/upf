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

// The graph answers as bessd does: these are the rules and errnos of
// bess/core/bessctl.cc, module.cc and modules/ip_lookup.cc.

func newGraph(t *testing.T) (*FakeBESS, *fakeBessService) {
	t.Helper()

	b := NewFakeBESS()
	b.AddRoutePipeline("core")

	return b, b.service
}

func code(e *bess_pb.Error) int32 { return e.GetCode() }

func TestGraphCreateAndConnect(t *testing.T) {
	_, s := newGraph(t)
	ctx := context.Background()

	resp, _ := s.CreateModule(ctx, &bess_pb.CreateModuleRequest{Name: "coreMerge", Mclass: "Update"})
	if code(resp.Error) != errnoExists {
		t.Errorf("create of an existing name: %v", resp.Error)
	}

	resp, _ = s.CreateModule(ctx, &bess_pb.CreateModuleRequest{Name: "x", Mclass: "NoSuchClass"})
	if code(resp.Error) != errnoNoEntry {
		t.Errorf("create of an unknown class: %v", resp.Error)
	}

	s.CreateModule(ctx, &bess_pb.CreateModuleRequest{Name: "u", Mclass: "Update"})

	c, _ := s.ConnectModules(ctx, &bess_pb.ConnectModulesRequest{M1: "coreRoutes", M2: "u", Ogate: 3})
	if code(c.Error) != 0 {
		t.Fatalf("connect: %v", c.Error)
	}

	c, _ = s.ConnectModules(ctx, &bess_pb.ConnectModulesRequest{M1: "coreRoutes", M2: "coreMerge", Ogate: 3})
	if code(c.Error) != errnoBusy {
		t.Errorf("connect of a connected gate: %v", c.Error)
	}

	c, _ = s.ConnectModules(ctx, &bess_pb.ConnectModulesRequest{M1: "u", M2: "coreMerge", Ogate: 1})
	if code(c.Error) != errnoInvalid {
		t.Errorf("connect of a gate Update doesn't have: %v", c.Error)
	}

	d, _ := s.DisconnectModules(ctx, &bess_pb.DisconnectModulesRequest{Name: "u", Ogate: 0})
	if code(d.Error) != 0 {
		t.Errorf("disconnect of an unconnected gate: %v", d.Error)
	}

	// Destroying a module disconnects the gates that led to it.
	s.DestroyModule(ctx, &bess_pb.DestroyModuleRequest{Name: "u"})

	info, _ := s.GetModuleInfo(ctx, &bess_pb.GetModuleInfoRequest{Name: "coreRoutes"})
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

	resp, err := s.ModuleCommand(context.Background(), &bess_pb.CommandRequest{Name: "coreRoutes", Cmd: cmd, Arg: a})
	if err != nil {
		t.Fatal(err)
	}

	return resp
}

func TestGraphIPLookup(t *testing.T) {
	b, s := newGraph(t)
	def := netip.MustParsePrefix("0.0.0.0/0")

	if got := b.RouteTable("coreRoutes")[def]; got != MaxGates-1 {
		t.Errorf("the pipeline's default route is on gate %d", got)
	}

	for _, bad := range []*bess_pb.IPLookupCommandAddArg{
		{Prefix: "10.0.0.1", PrefixLen: 24, Gate: 1},    // host bits set
		{Prefix: "10.0.0.0", PrefixLen: 33, Gate: 1},    // too long
		{Prefix: "10.0.0.0", PrefixLen: 24, Gate: 8193}, // no such gate (#1480)
	} {
		if r := command(t, s, "add", bad); code(r.Error) != errnoInvalid {
			t.Errorf("add %v: %v", bad, r.Error)
		}
	}

	if r := command(t, s, "delete", &bess_pb.IPLookupCommandDeleteArg{Prefix: "10.0.0.0", PrefixLen: 8}); code(r.Error) != errnoNoEntry {
		t.Errorf("delete of a missing route: %v", r.Error)
	}

	r := command(t, s, "apply", &bess_pb.IPLookupCommandApplyArg{
		Deletes: []*bess_pb.IPLookupCommandDeleteArg{{Prefix: "10.9.0.0", PrefixLen: 16}},
		Adds: []*bess_pb.IPLookupCommandAddArg{
			{Prefix: "10.0.0.0", PrefixLen: 8, Gate: 2},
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

	if len(dump.Routes) != 2 || dump.Routes[0].PrefixLen != 0 || dump.Routes[1].Prefix != "10.0.0.0" {
		t.Errorf("dump %v; want the default first, then 10.0.0.0/8", dump.Routes)
	}

	// clear resets the default route to the built-in drop gate (#1480).
	command(t, s, "clear", &bess_pb.EmptyArg{})

	if table := b.RouteTable("coreRoutes"); len(table) != 1 || table[def] != BuiltinDropGate {
		t.Errorf("after clear: %v", table)
	}

	if r := command(t, s, "nosuch", &bess_pb.EmptyArg{}); code(r.Error) != errnoNotSupported {
		t.Errorf("unknown command: %v", r.Error)
	}
}

func TestGraphFaults(t *testing.T) {
	b, s := newGraph(t)
	ctx := context.Background()

	b.InjectFault(Fault{Method: "CreateModule", Mode: FaultLoseResponse})

	if _, err := s.CreateModule(ctx, &bess_pb.CreateModuleRequest{Name: "u", Mclass: "Update"}); err == nil {
		t.Error("a lost response came back")
	}

	if _, ok := s.graph["u"]; !ok {
		t.Error("a lost response's change was not made")
	}

	b.InjectFault(Fault{Method: "CreateModule", Mode: FaultLoseRequest})

	if _, err := s.CreateModule(ctx, &bess_pb.CreateModuleRequest{Name: "v", Mclass: "Update"}); err == nil {
		t.Error("a lost request came back")
	}

	if _, ok := s.graph["v"]; ok {
		t.Error("a lost request's change was made")
	}

	b.InjectFault(Fault{Method: "CreateModule", Code: errnoBusy})

	resp, _ := s.CreateModule(ctx, &bess_pb.CreateModuleRequest{Name: "w", Mclass: "Update"})
	if code(resp.Error) != errnoBusy {
		t.Errorf("a refusal: %v", resp.Error)
	}

	if calls := b.Calls(); len(calls) != 3 || calls[0].Method != "CreateModule" {
		t.Errorf("calls %v", calls)
	}
}
