// SPDX-FileCopyrightText: 2026 The Linux Foundation
// SPDX-License-Identifier: Apache-2.0

package fake_bess

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"net/netip"
	"slices"

	"github.com/omec-project/upf-epc/pfcpiface/bess_pb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/anypb"
)

// The module graph: modules created with CreateModule and wired with
// ConnectModules, as the route controller builds them. Its rules and error
// codes are those of bess/core/bessctl.cc, module.cc and module_graph.cc,
// and its IPLookup is bess/core/modules/ip_lookup.cc. The session modules
// above are separate: they exist as soon as a command names them.

const (
	// MaxGates is how many input or output gates a module may have
	// (MAX_GATES in bess/core/gate.h).
	MaxGates = 8192
	// BuiltinDropGate is the gate IPLookup gives a lookup that matches
	// nothing (DROP_GATE): no module is behind it.
	BuiltinDropGate = MaxGates

	errnoNotSupported = 95 // ENOTSUP, a command the module doesn't have
	errnoBusy         = 16 // EBUSY, an output gate already connected
	errnoExists       = 17 // EEXIST, a module name already taken
	errnoInvalid      = 22 // EINVAL
)

// The module classes the graph knows.
const (
	classIPLookup = "IPLookup"
	classUpdate   = "Update"
	classMerge    = "Merge"
	classSink     = "Sink"
)

// moduleClasses gives each class its gate counts.
var moduleClasses = map[string]struct{ igates, ogates uint64 }{
	classIPLookup: {1, MaxGates},
	classUpdate:   {1, 1},
	classMerge:    {MaxGates, 1},
	classSink:     {1, 0},
}

// The RPCs the graph serves, as a Call or a Fault names them.
const (
	MethodListModules       = "ListModules"
	MethodCreateModule      = "CreateModule"
	MethodDestroyModule     = "DestroyModule"
	MethodConnectModules    = "ConnectModules"
	MethodDisconnectModules = "DisconnectModules"
	MethodGetModuleInfo     = "GetModuleInfo"
	MethodModuleCommand     = "ModuleCommand"
	MethodPauseAll          = "PauseAll"
	MethodResumeAll         = "ResumeAll"
)

type gateEnd struct {
	module string
	igate  uint64
}

type graphModule struct {
	name   string
	mclass string
	ogates map[uint64]gateEnd
	// IPLookup's table: the default route is kept apart, as in BESS.
	routes      map[netip.Prefix]uint64
	defaultGate uint64
	// Update's fields, as created and as changed by add and clear.
	fields []*bess_pb.UpdateArg_Field
}

// A Call is one RPC the fake was sent, for tests that check what a client
// did. Module is the module it named, if any, and Cmd the module command.
type Call struct {
	Method string
	Module string
	Cmd    string
}

func (c Call) String() string {
	return fmt.Sprintf("%s %s %s", c.Method, c.Module, c.Cmd)
}

// FaultMode is how an injected fault fails an RPC.
type FaultMode int

const (
	// FaultRefuse answers with an error in the response and changes
	// nothing, as BESS does when it refuses an operation.
	FaultRefuse FaultMode = iota
	// FaultLoseRequest fails the RPC with Unavailable and changes nothing:
	// the request never reached BESS.
	FaultLoseRequest
	// FaultLoseResponse makes the change and then fails the RPC with
	// Unavailable: the client can't tell that the change was made.
	FaultLoseResponse
)

// A Fault fails the next RPC that matches it, once. An empty Module or Cmd
// matches any.
type Fault struct {
	Method string
	Module string
	Cmd    string
	// Network, if set, makes the fault refuse the next IPLookup add of a
	// route to that network address, on its own or in an apply, whose other
	// entries are not affected. Of the other fields, only Module and Code
	// apply to such a fault.
	Network netip.Addr
	Mode    FaultMode
	// Code is the errno a FaultRefuse answers with; 0 means EINVAL.
	Code int32
}

