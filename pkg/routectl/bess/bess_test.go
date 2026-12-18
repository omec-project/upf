// SPDX-FileCopyrightText: 2026 The Linux Foundation
// SPDX-License-Identifier: Apache-2.0

package bess

import (
	"errors"
	"net"
	"net/netip"
	"slices"
	"testing"
	"time"

	pb "github.com/omec-project/upf-epc/pfcpiface/bess_pb"
	"github.com/omec-project/upf-epc/pkg/fake_bess"
	"github.com/omec-project/upf-epc/pkg/routectl"
	"google.golang.org/grpc"
	"google.golang.org/grpc/connectivity"
	"google.golang.org/protobuf/types/known/anypb"
)

const (
	acc  = "access"
	core = "core"
)

var (
	ifaces = []string{acc, core}
	macA   = mustMAC("02:00:00:00:00:0a")
	macB   = mustMAC("02:00:00:00:00:0b")
)

func mustMAC(s string) net.HardwareAddr {
	m, err := net.ParseMAC(s)
	if err != nil {
		panic(err)
	}

	return m
}

func pfx(s string) netip.Prefix { return netip.MustParsePrefix(s) }

func key(iface, prefix string) routectl.RouteKey {
	return routectl.RouteKey{Iface: iface, Prefix: pfx(prefix)}
}

func route(iface, prefix string, mac net.HardwareAddr) routectl.Route {
	return routectl.Route{RouteKey: key(iface, prefix), MAC: mac}
}

// testBESS is a fake bessd with both interfaces' pipelines built, and an
// adapter connected to it.
type testBESS struct {
	fake   *fake_bess.FakeBESS
	addr   string
	client pb.BESSControlClient
	conn   interface{ GetState() connectivity.State }
	a      *Adapter
}

// listen listens on addr. A restarted fake rebinds the address its
// predecessor just released, so a bind that fails is retried for a moment.
func listen(t *testing.T, addr string) net.Listener {
	t.Helper()

	deadline := time.Now().Add(2 * time.Second)

	for {
		lis, err := new(net.ListenConfig).Listen(t.Context(), "tcp", addr)
		if err == nil {
			return lis
		}

		if time.Now().After(deadline) {
			t.Fatal(err)
		}

		time.Sleep(20 * time.Millisecond)
	}
}

// serve runs a fake bessd, with both interfaces' pipelines built, on lis.
func serve(t *testing.T, lis net.Listener) *fake_bess.FakeBESS {
	t.Helper()

	f := fake_bess.NewFakeBESS()
	for _, iface := range ifaces {
		f.AddRoutePipeline(iface)
	}

	go func() {
		if err := f.Serve(lis); err != nil && !errors.Is(err, grpc.ErrServerStopped) {
			t.Errorf("fake bessd: %v", err)
		}
	}()

	t.Cleanup(f.Stop)

	return f
}

func newTestBESS(t *testing.T) *testBESS {
	t.Helper()

	// The fake serves on the listener that found a free port, so no other
	// process can take the port in between.
	lis := listen(t, "127.0.0.1:0")
	addr := lis.Addr().String()
	f := serve(t, lis)

	conn, err := Dial(t.Context(), addr)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = conn.Close() })

	client := pb.NewBESSControlClient(conn)

	return &testBESS{fake: f, addr: addr, client: client, conn: conn, a: New(client)}
}

// reconcile runs one reconcile of k against the adapter.
func (b *testBESS) reconcile(t *testing.T, k *routectl.FakeKernel) *routectl.Report {
	t.Helper()

	r := &routectl.Reconciler{Kernel: k, Datapath: b.a, Ifaces: ifaces}

	report, err := r.Reconcile(t.Context())
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}

	return report
}

// read returns what the adapter reads, sorted.
func (b *testBESS) read(t *testing.T) ([]routectl.Route, []routectl.RouteKey) {
	t.Helper()

	routes, broken, err := b.a.Read(t.Context(), ifaces)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}

	slices.SortFunc(routes, func(x, y routectl.Route) int { return compareKeys(x.RouteKey, y.RouteKey) })
	slices.SortFunc(broken, compareKeys)

	return routes, broken
}

