// SPDX-FileCopyrightText: 2026 The Linux Foundation
// SPDX-License-Identifier: Apache-2.0

package bess

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	pb "github.com/omec-project/upf-epc/pfcpiface/bess_pb"
	"github.com/omec-project/upf-epc/pkg/fake_bess"
	"github.com/omec-project/upf-epc/pkg/routectl"
	"google.golang.org/grpc/connectivity"
)

// The route control scenarios in conf/traces, run against the Go controller.
// conf/traces/README.md describes their format.
//
// The kernel is a FakeKernel and bessd a fake_bess; the reconciler and the
// adapter between them are the real ones. Each event a scenario delivers is
// one reconcile. The test checks where packets go (expect_state) and that the
// next hops a scenario wants probed are probed. It does not check the other
// calls in an expect block, which are one per route: this controller sends
// batches.

const scenarioFiles = "../../../conf/traces/scenarios/*.json"

// maxRetries is how many more reconciles a scenario may need, after its last
// event, to apply what bessd refused.
const maxRetries = 10

type trace struct {
	Name          string          `json:"name"`
	Description   string          `json:"description"`
	Interfaces    []string        `json:"interfaces"`
	Kernel        traceKernel     `json:"kernel"`
	Steps         []traceStep     `json:"steps"`
	PythonDiffers json.RawMessage `json:"python_differs"`
}

type traceKernel struct {
	Links     map[int]string  `json:"links"`
	Routes    []traceRoute    `json:"routes"`
	Neighbors []traceNeighbor `json:"neighbors"`
}

type traceRoute struct {
	Dst   netip.Prefix `json:"dst"`
	Gw    netip.Addr   `json:"gw"`
	Oif   int          `json:"oif"`
	Table int          `json:"table"`
	Type  int          `json:"type"`
	Scope int          `json:"scope"`
}

type traceNeighbor struct {
	Dst     netip.Addr `json:"dst"`
	Lladdr  string     `json:"lladdr"`
	Ifindex int        `json:"ifindex"`
}

// A traceStep is one input or one checkpoint. Decoding refuses a key that is
// not here, so that a kind of step this test can't run fails it. As in the
// Python runner, the key alone makes a step what it is: "start" starts the
// controller whatever its value.
type traceStep struct {
	Start           json.RawMessage `json:"start"`
	Sighup          json.RawMessage `json:"sighup"`
	Tick            *float64        `json:"tick"`
	RouteAdd        *traceRoute     `json:"route_add"`
	RouteDel        *traceRoute     `json:"route_del"`
	NeighAdd        *traceNeighbor  `json:"neigh_add"`
	NeighChange     *traceNeighbor  `json:"neigh_change"`
	NeighUnresolved *traceNeighbor  `json:"neigh_unresolved"`
	NeighDel        *traceNeighbor  `json:"neigh_del"`
	BessReload      json.RawMessage `json:"bess_reload"`
	BessRestart     json.RawMessage `json:"bess_restart"`
	BessSeed        *traceSeed      `json:"bess_seed"`
	BessError       *traceError     `json:"bess_error"`
	Expect          [][]any         `json:"expect"`
	ExpectState     *traceState     `json:"expect_state"`

	// Not used: what the Python does today, and how to compare calls.
	ExpectPython      json.RawMessage `json:"expect_python"`
	ExpectStatePython json.RawMessage `json:"expect_state_python"`
	Because           json.RawMessage `json:"because"`
	Note              json.RawMessage `json:"note"`
	Allow             json.RawMessage `json:"allow"`
	Ordered           json.RawMessage `json:"ordered"`
	Strict            json.RawMessage `json:"strict"`
	MaxPausedSleep    json.RawMessage `json:"max_paused_sleep"`

	// actions is how many inputs and checkpoints the step has.
	actions int
}

// stepOptions are the keys that go with an input or a checkpoint.
var stepOptions = []string{
	"expect_python", "expect_state_python", "because", "note",
	"allow", "ordered", "strict", "max_paused_sleep",
}