func (f Fault) matches(c Call) bool {
	return !f.Network.IsValid() && f.Method == c.Method && (f.Module == "" || f.Module == c.Module) && (f.Cmd == "" || f.Cmd == c.Cmd)
}

// InjectFault fails the next RPC that matches f.
func (b *FakeBESS) InjectFault(f Fault) {
	b.service.mtx.Lock()
	defer b.service.mtx.Unlock()

	b.service.faults = append(b.service.faults, f)
}

// PendingFaults returns how many injected faults have not happened.
func (b *FakeBESS) PendingFaults() int {
	b.service.mtx.Lock()
	defer b.service.mtx.Unlock()

	return len(b.service.faults)
}

// ClearModules removes every module from the graph, as re-running the
// pipeline script on a live daemon does before it builds the pipeline again.
func (b *FakeBESS) ClearModules() {
	b.service.mtx.Lock()
	defer b.service.mtx.Unlock()

	clear(b.service.graph)
}

// Calls returns every RPC sent to the module graph, in order.
func (b *FakeBESS) Calls() []Call {
	b.service.mtx.Lock()
	defer b.service.mtx.Unlock()

	return slices.Clone(b.service.calls)
}

// AddRoutePipeline builds the fixed part of an interface's pipeline, as
// conf/ports.py does: <iface>Routes, an IPLookup whose default route goes to
// gate MaxGates-1, connected to the <iface>bad_route sink, and <iface>Merge.
func (b *FakeBESS) AddRoutePipeline(iface string) {
	s := b.service
	s.mtx.Lock()
	defer s.mtx.Unlock()

	routes, merge, sink := iface+"Routes", iface+"Merge", iface+"bad_route"
	s.graph[routes] = newGraphModule(routes, classIPLookup)
	s.graph[routes].defaultGate = MaxGates - 1
	s.graph[merge] = newGraphModule(merge, classMerge)
	s.graph[sink] = newGraphModule(sink, classSink)
	s.graph[routes].ogates[MaxGates-1] = gateEnd{module: sink}
}

// RouteTable returns the routes of the IPLookup module name, the default
// route included, with their gates.
func (b *FakeBESS) RouteTable(name string) map[netip.Prefix]uint64 {
	b.service.mtx.Lock()
	defer b.service.mtx.Unlock()

	m := b.service.graph[name]
	if m == nil || m.mclass != classIPLookup {
		return nil
	}

	table := maps.Clone(m.routes)
	table[netip.PrefixFrom(netip.IPv4Unspecified(), 0)] = m.defaultGate

	return table
}

// UpdateFields returns the fields of the Update module name.
func (b *FakeBESS) UpdateFields(name string) []*bess_pb.UpdateArg_Field {
	b.service.mtx.Lock()
	defer b.service.mtx.Unlock()

	if m := b.service.graph[name]; m != nil {
		return slices.Clone(m.fields)
	}

	return nil
}

func newGraphModule(name, mclass string) *graphModule {
	return &graphModule{
		name:        name,
		mclass:      mclass,
		ogates:      map[uint64]gateEnd{},
		routes:      map[netip.Prefix]uint64{},
		defaultGate: BuiltinDropGate,
	}
}

func bessError(code int32, format string, a ...any) *bess_pb.Error {
	return &bess_pb.Error{Code: code, Errmsg: fmt.Sprintf(format, a...)}
}

var errLost = status.Error(codes.Unavailable, "fake_bess: connection lost")

// fault records c and returns the fault it meets, if any. A FaultRefuse
// comes back as err; the other modes as lost.
func (b *fakeBessService) fault(c Call) (refused *bess_pb.Error, mode FaultMode, hit bool) {
	b.calls = append(b.calls, c)

	for i, f := range b.faults {
		if f.matches(c) {
			b.faults = slices.Delete(b.faults, i, i+1)
			if f.Mode == FaultRefuse {
				return bessError(cmp.Or(f.Code, errnoInvalid), "fake_bess: refused %s", c), f.Mode, true
			}

			return nil, f.Mode, true
		}
	}

	return nil, 0, false
}

