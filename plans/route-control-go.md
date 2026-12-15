<!--
SPDX-FileCopyrightText: 2026 The Linux Foundation
SPDX-License-Identifier: Apache-2.0
-->
# Route control in Go (#1292, step 9)

## Objective

Replace `conf/route_control.py` with a route controller written in Go that
programs the same BESS pipeline from the same kernel state, without the
structural bugs of the current implementation. The new controller is a
rewrite that uses the Python as a guide to *what* to program, not a port of
*how* it does it.

The approach follows the review bgrewell posted on #1292
([comment](https://github.com/omec-project/upf/issues/1292#issuecomment-6774374545)).
That comment is the source of the bug inventory and of the six design
principles below. This plan turns those principles into decisions, records
the questions still open, and sets out the delivery sequence.

## Background and current state

### What route control does

The BESS pipeline forwards a packet out of an interface by looking up its
destination in that interface's route table and rewriting its destination
MAC to the next hop's. The kernel knows the routes and the next hops' MACs;
BESS does not. Route control copies one into the other.

`conf/ports.py` builds the fixed part of the pipeline for each interface:

- `<if>Routes`, an `IPLookup` module. Its `0.0.0.0/0` entry points to gate
  8191 (`MAX_GATES - 1`), which leads to the `<if>bad_route` sink.
- `<if>Merge`, which leads to `<if>SrcEther` (an `Update` that sets the source
  MAC) and the port's output.

`route_control.py` adds the per-next-hop part:

- one `Update` module per next hop, `<if>DstMAC<MAC>`, that sets the
  destination MAC;
- the links `<if>Routes:<gate> -> <if>DstMAC<MAC> -> <if>Merge`;
- one `IPLookup` entry per route, mapping the prefix to the next hop's gate.

A route on an attached network (no gateway) is carried as one host route per
neighbor on that network, up to 512 per network, because each gate stamps a
single MAC.

### How it runs

- It runs in the `routectl` container of the `bess-upf` chart
  (`omec-project/sdcore-helm-charts`), from the **bess** image, as
  `route_control.py -i <access ifname> <core ifname>`, connecting to `bessd` at
  `localhost:10514`.
- It uses `pyroute2` for netlink, `pybess` for BESS, and `scapy` to probe
  next hops. An `arping` sidecar keeps the gateways' kernel neighbor entries
  warm.
- `up4.bess` sends it `SIGHUP` on a pipeline reload (`conf/up4.bess:465-469`).

### Why rewrite rather than port

The review lists 13 bugs still open on main (at `5b6ab13`), most of
them reproduced. Nearly all of them come from the controller's structure:
state in five dictionaries behind one lock, fed by two threads; module names
computed in two places; a BESS client that connects once; retry loops that
sleep while the BESS workers are paused. A line-for-line port would carry
that structure, and the bugs, across. `conf/test_route_control.py` mocks the
naming function and tests Python mechanics, so it is not a usable spec
either.

## Design

### Overview

```text
kernel (netlink)        controller (pure Go)            BESS adapter
----------------        --------------------            ------------
route/neigh dump   -->  kernel mirror                   module naming
route/neigh events -->    |                             gate allocation
                          v                             PauseAll / batch / ResumeAll
                        desired state  --diff-->  ops --> gRPC to bessd
                          ^                  ^
                          |                  |
                        unresolved      applied ledger <-- verify (ListModules,
                        next hops -->   probe             GetModuleInfo)
```

One goroutine owns all controller state. Netlink events, verification
results and timers arrive on channels; the goroutine updates its kernel
mirror and runs a reconcile. There are no locks around controller state.

### 1. Desired state comes from the kernel

The controller keeps a mirror of the kernel's routes and neighbors for the
watched interfaces: a full dump at start, netlink events after, and a fresh
dump whenever the subscription reports an error or overflow. Every reconcile
computes the desired BESS state from the whole mirror, so a missed or
reordered event is corrected by the next reconcile instead of being lost.

The rules, written down once:

- **Interfaces:** `access.ifname` and `core.ifname` from `upf.jsonc`.
- **Routes:** IPv4, the main table (254) only, type unicast, output interface
  in the watched set. A route in any other table is ignored; this is what
  fixes "a default route in another table deletes the main default".
- **Routes with a gateway:** the prefix maps to the gateway on that
  interface.
- **Routes without a gateway** are attached networks if their prefix length
  is non-zero and their scope is not host. Each neighbor on that interface
  inside the network, with a usable MAC, gets a `/32` route to itself, up to
  512 per network.
- **The default route:** `0.0.0.0/0` via a gateway maps to that gateway. With
  no kernel default route, `0.0.0.0/0` maps back to the drop gate (8191); the
  controller never deletes it.
- **Neighbors** are keyed by (interface, address), so the same gateway
  address on both interfaces is two neighbors. A neighbor's MAC is usable in
  the kernel states REACHABLE, STALE, DELAY, PROBE and PERMANENT.
- **Unresolved next hops:** a route whose next hop has no usable MAC is not
  programmed. It is reported as unresolved and its next hop is probed (see
  section 5).

### 2. Applied state is a ledger, checked against BESS

`IPLookup` has `add`, `delete` and `clear`, and no way to list its entries
(`bess/core/modules/ip_lookup.cc`). So the controller keeps a ledger of what
it applied: for each (interface, prefix), the next hop MAC it points to.

A reconcile diffs desired state against the ledger and hands the datapath
one batch. The ledger is updated only for operations the datapath confirms,
so a refused operation stays in the diff and is retried by the next
reconcile. Nothing is "in neither cache".

What BESS *can* report is its module graph: `ListModules`, and
`GetModuleInfo`'s output gates for `<if>Routes`, which say which gate leads
to which `<if>DstMAC<MAC>`. The adapter checks the graph against the ledger
on a timer and after every reconnect. On a mismatch, it resyncs in full (see
section 4).

### 3. A narrow datapath interface

The controller knows interfaces, prefixes and MACs, never modules or gates:

```go
// A Route sends a prefix out of an interface to a next hop's MAC.
type Route struct {
	Iface  string
	Prefix netip.Prefix
	MAC    net.HardwareAddr
}

type Datapath interface {
	// Apply programs a batch: routes to set (add or move) and prefixes to
	// remove. It reports which operations took effect.
	Apply(ctx context.Context, set []Route, remove []RouteKey) (Result, error)
	// Resync replaces everything the datapath holds for ifaces with routes.
	Resync(ctx context.Context, routes []Route) error
	// Verify reports whether the datapath still matches what was applied.
	Verify(ctx context.Context) (bool, error)
}
```

Next hops are identified by (interface, MAC), not by gateway address. Two
gateways that share a MAC share an `Update` module, and a gateway whose MAC
changes is just a set of routes that move to a new MAC. The adapter counts
the routes using each next hop and destroys a next hop's module when the
count reaches zero.

The exact signatures are settled in PR 1. The point of the interface is that
module naming and gate wiring stay in the adapter, so the module-per-next-hop
scheme can change later without touching the controller, and the controller
can be tested against a fake.

### 4. The BESS adapter

- **Naming in one place.** `<if>Routes`, `<if>DstMAC<12 hex digits>` and
  `<if>Merge`, unchanged from today, built by one function each. A module is
  destroyed under the name it was created with.
- **Gate allocation with reuse.** The lowest free gate in `[0, 8190]`; 8191
  stays the drop gate. A gate is freed when its `Update` module is destroyed.
  At start, the allocator is rebuilt from `<if>Routes`' output gates, so the
  controller adopts the `DstMAC` modules a previous controller (Go or Python)
  left behind.
- **Order within a batch:**
  1. Graph additions: create each new `Update`, connect it to `<if>Merge`,
     connect `<if>Routes:<gate>` to it. BESS pauses the workers itself for
     these where it needs to (`bessctl.cc`), and a new module has no worker.
  2. One `PauseAll`, all `IPLookup` adds and deletes, one `ResumeAll`.
     `IPLookup`'s commands are thread-unsafe and BESS refuses them while a
     worker can reach the module, so this pause is required.
  3. Graph removals: destroy each `Update` no route points to any more.

  Routes always move to their new gate before the old module is destroyed,
  so no route points at a gate with nothing behind it.
- **Errors.** "Already exists" on create, and "already connected" on connect
  when `GetModuleInfo` shows the expected peer, are success (adoption). Any
  other error leaves that operation out of the result, and the next
  reconcile retries it. Retries and backoff happen outside the pause; the
  adapter never sleeps with the workers paused.
- **Resync.** One `PauseAll`; `clear` each `<if>Routes`; re-add the drop
  default and every route; one `ResumeAll`. Packets are not processed while
  paused, so traffic never sees the cleared table. Then destroy any
  `DstMAC` module no route uses.
- **Connection.** One gRPC client. A move of the channel out of READY and
  back is treated as a possible `bessd` restart: wait until `<if>Routes`
  exists again ("module not found" is normal while the pod's `postStart`
  script rebuilds the pipeline), then resync. The `SIGHUP` from `up4.bess`
  is not needed; the Go controller logs it and ignores it.

### 5. Neighbors through the kernel

To resolve a next hop, the controller sends one UDP datagram to it (to the
discard port) from an ordinary socket. The kernel has to resolve the address
to send it, so it creates the neighbor entry and solicits; the controller
learns the MAC from the neighbor event like any other. This needs no
capabilities, and works with af_packet and, over the slow path, with DPDK.
An unresolved next hop is re-probed on a timer.

A neighbor's MAC is an input to the desired state, so a changed MAC is one
more reconcile. Once this is deployed, the `arping` sidecar has nothing to
do; it leaves the chart only after an image with the probe is pinned.

### 6. One config, visible state

- The controller takes the agent's flags for both inputs: `-config` for
  `upf.jsonc`, from which it reads the interface names, and `-bess` for the
  `bessd` address (default `localhost:10514`).
- It serves its state over HTTP: desired, applied and unresolved routes, the
  last verification and its result, and recent errors. It exports
  Prometheus counters for reconciles, resyncs, and refused operations.

### Placement

A second binary, `cmd/routectl`, built into the **pfcp** image, run in its
own container. It does not run inside the agent: the agent clears every
session table in BESS at start (`pfcpiface/bess.go`, `clearState`), so a
route-control panic inside the agent would end every session, where a
`routectl` crash today loses nothing.

Code layout: `pkg/routectl` for the controller and the datapath interface,
`pkg/routectl/bess` for the adapter, `pkg/routectl/kernel` for the netlink
source, `cmd/routectl` for the binary. `pkg/fake_bess` gains the `IPLookup`,
`Update`, graph and pause operations the adapter needs.

### How the design answers the known bugs

| Bug on main (from the #1292 review) | Answered by |
|---|---|
| After a `bessd` restart, every BESS call fails until `routectl` restarts | Reconnect on channel state, then resync (4) |
| `Update` module destroyed under the wrong name, so it leaks | Naming in one function (4) |
| A gateway's changed MAC is never applied; `RTM_DELNEIGH` not handled | MAC is an input to desired state (1, 5) |
| The `scapy` probe doesn't create a kernel neighbor entry | Probe through the kernel (5) |
| A `routectl` restart retries an "already connected" error with workers paused | Adoption of the existing graph (4) |
| Every retry loop sleeps with the workers paused | Retries outside the pause (4) |
| Output gates are never reused | Gate allocation with reuse (4) |
| The same gateway on both interfaces lands on an empty gate | Neighbors keyed by (interface, address) (1) |
| A default route in another table deletes the main default | Main table only (1) |
| A refused `create_module` leaves routes on an empty gate | Graph before routes; ledger updated only on success (2, 4) |
| A refused route add is retried only on another route event | Every reconcile retries the diff (2) |
| Withdrawing an attached network destroys modules by the wrong name, in a varying order | Naming in one function; batches in a fixed order (4) |
| `errno` reaches the module only through a wildcard import | Python only |

## Open questions

1. **Multipath routes.** A route with several next hops has no single
   gateway. Program the first, skip the route, or report it as unsupported?
   The Python's behavior here is undefined.
2. **A neighbor that fails.** When a programmed next hop's entry goes to
   FAILED or is deleted, keep the last MAC until the route goes, or withdraw
   the route so its traffic falls to the default? Today the Python keeps it.
3. **Resync pause length.** A full resync re-adds every route under one
   pause. With a few thousand host routes on attached networks, is that pause
   short enough? To be measured in PR 2; if not, resync can re-add without
   `clear` and remove only what the graph check shows is stale.
4. **Reconcile pacing.** How long to collect netlink events before
   reconciling (a short debounce, on the order of 100 ms, is the starting
   point), and how often to verify (30 s is the starting point).
5. **The status port** for the HTTP state, and whether metrics share it.
6. **Rollback.** The Go controller adopts the Python's graph, but the Python
   does not adopt the Go controller's (that is one of its bugs). Rolling back
   from Go to Python therefore needs a `bessd` restart. Is that acceptable, or
   should the chart switch make it automatic?

IPv6 routes are out of scope, as they are today.

## Testing

- **Controller:** table-driven traces against a fake datapath: kernel state
  and events in, datapath operations out. Each controller-side bug in the
  table above is a case.
- **Adapter:** against `pkg/fake_bess`, extended with `IPLookup`, `Update`,
  the module graph and pause state. Cases include adoption, refused
  operations, reconnect and resync, and checking that nothing is applied to
  `IPLookup` while unpaused.
- **Kernel source:** a Linux-only test in a network namespace, with routes and
  neighbors added through netlink.
- **Parity:** the trace harness bgrewell offered (27 scenarios on a UPF
  host's kernel tables, twelve of them recording where main differs from the
  intent), run against both implementations.
- **Hardware:** before/after runs on an Aether OnRamp site with af_packet and
  the full pod (offered by bgrewell), and on the upf-testbed with DPDK.

## Delivery sequence

1. **This plan.** Agree the design and settle the open questions that block
   PR 1 (1 and 2).
2. **PR 1: the controller.** `pkg/routectl`: kernel mirror types, desired
   state, ledger, diff, the `Datapath` interface and a fake. No netlink, no
   BESS.
3. **PR 2: the BESS adapter.** `pkg/routectl/bess` and the `pkg/fake_bess`
   extensions.
4. **PR 3: the kernel source and the binary.** `pkg/routectl/kernel` (adds
   `github.com/vishvananda/netlink`), `cmd/routectl`, status endpoint and
   metrics, and the Dockerfile change that adds the binary to the pfcp
   image.
5. **Chart change** in `sdcore-helm-charts`: a value that runs the
   `routectl` container from the pfcp image with `/bin/routectl`, Python by
   default.
6. **Validation:** parity traces, then the OnRamp and testbed runs. Then make
   Go the chart default.
7. **Clean-up:** remove the `arping` sidecar once an image with the probe is
   pinned; then remove `route_control.py`, its tests, its Python
   dependencies, and the `SIGHUP` in `up4.bess`.

## Definition of done

- [ ] `routectl` programs the same BESS graph as `route_control.py` for every
      scenario in the parity traces, and the intended graph where the Python
      is known to be wrong.
- [ ] Each controller-side bug in the table above has a test that fails on
      the Python's behavior and passes on the Go controller's.
- [ ] A `bessd` restart, a `routectl` restart and a gateway MAC change each
      recover without manual action, on hardware.
- [ ] The chart runs the Go controller by default, and the `arping` sidecar
      is gone.
- [ ] `route_control.py` and its dependencies are removed.
