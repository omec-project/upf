// SPDX-FileCopyrightText: 2026 The Linux Foundation
// SPDX-License-Identifier: Apache-2.0

package routectl

import (
	"context"
	"errors"
	"testing"
	"time"
)

// clock is a time source that tests move by hand.
type clock struct{ t time.Time }

func (c *clock) now() time.Time { return c.t }

func newReconciler(k *FakeKernel, d *FakeDatapath) (*Reconciler, *clock) {
	c := &clock{t: time.Unix(1_000_000, 0)}

	return &Reconciler{Kernel: k, Datapath: d, Ifaces: ifaces, Now: c.now}, c
}

func reconcile(t *testing.T, r *Reconciler) *Report {
	t.Helper()

	report, err := r.Reconcile(context.Background())
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}

	return report
}

// datapathRoutes returns everything d forwards with, sorted.
func datapathRoutes(t *testing.T, d *FakeDatapath) []Route {
	t.Helper()

	routes, _, err := d.Read(context.Background(), ifaces)
	if err != nil {
		t.Fatal(err)
	}

	return routes
}

// A kernel with a default route on core and a network behind a gateway on
// access, both resolved.
func upfKernel() *FakeKernel {
	return &FakeKernel{
		Routes: []KernelRoute{
			via("0.0.0.0/0", core, "10.0.1.1"),
			via("192.168.0.0/16", acc, "10.0.0.1"),
		},
		Neighbors: []Neighbor{
			neigh(core, "10.0.1.1", macA, NeighReachable),
			neigh(acc, "10.0.0.1", macB, NeighReachable),
		},
	}
}

func upfRoutes() []Route {
	return sortedRoutes(
		rt(acc, "0.0.0.0/0", ""), rt(acc, "192.168.0.0/16", macB),
		rt(core, "0.0.0.0/0", macA),
	)
}

func TestReconcileConvergesInOne(t *testing.T) {
	d := NewFakeDatapath()
	r, _ := newReconciler(upfKernel(), d)

	if report := reconcile(t, r); !report.Changed() || report.NeedsRetry() {
		t.Fatalf("first reconcile: changed %v, retry %v", report.Changed(), report.NeedsRetry())
	}

	checkRoutes(t, "datapath", datapathRoutes(t, d), upfRoutes())

	if report := reconcile(t, r); report.Changed() || len(d.Applies) != 1 {
		t.Errorf("second reconcile changed %v, %d applies; want nothing", report.Set, len(d.Applies))
	}
}

// After a restart of either side, the controller adopts what the datapath
// already holds; it applies nothing if that is what the kernel calls for.
func TestReconcileAdoptsExistingRoutes(t *testing.T) {
	d := NewFakeDatapath(upfRoutes()...)
	r, _ := newReconciler(upfKernel(), d)

	if report := reconcile(t, r); report.Changed() || len(d.Applies) != 0 {
		t.Errorf("changed %v %v; want nothing applied", report.Set, report.Remove)
	}
}

// Routes the controller never set are removed, routes the datapath lost are
// set again, and broken routes, such as a default on BESS's built-in drop,
// are repaired.
func TestReconcileUndoesOtherChanges(t *testing.T) {
	d := NewFakeDatapath(upfRoutes()...)
	d.Routes[key(core, "172.16.0.0/12")] = mac(macC)
	delete(d.Routes, key(acc, "192.168.0.0/16"))
	d.Broken[key(core, "0.0.0.0/0")] = true

	r, _ := newReconciler(upfKernel(), d)
	report := reconcile(t, r)

	checkKeys(t, "remove", report.Remove, []RouteKey{key(core, "172.16.0.0/12")})
	checkRoutes(t, "set", report.Set, []Route{rt(acc, "192.168.0.0/16", macB), rt(core, "0.0.0.0/0", macA)})
	checkRoutes(t, "datapath", datapathRoutes(t, d), upfRoutes())
}

// From the #1292 review: a gateway's changed MAC was never applied, and a
// deleted neighbor was not handled.
func TestReconcileFollowsTheGatewaysMAC(t *testing.T) {
	k := upfKernel()
	d := NewFakeDatapath()
	r, _ := newReconciler(k, d)
	reconcile(t, r)

	k.Neighbors[0] = neigh(core, "10.0.1.1", macC, NeighReachable)
	reconcile(t, r)
	checkRoutes(t, "after the MAC change", datapathRoutes(t, d), sortedRoutes(
		rt(acc, "0.0.0.0/0", ""), rt(acc, "192.168.0.0/16", macB), rt(core, "0.0.0.0/0", macC)))

	k.Neighbors = k.Neighbors[1:]
	report := reconcile(t, r)
	checkRoutes(t, "after the neighbor is gone", datapathRoutes(t, d), sortedRoutes(
		rt(acc, "0.0.0.0/0", ""), rt(acc, "192.168.0.0/16", macB), rt(core, "0.0.0.0/0", "")))
	checkKeys(t, "unresolved", report.Desired.Unresolved, []RouteKey{key(core, "0.0.0.0/0")})

	k.Neighbors = append(k.Neighbors, neigh(core, "10.0.1.1", macA, NeighReachable))
	reconcile(t, r)
	checkRoutes(t, "after it resolves again", datapathRoutes(t, d), upfRoutes())
}