// refuseRoute returns the refusal that adding the route p to module meets, if
// a fault names it.
func (b *fakeBessService) refuseRoute(module string, p netip.Prefix) *bess_pb.Error {
	for i, f := range b.faults {
		if f.Network.IsValid() && f.Network == p.Addr() && (f.Module == "" || f.Module == module) {
			b.faults = slices.Delete(b.faults, i, i+1)
			return bessError(cmp.Or(f.Code, errnoInvalid), "fake_bess: refused %s add %s", module, p)
		}
	}

	return nil
}

// run records the call, applies any fault, and otherwise runs op, which
// returns BESS's answer. It returns the error to put in the response, or a
// gRPC error for a lost request or response.
func (b *fakeBessService) run(c Call, op func() *bess_pb.Error) (*bess_pb.Error, error) {
	refused, mode, hit := b.fault(c)

	switch {
	case !hit:
		return op(), nil
	case refused != nil:
		return refused, nil
	case mode == FaultLoseRequest:
		return nil, errLost
	default:
		op()
		return nil, errLost
	}
}

func (b *fakeBessService) ListModules(_ context.Context, _ *bess_pb.EmptyRequest) (*bess_pb.ListModulesResponse, error) {
	b.mtx.Lock()
	defer b.mtx.Unlock()

	resp := &bess_pb.ListModulesResponse{}

	berr, err := b.run(Call{Method: MethodListModules}, func() *bess_pb.Error {
		for _, name := range slices.Sorted(maps.Keys(b.graph)) {
			resp.Modules = append(resp.Modules, &bess_pb.ListModulesResponse_Module{Name: name, Mclass: b.graph[name].mclass})
		}

		return nil
	})
	if err != nil {
		return nil, err
	}

	if berr != nil {
		return &bess_pb.ListModulesResponse{Error: berr}, nil
	}

	return resp, nil
}

func (b *fakeBessService) CreateModule(_ context.Context, req *bess_pb.CreateModuleRequest) (*bess_pb.CreateModuleResponse, error) {
	b.mtx.Lock()
	defer b.mtx.Unlock()

	berr, err := b.run(Call{Method: MethodCreateModule, Module: req.Name}, func() *bess_pb.Error {
		if _, ok := moduleClasses[req.Mclass]; !ok {
			return bessError(errnoNoEntry, "No mclass '%s' found", req.Mclass)
		}

		if _, ok := b.graph[req.Name]; ok {
			return bessError(errnoExists, "Module %s exists", req.Name)
		}

		m := newGraphModule(req.Name, req.Mclass)

		if req.Mclass == classUpdate && req.Arg != nil {
			arg := &bess_pb.UpdateArg{}
			if err := req.Arg.UnmarshalTo(arg); err != nil {
				return bessError(errnoInvalid, "%v", err)
			}

			m.fields = arg.Fields
		}

		b.graph[req.Name] = m

		return nil
	})
	if err != nil {
		return nil, err
	}

	return &bess_pb.CreateModuleResponse{Error: berr, Name: req.Name}, nil
}

func (b *fakeBessService) DestroyModule(_ context.Context, req *bess_pb.DestroyModuleRequest) (*bess_pb.EmptyResponse, error) {
	b.mtx.Lock()
	defer b.mtx.Unlock()

	berr, err := b.run(Call{Method: MethodDestroyModule, Module: req.Name}, func() *bess_pb.Error {
		if _, ok := b.graph[req.Name]; !ok {
			return bessError(errnoNoEntry, "No module '%s' found", req.Name)
		}

		// Destroying a module disconnects it on both sides.
		delete(b.graph, req.Name)

		for _, m := range b.graph {
			maps.DeleteFunc(m.ogates, func(_ uint64, e gateEnd) bool { return e.module == req.Name })
		}

		return nil
	})
	if err != nil {
		return nil, err
	}

	return &bess_pb.EmptyResponse{Error: berr}, nil
}