func compareKeys(x, y routectl.RouteKey) int {
	if x.Iface != y.Iface {
		if x.Iface < y.Iface {
			return -1
		}

		return 1
	}

	if c := x.Prefix.Addr().Compare(y.Prefix.Addr()); c != 0 {
		return c
	}

	return x.Prefix.Bits() - y.Prefix.Bits()
}

func checkRoutes(t *testing.T, got []routectl.Route, want ...routectl.Route) {
	t.Helper()

	slices.SortFunc(want, func(x, y routectl.Route) int { return compareKeys(x.RouteKey, y.RouteKey) })

	if !slices.EqualFunc(got, want, func(x, y routectl.Route) bool {
		return x.RouteKey == y.RouteKey && slices.Equal(x.MAC, y.MAC)
	}) {
		t.Errorf("routes:\n got  %v\n want %v", got, want)
	}
}

// changesSince returns the RPCs made since mark that change something.
func (b *testBESS) changesSince(mark int) []fake_bess.Call {
	var changes []fake_bess.Call

	for _, c := range b.fake.Calls()[mark:] {
		switch {
		case c.Method == fake_bess.MethodListModules, c.Method == fake_bess.MethodGetModuleInfo,
			c.Method == fake_bess.MethodModuleCommand && c.Cmd == cmdDump:
		default:
			changes = append(changes, c)
		}
	}

	return changes
}

// connect rewires a gate directly, as another writer would.
func (b *testBESS) connect(t *testing.T, from string, gate uint64, to string) {
	t.Helper()

	if _, err := b.client.DisconnectModules(t.Context(), &pb.DisconnectModulesRequest{Name: from, Ogate: gate}); err != nil {
		t.Fatal(err)
	}

	resp, err := b.client.ConnectModules(t.Context(), &pb.ConnectModulesRequest{M1: from, M2: to, Ogate: gate})
	if err != nil || resp.Error.GetCode() != 0 {
		t.Fatalf("connect %s:%d->%s: %v %v", from, gate, to, err, resp.GetError())
	}
}

func (b *testBESS) disconnect(t *testing.T, from string, gate uint64) {
	t.Helper()

	if _, err := b.client.DisconnectModules(t.Context(), &pb.DisconnectModulesRequest{Name: from, Ogate: gate}); err != nil {
		t.Fatal(err)
	}
}

func (b *testBESS) create(t *testing.T, name string, mac net.HardwareAddr) {
	t.Helper()

	arg, err := anypb.New(&pb.UpdateArg{Fields: []*pb.UpdateArg_Field{{Size: 6, Value: macValue(mac)}}})
	if err != nil {
		t.Fatal(err)
	}

	resp, err := b.client.CreateModule(t.Context(), &pb.CreateModuleRequest{Name: name, Mclass: "Update", Arg: arg})
	if err != nil || resp.Error.GetCode() != 0 {
		t.Fatalf("create %s: %v %v", name, err, resp.GetError())
	}
}

func (b *testBESS) addRoute(t *testing.T, iface, prefix string, gate uint64) {
	t.Helper()

	p := pfx(prefix)
	arg := &pb.IPLookupCommandApplyArg{Adds: []*pb.IPLookupCommandAddArg{
		{Prefix: p.Addr().String(), PrefixLen: uint64(p.Bits()), Gate: gate},
	}}

	if err := b.a.command(t.Context(), routesModule(iface), cmdApply, arg, &pb.IPLookupCommandApplyResponse{}); err != nil {
		t.Fatal(err)
	}
}

func (b *testBESS) exists(name string) bool {
	return b.fake.UpdateFields(name) != nil
}

// A kernel with a default route via a resolved gateway on core and a network
// behind a gateway on access.
func upfKernel() *routectl.FakeKernel {
	return &routectl.FakeKernel{
		Routes: []routectl.KernelRoute{
			via("0.0.0.0/0", core, "10.0.1.1"),
			via("192.168.0.0/16", acc, "10.0.0.1"),
		},
		Neighbors: []routectl.Neighbor{
			neigh(core, "10.0.1.1", macA),
			neigh(acc, "10.0.0.1", macB),
		},
	}
}

func via(prefix, iface, gw string) routectl.KernelRoute {
	return routectl.KernelRoute{
		Table: routectl.MainTable, Type: routectl.RouteUnicast, Prefix: pfx(prefix),
		NextHops: []routectl.NextHop{{Iface: iface, Gateway: netip.MustParseAddr(gw)}},
	}
}