// A multipath route fails over to its other gateway when the chosen one
// fails, and back when it recovers.
func TestReconcileMultipathFailover(t *testing.T) {
	k := &FakeKernel{
		Routes: []KernelRoute{via("0.0.0.0/0", core, "10.0.1.1", "10.0.1.2")},
		Neighbors: []Neighbor{
			neigh(core, "10.0.1.1", macA, NeighReachable),
			neigh(core, "10.0.1.2", macB, NeighReachable),
		},
	}
	d := NewFakeDatapath()
	r, _ := newReconciler(k, d)

	for _, step := range []struct {
		state NeighState
		want  string
	}{
		{NeighReachable, macA},
		{NeighFailed, macB},
		{NeighReachable, macA},
	} {
		k.Neighbors[0].State = step.state
		reconcile(t, r)
		checkRoutes(t, "datapath", datapathRoutes(t, d),
			[]Route{rt(acc, "0.0.0.0/0", ""), rt(core, "0.0.0.0/0", step.want)})
	}
}

// From the #1292 review: a refused route add was retried only on another
// route event. Here the next reconcile retries it.
func TestReconcileRetriesAFailedRoute(t *testing.T) {
	d := NewFakeDatapath()
	refused := errors.New("refused")
	d.Fail[key(acc, "192.168.0.0/16")] = refused
	r, _ := newReconciler(upfKernel(), d)

	report := reconcile(t, r)
	if !report.NeedsRetry() || !errors.Is(report.Result.Failed[0], refused) {
		t.Fatalf("retry %v, failed %v; want the refused route reported", report.NeedsRetry(), report.Result.Failed)
	}

	delete(d.Fail, key(acc, "192.168.0.0/16"))

	report = reconcile(t, r)
	checkRoutes(t, "retried", report.Set, []Route{rt(acc, "192.168.0.0/16", macB)})
	checkRoutes(t, "datapath", datapathRoutes(t, d), upfRoutes())
}

func TestReconcileErrors(t *testing.T) {
	boom := errors.New("boom")

	t.Run("a failed kernel dump applies and probes nothing", func(t *testing.T) {
		k := upfKernel()
		k.DumpErr = boom
		d := NewFakeDatapath()
		r, _ := newReconciler(k, d)

		if _, err := r.Reconcile(context.Background()); !errors.Is(err, boom) {
			t.Fatalf("err %v, want %v", err, boom)
		}

		if len(d.Applies) != 0 || len(k.Probes) != 0 {
			t.Errorf("%d applies, %d probes; want none", len(d.Applies), len(k.Probes))
		}
	})

	t.Run("a failed datapath read applies nothing, but still probes", func(t *testing.T) {
		k := upfKernel()
		d := NewFakeDatapath()
		d.ReadErr = boom
		r, _ := newReconciler(k, d)

		if _, err := r.Reconcile(context.Background()); !errors.Is(err, boom) {
			t.Fatalf("err %v, want %v", err, boom)
		}

		if len(d.Applies) != 0 || len(k.Probes) != 2 {
			t.Errorf("%d applies, %d probes; want 0 and 2", len(d.Applies), len(k.Probes))
		}
	})

	t.Run("a failed apply is an error", func(t *testing.T) {
		d := NewFakeDatapath()
		d.ApplyErr = boom
		r, _ := newReconciler(upfKernel(), d)

		if _, err := r.Reconcile(context.Background()); !errors.Is(err, boom) {
			t.Fatalf("err %v, want %v", err, boom)
		}
	})
}

// Probes go to every next hop a route needs, at most once per interval; a
// probe that can't be sent is reported but fails nothing.
func TestReconcileProbes(t *testing.T) {
	k := upfKernel()
	k.ProbeErr = errors.New("unreachable")
	r, c := newReconciler(k, NewFakeDatapath())

	want := []NextHop{hop(acc, "10.0.0.1"), hop(core, "10.0.1.1")}

	report := reconcile(t, r)
	checkHops(t, "first", report.Probed, want)

	if len(report.ProbeErrors) != 2 {
		t.Errorf("got %d probe errors, want 2", len(report.ProbeErrors))
	}

	c.t = c.t.Add(DefaultProbeInterval - time.Millisecond)
	checkHops(t, "within the interval", reconcile(t, r).Probed, nil)

	c.t = c.t.Add(time.Millisecond)
	checkHops(t, "after the interval", reconcile(t, r).Probed, want)
	checkHops(t, "all probes", k.Probes, append(want, want...))
}