// UnmarshalJSON counts the step's actions by its keys, so that one with a
// zero value, such as "start": false, still counts.
func (s *traceStep) UnmarshalJSON(data []byte) error {
	type fields traceStep

	// The outer decoder's DisallowUnknownFields does not reach in here.
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()

	if err := dec.Decode((*fields)(s)); err != nil {
		return err
	}

	var keys map[string]json.RawMessage
	if err := json.Unmarshal(data, &keys); err != nil {
		return err
	}

	s.actions = 0

	for key := range keys {
		if !slices.Contains(stepOptions, key) {
			s.actions++
		}
	}

	return nil
}

// opLengths is how many elements each op in an expect block has, its name
// included: OP_ARITY in the Python runner.
var opLengths = map[string]int{
	"create_module": 4, "connect": 5, "disconnect": 3, "destroy_module": 2, "module_command": 4,
	"pause": 1, "resume": 1, "reconnect": 1, "list_modules": 1, "get_module_info": 2,
	"probe": 2, "sleep": 2, "error": 2,
}

// checkOps refuses ops that are not in opLengths. The replay checks only the
// probes, and would pass over a misspelled one.
func checkOps(ops [][]any) error {
	for _, op := range ops {
		if len(op) == 0 {
			return errors.New("an op is empty")
		}

		name, _ := op[0].(string)
		if want, ok := opLengths[name]; !ok || len(op) != want {
			return fmt.Errorf("op %v is unknown or has the wrong length", op)
		}
	}

	return nil
}

// checkSteps refuses steps the replay would not run in full, by the rules of
// the Python runner's validate_trace: each step is one input or one
// checkpoint, the ops in an expect are known, and the last step is a
// checkpoint.
func checkSteps(steps []traceStep) error {
	if len(steps) == 0 {
		return errors.New("no steps")
	}

	for i := range steps {
		if n := steps[i].actions; n != 1 {
			return fmt.Errorf("step %d has %d inputs and checkpoints, not one", i, n)
		}

		if err := checkOps(steps[i].Expect); err != nil {
			return fmt.Errorf("step %d: %w", i, err)
		}
	}

	if last := steps[len(steps)-1]; last.Expect == nil && last.ExpectState == nil {
		return errors.New("the last step is not a checkpoint")
	}

	return nil
}

type traceSeed struct {
	Modules map[string]traceModule       `json:"modules"`
	Links   []traceLink                  `json:"links"`
	Routes  map[string]map[string]uint64 `json:"routes"`
}

// A traceModule is an Update module that writes the destination MAC.
type traceModule struct {
	Mclass string `json:"mclass"`
	Arg    struct {
		Fields []struct {
			Offset int    `json:"offset"`
			Size   int    `json:"size"`
			Value  uint64 `json:"value"`
		} `json:"fields"`
	} `json:"arg"`
}

// A traceLink is written [from, output gate, to, input gate]. The input gate
// must be 0, the only one the modules here have.
type traceLink struct {
	from string
	gate uint64
	to   string
}

func (l *traceLink) UnmarshalJSON(data []byte) error {
	var igate uint64

	// Unmarshal takes an array of any length.
	fields := []any{&l.from, &l.gate, &l.to, &igate}
	want := len(fields)

	var items []json.RawMessage
	if err := json.Unmarshal(data, &items); err != nil {
		return err
	}

	if len(items) != want {
		return fmt.Errorf("link %s has %d items, not %d", data, len(items), want)
	}

	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}

	if igate != 0 {
		return fmt.Errorf("link %s has input gate %d, not 0", data, igate)
	}

	return nil
}

type traceError struct {
	Op    string `json:"op"`
	Code  string `json:"code"`
	Match struct {
		Name   string     `json:"name"`
		Prefix netip.Addr `json:"prefix"`
	} `json:"match"`
}

