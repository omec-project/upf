// SPDX-FileCopyrightText: 2026 The Linux Foundation
// SPDX-License-Identifier: Apache-2.0

package routectl

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// runLoop runs a Loop over a fake kernel and datapath, and returns a channel
// that receives the time of each reconcile.
func runLoop(t *testing.T, l *Loop, changed <-chan struct{}) <-chan time.Time {
	t.Helper()

	done := make(chan time.Time, 100)
	l.Done = func(*Report, error) { done <- time.Now() }

	ctx, cancel := context.WithCancel(t.Context())
	stopped := make(chan struct{})

	go func() {
		l.Run(ctx, changed)
		close(stopped)
	}()

	t.Cleanup(func() {
		cancel()
		<-stopped
	})

	return done
}

func newLoop(d *FakeDatapath) *Loop {
	return &Loop{
		Reconciler: &Reconciler{Kernel: upfKernel(), Datapath: d, Ifaces: ifaces},
		Debounce:   20 * time.Millisecond,
		Interval:   time.Hour,
		MinBackoff: 50 * time.Millisecond,
		MaxBackoff: 200 * time.Millisecond,
	}
}

// count returns how many reconciles arrive within d.
func count(done <-chan time.Time, d time.Duration) int {
	n := 0
	deadline := time.After(d)

	for {
		select {
		case <-done:
			n++
		case <-deadline:
			return n
		}
	}
}

func TestLoopReconcilesAtStartAndOncePerBurst(t *testing.T) {
	changed := make(chan struct{})
	done := runLoop(t, newLoop(NewFakeDatapath()), changed)

	if n := count(done, 100*time.Millisecond); n != 1 {
		t.Fatalf("%d reconciles at start; want 1", n)
	}

	for range 10 {
		changed <- struct{}{}
	}

	if n := count(done, 150*time.Millisecond); n != 1 {
		t.Errorf("%d reconciles after a burst of changes; want 1", n)
	}
}

func TestLoopReconcilesOnTheSafetyTimer(t *testing.T) {
	l := newLoop(NewFakeDatapath())
	l.Interval = 30 * time.Millisecond
	done := runLoop(t, l, nil)

	if n := count(done, 200*time.Millisecond); n < 4 {
		t.Errorf("%d reconciles in 200 ms with a 30 ms safety timer", n)
	}
}

// After a failure the loop backs off, doubling up to the maximum, and a
// change doesn't bring the retry forward.
func TestLoopBacksOffAfterAFailure(t *testing.T) {
	d := NewFakeDatapath()
	d.ReadErr = errors.New("bessd is restarting")
	changed := make(chan struct{})
	done := runLoop(t, newLoop(d), changed)

	var times []time.Time

	stop := time.After(700 * time.Millisecond)

loop:
	for {
		select {
		case at := <-done:
			times = append(times, at)
		case changed <- struct{}{}: // as fast as the loop takes them
		case <-stop:
			break loop
		}
	}

	// At start, then after about 50, 100, 200, 200 and 200 ms.
	if len(times) < 4 || len(times) > 7 {
		t.Fatalf("%d reconciles in 700 ms; want about 6", len(times))
	}

	for i := 2; i < len(times); i++ {
		if gap := times[i].Sub(times[i-1]); gap < 40*time.Millisecond {
			t.Errorf("reconcile %d came %v after the one before; changes brought a retry forward", i, gap)
		}
	}
}

// flakyDatapath fails its reads while fail is set.
type flakyDatapath struct {
	*FakeDatapath
	fail atomic.Bool
}

func (d *flakyDatapath) Read(ctx context.Context, ifaces []string) ([]Route, []RouteKey, error) {
	if d.fail.Load() {
		return nil, nil, errors.New("bessd is restarting")
	}

	return d.FakeDatapath.Read(ctx, ifaces)
}

