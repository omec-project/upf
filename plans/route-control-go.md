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

### What BESS can and cannot report

`IPLookup` accepts `add`, `delete` and `clear`, and has no command that lists
its routes (`bess/core/modules/ip_lookup.cc`). A route controller therefore
cannot read back what it programmed. The Python keeps its own record, in five
dictionaries, and any difference between that record and BESS goes unseen.

The routes are not lost inside BESS, though. The bess image builds against
the distribution's DPDK (`libdpdk-dev`), and on DPDK 19.11 and later
`IPLookup` stores its routes with DPDK's `rte_fib`, which keeps every route
in an `rte_rib` and builds its fast lookup table from it. `rte_rib` can be
walked (`rte_fib_get_rib`, `rte_rib_get_nxt`). The default route is the
one exception: `IPLookup` keeps `0.0.0.0/0` outside the FIB, as
`default_gate_`, and deleting it sets the default back to the drop gate.
Since BESS is now part of this repository (#1224), the missing command
can be added here.

## Relation to #1292

#1292 covers route control in three places: item 8 of its "Current
architectural issues", section 10 ("Move `route_control.py` into Go"), and
phase 6 of its migration sequence, with route-control parity listed as a
risk. This plan follows
those sections where they agree with what has been learned since, and
departs from them in four places, each on purpose.

**Where it follows #1292:**

- Route control moves from Python to Go, with a netlink source and a BESS
  adapter behind an interface, so route behavior can be tested without BESS
  (section 10).
- Parity is shown by replaying kernel event traces against both
  implementations, and the Python container is removed only once parity is
  established (phase 6, and the parity risk).
- Applied state is kept apart from desired state. #1292 proposes this for
  sessions (its section 8, "Introduce desired vs applied state"); routes are
  a smaller place to prove it.
- Configuration comes from the agent's own `upf.jsonc` rather than from
  chart arguments (section 18).

**Where it departs, and why:**

| #1292 | This plan | Why |
|---|---|---|
| Port the cache and retry behavior of `route_control.py` (phase 6) | Rewrite, using the Python as a guide to what to program | The review on #1292 found that most of the open bugs come from that behavior and the structure around it; a port would carry them across |
| An event source feeding a manager (section 10) | A reconciler that computes desired state from the whole kernel mirror | The order of events doesn't matter, and a periodic re-dump of the kernel bounds how long a lost event can leave BESS wrong |
| Route control inside the Go agent process (sections 10, 13 and 17) | A separate `routectl` binary in the pfcp image, in its own container | The agent clears every session table in BESS when it starts, so a route-control crash inside the agent would end every session; a separate container keeps today's isolation |
| Port the Python's unresolved-ARP handling | Resolve next hops through the kernel, with a UDP probe | The kernel then owns neighbor state; the `arping` sidecar is no longer needed |

The plan also adds one thing #1292 does not cover: an `IPLookup` `dump`
command. Keeping applied state apart from desired state only helps if the
applied state can be read, and `IPLookup` could not report its routes.

The interface differs in form from section 10's `UpsertRoute`,
`DeleteRoute`, `UpsertNeighbor` and `DeleteNeighbor`, but not in intent: a
`Route` here carries its next hop's MAC, so a neighbor is not a separate
datapath object, and `Read` returns what the datapath holds.

Section 10 names the package `internal/routing`; this plan uses
`pkg/routectl`, next to the repository's existing `pkg/fake_bess`.

## Design

### Overview

```text
kernel (netlink)        controller (pure Go)            BESS adapter
----------------        --------------------            ------------
route/neigh dump   -->  kernel mirror                   module naming
route/neigh events -->    |                             gate allocation
                          v                             PauseAll / batch / ResumeAll
                        desired state  --diff-->  ops --> gRPC to bessd
                          ^               ^
                          |               |
                        unresolved      applied state <-- IPLookup dump,
                        next hops -->   probe             GetModuleInfo
```

One goroutine owns all controller state. Netlink events, reads of the
datapath and timers arrive on channels; the goroutine updates its kernel
mirror and runs a reconcile. There are no locks around controller state.

### 1. Desired state comes from the kernel

The controller keeps a mirror of the kernel's routes and neighbors for the
watched interfaces:

- **At start,** it subscribes to route and neighbor events first, then dumps
  the tables, buffering the events that arrive during the dump and applying
  them after it. A change made while the dump runs is then in the mirror
  either way.
- **After that,** events keep the mirror current.
- **A fresh dump,** done the same way, replaces the mirror whenever the
  subscription reports an error or overflow, and on a timer. The timer
  bounds how long a lost or misapplied event can leave the mirror wrong.

Every reconcile computes the desired BESS state from the whole mirror rather
than from the event that triggered it, so the order in which events arrive
doesn't matter, and once the mirror is right again so is BESS.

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
  no kernel default route, `0.0.0.0/0` maps to the drop gate (8191), as
  `ports.py` sets it up.
- **Neighbors** are keyed by (interface, address), so the same gateway
  address on both interfaces is two neighbors. A neighbor's MAC is usable in
  the kernel states REACHABLE, STALE, DELAY, PROBE and PERMANENT.
- **Unresolved next hops:** a route whose next hop has no usable MAC is not
  programmed. It is reported as unresolved and its next hop is probed (see
  section 5).

### 2. Applied state is read from BESS

A new `IPLookup` command, `dump`, returns the module's routes: each prefix,
prefix length and gate, with `0.0.0.0/0` reported from `default_gate_`. It
reads them by walking the `rte_rib` behind the FIB, so it reports what
DPDK holds, not a copy kept beside it. Workers never touch the RIB (they
read the lookup table built from it), so `dump` can be marked thread-safe
and needs no pause; PR 1 confirms this. The response is a new message in
`module_msg.proto`, and the Go and Python bindings are regenerated with it.

Together with the module graph (`GetModuleInfo`'s output gates for
`<if>Routes`, which say which gate leads to which `<if>DstMAC<MAC>`), this
gives the controller the routes BESS actually forwards with: for each
(interface, prefix), the next hop MAC.

The controller reads the applied state:

- **at start,** so it adopts whatever a previous controller (Go or Python)
  left, routes included;
- **after every reconnect,** so a `bessd` restart or a pipeline rebuild is
  seen as the empty or partial table it is;
- **on a timer,** so any change made by another writer, or any operation
  whose outcome was uncertain, is found and corrected.

Between reads, the controller keeps the applied state it last read, updated
with the operations the adapter confirms, so an ordinary reconcile does not
need a read. Its correctness never depends on that record, because the next
read replaces it. A refused or uncertain operation stays in the diff and is
retried by the next reconcile.

This is why the dump is worth a change to BESS. A record kept by the
controller drifts from BESS whenever a call's outcome is unknown (a timeout
or a dropped connection after `bessd` applied it), whenever `bessd` or the
controller restarts without the other, and whenever something else writes
the table. The RIB is changed in the same call that changes the lookup
table, sees every writer, and is lost together with it, so there is nothing
to drift.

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
	// Read returns the routes the datapath forwards with, for ifaces.
	Read(ctx context.Context, ifaces []string) ([]Route, error)
	// Apply programs a batch: routes to set (add or move) and prefixes to
	// remove. It reports which operations took effect.
	Apply(ctx context.Context, set []Route, remove []RouteKey) (Result, error)
}
```

Next hops are identified by (interface, MAC), not by gateway address. Two
gateways that share a MAC share an `Update` module, and a gateway whose MAC
changes is just a set of routes that move to a new MAC. The adapter counts
the routes using each next hop and destroys a next hop's module when the
count reaches zero.

The exact signatures are settled in the controller PR. The point of the
interface is that module naming and gate wiring stay in the adapter, so the
module-per-next-hop scheme can change later without touching the
controller, and the controller can be tested against a fake.

### 4. The BESS adapter

- **Naming in one place.** `<if>Routes`, `<if>DstMAC<12 hex digits>` and
  `<if>Merge`, unchanged from today, built by one function each. A module is
  destroyed under the name it was created with.
- **Reading.** `Read` combines `dump` on `<if>Routes` with `GetModuleInfo`
  on `<if>Routes` and on each `DstMAC` module. A route maps to a next hop's
  MAC only if the whole path is right: its gate leads to a `DstMAC` module,
  and that module's output leads to `<if>Merge`. A route on the drop gate is
  the default drop. A route whose gate has nothing behind it, or whose
  `DstMAC` module is not connected to `<if>Merge`, is reported as broken,
  so the controller replaces it.
- **Gate allocation with reuse.** The lowest free gate in `[0, 8190]`; 8191
  stays the drop gate. A gate is in use if a `DstMAC` module is connected to
  it *or* any route in the dump points to it, so a gate a broken route still
  names is never given to another next hop: that would send the broken
  route's traffic to the new next hop's MAC before the route is repaired. A
  gate is freed when no route points to it and its `Update` module, if any,
  is destroyed. The allocator is rebuilt from the dump and `<if>Routes`'
  output gates on every read, so it adopts the `DstMAC` modules a previous
  controller left behind.
- **Order within a batch:**
  1. Graph additions: create each new `Update`, connect it to `<if>Merge`,
     connect `<if>Routes:<gate>` to it. BESS pauses the workers itself for
     these where it needs to (`bessctl.cc`), and a new module has no worker.
  2. One `PauseAll`, all `IPLookup` adds and deletes, one `ResumeAll`.
     `IPLookup`'s `add`, `delete` and `clear` are thread-unsafe and BESS
     refuses them while a worker can reach the module, so this pause is
     required.
  3. Graph removals: destroy each `Update` no route points to any more.

  Routes always move to their new gate before the old module is destroyed,
  so no route points at a gate with nothing behind it.
- **Errors.** "Already exists" on create, and "already connected" on connect
  when `GetModuleInfo` shows the expected peer, are success (adoption). Any
  other error leaves that operation out of the result, and the next
  reconcile retries it. Retries and backoff happen outside the pause; the
  adapter never sleeps with the workers paused.
- **No full resync.** Recovery after a restart or reconnect is an ordinary
  reconcile against what `Read` returns: only the differences are applied,
  under one pause. The table is never cleared to be rebuilt.
- **Connection.** One gRPC client. A move of the channel out of READY and
  back is treated as a possible `bessd` restart: wait until `<if>Routes`
  exists again ("module not found" is normal while the pod's `postStart`
  script rebuilds the pipeline), then read and reconcile. The `SIGHUP` from
  `up4.bess` is not needed; the Go controller logs it and ignores it.
- **Version check.** At start, the adapter calls `dump` once. If `bessd`
  doesn't know the command, the controller exits with an error that says
  the bess image is older than the pfcp image (see "Versions" below).

### 5. Neighbors through the kernel

To resolve a next hop, the controller sends one UDP datagram to it (to the
discard port). The kernel has to resolve the address to send it, so it
creates the neighbor entry and solicits; the controller learns the MAC from
the neighbor event like any other. This works with af_packet and, over the
slow path, with DPDK.

- **Each probe names its interface.** A datagram sent to an address alone
  leaves by whichever interface the kernel's routing picks, so when the same
  gateway address is on both interfaces, every probe would leave by one of
  them and the other neighbor would never resolve. The probe sets the
  outgoing interface explicitly (`IP_PKTINFO` with the interface index, or
  `SO_BINDTODEVICE`). PR 4 settles which, and what capability it needs in
  the container.
- **Unresolved next hops** are re-probed on a timer.
- **Resolved next hops that routes use are probed too,** on a timer about
  as long as the kernel's reachable time, unless their entry is PERMANENT.
  BESS forwards without the kernel, so its traffic never confirms a
  neighbor; without a probe, an entry ages to STALE and stays there with
  whatever MAC it last had, even if the gateway's MAC has changed. A probe
  to a STALE entry makes the kernel check it again, so a changed MAC arrives
  as a neighbor event soon after the entry goes STALE. This is the job the
  `arping` sidecar does today, by pinging both gateways periodically.

A neighbor's MAC is an input to the desired state, so a changed MAC is one
more reconcile. Once this is deployed, the `arping` sidecar has nothing to
do; it leaves the chart only after an image with the probe is pinned.

### 6. One config, visible state

- The controller takes the agent's flags for both inputs: `-config` for
  `upf.jsonc`, from which it reads the interface names, and `-bess` for the
  `bessd` address (default `localhost:10514`).
- It serves its state over HTTP: desired, applied and unresolved routes, the
  last read of the datapath and what it found, and recent errors. It exports
  Prometheus counters for reconciles, reads that found a difference, and
  refused operations.

### Placement

A second binary, `cmd/routectl`, built into the **pfcp** image, run in its
own container. It does not run inside the agent: the agent clears every
session table in BESS at start (`pfcpiface/bess.go`, `clearState`), so a
route-control panic inside the agent would end every session, where a
`routectl` crash today loses nothing.

Code layout: `pkg/routectl` for the controller and the datapath interface,
`pkg/routectl/bess` for the adapter, `pkg/routectl/kernel` for the netlink
source, `cmd/routectl` for the binary. `pkg/fake_bess` gains the `IPLookup`
(including `dump`), `Update`, graph and pause operations the adapter needs.

### Versions

The Go controller needs a `bessd` with `dump`. The chart sets the bess and
pfcp image tags separately, so a newer pfcp image could meet an older bess
image. Both images are built and released together from this repository, so
the plan requires matching versions rather than carrying a fallback: the
adapter checks for `dump` at start and fails with a clear error. The
alternative, a fallback to a controller-kept record, would keep the design
this plan replaces alive as a second code path.

### How the design answers the known bugs

| Bug on main (from the #1292 review) | Answered by |
|---|---|
| After a `bessd` restart, every BESS call fails until `routectl` restarts | Reconnect on channel state, then read and reconcile (2, 4) |
| `Update` module destroyed under the wrong name, so it leaks | Naming in one function (4) |
| A gateway's changed MAC is never applied; `RTM_DELNEIGH` not handled | MAC is an input to desired state (1, 5) |
| The `scapy` probe doesn't create a kernel neighbor entry | Probe through the kernel (5) |
| A `routectl` restart retries an "already connected" error with workers paused | Applied state read at start; adoption of the existing graph (2, 4) |
| Every retry loop sleeps with the workers paused | Retries outside the pause (4) |
| Output gates are never reused | Gate allocation with reuse (4) |
| The same gateway on both interfaces lands on an empty gate | Neighbors keyed by (interface, address) (1) |
| A default route in another table deletes the main default | Main table only (1) |
| A refused `create_module` leaves routes on an empty gate | Graph before routes; a route on an empty gate is read as broken and replaced (2, 4) |
| A refused route add is retried only on another route event | Every reconcile retries the diff (2) |
| Withdrawing an attached network destroys modules by the wrong name, in a varying order | Naming in one function; batches in a fixed order (4) |
| `errno` reaches the module only through a wildcard import | Python only |

## Alternatives considered

- **A record kept only by the controller** (the first draft of this plan).
  The controller would keep a ledger of what it applied and could check only
  the module graph against BESS, not the routes. A missing, stale or
  misdirected route would go unseen, so recovery had to be a full clear and
  re-add under one pause, whose length grows with the number of routes.
  Rejected because of the drift described in section 2.
- **A copy of the routes kept inside `IPLookup`**, updated by `add`,
  `delete` and `clear`. It has the same advantages as the RIB, since it
  changes in the same call and sees every writer, but it is still a copy.
  Walking the RIB reads DPDK's own record. The copy is the fallback if the
  RIB walk turns out not to be usable (open question 3).
- **No route controller: a BESS router module with static routes and its own
  neighbor resolution**, the approach in
  [`krsna1729/upf`](https://github.com/krsna1729/upf) and its BESS fork
  (linked from #1292). A new BESS `Router` module replaces `IPLookup` and the
  per-next-hop `Update` modules; routes are static deployment configuration,
  mostly a default route per interface domain; and the module resolves
  neighbors itself with ARP and IPv6 Neighbor Discovery, so neither the
  kernel's tables nor `arping` are involved
  ([docs/router.md](https://github.com/krsna1729/upf/blob/main/docs/router.md)).
  It removes route control rather than rewriting it. It is not this step
  because it depends on that fork's new module and its rebuilt control plane
  (pipeline resources that change in transactions and can be read back), which
  cannot be taken into this repository's BESS piece by piece, and because it
  changes where routes come from: today's deployments take them from the pod's
  kernel routing table. Neighbor resolution in the datapath remains a possible
  later step. This plan takes two things from it: its Router fails closed,
  dropping and counting traffic to an unresolved next hop (a data point for
  open question 2), and its network-namespace tests check a peer's packet
  capture through a MAC change and a removed gateway (a model for the
  kernel-source and hardware tests).

## Open questions

1. **Multipath routes.** A route with several next hops has no single
   gateway. Program the first, skip the route, or report it as unsupported?
   The Python's behavior here is undefined.
2. **A neighbor that fails.** When a programmed next hop's entry goes to
   FAILED or is deleted, keep the last MAC until the route goes, or withdraw
   the route so its traffic falls to the default? Today the Python keeps it;
   the router in `krsna1729/upf` fails closed (see "Alternatives considered").
3. **The RIB walk.** Is the `rte_rib` iteration API stable (not marked
   experimental) in the DPDK the bess image uses, and is walking it while
   workers forward safe without a pause? To be settled in the `dump` PR; if
   either answer is no, `IPLookup` keeps its own copy (see "Alternatives
   considered").
4. **Reconcile pacing.** How long to collect netlink events before
   reconciling (a short debounce, on the order of 100 ms, is the starting
   point), and how often to read the datapath (30 s is the starting point).
5. **The status port** for the HTTP state, and whether metrics share it.
6. **Rollback.** The Go controller adopts the Python's state, but the Python
   does not adopt the Go controller's (that is one of its bugs). Rolling back
   from Go to Python therefore needs a `bessd` restart. Is that acceptable, or
   should the chart switch make it automatic?

IPv6 routes are out of scope, as they are today.

## Testing

- **`dump`:** a BESS module test (`bess/bessctl/module_tests/iplookup.py`)
  that adds, replaces, deletes and clears routes, including the default, and
  checks that `dump` reports exactly the table.
- **Controller:** table-driven traces against a fake datapath: kernel state
  and events in, datapath operations out. Each controller-side bug in the
  table above is a case, and so is a datapath read that differs from what
  the controller last applied.
- **Adapter:** against `pkg/fake_bess`, extended with `IPLookup` (including
  `dump`), `Update`, the module graph and pause state. Cases include
  adoption, refused and uncertain operations, a route on a gate with nothing
  behind it, a `DstMAC` module not connected to `<if>Merge`, a broken
  route's gate never being given to another next hop, reconnect, and
  checking that nothing is applied to `IPLookup` while unpaused.
- **Kernel source:** a Linux-only test in a network namespace, with routes and
  neighbors added through netlink. Like `ci/veth-transport.sh` in
  `krsna1729/upf`, it checks what reaches a peer through a MAC change and a
  removed gateway. It also checks that the same gateway address on both
  interfaces resolves on each, that events during the start-up dump are not
  lost, and that a MAC change behind an idle, STALE neighbor is picked up by
  the refresh probe.
- **Parity:** the trace harness bgrewell offered (27 scenarios on a UPF
  host's kernel tables, twelve of them recording where main differs from the
  intent), run against both implementations.
- **Hardware:** before/after runs on an Aether OnRamp site with af_packet and
  the full pod (offered by bgrewell), and on the upf-testbed with DPDK.

## Delivery sequence

1. **This plan.** Agree the design and settle the open questions that block
   the controller (1 and 2).
2. **PR 1: `IPLookup` `dump`.** The command, its message in
   `module_msg.proto`, regenerated Go and Python bindings, and its module
   test. It is useful on its own: `bessctl` can show a route table for the
   first time.
3. **PR 2: the controller.** `pkg/routectl`: kernel mirror types, desired
   state, applied state, diff, the `Datapath` interface and a fake. No
   netlink, no BESS.
4. **PR 3: the BESS adapter.** `pkg/routectl/bess` and the `pkg/fake_bess`
   extensions.
5. **PR 4: the kernel source and the binary.** `pkg/routectl/kernel` (adds
   `github.com/vishvananda/netlink`), `cmd/routectl`, status endpoint and
   metrics, and the Dockerfile change that adds the binary to the pfcp
   image.
6. **Chart change** in `sdcore-helm-charts`: a value that runs the
   `routectl` container from the pfcp image with `/bin/routectl`, Python by
   default.
7. **Validation:** parity traces, then the OnRamp and testbed runs. Then make
   Go the chart default.
8. **Clean-up:** remove the `arping` sidecar once an image with the probe is
   pinned; then remove `route_control.py`, its tests, its Python
   dependencies, and the `SIGHUP` in `up4.bess`.

## Definition of done

- [ ] `IPLookup` reports its routes with `dump`.
- [ ] `routectl` programs the same BESS graph as `route_control.py` for every
      scenario in the parity traces, and the intended graph where the Python
      is known to be wrong.
- [ ] Each controller-side bug in the table above has a test that fails on
      the Python's behavior and passes on the Go controller's.
- [ ] A `bessd` restart, a `routectl` restart, a gateway MAC change and a
      route removed from BESS by hand each recover without manual action, on
      hardware.
- [ ] The chart runs the Go controller by default, and the `arping` sidecar
      is gone.
- [ ] `route_control.py` and its dependencies are removed.