type traceState struct {
	Forwarding map[string]map[string]destination `json:"forwarding"`
	Absent     []string                          `json:"absent"`
}

// A destination is where an interface's packets for a prefix go: "drop",
// "unwired" for a gate with nothing behind it, or the MAC they are sent to
// and the module they reach.
type destination string

const unwired = "unwired"

func toMAC(mac, module string) destination {
	return destination(mac + " to " + module)
}

func (d *destination) UnmarshalJSON(data []byte) error {
	if data[0] == '"' {
		return json.Unmarshal(data, (*string)(d))
	}

	var hop struct {
		DstMAC string `json:"dst_mac"`
		To     string `json:"to"`
	}

	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()

	err := dec.Decode(&hop)
	*d = toMAC(hop.DstMAC, hop.To)

	return err
}

// The errors the scenarios make bessd answer with.
var errnos = map[string]int32{"EIO": 5, "ENOMEM": 12, "EBUSY": 16, "EINVAL": 22}

// sameRoute reports whether the kernel holds only one of r and o: here, one
// route per table and destination.
func (r traceRoute) sameRoute(o traceRoute) bool {
	return r.table() == o.table() && r.Dst.Masked() == o.Dst.Masked()
}

func (r traceRoute) table() int { return cmp.Or(r.Table, routectl.MainTable) }

// addRoute is ip route replace.
func (k *traceKernel) addRoute(r traceRoute) {
	k.Routes = append(slices.DeleteFunc(k.Routes, r.sameRoute), r)
}

// deleteRoute is ip route del, narrowed by the gateway and interface if r has
// them.
func (k *traceKernel) deleteRoute(t *testing.T, what string, r traceRoute) {
	t.Helper()

	before := len(k.Routes)
	k.Routes = slices.DeleteFunc(k.Routes, func(o traceRoute) bool {
		return r.sameRoute(o) && (!r.Gw.IsValid() || r.Gw == o.Gw) && (r.Oif == 0 || r.Oif == o.Oif)
	})

	if len(k.Routes) == before {
		t.Fatalf("%s: the kernel has no route %+v", what, r)
	}
}

func (n traceNeighbor) sameNeighbor(o traceNeighbor) bool {
	return n.Dst == o.Dst && n.Ifindex == o.Ifindex
}

func (k *traceKernel) setNeighbor(n traceNeighbor) {
	k.Neighbors = append(slices.DeleteFunc(k.Neighbors, n.sameNeighbor), n)
}

func (k *traceKernel) deleteNeighbor(t *testing.T, what string, n traceNeighbor) {
	t.Helper()

	before := len(k.Neighbors)
	k.Neighbors = slices.DeleteFunc(k.Neighbors, n.sameNeighbor)

	if len(k.Neighbors) == before {
		t.Fatalf("%s: the kernel has no neighbor %+v", what, n)
	}
}

// fill gives f the tables as a dump would return them. A dump asks for IPv4
// only, so nothing else reaches the controller.
func (k *traceKernel) fill(t *testing.T, f *routectl.FakeKernel) {
	t.Helper()

	link := func(index int) string {
		name, ok := k.Links[index]
		if !ok {
			t.Fatalf("the scenario has no link %d", index)
		}

		return name
	}

	f.Routes, f.Neighbors = nil, nil

	for _, r := range k.Routes {
		if r.Dst.Addr().Is4() {
			f.Routes = append(f.Routes, routectl.KernelRoute{
				Table: r.table(), Type: cmp.Or(r.Type, routectl.RouteUnicast), Scope: r.Scope,
				Prefix:   r.Dst.Masked(),
				NextHops: []routectl.NextHop{{Iface: link(r.Oif), Gateway: r.Gw}},
			})
		}
	}

	for _, n := range k.Neighbors {
		if !n.Dst.Is4() {
			continue
		}

		entry := routectl.Neighbor{Iface: link(n.Ifindex), Addr: n.Dst, State: routectl.NeighIncomplete}
		if n.Lladdr != "" {
			entry.MAC, entry.State = mustMAC(n.Lladdr), routectl.NeighReachable
		}

		f.Neighbors = append(f.Neighbors, entry)
	}
}

