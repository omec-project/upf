// SPDX-FileCopyrightText: 2026 The Linux Foundation
// SPDX-License-Identifier: Apache-2.0

// Package kernel is the route controller's view of the Linux kernel's
// tables: it implements routectl.Kernel over netlink, and watches the
// kernel's route, neighbor and link events to tell the controller when to
// reconcile. It builds only on Linux.
//
// The kernel resolves the next hops itself. A probe is one UDP datagram to
// the discard port, sent out of a named interface, which makes the kernel
// create or check the neighbor entry; the answer arrives as a neighbor
// event. The design is in section 5 of plans/route-control-go.md.
package kernel
