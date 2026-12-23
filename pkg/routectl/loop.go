// SPDX-FileCopyrightText: 2026 The Linux Foundation
// SPDX-License-Identifier: Apache-2.0

package routectl

import (
	"cmp"
	"context"
	"time"
)

// Default pacing for a Loop (open question 4 of plans/route-control-go.md).
const (
	// DefaultDebounce is how long a Loop waits after a change before it
	// reconciles, so a burst of changes leads to one reconcile.
	DefaultDebounce = 100 * time.Millisecond
	// DefaultInterval is how long a Loop waits after a successful
	// reconcile before it reconciles with no change to prompt it: the
	// safety timer that makes up for a lost event.
	DefaultInterval = 30 * time.Second
	// DefaultMinBackoff and DefaultMaxBackoff bound the wait after a
	// reconcile that failed, which doubles with each failure in a row.
	DefaultMinBackoff = 100 * time.Millisecond
	DefaultMaxBackoff = 5 * time.Second
)

// A Loop runs a Reconciler: once at start, after each change it is told
// of, again after a failure, with backoff, when a skipped probe that a next
// hop needs to resolve is due, and on a safety timer.
type Loop struct {
	Reconciler *Reconciler
	// Pacing; zero means the default.
	Debounce   time.Duration
	Interval   time.Duration
	MinBackoff time.Duration
	MaxBackoff time.Duration
	// Done, if set, is called after each reconcile with its report and
	// error, from the goroutine that runs Run.
	Done func(*Report, error)
}

// Run reconciles until ctx is done. A value on changed says that the
// kernel or the datapath may have changed; changes that arrive before the
// next reconcile starts are folded into it. Neither a change nor a due probe
// brings a retry forward: after a failure, the next reconcile waits out the
// backoff, so a probe may be late by up to MaxBackoff.
func (l *Loop) Run(ctx context.Context, changed <-chan struct{}) {
	debounce := cmp.Or(l.Debounce, DefaultDebounce)
	interval := cmp.Or(l.Interval, DefaultInterval)
	minBackoff := cmp.Or(l.MinBackoff, DefaultMinBackoff)
	maxBackoff := cmp.Or(l.MaxBackoff, DefaultMaxBackoff)

	var (
		backoff  time.Duration
		notUntil time.Time // no reconcile before this, after a failure
	)

	next := time.Now()
	timer := time.NewTimer(0)

	defer timer.Stop()

	schedule := func(at time.Time) {
		next = at
		timer.Reset(time.Until(at))
	}

	for {
		select {
		case <-ctx.Done():
			return
		case <-changed:
			if at := maxTime(time.Now().Add(debounce), notUntil); at.Before(next) {
				schedule(at)
			}
		case <-timer.C:
			if time.Now().Before(next) {
				// A timer reset races with one that already fired.
				timer.Reset(time.Until(next))
				continue
			}

			report, err := l.Reconciler.Reconcile(ctx)
			if ctx.Err() != nil {
				return
			}

			if l.Done != nil {
				l.Done(report, err)
			}

			if err != nil || report.NeedsRetry() {
				backoff = min(max(2*backoff, minBackoff), maxBackoff)
				notUntil = time.Now().Add(backoff)
				schedule(notUntil)

				continue
			}

			backoff = 0
			notUntil = time.Time{}

			at := time.Now().Add(interval)
			if due := report.ProbeDue; !due.IsZero() && due.Before(at) {
				at = due
			}

			schedule(at)
		}
	}
}

func maxTime(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}

	return b
}