func TestTraces(t *testing.T) {
	files, err := filepath.Glob(scenarioFiles)
	if err != nil || len(files) == 0 {
		t.Fatalf("no scenarios in %s: %v", scenarioFiles, err)
	}

	for _, file := range files {
		t.Run(strings.TrimSuffix(filepath.Base(file), ".json"), func(t *testing.T) {
			data, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}

			var tr trace

			dec := json.NewDecoder(bytes.NewReader(data))
			dec.DisallowUnknownFields()

			if err := dec.Decode(&tr); err != nil {
				t.Fatal(err)
			}

			if !slices.Equal(tr.Interfaces, ifaces) {
				t.Fatalf("the scenario is for interfaces %v, and the fake bessd has %v", tr.Interfaces, ifaces)
			}

			if err := checkSteps(tr.Steps); err != nil {
				t.Fatal(err)
			}

			newReplay(t, tr.Kernel).run(t, tr.Steps)
		})
	}
}

func TestCheckSteps(t *testing.T) {
	for _, tc := range []struct {
		name  string
		steps string
		ok    bool
	}{
		{"an input and a checkpoint", `[{"start": true}, {"expect_state": {}}]`, true},
		{"an empty expect", `[{"start": true}, {"expect": [], "note": "nothing"}]`, true},
		{"an input and a checkpoint in one step", `[{"start": true}, {"route_add": {"dst": "10.0.0.0/8"}, "expect_state": {}}]`, false},
		{"two inputs in one step", `[{"start": true, "tick": 10}, {"expect": []}]`, false},
		{"two checkpoints in one step", `[{"start": true}, {"expect": [], "expect_state": {}}]`, false},
		{"a false input and a checkpoint in one step", `[{"start": false, "expect_state": {}}]`, false},
		{"a zero input and a checkpoint in one step", `[{"tick": 0, "expect_state": {}}]`, false},
		{"a null input and a checkpoint in one step", `[{"route_add": null, "expect_state": {}}]`, false},
		{"a step that does nothing", `[{"note": "nothing"}, {"expect": []}]`, false},
		{"known ops", `[{"expect": [["probe", "10.2.0.1"], ["pause"]]}]`, true},
		{"a misspelled op", `[{"expect": [["prob", "10.2.0.1"]]}]`, false},
		{"an op that is too short", `[{"expect": [["probe"]]}]`, false},
		{"an op that is too long", `[{"expect": [["probe", "10.2.0.1", "core"]]}]`, false},
		{"an op whose name is not a string", `[{"expect": [[1, "10.2.0.1"]]}]`, false},
		{"an empty op", `[{"expect": [[]]}]`, false},
		{"no checkpoint at the end", `[{"expect": []}, {"start": true}]`, false},
		{"no steps", `[]`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var steps []traceStep
			if err := json.Unmarshal([]byte(tc.steps), &steps); err != nil {
				t.Fatal(err)
			}

			if err := checkSteps(steps); (err == nil) != tc.ok {
				t.Errorf("checkSteps: %v", err)
			}
		})
	}
}