func neigh(iface, addr string, mac net.HardwareAddr) routectl.Neighbor {
	return routectl.Neighbor{Iface: iface, Addr: netip.MustParseAddr(addr), MAC: mac, State: routectl.NeighReachable}
}

func upfRoutes() []routectl.Route {
	return []routectl.Route{
		route(acc, "0.0.0.0/0", nil), route(acc, "192.168.0.0/16", macB),
		route(core, "0.0.0.0/0", macA),
	}
}

func TestNames(t *testing.T) {
	name := dstMACModule(acc, macA)
	if name != "accessDstMAC02000000000A" {
		t.Errorf("dstMACModule = %q", name)
	}

	if mac, ok := parseDstMACModule(acc, name); !ok || !slices.Equal(mac, macA) {
		t.Errorf("parseDstMACModule(%q) = %v, %v", name, mac, ok)
	}

	for _, bad := range []string{"coreDstMAC02000000000A", "accessRoutesDstMAC02000000000A", "accessDstMAC02000000000", "accessDstMACXX0000000000", "accessMerge"} {
		if _, ok := parseDstMACModule(acc, bad); ok {
			t.Errorf("parseDstMACModule(%q) accepted", bad)
		}
	}
}

func TestConvergesAndThenChangesNothing(t *testing.T) {
	b := newTestBESS(t)
	k := upfKernel()

	report := b.reconcile(t, k)
	if report.NeedsRetry() {
		t.Fatalf("first reconcile failed: %v", report.Result)
	}

	routes, broken := b.read(t)
	checkRoutes(t, routes, upfRoutes()...)

	if len(broken) > 0 {
		t.Errorf("broken %v", broken)
	}

	// The next hop's module sets its MAC, as conf/route_control.py's do.
	fields := b.fake.UpdateFields(dstMACModule(core, macA))
	if len(fields) != 1 || fields[0].Offset != 0 || fields[0].Size != 6 || fields[0].Value != 0x02000000000a {
		t.Errorf("core next hop fields %v", fields)
	}

	if got := b.fake.RouteTable(routesModule(core))[pfx("0.0.0.0/0")]; got != 0 {
		t.Errorf("core default route on gate %d, want 0", got)
	}

	mark := len(b.fake.Calls())

	if report := b.reconcile(t, k); report.Changed() {
		t.Errorf("second reconcile changed %v %v", report.Set, report.Remove)
	}

	if changes := b.changesSince(mark); len(changes) > 0 {
		t.Errorf("a reconcile with nothing to do changed BESS: %v", changes)
	}
}

// What the Python controller leaves is adopted: same names, same wiring.
func TestAdoptsWhatThePythonLeft(t *testing.T) {
	b := newTestBESS(t)

	b.create(t, dstMACModule(core, macA), macA)
	b.connect(t, dstMACModule(core, macA), 0, mergeModule(core))
	b.connect(t, routesModule(core), 3, dstMACModule(core, macA))
	b.addRoute(t, core, "0.0.0.0/0", 3)
	b.create(t, dstMACModule(acc, macB), macB)
	b.connect(t, dstMACModule(acc, macB), 0, mergeModule(acc))
	b.connect(t, routesModule(acc), 0, dstMACModule(acc, macB))
	b.addRoute(t, acc, "192.168.0.0/16", 0)
	b.addRoute(t, acc, "0.0.0.0/0", dropGate)

	mark := len(b.fake.Calls())

	if report := b.reconcile(t, upfKernel()); report.Changed() {
		t.Errorf("reconcile changed %v %v; want everything adopted", report.Set, report.Remove)
	}

	if changes := b.changesSince(mark); len(changes) > 0 {
		t.Errorf("adoption changed BESS: %v", changes)
	}
}

// A default route BESS gives its built-in drop gate, as after a delete or a
// clear, ends on the pipeline's drop gate.
func TestDefaultOnTheBuiltinDropGate(t *testing.T) {
	b := newTestBESS(t)
	b.addRoute(t, acc, "0.0.0.0/0", fake_bess.BuiltinDropGate)

	if _, broken := b.read(t); !slices.Contains(broken, key(acc, "0.0.0.0/0")) {
		t.Fatalf("broken %v; want the access default", broken)
	}

	b.reconcile(t, upfKernel())

	if got := b.fake.RouteTable(routesModule(acc))[pfx("0.0.0.0/0")]; got != dropGate {
		t.Errorf("access default on gate %d, want %d", got, dropGate)
	}
}

