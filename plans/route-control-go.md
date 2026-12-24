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
That comment is the source of the bug inventory and of the design
principles that sections 1 to 6 below build on. This plan turns those
principles into decisions, records the questions still open, and sets out
the delivery sequence. It departs from the review in one place: the review
has the controller keep a ledger of applied routes and check it against the
BESS module graph, where this plan reads the routes back from BESS itself
(section 2).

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

The review on #1292 lists 13 bugs still open on main (at `5b6ab13`), most
of them reproduced. Nearly all of them come from the controller's structure:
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
`default_gate_`, and deleting it sets the default back to BESS's built-in
drop (gate 8192, which has no module behind it).
Since BESS is now part of this repository (#1224), the missing command
can be added here.

## Relation to #1292

#1292 covers route control in three places: item 8 of its "Current
architectural issues", section 10 ("Move `route_control.py` into Go"), and
phase 6 of its migration sequence, with route-control parity listed as a
risk. This plan follows those sections where they agree with what has been
learned since, and departs from them in four places, each on purpose.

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
| An event source feeding a manager (section 10) | A reconciler that reads the kernel and BESS afresh each time and applies the difference | Events only schedule a reconcile, so one that is reordered or arrives during a dump changes nothing, and a lost one is made good by the next reconcile; there is no state to keep in step |
| Route control inside the Go agent process (sections 10, 13 and 17) | A separate `routectl` binary in the pfcp image, in its own container | The agent clears every session table in BESS when it starts, so a route-control crash inside the agent would end every session; a separate container keeps today's isolation |
| Port the Python's unresolved-ARP handling | Resolve next hops through the kernel, with a UDP probe | The kernel then owns neighbor state; the `arping` sidecar is no longer needed |

The plan also adds two things #1292 does not cover, both `IPLookup`
commands. `dump`: keeping applied state apart from desired state only helps
if the applied state can be read, and `IPLookup` could not report its
routes. `apply`: a batch of route changes made in one call, with BESS
pausing and resuming the workers inside it, so no client ever holds the
workers paused (section 4).

The interface differs in form from section 10's `UpsertRoute`,
`DeleteRoute`, `UpsertNeighbor` and `DeleteNeighbor`, but not in intent: a
`Route` here carries its next hop's MAC, so a neighbor is not a separate
datapath object, and `Read` returns what the datapath holds.

Section 10 names the package `internal/routing`; this plan uses
`pkg/routectl`, next to the repository's existing `pkg/fake_bess`.

## Design

### Overview

Every reconcile does the same four steps, and carries nothing that its
result depends on from one reconcile to the next:

1. **Dump the kernel's** routes and neighbors on the watched interfaces.
2. **Read BESS:** the routes it forwards with, and the module graph behind
   them.
3. **Compute the difference** between what the kernel's tables call for and
   what BESS holds.
4. **Apply it,** in one batch.

```text
netlink events --> "something changed" --> reconcile (after a short delay)
safety timer   --> reconcile                  |
reconnect      --> reconcile                  v
                                 1. dump kernel routes and neighbors
                                 2. read BESS (dump, GetModuleInfo, ListModules)
                                 3. diff desired against applied
                                 4. apply: graph, one apply call, graph
                                 + probe next hops that routes use
```

Netlink events carry no state: each only says that something may have
changed, and schedules a reconcile after a short delay, so a burst of events
leads to one reconcile. A slow safety timer schedules one as well, and so
does a reconnect to `bessd`. One goroutine runs the reconciles, so
there are no locks.

Because both sides are read fresh every time, there is no copy of the
kernel's tables to keep in step with it, and no record of what was applied
to drift from BESS. An event that arrives out of order or during a dump
does not matter: the next reconcile reads the tables as they are. An event
that is lost only delays the change until the next reconcile, at worst the
safety timer's. Start-up is just "subscribe, then reconcile". The cost is a
few cheap reads per reconcile (see "Performance").

### 1. Desired state comes from the kernel

Each reconcile dumps the IPv4 main routing table, on every interface, since
a more specific route on another interface decides where the kernel sends an
address, and the neighbor table's entries on the watched interfaces, and
computes the desired BESS routes from them. The subscription to route and
neighbor events is opened before the first reconcile, so a change made
during that first dump schedules another reconcile. If the subscription
reports an error or overflow, it is reopened and a reconcile is scheduled.

The rules at a glance, one row per kind of destination on a watched
interface. "Usable" means the neighbor entry has a non-zero MAC and a state
in which the kernel uses it (below); "checked" means any state but
PERMANENT and NOARP, which the kernel never checks.

| Destination | BESS route | Reported | Probed |
|---|---|---|---|
| Route in another table, limited to one TOS value, IPv6, or not unicast | None; ignored | No | No |
| Prefix whose kernel route has a gateway | Prefix → lowest usable IPv4 gateway's MAC; drop if none is usable (an IPv6 gateway is never usable) | Unresolved if dropped; multipath if several gateways | Each IPv4 gateway, unless its entry is unchecked |
| Same prefix, several routes on one interface | Lowest metric wins; equal metrics form one multipath route | Multipath, if tied | As above |
| Default route | Always present on each interface: the gateway's MAC as above, or drop if there is no kernel default or it has no gateway | Unresolved if its gateway isn't usable | As above |
| Attached network (on-link, scope not host, not `/0`, first among tied routes) | None for the network itself, unless its route also has a gateway (then as a gateway route) | Multipath if several next hops | An attached `/32` with no neighbor entry |
| Usable neighbor on that network, which is the kernel's route for its address | `/32` → its MAC, within 512 routes per network | No | Unless unchecked |
| Unresolved neighbor there (resolving or FAILED, checked) | `/32` → drop, within the same 512, after usable ones; none if the network's route has a gateway, so its traffic takes the gateway | Unresolved, if dropped | Yes, up to 512 per network |
| Unusable neighbor in an unchecked state | None | No | No |
| Neighbor under a more specific route (any interface) | No `/32`; that route decides | No | No |
| Address the kernel has never resolved | None; takes the next route BESS holds, usually the default | No | No; learned from the host's ARP request |

The rules in detail:

- **Interfaces:** `access.ifname` and `core.ifname` from `upf.jsonc`.
- **Routes:** IPv4, the main table (254) only, type unicast, output
  interface in the watched set. A route in any other table is ignored; this
  is what fixes "a default route in another table deletes the main default".
  So is a route limited to one TOS value: the datapath matches the
  destination alone, so it follows the kernel's route for every other TOS
  value.
- **Routes with a gateway:** the prefix maps to the gateway on that
  interface. A gateway the datapath can't resolve, such as an IPv6 one,
  still counts as the kernel's choice: the route goes to the drop gate, and a
  higher-metric route is not programmed in its place.
- **Several routes for the same prefix on one interface,** with different
  metrics (a backup route, for example): the one with the lowest metric
  wins, as it does in the kernel. Routes with equal metrics, or one route
  with several next hops, form a multipath route. Proposed (open question
  1): of its next hops with a usable MAC, the one with the lowest gateway
  address is programmed, and the route is reported as multipath; with none
  usable, it goes to the drop gate like any unresolved route (below).
  Choosing by address, not by the order netlink lists the next hops in,
  gives the same choice from one reconcile to the next.
- **Routes without a gateway** are attached networks if their prefix length
  is non-zero and their scope is not host. A neighbor on that interface
  inside the network, with a usable MAC, gets a `/32` route to itself, up to
  512 per network, but only if the attached network is the route the kernel
  would choose for that address: the most specific main-table route that
  contains it, the lowest metric among those, and the first in the kernel's
  order among routes still tied. Otherwise a more specific gateway route
  covers the address (say `10.0.0.128/25 via 10.0.0.1` inside
  `10.0.0.0/24`), and a `/32` to the neighbor would send its traffic around
  that gateway. A host-scoped route chosen this way doesn't count as the
  attached network. The kernel adapter must list routes in the kernel's
  order for these ties to be decided right.
- **Unresolved neighbors on an attached network** each get a `/32` on the
  drop gate, under the same check: a neighbor the kernel lists without a
  usable MAC (resolving, or FAILED) and in a state it checks. Reachable and
  unresolved neighbors share the limit of 512 routes per network, reachable
  ones first, because each `/24` holding a `/32` takes one of the 512 groups
  a BESS route table has for prefixes longer than `/24`
  (`MAX_ROUTE_TBL8S`); unresolved neighbors past the limit are still
  probed, up to 512. The kernel drops traffic to such a host while it tries to resolve
  it, and the controller probes it (section 5), so a host that comes back
  gets its MAC on the next reconcile. This is the rule for unresolved next
  hops (below), applied to an attached network's neighbors. If the
  network's route on that interface also has a gateway, such as one route
  with a direct next hop and a gateway, an unresolved neighbor gets no `/32`
  and its traffic takes the gateway: the multipath rule (open question 1)
  picks a usable next hop over a failed one. The network
  itself gets no route, as in the Python: an address the kernel has never
  resolved takes the next route the datapath holds, usually the default via
  a router. The datapath forwards without the kernel, so a drop there would
  never make the kernel resolve the address; through the router, the host's
  reply (which needs the UPF's MAC) makes the kernel learn it, and its `/32`
  follows. A tied gateway route that comes after the attached network is
  still programmed for that fallback.
- **Hosts the kernel has not seen yet:** an attached `/32` names its one
  host, so the controller probes it even with no neighbor entry. A wider
  network's unseen hosts can't be listed. The kernel learns one when the
  host sends an ARP request for the UPF's address, which creates the entry,
  but sending traffic doesn't guarantee that request: a host that already
  has the UPF's MAC sends none, and a core host may reply through another
  router. A gNB on an attached access network that has not resolved the UPF
  sends one before its first uplink packet; a data network host sends one
  when it replies through the UPF and lacks its MAC. Otherwise an unseen
  host takes the fallback route above, or, on an interface with no default
  route (often access), stays unreachable until the kernel learns it some
  other way. Validation checks both cases from a cold neighbor table
  (Testing).
- **The default route:** desired state always holds `0.0.0.0/0` on every
  watched interface, and the controller sets it but never deletes it. Via a
  gateway with a usable MAC, it maps to that gateway. With no kernel default
  route, or one whose gateway is not resolved yet, it maps to the drop gate,
  as `ports.py` sets it up. In this plan "the drop gate" means gate 8191 of
  `<if>Routes`, which `ports.py` connects to the `<if>bad_route` sink; it is
  an ordinary gate that drops only because of that connection. Deleting
  `0.0.0.0/0` would not remove it: `IPLookup` would fall back to its
  built-in drop, 8192, and `dump` would still report the route, so every
  reconcile would find it again. `dump` reports a default on 8192 like any
  route on a gate with nothing behind it, as broken, so the next reconcile
  sets it to the drop gate or the gateway.
- **Neighbors** are keyed by (interface, address), so the same gateway address
  on both interfaces is two neighbors. A neighbor's MAC is usable when the
  entry has one and is in the kernel state REACHABLE, STALE, DELAY, PROBE,
  PERMANENT or NOARP. NOARP entries are set up so that the kernel never checks
  that the neighbor answers, and the Python uses their MAC today. A neighbor
  that is FAILED or gone has no usable MAC.
- **Unresolved next hops:** proposed (open question 2), a route whose next
  hop has no usable MAC maps to the drop gate, as the default route does
  (above), whether the next hop never resolved or has failed since. That is
  what the kernel does with the same tables: it keeps the route, keeps
  trying to resolve the next hop, and drops the route's traffic meanwhile,
  rather than sending it by a less specific route. The route is reported as
  unresolved and its next hop is probed (see section 5); once the next hop
  resolves, the next reconcile moves the route to it. STALE, DELAY and PROBE
  count as usable, so a neighbor's normal aging changes nothing; only an
  entry that has failed its probes moves its routes to the drop gate.

### 2. Applied state is read from BESS

A new `IPLookup` command, `dump`, returns the module's routes: each prefix,
prefix length and gate, with `0.0.0.0/0` reported from `default_gate_`. It
reads them by walking the `rte_rib` behind the FIB, so it reports what
DPDK holds, not a copy kept beside it. Workers never touch the RIB (they
read the lookup table built from it), so `dump` can be marked thread-safe
and needs no pause; PR 1 confirms this (open question 3). The response is a
new message in `module_msg.proto`, and the Go and Python bindings are
regenerated with it.

Together with the module graph, this gives the controller the routes BESS
actually forwards with: for each (interface, prefix), the next hop MAC (see
"Reading" in section 4). The controller reads it at the start of every
reconcile and keeps nothing between reconciles. So it adopts whatever a
previous controller (Go or Python) left, routes included; it sees a `bessd`
restart or a pipeline rebuild as the empty or partial table it is; and it
notices a change made behind its back, for example by hand with `bessctl`,
and any operation whose outcome was uncertain. A refused or uncertain
operation is simply still in the difference next time, and a change made
behind its back is undone. The controller does not share the route tables
with a concurrent writer: it is their only writer while it runs (see "One
writer" in section 4).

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
// A RouteKey names a route: an interface and a prefix.
type RouteKey struct {
	Iface  string
	Prefix netip.Prefix
}

// A Route sends a prefix out of an interface to a next hop's MAC, or, with
// a nil MAC, to the drop gate.
type Route struct {
	RouteKey
	MAC net.HardwareAddr
}

type Datapath interface {
	// Read returns the routes the datapath forwards with on ifaces, and the
	// prefixes whose path through the module graph is broken.
	Read(ctx context.Context, ifaces []string) (
		routes []Route, broken []RouteKey, err error)
	// Apply programs a batch: routes to set (add, move or repair) and
	// prefixes to remove. Its result is for logs and metrics only; the
	// next Read, not the result, is what the controller acts on.
	Apply(ctx context.Context, set []Route, remove []RouteKey) (Result, error)
}
```

Next hops are identified by (interface, MAC), not by gateway address. Two
gateways that share a MAC share an `Update` module, and a gateway whose MAC
changes is just a set of routes that move to a new MAC. A next hop's module
is destroyed once a read finds that no route points to it and no desired
route needs it (see "Order within a batch" in section 4), so the adapter
keeps no counts.

PR 2 settles the signatures in `pkg/routectl`, with a `Kernel` interface
beside this one for the kernel's tables and the probe. The point of the
interface is that module naming and gate wiring stay in the adapter, so the
module-per-next-hop scheme can change later without touching the
controller, and the controller can be tested against a fake.

### 4. The BESS adapter

- **Naming in one place.** `<if>Routes`, `<if>DstMAC<12 hex digits>` and
  `<if>Merge`, unchanged from today, built by one function each. A module is
  destroyed under the name it was created with.
- **Reading.** `Read` makes three calls per interface: `dump` on
  `<if>Routes`; `GetModuleInfo` on `<if>Routes`, whose output gates say
  which gate leads to which `DstMAC` module; and `GetModuleInfo` on
  `<if>Merge`, whose input gate lists every module connected to it. One
  `ListModules` call lists every `<if>DstMAC<MAC>` module, so a module
  connected to nothing, such as one whose creation succeeded and whose
  connections failed, is still found and can be removed. A route maps to a
  next hop's MAC only if the whole path is right: its gate leads to a
  `DstMAC` module, and that module leads to `<if>Merge`. A route on the drop
  gate maps to the drop gate only if the same `GetModuleInfo` on
  `<if>Routes` shows gate 8191 connected to `<if>bad_route`; if it leads
  anywhere else, every route on it is reported as broken. Any other route
  is reported as broken too, so the controller sets it again.
- **`DstMAC` modules are owned by the controller and never changed.** A
  module's MAC is fixed when it is created and is part of its name; the
  controller never runs `add` or `clear` on one, and a next hop with a new
  MAC gets a new module. The read therefore takes the MAC from the name.
  BESS offers no command that returns an `Update` module's current fields
  (`get_initial_arg` returns only what it was created with), so a change
  made to a `DstMAC` module by another writer would not be seen. That is
  outside what this design covers; if it ever needs covering, a small
  command on `Update` that returns its fields, like `dump` on `IPLookup`,
  would let the read check it.
- **Gate allocation with reuse.** The lowest free gate in `[0, 8190]`; 8191
  stays the drop gate. A gate is in use if anything refers to it: a route in
  the dump, or a connection from `<if>Routes`. So a gate a broken route
  still names is never given to another next hop, which would send that
  route's traffic to the new MAC before the route is repaired. The free
  gates are worked out from each read, not remembered, so the controller
  adopts the `DstMAC` modules a previous controller left behind.
- **Order within a batch:**
  1. Graph additions: create each new `Update`, connect it to `<if>Merge`,
     connect `<if>Routes:<gate>` to it, and reconnect any `DstMAC` module the
     read found cut off from `<if>Merge` or connected to something else,
     and reconnect gate 8191 to `<if>bad_route` if it leads elsewhere. A
     connection to the wrong module is disconnected first, since BESS
     refuses to connect an output gate that is already connected. BESS
     pauses the workers itself for these where it needs to (`bessctl.cc`),
     and a new module has no worker.
  2. One `IPLookup` `apply` call per interface, carrying the batch's route
     adds and deletes. A route is set only if its next hop's path is
     complete: every step 1 operation it depends on succeeded, or the read
     found the path already in place. Otherwise the route is left as it
     is, still working on its old path, and the next reconcile tries again.
     `apply` reports the result of each add and delete.
  3. Graph removals: destroy each `DstMAC` module that the read at the start
     of this reconcile found unused (no route in the dump points to it) and
     that no desired route needs. A module this batch has only just emptied
     is left for the next reconcile, which destroys it once its read
     confirms nothing points to it. So a route change that failed, or whose
     outcome is uncertain, never leads to a module still in use being
     destroyed.
- **One writer.** While it runs, the controller is the only writer of the
  `<if>Routes` entries and of the `DstMAC` modules. BESS takes its lock per
  call, so nothing makes a read and a later destroy atomic: if another client
  pointed a route at a module between the two, destroying the module would
  leave that route on an empty gate. The design does not try to coordinate
  with such a writer; it rules one out. The chart runs either the Python
  controller or the Go one, never both, and a change made by hand with
  `bessctl` is something the controller undoes, not a way of sharing the
  tables. The pipeline build, at pod start or on a reload with `bessctl`, is
  the one other writer, and it only ever starts from an empty pipeline: it
  creates `<if>Routes` with its drop entry and `<if>Merge`, and a reload first
  destroys every module, `DstMAC` modules included. The controller treats a
  rebuilt pipeline as it treats a `bessd` restart: a reconcile that overlaps
  the build may fail partway, and the next one, reading the new pipeline,
  programs it in full. A reload with no `bessd` restart does not drop the gRPC
  channel, so that next reconcile may be the safety timer's (open question 4).
- **The pause lives inside one BESS call.** `IPLookup`'s `add`, `delete` and
  `clear` are thread-unsafe, and BESS refuses them while a worker can reach
  the module, so route changes need the workers paused. The Python brackets
  them with `PauseAll` and `ResumeAll`, two separate calls: if the controller
  crashes or loses its connection between them, forwarding stays paused
  (`bess/core/bessctl.cc`), and nothing in the difference the next reconcile
  reads would resume it. A controller that resumes on start-up to recover
  cannot tell its own pause from one by another client, such as `bessctl`
  pausing the workers while it builds the pipeline, and resuming then would
  start a half-built pipeline. So the Go controller never calls `PauseAll` or
  `ResumeAll`. The new `apply` command pauses the workers that are running for
  the length of the call and resumes exactly those, using the `WorkerPauser`
  BESS already uses for its graph edits (`bess/core/worker.h`). A crash, a
  canceled context or a dropped connection cannot leave forwarding paused, and
  workers someone else paused stay paused. The pause also lasts only as long
  as the route changes themselves. Because it pauses the workers itself,
  `apply` is registered as safe to run while they run.
- **Errors.** "Already exists" on create, and "already connected" on connect
  when `GetModuleInfo` shows the expected peer, are success (adoption).
  "Already connected" to any other peer is not: the connection is wrong, and
  the next read reports the route as broken, so the next reconcile
  disconnects it and connects the right one. Any
  other error ends that operation and anything in the batch that depends on
  it; the rest of the batch carries on. A batch with errors schedules another
  reconcile, with backoff; the difference that reconcile reads is the retry.
  Nothing waits or sleeps with the workers paused.
- **No full resync.** Recovery after a restart or reconnect is an ordinary
  reconcile: only the differences are applied, in one `apply` call. The table
  is never cleared to be rebuilt.
- **Connection.** One gRPC client. A gRPC channel that loses its connection
  goes to IDLE and connects again only on the next call, so the client asks
  it to connect whenever it is IDLE, and idle mode is off; otherwise a
  channel that waits for a reconnect to send its next call never comes
  back. A move of the channel out of READY and back is treated as a
  possible `bessd` restart: wait until `<if>Routes` exists
  again ("module not found" is normal while the pod's `postStart` script
  rebuilds the pipeline), then reconcile. The `SIGHUP` that `up4.bess` sends
  after a reload finds the Python controller by its process name, so it will
  not reach the Go controller; a reload is picked up by the next reconcile
  (open question 4).
- **Version check.** At start, the adapter calls `dump`, and `apply` with
  an empty batch, once each. If `bessd` doesn't know either command, the
  controller exits with an error that says the bess image is older than the
  pfcp image (see "Versions" below).

### 5. Neighbors through the kernel

To resolve a next hop, the controller sends one UDP datagram to it (to the
discard port). The kernel has to resolve the address to send it, so it
creates the neighbor entry and solicits; the answer changes the neighbor
table, whose event schedules a reconcile, and that reconcile finds the MAC
in its dump. This works with af_packet and, over the
slow path, with DPDK.

- **Each probe names its interface.** A datagram sent to an address alone
  leaves by whichever interface the kernel's routing picks, so when the same
  gateway address is on both interfaces, every probe would leave by one of
  them and the other neighbor would never resolve. The probe sets the
  outgoing interface explicitly, per datagram, with `IP_PKTINFO` and the
  interface index (settled in PR 4). Unlike `SO_BINDTODEVICE`, it needs no
  capability in the container. The socket is also `SO_DONTROUTE`, so the
  probe goes to the gateway on that link instead of following the
  interface's routes: a gateway outside the interface's subnet, reachable
  through an `onlink` route, would otherwise be sent to the default gateway
  and never resolved.
- **One rule decides what to probe:** each reconcile ends by probing every
  next hop a route needs, resolved or not, unless its entry is PERMANENT or
  NOARP (the kernel does not check those) or it was probed within the last
  few seconds. The neighbors the kernel lists on an attached network without
  a usable MAC are probed too, up to 512 per network, so a host that failed
  is noticed when it comes back even if it sends the kernel nothing. The
  limit on how often only keeps bursts of reconciles from flooding probes.
  When it skips a next hop that has no usable MAC, the next reconcile is
  scheduled for when that probe is due: the next hop's routes are on the drop
  gate, and the kernel may have nothing more to report until it is probed.
  The safety timer's reconciles keep the probes regular when nothing else
  happens.
- **Why resolved next hops are probed too:** BESS forwards without the
  kernel, so its traffic never confirms a neighbor. Without a probe, an
  entry ages to STALE and stays there with whatever MAC it last had, even if
  the gateway's MAC has changed. A probe to a STALE entry makes the kernel
  check it again, so a changed MAC arrives as a neighbor event. This is the
  job the `arping` sidecar does today, by pinging both gateways
  periodically.

A neighbor's MAC is an input to the desired state, so a changed MAC is one
more reconcile. Once this is deployed, the `arping` sidecar has nothing to
do; it leaves the chart only after an image with the probe is pinned.

### 6. One config, visible state

- The controller takes the agent's flags for both inputs: `-config` for
  `upf.jsonc`, from which it reads the interface names and log level, and
  `-bess` for the `bessd` address (default `localhost:10514`).
- It serves the last reconcile over HTTP, on `/status`: desired, applied,
  unresolved and multipath routes, the difference it found and applied, and
  recent errors. It exports Prometheus counters and timings on `/metrics`,
  on the same port: reconciles by result, reconciles that found a
  difference, refused operations, probes that could not be sent, and the
  duration of each step, and gauges of unresolved and multipath routes.
  The port is set with `-http` (default `:8081`; the agent's is 8080, and
  the two containers share the pod's network).

### Performance

Reading both sides on every reconcile trades a little work for having no
state to keep correct. The design assumes what a UPF host has: a small main
routing table on the watched interfaces, and neighbors bounded by the 512
per attached network.

- **Per reconcile:** a filtered kernel dump of a few thousand entries at most,
  three local gRPC reads per interface, and one `ListModules`. Both are
  expected to take milliseconds. Reads need no pause, so forwarding is not
  touched; only an apply with a non-empty difference pauses the workers, as in
  any design.
- **How often:** the short delay folds a burst of events into one
  reconcile, so there are at most about ten a second, and almost none on a
  quiet host. From a kernel change to BESS takes about the delay plus one
  reconcile.
- **Pressure points:**
  - *Busy neighbor tables.* Every neighbor changes state over time
    (REACHABLE to STALE about every 30 s by default), so a host with
    hundreds of neighbors sees a steady stream of events. If that turns out
    to cost too much, the first step is to ignore events that cannot change
    the desired state, such as a state change with the same MAC. That is a
    filter on what schedules a reconcile, not state the reconcile depends
    on.
  - *A very large routing table,* such as a full Internet table in the main
    table. The kernel walks the whole table to filter it, so each dump would
    cost much more. This design does not target such a host.
- **Measured in validation:** the time of each step, on the upf-testbed,
  with the full 512 neighbors on an attached network, from the timings of
  each step PR 4 exports. On 2026-12-21, with 512 neighbors on a `/22`, each
  with its own MAC ([results](https://github.com/andybavier/upf-testbed/blob/main/docs/phase3.md#512-neighbors)): a reconcile with
  nothing to change took 32 ms for 517 routes (dump 6.5 ms, read 25 ms).
  Adding the 512 took one apply of 9.07 s, nearly all of it creating the 512
  next-hop modules, about 17 ms each; `route_control.py` took 23.5 s for the
  same, one neighbor at a time. See open question 4 for what that delay
  means after a `bessd` restart.

  The pause an apply needs delays forwarding by a few milliseconds per
  change. With the PTF linerate `baseline` test running and one route change
  a second ([results](https://github.com/andybavier/upf-testbed/blob/main/docs/phase3.md#route-changes-under-traffic)),
  p99.9 latency went from 60 µs to 4 ms when only a route changed, and to
  5 ms when each change also needed a new next-hop module, with no loss.
  `route_control.py`, which pauses the workers for each route and module
  operation, reached 8 ms and 9 ms, and lost 0.0097% of packets in the
  second case. Both fail `baseline` at that rate, which is far above what a
  UPF host sees in service.

### Placement

A second binary, `cmd/routectl`, built into the **pfcp** image, run in its
own container. It does not run inside the agent: the agent clears every
session table in BESS at start (`pfcpiface/bess.go`, `clearState`), so a
route-control panic inside the agent would end every session, where a
`routectl` crash today loses nothing.

Code layout: `pkg/routectl` for the controller and the datapath interface,
`pkg/routectl/bess` for the adapter, `pkg/routectl/kernel` for the kernel
side (dumps, the event subscription and probes), `cmd/routectl` for the
binary. `pkg/fake_bess` gains the `IPLookup` (including `dump` and
`apply`), `Update` and graph operations the adapter needs.

### Versions

The Go controller needs a `bessd` with `dump` and `apply`. The chart sets the
bess and pfcp image tags separately, so a newer pfcp image could meet an older
bess image. Both images are built and released together from this repository,
so the plan requires matching versions rather than carrying a fallback: the
adapter checks for both commands at start and fails with a clear error. The
alternative, a fallback to a controller-kept record, would keep the design
this plan replaces alive as a second code path.

### How the design answers the known bugs

| Bug on main (from the #1292 review) | Answered by |
|---|---|
| After a `bessd` restart, every BESS call fails until `routectl` restarts | Reconnect on channel state, then reconcile, which reads BESS afresh (2, 4) |
| `Update` module destroyed under the wrong name, so it leaks | Naming in one function (4) |
| A gateway's changed MAC is never applied; `RTM_DELNEIGH` not handled | MAC is an input to desired state (1, 5) |
| The `scapy` probe doesn't create a kernel neighbor entry | Probe through the kernel (5) |
| A `routectl` restart retries an "already connected" error with workers paused | BESS read on every reconcile, so the existing graph is adopted (2, 4) |
| Every retry loop sleeps with the workers paused | The pause lasts one BESS call, which never retries or sleeps (4) |
| Output gates are never reused | Gate allocation with reuse (4) |
| The same gateway on both interfaces lands on an empty gate | Neighbors keyed by (interface, address); each probe names its interface (1, 5) |
| A default route in another table deletes the main default | Main table only (1) |
| A refused `create_module` leaves routes on an empty gate | A route moves only once its next hop's path is complete; a route on an empty gate is read as broken and replaced (2, 4) |
| A refused route add is retried only on another route event | A batch with errors schedules another reconcile, which reads the difference afresh (2, 4) |
| Withdrawing an attached network destroys modules by the wrong name, in a varying order | Naming in one function; batches in a fixed order (4) |
| `errno` reaches the module only through a wildcard import | Python only |

## Alternatives considered

- **Incremental state: a mirror of the kernel kept current by events, and
  the last BESS read kept between reconciles.** Each reconcile would then
  need no reads. But the mirror has to be built without missing changes
  made during the start-up dump (subscribe first, buffer, replay) and
  re-dumped on a timer in case an event was lost, and the kept BESS state
  can drift for the reasons section 2 gives. An earlier draft of this plan
  had both. Rejected in favor of reading both sides on every reconcile; if
  measurements ever call for less work, a filter on events comes first (see
  "Performance").
- **`PauseAll` and `ResumeAll` from the controller, with recovery.** The
  controller would always send `ResumeAll` after a batch, from a context
  that a canceled batch cannot cancel, and on start-up or reconnect would
  resume workers it finds paused. That narrows the window but cannot close
  it: a crash between the two calls still leaves forwarding paused until
  the next start, and resuming at start-up cannot tell this controller's
  pause from `bessctl`'s while it builds the pipeline. Rejected in favor of
  `apply`, which keeps the pause inside one BESS call.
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
  dropping and counting traffic to an unresolved next hop (the behavior
  proposed for open question 2), and its network-namespace tests check a
  peer's packet capture through a MAC change and a removed gateway (a model
  for the kernel-side and hardware tests).

## Open questions

1. **Multipath routes.** A route with several next hops, or several routes
   for one prefix with equal metrics, has no single gateway. Proposed:
   program one next hop, the lowest gateway address among those with a
   usable MAC, and report the route as multipath (section 1). Skipping the
   prefix would drop the traffic the kernel delivers, or send it by a less
   specific route; for a multipath default route, that is an outage. Taking
   the first next hop in the order netlink lists them in could change from
   one dump to the next and move the route back and forth. Spreading traffic
   over the next hops would need a load-balancing module per route, and
   nothing asks for that so far. The Python's behavior here is undefined.
   bgrewell agreed on #1292.
2. **A neighbor that fails.** When a programmed next hop's entry goes to
   FAILED or is deleted, should its routes (a) keep the last MAC until the
   kernel route goes, (b) be removed from BESS, so their traffic takes the
   next less specific route, or (c) point to the drop gate, failing closed?
   Proposed: (c), as one rule for every route whose next hop has no usable
   MAC, whether it never resolved or has failed since (section 1). It is
   what the kernel does with the same tables, and what the router in
   `krsna1729/upf` does (see "Alternatives considered"). Option (b) sends a
   prefix's traffic by a less specific route, usually the default via
   another gateway, so traffic meant for one network (an enterprise network
   behind N6, say) can go somewhere else with no sign of it. Option (a),
   which the Python does today, forwards to a gateway the kernel has given
   up on, and it needs state: BESS records only a route's MAC, not its
   gateway, so a read cannot tell "this route's gateway failed" from "this
   route moved to a different gateway that is not resolved yet", and keeping
   the MAC in the second case would send the route's traffic to the old
   gateway. What would change the answer is evidence that sites rely on
   traffic falling through to a less specific route when a gateway fails;
   the parity traces and OnRamp runs (see "Testing") would show it.
   bgrewell agreed on #1292.
3. **The BESS commands.** Settled in PR 1. The bess image builds against
   DPDK 25.11 (Ubuntu 26.04's `libdpdk-dev`), whose `rte_fib_get_rib` and
   `rte_rib_get_nxt` are stable API, not marked experimental. Workers look
   packets up in the table built from the RIB and never touch the RIB
   itself, so `dump` is marked thread-safe and needs no pause. A module
   command can use `WorkerPauser`: `Qos` and `WildcardMatch` already pause
   the workers inside their own commands, so `apply` needs no hook in the
   server.
4. **Reconcile pacing.** How long to wait after an event before reconciling
   (on the order of 100 ms is the starting point), how often the safety
   timer reconciles (30 s), and how recently a next hop may have been probed
   before it is skipped (a few seconds). The safety timer also bounds how
   long routes are missing after a pipeline reload with no `bessd` restart;
   if that is too long, `up4.bess` could signal the controller at the end of
   a reload, as it signals the Python today, and the signal would only
   schedule a reconcile. PR 4 starts with 100 ms, 30 s and 3 s, and backs
   off from 100 ms to 5 s after a failed reconcile; validation confirms or
   tunes them.

   On the upf-testbed on 2026-12-21 ([results](https://github.com/andybavier/upf-testbed/blob/main/docs/phase3.md#2026-12-21-route-control-in-go-on-hardware)),
   these values worked, and three delays stood out:
   - **After a `bessd` restart, routes return up to 5 s after `up4`.** Until
     `up4` rebuilds the pipeline, each reconcile fails and the backoff grows
     to its 5 s cap; routes came back 1.2 s after `up4`, but could take up
     to 5 s. The `up4.bess` signal above would remove that wait.
   - **A route lost from BESS alone waits for the safety timer.** A route
     deleted by hand came back after 27.9 s.
   - **Every route in a batch waits for the batch's new next-hop modules.**
     Step 1 of an apply (section 4) creates and connects every new `DstMAC`
     module before step 2 sets any route, and each module costs about 17 ms
     of BESS calls. After a `bessd` restart with 512 attached hosts, each
     with its own MAC, the default and gNB routes waited about 9 s behind
     the hosts' modules. Proposed: apply a large batch in two rounds, first
     the routes through a gateway (with the modules they need) and the
     routes whose path is already in place, then the hosts on attached
     networks. The change is confined to the adapter's apply
     (`pkg/routectl/bess/apply.go`); #1496 implements it, and with it the
     default route came back 0.44 s after `up4` instead of 10.57 s.
5. **The status port** for the HTTP state, and whether metrics share it.
   PR 4 serves both on one port, `:8081` by default (section 6).
6. **Rollback.** The Go controller adopts the Python's state, but the Python
   does not adopt the Go controller's (that is one of its bugs). Rolling back
   from Go to Python therefore needs a `bessd` restart. Answered by the chart
   (omec-project/sdcore-helm-charts#252): its value switches what the one
   `routectl` container runs, and changing it changes the pod template, so
   the pod is replaced and `bessd` starts with no routes. No separate restart
   is needed.

IPv6 routes are out of scope, as they are today.

## Testing

- **`dump` and `apply`:** BESS module tests
  (`bess/bessctl/module_tests/iplookup.py`). For `dump`: add, replace,
  delete and clear routes, including the default, and check that `dump`
  reports exactly the table. For `apply`: a batch with a mix of adds,
  deletes and invalid entries reports each result; running workers are
  resumed when the call returns, including when an entry fails; and
  workers paused before the call are still paused after it.
- **Controller:** table-driven cases against a fake datapath: kernel tables
  and datapath contents in, datapath operations out. Because a reconcile
  keeps nothing between runs, each case is one reconcile, with no history
  to set up. Each controller-side bug in the table above is a case, and so
  are a datapath holding routes the controller never set, or lacking ones
  it did; a neighbor inside an attached network but under a more specific
  gateway route, which gets no `/32`; a default route whose gateway is
  unresolved, or a default found on BESS's built-in drop, both of which end
  on the drop gate after one reconcile and need nothing after that; a route
  whose next hop never resolved or has failed, which goes to the drop gate
  and back to the next hop once it resolves; and a multipath route, which
  gets its lowest usable gateway and moves to another when that one fails.
- **Adapter:** against `pkg/fake_bess`, extended with `IPLookup` (including
  `dump` and `apply`), `Update` and the module graph. Cases include
  adoption, refused and uncertain operations, a route on a gate with nothing
  behind it, a `DstMAC` module cut off from `<if>Merge` and reconnected, a
  `DstMAC` module connected to nothing and removed, a failed module
  creation leaving its routes on their old path, a module emptied by a
  batch surviving until the next read, gate 8191 rewired away from
  `<if>bad_route` and repaired, a broken route's gate never being
  given to another next hop, reconnect, and checking that the adapter
  changes routes only through `apply` and never calls `PauseAll` or
  `ResumeAll`.
- **Kernel side:** a Linux-only test in a network namespace, with routes and
  neighbors added through netlink. Like `ci/veth-transport.sh` in
  `krsna1729/upf`, it checks what reaches a peer through a MAC change and a
  removed gateway. It also checks that the same gateway address on both
  interfaces resolves on each, that a change made during a dump is picked
  up by the next reconcile, and that a MAC change behind an idle, STALE
  neighbor is picked up through the probe.
- **Parity:** the scenarios bgrewell contributed in `conf/traces` (#1501):
  events on a UPF host's kernel tables, and where each prefix's packets
  should then go. Both controllers run them: the Python in
  `conf/test_route_control_traces.py`, which also records where it differs
  from the intent, and the Go in `pkg/routectl/bess/traces_test.go`, which
  must match the intent everywhere.
- **Hardware:** before/after runs on an Aether OnRamp site with af_packet and
  the full pod (offered by bgrewell), and on the upf-testbed with DPDK. Each
  includes a cold neighbor table, for a host on an attached network on
  access and on core. First, flush the UPF's entry for the host and the
  host's entry for the UPF: check that the host's ARP request reaches the
  UPF, that the kernel learns the host, and that its `/32` follows. Then
  flush only the UPF's entry, so the host sends no request, and record
  what traffic to the host does and how long until its `/32` appears.

## Delivery sequence

1. **This plan.** Agreed in #1477. Open questions 1 and 2, which the
   controller depends on, have proposed answers that PR 2 builds on, and
   that bgrewell agreed with.
2. **PR 1: `IPLookup` `dump` and `apply`.** The two commands, their
   messages in `module_msg.proto`, regenerated Go and Python bindings, and
   their module tests. `dump` is useful on its own: `bessctl` can show a
   route table for the first time. Merged in #1479.
3. **PR 2: the controller.** `pkg/routectl`: the kernel and datapath
   types, desired state from the kernel's tables, the diff, the probe rule,
   the `Datapath` interface and a fake. No netlink, no BESS.
4. **PR 3: the BESS adapter.** `pkg/routectl/bess` and the `pkg/fake_bess`
   extensions.
5. **PR 4: the kernel side and the binary.** `pkg/routectl/kernel` (adds
   `github.com/vishvananda/netlink`), `cmd/routectl`, status endpoint and
   metrics, and the Dockerfile change that adds the binary to the pfcp
   image.
6. **Chart change** in `sdcore-helm-charts`: a value that runs the
   `routectl` container from the pfcp image with `/bin/routectl`. It
   replaces the container's command, so the two controllers never run
   together (see "One writer" in section 4). Merged in
   omec-project/sdcore-helm-charts#252, which made Go the default rather
   than waiting for step 7.
7. **Validation:** parity traces, then the OnRamp and testbed runs.
8. **Clean-up:** remove the `arping` sidecar once an image with the probe is
   pinned; then remove `route_control.py`, its tests, its Python
   dependencies, and the `SIGHUP` in `up4.bess`.

## Definition of done

- [x] `IPLookup` reports its routes with `dump` and changes them in batches
      with `apply` (#1479).
- [x] `routectl` forwards as `route_control.py` does in every scenario in
      the parity traces, and as intended where the Python is known to be
      wrong (`TestTraces` in `pkg/routectl/bess`).
- [ ] Each controller-side bug in the table above has a test that fails on
      the Python's behavior and passes on the Go controller's.
- [x] A `bessd` restart, a `routectl` restart, a gateway MAC change and a
      route removed from BESS by hand each recover without manual action, on
      hardware (upf-testbed, 2026-12-21).
- [ ] The chart runs the Go controller by default, and the `arping` sidecar
      is gone.
- [ ] `route_control.py` and its dependencies are removed.