func (b *fakeBessService) ConnectModules(_ context.Context, req *bess_pb.ConnectModulesRequest) (*bess_pb.EmptyResponse, error) {
	b.mtx.Lock()
	defer b.mtx.Unlock()

	berr, err := b.run(Call{Method: MethodConnectModules, Module: req.M1}, func() *bess_pb.Error {
		m1, m2 := b.graph[req.M1], b.graph[req.M2]

		switch {
		case m1 == nil:
			return bessError(errnoNoEntry, "No module '%s' found", req.M1)
		case m2 == nil:
			return bessError(errnoNoEntry, "No module '%s' found", req.M2)
		case req.Ogate >= moduleClasses[m1.mclass].ogates || req.Igate >= moduleClasses[m2.mclass].igates:
			return bessError(errnoInvalid, "Connection %s:%d->%d:%s failed", req.M1, req.Ogate, req.Igate, req.M2)
		}

		if _, ok := m1.ogates[req.Ogate]; ok {
			return bessError(errnoBusy, "Connection %s:%d->%d:%s failed", req.M1, req.Ogate, req.Igate, req.M2)
		}

		m1.ogates[req.Ogate] = gateEnd{module: req.M2, igate: req.Igate}

		return nil
	})
	if err != nil {
		return nil, err
	}

	return &bess_pb.EmptyResponse{Error: berr}, nil
}

func (b *fakeBessService) DisconnectModules(_ context.Context, req *bess_pb.DisconnectModulesRequest) (*bess_pb.EmptyResponse, error) {
	b.mtx.Lock()
	defer b.mtx.Unlock()

	berr, err := b.run(Call{Method: MethodDisconnectModules, Module: req.Name}, func() *bess_pb.Error {
		m := b.graph[req.Name]

		switch {
		case m == nil:
			return bessError(errnoNoEntry, "No module '%s' found", req.Name)
		case req.Ogate >= moduleClasses[m.mclass].ogates:
			return bessError(errnoInvalid, "Disconnection %s:%d failed", req.Name, req.Ogate)
		}

		// A gate that isn't connected is not an error.
		delete(m.ogates, req.Ogate)

		return nil
	})
	if err != nil {
		return nil, err
	}

	return &bess_pb.EmptyResponse{Error: berr}, nil
}

func (b *fakeBessService) GetModuleInfo(_ context.Context, req *bess_pb.GetModuleInfoRequest) (*bess_pb.GetModuleInfoResponse, error) {
	b.mtx.Lock()
	defer b.mtx.Unlock()

	resp := &bess_pb.GetModuleInfoResponse{Name: req.Name}

	berr, err := b.run(Call{Method: MethodGetModuleInfo, Module: req.Name}, func() *bess_pb.Error {
		m := b.graph[req.Name]
		if m == nil {
			return bessError(errnoNoEntry, "No module '%s' found", req.Name)
		}

		resp.Mclass = m.mclass

		for _, g := range slices.Sorted(maps.Keys(m.ogates)) {
			resp.Ogates = append(resp.Ogates, &bess_pb.GetModuleInfoResponse_OGate{
				Ogate: g, Name: m.ogates[g].module, Igate: m.ogates[g].igate,
			})
		}

		igates := map[uint64][]*bess_pb.GetModuleInfoResponse_IGate_OGate{}

		for _, name := range slices.Sorted(maps.Keys(b.graph)) {
			up := b.graph[name]
			for _, g := range slices.Sorted(maps.Keys(up.ogates)) {
				if e := up.ogates[g]; e.module == req.Name {
					igates[e.igate] = append(igates[e.igate], &bess_pb.GetModuleInfoResponse_IGate_OGate{Ogate: g, Name: name})
				}
			}
		}

		for _, g := range slices.Sorted(maps.Keys(igates)) {
			resp.Igates = append(resp.Igates, &bess_pb.GetModuleInfoResponse_IGate{Igate: g, Ogates: igates[g]})
		}

		return nil
	})
	if err != nil {
		return nil, err
	}

	if berr != nil {
		return &bess_pb.GetModuleInfoResponse{Error: berr}, nil
	}

	return resp, nil
}