func TestRepairsBrokenPaths(t *testing.T) {
	cases := []struct {
		name   string
		break_ func(t *testing.T, b *testBESS)
	}{
		{"a route on a gate with nothing behind it", func(t *testing.T, b *testBESS) {
			b.disconnect(t, routesModule(core), 0)
		}},
		{"a next hop cut off from Merge", func(t *testing.T, b *testBESS) {
			b.disconnect(t, dstMACModule(core, macA), 0)
		}},
		{"a next hop leading somewhere else", func(t *testing.T, b *testBESS) {
			b.connect(t, dstMACModule(core, macA), 0, badRouteModule(core))
		}},
		{"the drop gate rewired away from bad_route", func(t *testing.T, b *testBESS) {
			b.connect(t, routesModule(acc), dropGate, mergeModule(acc))
		}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b := newTestBESS(t)
			k := upfKernel()

			b.reconcile(t, k)
			tc.break_(t, b)

			if _, broken := b.read(t); len(broken) == 0 {
				t.Fatal("Read found nothing broken")
			}

			if report := b.reconcile(t, k); report.NeedsRetry() {
				t.Fatalf("repair failed: %v", report.Result)
			}

			routes, broken := b.read(t)
			checkRoutes(t, routes, upfRoutes()...)

			if len(broken) > 0 {
				t.Errorf("still broken: %v", broken)
			}
		})
	}
}

// A gate a broken route still names is never given to another next hop:
// that would send the route's traffic to the new MAC before it is repaired.
func TestABrokenRoutesGateIsNotReused(t *testing.T) {
	b := newTestBESS(t)
	b.addRoute(t, core, "10.9.0.0/16", 0) // gate 0 leads nowhere

	k := upfKernel()
	b.reconcile(t, k)

	if got := b.fake.RouteTable(routesModule(core))[pfx("0.0.0.0/0")]; got == 0 {
		t.Errorf("the new next hop was given gate 0, which a broken route names")
	}

	if _, ok := b.fake.RouteTable(routesModule(core))[pfx("10.9.0.0/16")]; ok {
		t.Errorf("the broken route the kernel doesn't have was not removed")
	}
}

// A next-hop module whose only connection is the drop gate gets a gate of
// its own: a route on the drop gate never reads as a next hop's.
func TestNeverGivesANextHopTheDropGate(t *testing.T) {
	b := newTestBESS(t)
	b.create(t, dstMACModule(core, macA), macA)
	b.connect(t, dstMACModule(core, macA), 0, mergeModule(core))
	b.connect(t, routesModule(core), dropGate, dstMACModule(core, macA))

	k := upfKernel()
	b.reconcile(t, k)

	if got := b.fake.RouteTable(routesModule(core))[pfx("0.0.0.0/0")]; got > lastNextHopGate {
		t.Errorf("core default on gate %d; want a next-hop gate", got)
	}

	routes, _ := b.read(t)
	checkRoutes(t, routes, upfRoutes()...)

	if report := b.reconcile(t, k); report.Changed() {
		t.Errorf("second reconcile changed %v %v", report.Set, report.Remove)
	}
}

// While the pipeline is being rebuilt, its route module is missing: Read
// fails with BESS's ENOENT, and the next reconcile tries again.
func TestReadOfAMissingPipeline(t *testing.T) {
	b := newTestBESS(t)

	if _, _, err := b.a.Read(t.Context(), []string{"n9"}); errnoOf(err) != errnoNoEntry {
		t.Errorf("Read of an interface with no pipeline: %v; want ENOENT", err)
	}

	b.fake.AddRoutePipeline("n9")

	if _, _, err := b.a.Read(t.Context(), []string{"n9"}); err != nil {
		t.Errorf("Read once the pipeline is built: %v", err)
	}
}

