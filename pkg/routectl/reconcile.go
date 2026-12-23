// SPDX-FileCopyrightText: 2026 The Linux Foundation
// SPDX-License-Identifier: Apache-2.0

package routectl

import (
	"context"
	"fmt"
	"slices"
	"time"
)

// DefaultProbeInterval is how recently a next hop may have been probed
// before a reconcile skips it.
const DefaultProbeInterval = 3 * time.Second

// A Reconciler makes a datapath's routes follow the kernel's tables, one
// Reconcile at a time. It is not safe for concurrent use: one goroutine runs
// the reconciles.
type Reconciler struct {
	Kernel   Kernel
	Datapath Datapath
	// Ifaces are the watched interfaces.
	Ifaces []string
	// ProbeInterval limits how often a next hop is probed, so that a burst
	// of reconciles does not flood probes. Zero means DefaultProbeInterval.
	ProbeInterval time.Duration
	// Now returns the current time. Nil means time.Now.
	Now func() time.Time

	// probed is when each next hop was last probed. It only paces probes:
	// a report's Probed, ProbeErrors and ProbeIn depend on it, but the
	// routes a reconcile sets and removes never do.
	probed map[NextHop]time.Time
}

// A Report is what one reconcile found and did.
type Report struct {
	Desired Desired
	Applied []Route
	Broken  []RouteKey
	Set     []Route
	Remove  []RouteKey
	Result  Result
	// Probed lists the next hops probed, and ProbeErrors the probes that
	// could not be sent.
	Probed      []NextHop
	ProbeErrors []error
	// ProbeIn is how long until a next hop with no usable MAC, skipped
	// because it was probed too recently, may be probed again: the shortest
	// such wait, or zero if none was skipped. The caller should reconcile
	// then, since nothing else may prompt the probe that resolves it.
	ProbeIn time.Duration
	// Durations is how long each step took, for metrics.
	Durations Durations
}

// Durations is how long each step of a reconcile took. A step that didn't
// run took zero.
type Durations struct {
	Dump  time.Duration
	Read  time.Duration
	Apply time.Duration
	Probe time.Duration
}

// Changed reports whether the reconcile found a difference to apply.
func (r *Report) Changed() bool {
	return len(r.Set) > 0 || len(r.Remove) > 0
}

// Reconcile reads the kernel and the datapath, applies the difference, and
// probes the next hops that routes need. It returns an error if a read or the
// batch as a whole failed; routes that failed on their own are in the
// report's Result. Either way, the caller should schedule another reconcile,
// whose reads are the retry.
func (r *Reconciler) Reconcile(ctx context.Context) (*Report, error) {
	report := &Report{}

	start := time.Now()
	routes, neighbors, err := r.Kernel.Dump(ctx, r.Ifaces)
	report.Durations.Dump = time.Since(start)

	if err != nil {
		return report, fmt.Errorf("dumping the kernel's tables: %w", err)
	}

	report.Desired = Desire(r.Ifaces, routes, neighbors)

	// The probes don't depend on the datapath, so they go out even if
	// reading or changing it fails.
	defer func() {
		probeStart := time.Now()
		r.probe(ctx, report)
		report.Durations.Probe = time.Since(probeStart)
	}()

	start = time.Now()
	report.Applied, report.Broken, err = r.Datapath.Read(ctx, r.Ifaces)
	report.Durations.Read = time.Since(start)

	if err != nil {
		return report, fmt.Errorf("reading the datapath: %w", err)
	}

	report.Set, report.Remove = Diff(report.Desired.Routes, report.Applied, report.Broken)

	// Apply is called even with no routes to change, so the datapath can
	// finish what its Read found, such as removing modules nothing uses.
	start = time.Now()
	report.Result, err = r.Datapath.Apply(ctx, report.Set, report.Remove)
	report.Durations.Apply = time.Since(start)

	if err != nil {
		return report, fmt.Errorf("applying %d routes and removing %d: %w", len(report.Set), len(report.Remove), err)
	}

	return report, nil
}

// NeedsRetry reports whether some of the difference may not have been
// applied, so the caller should reconcile again soon.
func (r *Report) NeedsRetry() bool {
	return len(r.Result.Failed) > 0 || len(r.Result.Errors) > 0
}

// probe probes every next hop the desired routes need that was not probed in
// the last ProbeInterval.
func (r *Reconciler) probe(ctx context.Context, report *Report) {
	now := time.Now
	if r.Now != nil {
		now = r.Now
	}

	interval := r.ProbeInterval
	if interval == 0 {
		interval = DefaultProbeInterval
	}

	if r.probed == nil {
		r.probed = map[NextHop]time.Time{}
	}

	for hop, last := range r.probed {
		if now().Sub(last) >= interval {
			delete(r.probed, hop)
		}
	}

	for _, hop := range report.Desired.Probe {
		// A probe that can't be sent now must not count as recent, or a
		// retry with a fresh context would skip it.
		if ctx.Err() != nil {
			return
		}

		t := now()
		if last, ok := r.probed[hop]; ok && t.Sub(last) < interval {
			wait := interval - t.Sub(last)
			if slices.Contains(report.Desired.NoMAC, hop) && (report.ProbeIn == 0 || wait < report.ProbeIn) {
				report.ProbeIn = wait
			}

			continue
		}

		r.probed[hop] = t
		report.Probed = append(report.Probed, hop)

		if err := r.Kernel.Probe(ctx, hop); err != nil {
			report.ProbeErrors = append(report.ProbeErrors, fmt.Errorf("probing %s: %w", hop, err))
		}
	}
}