func (b *fakeBessService) PauseAll(_ context.Context, _ *bess_pb.EmptyRequest) (*bess_pb.EmptyResponse, error) {
	b.mtx.Lock()
	defer b.mtx.Unlock()

	b.calls = append(b.calls, Call{Method: MethodPauseAll})

	return &bess_pb.EmptyResponse{}, nil
}

func (b *fakeBessService) ResumeAll(_ context.Context, _ *bess_pb.EmptyRequest) (*bess_pb.EmptyResponse, error) {
	b.mtx.Lock()
	defer b.mtx.Unlock()

	b.calls = append(b.calls, Call{Method: MethodResumeAll})

	return &bess_pb.EmptyResponse{}, nil
}

// isSessionModule reports whether name is one of the session modules, which
// exist as soon as a command names them.
func isSessionModule(name string) bool {
	switch name {
	case pdrLookupModuleName, farLookupModuleName, sessionQerModuleName, appQerModuleName, gtpuPathMonitoringModuleName:
		return true
	default:
		return false
	}
}

// missingModuleCommand answers a command to a module that doesn't exist, as
// bessd does: ENOENT in the response. A route module is missing while the
// pipeline is being rebuilt.
func (b *fakeBessService) missingModuleCommand(req *bess_pb.CommandRequest) (*bess_pb.CommandResponse, error) {
	berr, err := b.run(Call{Method: MethodModuleCommand, Module: req.Name, Cmd: req.Cmd}, func() *bess_pb.Error {
		return bessError(errnoNoEntry, "No module '%s' found", req.Name)
	})
	if err != nil {
		return nil, err
	}

	return &bess_pb.CommandResponse{Error: berr}, nil
}

// graphCommand runs a module command on a graph module.
func (b *fakeBessService) graphCommand(m *graphModule, req *bess_pb.CommandRequest) (*bess_pb.CommandResponse, error) {
	resp := &bess_pb.CommandResponse{}

	berr, err := b.run(Call{Method: MethodModuleCommand, Module: req.Name, Cmd: req.Cmd}, func() *bess_pb.Error {
		var (
			data *anypb.Any
			berr *bess_pb.Error
		)

		switch m.mclass {
		case classIPLookup:
			data, berr = b.ipLookupCommand(m, req.Cmd, req.Arg)
		case classUpdate:
			berr = m.updateCommand(req.Cmd, req.Arg)
		default:
			berr = bessError(errnoNotSupported, "'%s' does not support command '%s'", m.name, req.Cmd)
		}

		resp.Data = data

		return berr
	})
	if err != nil {
		return nil, err
	}

	resp.Error = berr

	return resp, nil
}

func (m *graphModule) updateCommand(cmd string, arg *anypb.Any) *bess_pb.Error {
	switch cmd {
	case addCmd:
		a := &bess_pb.UpdateArg{}
		if err := arg.UnmarshalTo(a); err != nil {
			return bessError(errnoInvalid, "%v", err)
		}

		m.fields = append(m.fields, a.Fields...)
	case clearCmd:
		m.fields = nil
	default:
		return bessError(errnoNotSupported, "'%s' does not support command '%s'", m.name, cmd)
	}

	return nil
}