func TestLoopRecoversAfterAFailure(t *testing.T) {
	d := &flakyDatapath{FakeDatapath: NewFakeDatapath()}
	d.fail.Store(true)

	l := newLoop(nil)
	l.Reconciler.Datapath = d
	errs := make(chan error, 100)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	l.Done = func(_ *Report, err error) { errs <- err }

	go l.Run(ctx, nil)

	if err := <-errs; err == nil {
		t.Fatal("the first reconcile succeeded")
	}

	d.fail.Store(false)

	deadline := time.After(time.Second)

	for {
		select {
		case err := <-errs:
			if err == nil {
				return
			}
		case <-deadline:
			t.Fatal("no reconcile succeeded once the datapath came back")
		}
	}
}

// A gateway whose neighbor entry is deleted just after a probe is probed
// again as soon as the probe interval allows, not on the safety timer: its
// routes are on the drop gate until it resolves.
func TestLoopProbesALostGatewayWhenDue(t *testing.T) {
	for _, after := range []time.Duration{time.Second, DefaultProbeInterval - time.Millisecond, 2 * DefaultProbeInterval} {
		t.Run(after.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				k := upfKernel()
				neighbors := k.Neighbors
				changed := make(chan struct{}, 1)

				l := &Loop{Reconciler: &Reconciler{Kernel: k, Datapath: NewFakeDatapath(), Ifaces: ifaces}}
				done := make(chan *Report, 100)
				l.Done = func(r *Report, _ error) { done <- r }

				go l.Run(t.Context(), changed)

				<-done // probes both gateways
				time.Sleep(after)
				synctest.Wait()

				// Both entries go, and the next probe brings them back.
				k.Neighbors = nil
				k.OnProbe = func(NextHop) {
					k.Neighbors = neighbors

					select {
					case changed <- struct{}{}:
					default:
					}
				}
				lost := time.Now()
				changed <- struct{}{}

				if r := <-done; len(r.Desired.Unresolved) == 0 {
					t.Fatal("the routes kept a gateway with no neighbor entry")
				}

				for r := range done {
					if len(r.Desired.Unresolved) == 0 {
						break
					}
				}

				if d, limit := time.Since(lost), DefaultProbeInterval+2*DefaultDebounce; d > limit {
					t.Errorf("the routes were back after %v; want at most %v", d, limit)
				}
			})
		})
	}
}

// Skipping the probe of a gateway that has a usable MAC is no reason to
// reconcile early.
func TestLoopWaitsForTheSafetyTimerWhenResolved(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		changed := make(chan struct{}, 1)
		l := &Loop{Reconciler: &Reconciler{Kernel: upfKernel(), Datapath: NewFakeDatapath(), Ifaces: ifaces}}
		done := make(chan *Report, 100)
		l.Done = func(r *Report, _ error) { done <- r }

		go l.Run(t.Context(), changed)

		<-done

		changed <- struct{}{}

		<-done

		last := time.Now()

		<-done

		if d := time.Since(last); d != DefaultInterval {
			t.Errorf("reconciled again after %v; want %v", d, DefaultInterval)
		}
	})
}

// The time a reconcile's Done callback takes does not put off a due probe.
func TestLoopKeepsTheProbeDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		k := upfKernel()
		k.Neighbors = nil

		var probes []time.Time

		k.OnProbe = func(h NextHop) {
			if h.Iface == core {
				probes = append(probes, time.Now())
			}
		}

		changed := make(chan struct{}, 1)
		l := &Loop{Reconciler: &Reconciler{Kernel: k, Datapath: NewFakeDatapath(), Ifaces: ifaces}}
		l.Done = func(*Report, error) { time.Sleep(time.Second) }

		go l.Run(t.Context(), changed)

		// Once the first reconcile has probed, prompt a second one, which
		// skips the probes.
		time.Sleep(time.Millisecond)

		changed <- struct{}{}

		time.Sleep(2 * DefaultProbeInterval)
		synctest.Wait()

		if len(probes) < 2 {
			t.Fatalf("%d probes, want at least 2", len(probes))
		}

		if gap := probes[1].Sub(probes[0]); gap != DefaultProbeInterval {
			t.Errorf("probed again after %v, want %v", gap, DefaultProbeInterval)
		}
	})
}