func TestRemovesAnUnconnectedNextHop(t *testing.T) {
	b := newTestBESS(t)
	orphan := dstMACModule(core, macB)
	b.create(t, orphan, macB) // created, then its connections failed

	b.reconcile(t, upfKernel())

	if b.exists(orphan) {
		t.Errorf("%s survived", orphan)
	}
}

// A module that can't be destroyed is reported apart from any route, the
// reconcile asks to be retried, and the next one destroys it.
func TestAFailedCleanupIsReportedAndRetried(t *testing.T) {
	b := newTestBESS(t)
	orphan := dstMACModule(core, macB)
	b.create(t, orphan, macB)

	b.fake.InjectFault(fake_bess.Fault{Method: fake_bess.MethodDestroyModule, Module: orphan})

	report := b.reconcile(t, upfKernel())
	if len(report.Result.Errors) != 1 || len(report.Result.Failed) != 0 || !report.NeedsRetry() {
		t.Fatalf("result %v, retry %v; want one error and a retry", report.Result, report.NeedsRetry())
	}

	if !b.exists(orphan) {
		t.Fatalf("%s was destroyed despite the refusal", orphan)
	}

	if report := b.reconcile(t, upfKernel()); report.NeedsRetry() {
		t.Errorf("retry failed: %v", report.Result)
	}

	if b.exists(orphan) {
		t.Errorf("%s survived the retry", orphan)
	}
}

// A module a batch has just emptied is destroyed only once a Read confirms
// that nothing uses it.
func TestAnEmptiedNextHopWaitsForTheNextRead(t *testing.T) {
	b := newTestBESS(t)
	k := upfKernel()
	b.reconcile(t, k)

	old := dstMACModule(core, macA)
	k.Neighbors[0].MAC = mustMAC("02:00:00:00:00:0c")

	b.reconcile(t, k)

	if !b.exists(old) {
		t.Fatalf("%s was destroyed in the batch that emptied it", old)
	}

	b.reconcile(t, k)

	if b.exists(old) {
		t.Errorf("%s survived the next reconcile", old)
	}
}

// A next hop whose module can't be created leaves its route on its old path.
func TestAFailedCreateLeavesTheRouteOnItsOldPath(t *testing.T) {
	b := newTestBESS(t)
	k := upfKernel()
	b.reconcile(t, k)

	newMAC := mustMAC("02:00:00:00:00:0c")
	k.Neighbors[0].MAC = newMAC
	b.fake.InjectFault(fake_bess.Fault{Method: fake_bess.MethodCreateModule, Module: dstMACModule(core, newMAC)})

	report := b.reconcile(t, k)
	if !report.NeedsRetry() || len(report.Result.Failed) != 1 || report.Result.Failed[0].RouteKey != key(core, "0.0.0.0/0") {
		t.Fatalf("result %v; want the core default failed", report.Result)
	}

	routes, _ := b.read(t)
	checkRoutes(t, routes, upfRoutes()...)

	b.reconcile(t, k)

	routes, _ = b.read(t)
	checkRoutes(t, routes, route(acc, "0.0.0.0/0", nil), route(acc, "192.168.0.0/16", macB), route(core, "0.0.0.0/0", newMAC))
}

// An apply whose response is lost was made; the next Read sees it, and the
// reconcile after has nothing to do.
func TestAnUncertainApplyIsSettledByTheNextRead(t *testing.T) {
	b := newTestBESS(t)
	k := upfKernel()

	b.fake.InjectFault(fake_bess.Fault{Method: fake_bess.MethodModuleCommand, Module: routesModule(core), Cmd: cmdApply, Mode: fake_bess.FaultLoseResponse})

	if report := b.reconcile(t, k); !report.NeedsRetry() {
		t.Fatal("a lost apply response was reported as success")
	}

	if report := b.reconcile(t, k); report.Changed() {
		t.Errorf("reconcile after a lost response changed %v %v", report.Set, report.Remove)
	}
}