func (b *fakeBessService) ipLookupCommand(m *graphModule, cmd string, arg *anypb.Any) (*anypb.Any, *bess_pb.Error) {
	switch cmd {
	case addCmd:
		a := &bess_pb.IPLookupCommandAddArg{}
		if err := arg.UnmarshalTo(a); err != nil {
			return nil, bessError(errnoInvalid, "%v", err)
		}

		return nil, b.ipLookupAdd(m, a)
	case deleteCmd:
		a := &bess_pb.IPLookupCommandDeleteArg{}
		if err := arg.UnmarshalTo(a); err != nil {
			return nil, bessError(errnoInvalid, "%v", err)
		}

		return nil, m.ipLookupDelete(a)
	case clearCmd:
		clear(m.routes)
		m.defaultGate = BuiltinDropGate

		return nil, nil
	case "dump":
		resp := &bess_pb.IPLookupCommandDumpResponse{Routes: []*bess_pb.IPLookupCommandAddArg{
			{Prefix: "0.0.0.0", PrefixLen: 0, Gate: m.defaultGate},
		}}

		for _, p := range slices.SortedFunc(maps.Keys(m.routes), comparePrefixes) {
			resp.Routes = append(resp.Routes, &bess_pb.IPLookupCommandAddArg{
				Prefix: p.Addr().String(), PrefixLen: uint64(p.Bits()), Gate: m.routes[p],
			})
		}

		data, err := anypb.New(resp)
		if err != nil {
			return nil, bessError(errnoInvalid, "%v", err)
		}

		return data, nil
	case "apply":
		a := &bess_pb.IPLookupCommandApplyArg{}
		if err := arg.UnmarshalTo(a); err != nil {
			return nil, bessError(errnoInvalid, "%v", err)
		}

		resp := &bess_pb.IPLookupCommandApplyResponse{}
		for _, d := range a.Deletes {
			resp.Deletes = append(resp.Deletes, okOr(m.ipLookupDelete(d)))
		}

		for _, add := range a.Adds {
			resp.Adds = append(resp.Adds, okOr(b.ipLookupAdd(m, add)))
		}

		data, err := anypb.New(resp)
		if err != nil {
			return nil, bessError(errnoInvalid, "%v", err)
		}

		return data, nil
	default:
		return nil, bessError(errnoNotSupported, "'%s' does not support command '%s'", m.name, cmd)
	}
}

// okOr is the per-entry result apply reports: code 0 for success.
func okOr(e *bess_pb.Error) *bess_pb.Error {
	if e == nil {
		return &bess_pb.Error{}
	}

	return e
}

func parsePrefix(addr string, bits uint64) (netip.Prefix, *bess_pb.Error) {
	a, err := netip.ParseAddr(addr)
	if err != nil || !a.Is4() {
		return netip.Prefix{}, bessError(errnoInvalid, "Invalid IP prefix: %s", addr)
	}

	if bits > 32 {
		return netip.Prefix{}, bessError(errnoInvalid, "Invalid prefix length: %d", bits)
	}

	p := netip.PrefixFrom(a, int(bits))
	if p.Masked() != p {
		return netip.Prefix{}, bessError(errnoInvalid, "Invalid IP prefix %s/%d", addr, bits)
	}

	return p, nil
}

func (b *fakeBessService) ipLookupAdd(m *graphModule, a *bess_pb.IPLookupCommandAddArg) *bess_pb.Error {
	p, berr := parsePrefix(a.Prefix, a.PrefixLen)
	if berr != nil {
		return berr
	}

	if a.Gate >= MaxGates && a.Gate != BuiltinDropGate {
		return bessError(errnoInvalid, "Invalid gate: %d", a.Gate)
	}

	if berr := b.refuseRoute(m.name, p); berr != nil {
		return berr
	}

	if p.Bits() == 0 {
		m.defaultGate = a.Gate
	} else {
		m.routes[p] = a.Gate
	}

	return nil
}

func (m *graphModule) ipLookupDelete(a *bess_pb.IPLookupCommandDeleteArg) *bess_pb.Error {
	p, berr := parsePrefix(a.Prefix, a.PrefixLen)
	if berr != nil {
		return berr
	}

	if p.Bits() == 0 {
		m.defaultGate = BuiltinDropGate
		return nil
	}

	if _, ok := m.routes[p]; !ok {
		return bessError(errnoNoEntry, "Failed to delete %s: No such file or directory", p)
	}

	delete(m.routes, p)

	return nil
}

func comparePrefixes(a, b netip.Prefix) int {
	return cmp.Or(a.Addr().Compare(b.Addr()), cmp.Compare(a.Bits(), b.Bits()))
}
