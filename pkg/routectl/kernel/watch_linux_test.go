// SPDX-FileCopyrightText: 2026 The Linux Foundation
// SPDX-License-Identifier: Apache-2.0

package kernel

import (
	"runtime"
	"testing"
	"time"

	"github.com/vishvananda/netlink"
)

// TestCloseAfterAPartialSubscribe closes a subscription whose route
// subscription started and whose neighbor subscription failed, as subscribe
// does, and checks that no goroutine is left waiting on a channel that will
// never be closed. Unlike the tests in kernel_linux_test.go it needs no
// privilege.
func TestCloseAfterAPartialSubscribe(t *testing.T) {
	before := runtime.NumGoroutine()

	s := &subscription{
		done:   make(chan struct{}),
		routes: make(chan netlink.RouteUpdate, 1),
		errs:   make(chan error, 1),
	}
	s.routes <- netlink.RouteUpdate{}

	s.close()

	// The netlink package closes a started subscription's channel once done
	// is closed.
	close(s.routes)

	deadline := time.Now().Add(2 * time.Second)
	for runtime.NumGoroutine() > before {
		if time.Now().After(deadline) {
			t.Fatalf("%d goroutines left running after close, want %d", runtime.NumGoroutine(), before)
		}

		time.Sleep(10 * time.Millisecond)
	}
}