// An apply that fails on one interface fails only that interface's routes.
func TestAFailedApplyFailsOnlyItsInterface(t *testing.T) {
	b := newTestBESS(t)

	b.fake.InjectFault(fake_bess.Fault{Method: fake_bess.MethodModuleCommand, Module: routesModule(acc), Cmd: cmdApply, Mode: fake_bess.FaultLoseRequest})

	report := b.reconcile(t, upfKernel())

	var failed []routectl.RouteKey
	for _, f := range report.Result.Failed {
		failed = append(failed, f.RouteKey)
	}

	slices.SortFunc(failed, compareKeys)

	// The access route to set was in the lost call; the access default is
	// already on the drop gate, and nothing on core was in it.
	if want := []routectl.RouteKey{key(acc, "192.168.0.0/16")}; !slices.Equal(failed, want) {
		t.Errorf("failed %v; want %v", failed, want)
	}

	routes, _ := b.read(t)
	if !slices.ContainsFunc(routes, func(r routectl.Route) bool { return r.RouteKey == key(core, "0.0.0.0/0") }) {
		t.Errorf("core default not set while access failed: %v", routes)
	}
}

// Routes change only through apply, and the adapter never pauses the
// workers: apply does that for the length of the call.
func TestRoutesChangeOnlyThroughApply(t *testing.T) {
	b := newTestBESS(t)
	k := upfKernel()

	b.reconcile(t, k)
	k.Neighbors[0].MAC = mustMAC("02:00:00:00:00:0c")
	b.reconcile(t, k)
	b.reconcile(t, k)

	for _, c := range b.fake.Calls() {
		switch {
		case c.Method == fake_bess.MethodPauseAll, c.Method == fake_bess.MethodResumeAll:
			t.Errorf("the adapter called %s", c.Method)
		case c.Method == fake_bess.MethodModuleCommand && c.Cmd != cmdDump && c.Cmd != cmdApply:
			t.Errorf("the adapter ran %s", c)
		}
	}
}

func TestApplyWithNothingToDoMakesNoCalls(t *testing.T) {
	b := newTestBESS(t)
	b.reconcile(t, upfKernel())
	b.read(t)

	mark := len(b.fake.Calls())

	if _, err := b.a.Apply(t.Context(), nil, nil); err != nil {
		t.Fatal(err)
	}

	if calls := b.fake.Calls()[mark:]; len(calls) > 0 {
		t.Errorf("an empty Apply made %v", calls)
	}
}

func TestApplyNeedsARead(t *testing.T) {
	// The check comes before any call, so no bessd is needed.
	a := New(nil)

	if _, err := a.Apply(t.Context(), []routectl.Route{route(acc, "0.0.0.0/0", nil)}, nil); !errors.Is(err, errNoRead) {
		t.Errorf("Apply without a Read: %v", err)
	}
}

func TestCheckVersion(t *testing.T) {
	b := newTestBESS(t)

	if err := b.a.CheckVersion(t.Context(), acc); err != nil {
		t.Errorf("CheckVersion: %v", err)
	}

	b.fake.InjectFault(fake_bess.Fault{Method: fake_bess.MethodModuleCommand, Cmd: cmdDump, Code: errnoNotSupported})

	if err := b.a.CheckVersion(t.Context(), acc); !errors.Is(err, ErrOldBESS) {
		t.Errorf("CheckVersion on an old bessd: %v", err)
	}
}

// After bessd restarts, the channel reconnects with no call to wake it, and
// the next reconcile programs the rebuilt pipeline in full.
func TestReconnectsAfterABESSRestart(t *testing.T) {
	b := newTestBESS(t)
	k := upfKernel()
	b.reconcile(t, k)

	b.fake.Stop()
	waitFor(t, b.conn, func(s connectivity.State) bool { return s != connectivity.Ready })

	b.fake = serve(t, listen(t, b.addr))
	waitFor(t, b.conn, func(s connectivity.State) bool { return s == connectivity.Ready })

	if report := b.reconcile(t, k); report.NeedsRetry() {
		t.Fatalf("reconcile after restart failed: %v", report.Result)
	}

	routes, _ := b.read(t)
	checkRoutes(t, routes, upfRoutes()...)
}

// waitFor waits, making no call, until the channel's state satisfies ok.
func waitFor(t *testing.T, conn interface{ GetState() connectivity.State }, ok func(connectivity.State) bool) {
	t.Helper()

	deadline := time.Now().Add(10 * time.Second)
	for !ok(conn.GetState()) {
		if time.Now().After(deadline) {
			t.Fatalf("channel stuck in %v", conn.GetState())
		}

		time.Sleep(20 * time.Millisecond)
	}
}