func TestStepRefusesBadShape(t *testing.T) {
	for _, tc := range []struct{ name, step string }{
		{"an unknown key", `{"expect": [], "link_down": 3}`},
		{"an unknown key in a destination", `{"expect_state": {"forwarding": {"coreRoutes": {"0.0.0.0/0": {"dst_mac": "aa:bb:cc:00:00:02", "to": "coreMerge", "gate": 1}}}}}`},
		{"a short link", `{"bess_seed": {"links": [["coreRoutes", 0, "coreMerge"]]}}`},
		{"a long link", `{"bess_seed": {"links": [["coreRoutes", 0, "coreMerge", 0, 0]]}}`},
		{"a link to another input gate", `{"bess_seed": {"links": [["coreRoutes", 0, "coreMerge", 1]]}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var step traceStep
			if err := json.Unmarshal([]byte(tc.step), &step); err == nil {
				t.Errorf("%s was accepted", tc.step)
			}
		})
	}
}

// neigh_unresolved leaves the neighbor without a MAC, even if it gives one.
func TestReplayUnresolvedNeighbor(t *testing.T) {
	var step traceStep
	if err := json.Unmarshal([]byte(`{"neigh_unresolved": {"dst": "10.2.0.1", "lladdr": "aa:bb:cc:00:00:02", "ifindex": 3}}`), &step); err != nil {
		t.Fatal(err)
	}

	r := newReplay(t, traceKernel{Links: map[int]string{3: ifaces[1]}})
	r.input(t, "the step", step)

	if n := r.kernel.Neighbors; len(n) != 1 || n[0].MAC != nil || n[0].State != routectl.NeighIncomplete {
		t.Errorf("the kernel has neighbors %+v, want one without a MAC", n)
	}
}

// An input with a zero value is still delivered.
func TestReplayZeroInputs(t *testing.T) {
	for _, tc := range []struct {
		step       string
		reconciles bool
	}{
		{`{"start": false}`, true},
		{`{"sighup": false}`, true},
		{`{"tick": 0}`, true},
		{`{"bess_reload": false}`, false},
		{`{"bess_restart": false}`, false},
	} {
		t.Run(tc.step, func(t *testing.T) {
			var step traceStep
			if err := json.Unmarshal([]byte(tc.step), &step); err != nil {
				t.Fatal(err)
			}

			r := newReplay(t, traceKernel{})
			r.input(t, "the step", step)

			if got := r.last != nil; got != tc.reconciles {
				t.Errorf("reconciled: %v, want %v", got, tc.reconciles)
			}
		})
	}
}

// A scenario may check the state before the controller starts.
func TestReplayBeforeStart(t *testing.T) {
	newReplay(t, traceKernel{}).run(t, []traceStep{
		{Expect: [][]any{}},
		{ExpectState: &traceState{Absent: []string{"noSuchModule"}}},
	})
}

// A replay runs one scenario.
type replay struct {
	bess   *testBESS
	tables traceKernel
	kernel *routectl.FakeKernel
	rec    *routectl.Reconciler
	now    time.Time
	// last is the latest reconcile's report, nil before the first.
	last *routectl.Report
	// probesSeen is how many of the kernel's probes earlier checkpoints
	// covered.
	probesSeen int
}

func newReplay(t *testing.T, tables traceKernel) *replay {
	t.Helper()

	r := &replay{bess: newTestBESS(t), tables: tables, kernel: &routectl.FakeKernel{}, now: time.Unix(0, 0)}
	r.rec = &routectl.Reconciler{
		Kernel: r.kernel, Datapath: r.bess.a, Ifaces: ifaces,
		Now: func() time.Time { return r.now },
	}

	return r
}

func (r *replay) run(t *testing.T, steps []traceStep) {
	t.Helper()

	checked := false

	for i, s := range steps {
		if i == len(steps)-1 {
			r.settle(t)
		}

		what := fmt.Sprintf("step %d", i)

		switch {
		case s.Expect != nil:
			r.checkProbes(t, what, s.Expect)
		case s.ExpectState != nil:
			r.checkState(t, what, s.ExpectState)

			checked = true
		default:
			r.input(t, what, s)
		}
	}

	if !checked {
		t.Error("the scenario has no expect_state, so nothing was checked")
	}

	if n := r.bess.fake.PendingFaults(); n > 0 {
		t.Errorf("%d of the scenario's bess_errors never happened", n)
	}
}

// input makes the change s describes and delivers the event, if it is one the
// controller would see.
func (r *replay) input(t *testing.T, what string, s traceStep) {
	t.Helper()

	switch {
	case s.Start != nil, s.Sighup != nil:
	case s.Tick != nil:
		r.now = r.now.Add(time.Duration(*s.Tick * float64(time.Second)))
	case s.RouteAdd != nil:
		r.tables.addRoute(*s.RouteAdd)
	case s.RouteDel != nil:
		r.tables.deleteRoute(t, what, *s.RouteDel)
	case s.NeighAdd != nil:
		r.tables.setNeighbor(*s.NeighAdd)
	case s.NeighChange != nil:
		r.tables.setNeighbor(*s.NeighChange)
	case s.NeighUnresolved != nil:
		// Unresolved, even if the step gives a MAC.
		n := *s.NeighUnresolved
		n.Lladdr = ""
		r.tables.setNeighbor(n)
	case s.NeighDel != nil:
		r.tables.deleteNeighbor(t, what, *s.NeighDel)
	case s.BessReload != nil:
		r.reload()
		return
	case s.BessRestart != nil:
		r.restart(t)
		return
	case s.BessSeed != nil:
		r.seed(t, s.BessSeed)
		return
	case s.BessError != nil:
		r.refuse(t, what, s.BessError)
		return
	default:
		t.Fatalf("%s: nothing to do", what)
	}

	r.reconcile(t)
}

func (r *replay) reconcile(t *testing.T) {
	t.Helper()

	r.tables.fill(t, r.kernel)

	report, err := r.rec.Reconcile(t.Context())
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}

	r.last = report
}

// settle retries what bessd refused, as the loop does, and then checks that
// the controller has nothing left to change. A controller that has not started
// has nothing to settle.
func (r *replay) settle(t *testing.T) {
	t.Helper()

	if r.last == nil {
		return
	}

	for n := 0; r.last.NeedsRetry(); n++ {
		if n == maxRetries {
			t.Fatalf("still failing after %d retries: %v %v", n, r.last.Result.Failed, r.last.Result.Errors)
		}

		r.reconcile(t)
	}

	r.reconcile(t)

	if r.last.Changed() {
		t.Errorf("a reconcile with nothing new set %v and removed %v", r.last.Set, r.last.Remove)
	}
}

// checkProbes checks that the next hops expect wants probed were probed since
// the last checkpoint. The controller limits how often it probes a next hop,
// and reports when a probe it held back is due: the clock moves on to then,
// as the loop would. Other probes are fine, since this controller also probes
// the next hops it has a MAC for.
func (r *replay) checkProbes(t *testing.T, what string, expect [][]any) {
	t.Helper()

	probed := func(addr string) bool {
		return slices.ContainsFunc(r.kernel.Probes[r.probesSeen:], func(h routectl.NextHop) bool {
			return h.Gateway.String() == addr
		})
	}

	for _, op := range expect {
		if op[0] != "probe" {
			continue
		}

		addr, _ := op[1].(string)
		if !probed(addr) && r.last != nil && !r.last.ProbeDue.IsZero() {
			r.now = r.last.ProbeDue
			r.reconcile(t)
		}

		if !probed(addr) {
			t.Errorf("%s: %s was not probed", what, addr)
		}
	}

	r.probesSeen = len(r.kernel.Probes)
}

func (r *replay) checkState(t *testing.T, what string, want *traceState) {
	t.Helper()

	for module, routes := range want.Forwarding {
		if got := r.bess.forwarding(t, module); !maps.Equal(got, routes) {
			t.Errorf("%s: %s forwards\n got %v\nwant %v", what, module, got, routes)
		}
	}

	for _, name := range want.Absent {
		if r.bess.exists(name) {
			t.Errorf("%s: module %s still exists", what, name)
		}
	}
}

// forwarding follows each prefix in an IPLookup module to where its packets
// go. It reads the fake's graph rather than using the adapter's Read, so that
// a mistake there can't hide itself.
func (b *testBESS) forwarding(t *testing.T, routes string) map[string]destination {
	t.Helper()

	next := func(name string, gate uint64) string {
		info, err := b.client.GetModuleInfo(t.Context(), &pb.GetModuleInfoRequest{Name: name})
		if err != nil {
			t.Fatal(err)
		}

		for _, g := range info.GetOgates() {
			if g.GetOgate() == gate {
				return g.GetName()
			}
		}

		return unwired
	}

	got := map[string]destination{}

	for prefix, gate := range b.fake.RouteTable(routes) {
		if gate == fake_bess.BuiltinDropGate {
			got[prefix.String()] = "drop"
			continue
		}

		module := next(routes, gate)

		switch {
		case module == unwired:
			got[prefix.String()] = unwired
		case strings.HasSuffix(module, "bad_route"):
			got[prefix.String()] = "drop"
		default:
			got[prefix.String()] = toMAC(writtenMAC(t, module, b.fake.UpdateFields(module)), next(module, 0))
		}
	}

	return got
}

// writtenMAC returns the destination MAC an Update module with these fields
// writes to a frame.
func writtenMAC(t *testing.T, module string, fields []*pb.UpdateArg_Field) string {
	t.Helper()

	if len(fields) != 1 || fields[0].GetOffset() != 0 || fields[0].GetSize() != 6 {
		t.Fatalf("%s writes %v, not a destination MAC", module, fields)
	}

	return macOf(fields[0].GetValue()).String()
}

// macOf is the MAC that an Update field of value v writes.
func macOf(v uint64) net.HardwareAddr {
	mac := make(net.HardwareAddr, 6)
	for i := range mac {
		mac[i] = byte(v >> (8 * (5 - i)))
	}

	return mac
}

// reload builds the pipeline again on the live daemon.
func (r *replay) reload() {
	r.bess.fake.ClearModules()

	for _, iface := range ifaces {
		r.bess.fake.AddRoutePipeline(iface)
	}
}

// restart replaces the daemon, and waits for the channel to notice it went
// and to connect to the new one.
func (r *replay) restart(t *testing.T) {
	t.Helper()

	b := r.bess
	b.fake.Stop()
	waitFor(t, b.conn, func(s connectivity.State) bool { return s != connectivity.Ready })
	b.fake = serve(t, listen(t, b.addr))
	waitFor(t, b.conn, func(s connectivity.State) bool { return s == connectivity.Ready })
}

func (r *replay) seed(t *testing.T, s *traceSeed) {
	t.Helper()

	for name, m := range s.Modules {
		f := m.Arg.Fields
		if m.Mclass != "Update" || len(f) != 1 || f[0].Offset != 0 || f[0].Size != 6 {
			t.Fatalf("seeded module %s does not write a destination MAC: %+v", name, m)
		}

		r.bess.create(t, name, macOf(f[0].Value))
	}

	for _, l := range s.Links {
		r.bess.connect(t, l.from, l.gate, l.to)
	}

	for module, routes := range s.Routes {
		for prefix, gate := range routes {
			r.bess.addRoute(t, strings.TrimSuffix(module, "Routes"), prefix, gate)
		}
	}
}

// refuse makes bessd refuse the next call that e matches.
func (r *replay) refuse(t *testing.T, what string, e *traceError) {
	t.Helper()

	code, ok := errnos[e.Code]
	if !ok {
		t.Fatalf("%s: unknown error code %s", what, e.Code)
	}

	fault := fake_bess.Fault{Module: e.Match.Name, Code: code}

	switch {
	case e.Op == "create_module" && !e.Match.Prefix.IsValid():
		fault.Method = fake_bess.MethodCreateModule
	case e.Op == "module_command" && e.Match.Prefix.IsValid():
		fault.Network = e.Match.Prefix
	default:
		t.Fatalf("%s: can't refuse a %s", what, e.Op)
	}

	r.bess.fake.InjectFault(fault)
}
