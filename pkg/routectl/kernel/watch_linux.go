// SPDX-FileCopyrightText: 2026 The Linux Foundation
// SPDX-License-Identifier: Apache-2.0

package kernel

import (
	"context"
	"fmt"
	"time"

	"github.com/omec-project/upf-epc/logger"
	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
)

// resubscribeDelay is how long the watch waits before reopening a
// subscription that failed.
const resubscribeDelay = time.Second

// Watch subscribes to the kernel's route, neighbor and link events and
// returns a channel that is signaled when the tables may have changed. The
// events carry no state: a signal only says to reconcile, and signals that
// arrive before one is taken are folded into one.
//
// The subscription is open when Watch returns, and the channel is already
// signaled, so a reconcile started from it misses no change. A subscription
// that fails, for example when the kernel drops events because the socket's
// buffer is full, is reopened and the channel signaled again, since the
// lost events may have mattered. The watch ends when ctx is done.
func (k *Kernel) Watch(ctx context.Context) (<-chan struct{}, error) {
	changed := make(chan struct{}, 1)
	signal := func() {
		select {
		case changed <- struct{}{}:
		default:
		}
	}

	sub, err := subscribe()
	if err != nil {
		return nil, err
	}

	signal()

	go func() {
		for {
			if !sub.forward(ctx, signal) {
				return
			}

			for {
				select {
				case <-ctx.Done():
					return
				case <-time.After(resubscribeDelay):
				}

				if sub, err = subscribe(); err == nil {
					break
				}

				logger.RouteLog.Warnln("reopening the netlink subscription:", err)
			}

			signal()
		}
	}()

	return changed, nil
}

// subscription holds one set of netlink subscriptions. A channel is set
// only once its subscription has started: the netlink package closes the
// channel when a started subscription ends, and never closes one whose
// subscription failed to start.
type subscription struct {
	done   chan struct{}
	routes chan netlink.RouteUpdate
	neighs chan netlink.NeighUpdate
	links  chan netlink.LinkUpdate
	errs   chan error
}

func subscribe() (*subscription, error) {
	s := &subscription{
		done: make(chan struct{}),
		errs: make(chan error, 3),
	}

	onErr := func(err error) {
		select {
		case s.errs <- err:
		default:
		}
	}

	routes := make(chan netlink.RouteUpdate, 64)
	if err := netlink.RouteSubscribeWithOptions(routes, s.done, netlink.RouteSubscribeOptions{ErrorCallback: onErr}); err != nil {
		s.close()
		return nil, fmt.Errorf("subscribing to routes: %w", err)
	}

	s.routes = routes

	neighs := make(chan netlink.NeighUpdate, 64)
	if err := netlink.NeighSubscribeWithOptions(neighs, s.done, netlink.NeighSubscribeOptions{ErrorCallback: onErr}); err != nil {
		s.close()
		return nil, fmt.Errorf("subscribing to neighbors: %w", err)
	}

	s.neighs = neighs

	links := make(chan netlink.LinkUpdate, 64)
	if err := netlink.LinkSubscribeWithOptions(links, s.done, netlink.LinkSubscribeOptions{ErrorCallback: onErr}); err != nil {
		s.close()
		return nil, fmt.Errorf("subscribing to links: %w", err)
	}

	s.links = links

	return s, nil
}

// forward signals on every event that may change the desired routes until
// the subscription fails, when it returns true, or ctx is done, when it
// returns false.
func (s *subscription) forward(ctx context.Context, signal func()) bool {
	defer s.close()

	for {
		select {
		case <-ctx.Done():
			return false
		case u, ok := <-s.routes:
			if !ok {
				return true
			}

			if u.Table == unix.RT_TABLE_MAIN {
				signal()
			}
		case u, ok := <-s.neighs:
			if !ok {
				return true
			}

			if u.Family == netlink.FAMILY_V4 {
				signal()
			}
		case _, ok := <-s.links:
			if !ok {
				return true
			}

			// An interface that comes, goes or changes index changes
			// which routes and neighbors are on the watched interfaces.
			signal()
		case err := <-s.errs:
			logger.RouteLog.Warnln("netlink subscription failed:", err)
			return true
		}
	}
}

// close ends the subscription's readers and drains what they still send.
// It drains only the channels of subscriptions that started, since only
// those are ever closed.
func (s *subscription) close() {
	close(s.done)
	drain(s.routes)
	drain(s.neighs)
	drain(s.links)
}

// drain reads ch in the background until it is closed. A nil ch, whose
// subscription never started, is left alone.
func drain[T any](ch chan T) {
	if ch == nil {
		return
	}

	go func() {
		for range ch { //nolint:revive // draining
		}
	}()
}
