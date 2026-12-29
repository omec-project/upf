<!--
SPDX-FileCopyrightText: 2026 The Linux Foundation
SPDX-License-Identifier: Apache-2.0
-->
# Programming sessions by desired state (#1292, phases 2 and 3)

## Objective

Replace `SendMsgToUPF`, which sends the datapath a list of rules to add,
modify or delete, with one call that says what a session's traffic should get:

```go
result := datapath.Apply(ctx, session)
```

The datapath works out which table entries to write and which to remove, and
remembers what it wrote. Establishing a session, modifying it, undoing a
refused modification and deleting it all become this one call.

This covers phases 2 and 3 of #1292: a session model that depends on neither
PFCP nor BESS, and a datapath interface that takes it. It also lays the ground
for phase 5, desired and applied state.

The code this plan describes is main at `0e2c4a84`.

## Background and current state

### How a session reaches BESS

The PFCP handlers parse rules into `pdr`, `far` and `qer` values and pass lists
of them to the datapath (`pfcpiface/datapath.go`). BESS keeps them in four
tables:

| Table | Module | Key | Written for |
|---|---|---|---|
| `pdrLookup` | `WildcardMatch` | the packet fields a PDR matches, and their masks | each PDR, once per port range it expands to |
| `farLookup` | `ExactMatch` | session, FAR ID | each FAR |
| `appQERLookup` | `Qos` | direction, session, QER ID | each application QER, in both directions |
| `sessionQERLookup` | `Qos` | direction, session | the session QER, in both directions |

The entry of a PDR holds one QER ID, the first in its list. A packet is looked up in
`pdrLookup`, then in `appQERLookup` by that ID, then in `sessionQERLookup`, then
in `farLookup`. A miss in `sessionQERLookup` passes the packet on; a miss in
any of the others drops it.

### The problem: a list of commands does not say what is left behind

A rule's key can change while its ID stays the same: the key of a PDR is what it
matches, and the table of a QER depends on whether it is the session QER. Writing the
new version does not remove the old entry. Nor does a write that was refused, or
never answered, say which of its entries BESS holds.

So every caller has to work out what earlier commands may have left behind. Most
of `handleSessionModificationRequest` does this, and nine fixes merged since
September each closed one more case: #1290, #1294, #1299, #1300, #1303, #1305,
#1311, #1315 and #1322. The machinery they left is spread over the session code:

- the rollback, which removes what the message created or moved, then rewrites
  everything the session had, in that order;
- `heldVersions`, `remarked`, `withPDRs` and `withQERs`, which choose what a
  modification writes;
- `occupiesSameEntryAs`, `holdsPDREntry` and `holdsQEREntry`, which repeat outside
  `bess.go` how it builds its keys;
- `PFCPSession.unconfirmed`, `rulesToRemove` and `quotaGateUnconfirmed`, which
  record what BESS may hold.

Two cases are still open. Both were reproduced on `0e2c4a84` by driving the PFCP
handlers and the real `bess` type against an in-memory copy of the tables:

| Case | What is left in BESS after the session is deleted |
|---|---|
| An Update PDR changes what the PDR matches, such as its UE address or filter | The old `pdrLookup` entry of the PDR. Until then it also goes on matching the old traffic |
| A modification makes another QER the session QER | The old `appQERLookup` entries of the new session QER, one per direction |

Nothing removes these until the agent restarts and clears the tables. An old PDR
entry can match again if its UE address is given to another session. It then
points to a FAR that is gone, so the packets it wins are dropped.

### What BESS can and cannot report

Route control reads its routes back from BESS and keeps no state of its own
(`plans/route-control-go.md`). Sessions cannot work that way today:

- `Qos` has no command that lists its entries.
- `WildcardMatch` and `ExactMatch` do (`get_runtime_config`), but only the whole
  table, for every session, which is too much to read for each PFCP message.

The agent therefore has to remember what it wrote. It is the only writer of these
tables and clears them when it starts (`clearState`), so its record and the tables
can start out in step. Today a clear that fails is only logged. With a record that is
not enough, because entries that survive the clear would never be removed. So the
agent must retry until BESS has answered the clear of every table, and accept no
sessions before that.

## Relation to #1292

**Where it follows #1292:**

- PFCP rules are compiled to a session model, and that model to BESS commands
  (its sections 1 and 6).
- `SendMsgToUPF` and `upfMsgType` go (section 2).
- A result separates applied, refused and unknown (section 7).
- What was applied is kept apart from what is wanted (section 8).

**Where it departs, and why:**

| #1292 | This plan | Why |
|---|---|---|
| `ApplySession` and `DeleteSession` | `Apply` only; an empty session is a deletion | Removing every entry is the same work as removing some, with the same outcomes |
| Desired and applied programs, and generations, in the session | The applied record is inside the BESS adapter | Only the adapter knows what an entry is; callers have no use for the record |
| One `ApplyStatus` | Two facts: refused, and unsettled | A batch can be both, and the handlers act on each |
| Packages under `internal/`, moved first (phase 1) | `pkg/datapath`, with `bess.go` moved last | Matches `pkg/routectl`; moving a file that others are changing is cheapest once the interface is small |

A `SessionService` between the PFCP handlers and the datapath (section 4), a
reconcile loop (phase 5) and pipeline construction (phase 7) are not in this
plan.

## Design

### 1. The session model

`pkg/datapath` holds plain values, with no PFCP or BESS types:

```go
// A Session is what the datapath should do with one PFCP session's traffic.
type Session struct {
    ID   SessionID // the UP F-SEID
    PDRs []PDR
    FARs []FAR
    QERs []QER
}
```

- `PDR` has its ID, precedence, match, whether to remove the outer header, its FAR,
  its QERs in the order the control plane gave them, and `Blocked`.
- `FAR` has its ID, action (forward, drop or buffer), destination side, outer
  header if any, and `Duplicate`.
- `QER` has its ID, QoS flow ID, gate for each direction, and rates.

`Blocked` stops the traffic of one PDR whatever its QERs say. It replaces the quota
gate, which closes a QER and so also stops every other PDR that uses it. The usage code
knows which PDRs a used-up quota stops. For those, the adapter writes a reserved QER ID,
`0xFFFFFFFF`, in the `pdrLookup` entry. The `appQERLookup` entry of that ID, one per
direction, sends the packet to gate 7, where a used-up quota sends it today. So both
pipelines drop it, and `appQERQuotaDrop` still counts it. If the entry is missing, the
lookup misses, and the packet is dropped all the same. Other PDRs keep their own QERs,
so they are not affected. TS 29.244 (clause 8.2.75) sets IDs with the top bit aside for
rules predefined in the UPF, and this UPF has none, so a control plane does not assign
them. The adapter refuses a QER with a reserved ID.

Until PR 5, `QER` also has `Session`, which says that `MarkSessionQer` chose it as the
session QER, as `qosLevel` does today. The adapter uses the flag as given. PR 5 moves
the choice into the adapter and removes the flag.

The model has no counter ID. A `pdrLookup` value has a field for one, `ctr_id`, but the
PFCP handlers never set it and no module in `up4.bess` reads it: `FlowMeasure` counts
usage by `fseid` and `pdr_id`. The adapter writes 0 there, as happens today.

Details that only PFCP needs stay in `pfcpiface`: which fields an Update carried,
CHOOSE IDs, network instances, URRs, and whether duplication was asked for by the
control plane or by interception tasking. So does the end marker, which is a
packet to send, not state.

### 2. One call

```go
type Programmer interface {
    // Apply makes the datapath hold the entries s calls for and no others of its
    // own, unless the Result says otherwise. A session with no rules is removed.
    // Entries already in place are not written again.
    // Calls run one at a time. Apply keeps no part of s.
    Apply(ctx context.Context, s Session) Result
}

// A Result says how an Apply went. Both can be true.
type Result struct {
    Refused   bool // a rule cannot be compiled, or BESS declined a command
    Unsettled bool // an entry of s is not known to be as wanted
}
```

`Refused` is about this call's commands. `Unsettled` is about the session's entries: a
command for one of them got no answer, in this call or shortly before, so BESS may hold
something else (section 3). After either, calling `Apply` again retries what is not
known to be in place.

All the callers below, and the interception code, go through one function in
`pfcpiface`, `applySession`, which does what each would otherwise have to remember. It
is called under the lock of the session (`lockSession`), copies the rules of the
`PFCPSession` to a new `Session`, including the QER list of each PDR, sets `Duplicate`
(section 4), and calls `Apply`. `Apply` keeps no part of the `Session`, only the entries
it compiles from it.

Handlers use it like this:

| Handler | Calls | On refusal |
|---|---|---|
| Establishment | `Apply(new)` | `Apply` of the empty session, and refuse the request. Keep the session if its entries are not known to be gone; today it is kept if unfinished |
| Modification | `Apply(new)` | `Apply(old)`, and refuse the request |
| Deletion | `Apply` of the empty session | Keep the session, and refuse the request |
| Association release | `Apply` of the empty session | Report it, drop the session, and hold its UE address |
| Quota poll | `Apply(session)` | Try again at the next poll, as today |

An `Apply` that removes a session or undoes a change is tried a second time at once if
it is refused or unsettled. Only the second result counts. This is the same for all four
handlers.

An `Apply` takes up to two rounds of commands, writes and then deletions, and a round
takes up to a second if BESS is slow to answer. A refused modification can take five
rounds: one for the refused writes, and two for each try at putting the old rules back.
It takes six if a deletion is what was refused. Today it takes three or four. The
omec-project SMF waits nine seconds for an answer.

The rules for answering PFCP do not change. A refusal is answered as a rejection. A
result that is only unsettled is answered as accepted, except for a deletion, which is
refused. TS 29.244 accepts a deletion only if it succeeded (clause 6.3.4.3), and does
not say that the control plane retries a refused one, which is why the handler tries
again itself. The session is dropped, and its UE address goes back to the pool, only
when the result is neither refused nor unsettled.

Association release differs in one way: the control plane is gone, so it drops the
session in any case, as today. The rule for the address still holds. If the second
attempt is refused or unsettled, the address is held until the agent restarts and clears
the tables, because an entry that is left could match a new session with the same
address. A rule that may still be duplicating is reported to the administration
function.

Today a refusal gives the address back, because the only rules BESS refuses to delete
are malformed ones that it never took. The plan does not rely on that. The main such
case goes away anyway: a rule that cannot be compiled is refused before anything is
sent, so it leaves nothing to delete.

### 3. Entries, the diff and the record

Inside the BESS adapter:

1. **Compile** the session to entries: a map from table and key to value. The value is
   everything in the command that adds the entry, apart from the key: the stored
   fields, the output gate, the priority, and the rates and burst sizes of a meter. So
   a change to any of these is seen as a change to the entry. Compiling is a pure
   function, and the only place that knows how a rule becomes entries. If two PDRs of
   a session have the same key, the one with the higher precedence wins, then the
   lower ID; today they race. The entry of a PDR names the first of its QERs that is
   not the session QER, wherever the session QER is in the list. Today
   `MarkSessionQer` ensures this by moving the session QER to the end. A PDR with only
   the session QER is open question 1.
2. **Compare** it with the record. An entry is written if its recorded value differs
   or is unknown. A recorded key that is no longer called for is deleted.
3. **Send** the writes, then the deletions if no write was refused, as a
   modification does today. Each stage is sent concurrently and has the current
   one-second limit.
4. **Record** each answer. A write that BESS took is recorded with its value, and an
   answered deletion drops the entry; "not found" counts as deleted, as it does now.
   Anything else is recorded as unknown.

The record replaces every item in the list under "The problem" above. For
example, undoing a refused modification needs no ordering rule: `Apply(old)`
deletes only keys the old session does not use, so it cannot remove an entry that
it is also restoring.

**One `Apply` at a time.** A single lock in the adapter covers the whole of `Apply`, and
its time limit starts once it has the lock. The commands of one stage are still sent
together. Little is lost, because `bessd` runs commands one at a time in any case, and
the session handlers of an association already do. Associations wait for each other,
though, and if BESS hangs, those waits add up. The second attempt of an association
release, which today runs for all sessions at once, goes one by one. PR 3 measures the
effect on session setup with one and with several associations. The lock can be split
later without changing the callers.

**Commands that land late.** `bessd` runs a command when it gets its lock, even if the
agent has given up on it by then. An unanswered write can therefore land after the next
write or deletion of the same key, and undo it. So one answer is not enough to settle
such an entry. After an unanswered command, the entry stays unknown, and tied to its
session, until two later commands for it have been answered. Since `Apply` sends at most
one command for a key, the second comes with the next `Apply` of the session:

- A deletion, or undoing a refused establishment or modification, is tried twice, so it
  can settle such an entry itself. If the second try gets no answer either, the entry
  stays unknown, and a session that was to be removed is kept.
- After an accepted modification with an unanswered write, the next message for the
  session writes the entry again, or the next poll if it has URRs.

Two answers are needed only after a command that got none. In the other cases where an
entry is unknown, one is enough, because no earlier command can still land:

- After a refused write, since the refusal is itself an answer.
- After a reconnect, unless the entry also has an unanswered command.

In every case the last answer has to be a success. A refusal leaves the entry unknown.

Nothing runs in the background. Until that next `Apply`, a late write can leave the
wrong value in an entry, as it can today. Open question 3 is about this.

Unanswered commands do not pile up in the agent. A call ends at its time limit, and
what is kept is one small count per entry, not the command. Since `Apply` calls run one
at a time, no more than one stage of commands is waiting for an answer. `bessd` may
still hold commands that the agent has given up on, as it can today.

A lost connection counts as no answer. When the agent reconnects, it takes the adapter
lock and marks every entry unknown. It does not clear the tables. An `Apply` that is
running finishes first, and its entries are then marked as well. If `bessd` restarted
in the meantime, that `Apply` may have reported entries as settled that are gone. This
is the same as a restart just after it: the next `Apply` of the session writes them all.

**Keys that two sessions share.** The other three tables have the session in their key.
`pdrLookup` does not: two sessions whose PDRs match the same packets, such as an old
and a new session with the same UE address, use the same entry. Today the last write
wins, whichever session it is for, and deleting either session removes the entry of
both. TS 29.244 (clause 5.2.1) does not let a control plane provision overlapping PDRs
in two sessions, apart from cases such as multicast, so the UPF is free to choose what
happens if one does.

So the record is kept per key, not per session. For each key it has the value BESS
holds, or unknown, and the value each session calls for. If several sessions call for a
key, the wanted value is that of the newest one. A session gets its place in this order
at its first `Apply`, and keeps it when it is modified. The comparison is always between
the wanted value and what BESS holds, which covers the cases that matter:

- The write of a second session is refused, and that session is removed. The value of
  the first is wanted again, and is written because the entry is unknown.
- The newest session is deleted. The entry gets the value of the one before it, and is
  deleted only when no session calls for the key.
- An older session is deleted or modified. The entry does not change.

The last case differs from today, where changing such a PDR of the older session makes
its value the last write. That would let a session that is on its way out take the
traffic back from the one that replaced it, for instance when its quota runs out and its
PDRs are blocked. It would also make undoing a refused modification depend on who wrote
last. With a fixed order, the tables depend only on the sessions that exist and the
order in which they were established.

**Path monitoring.** Writing a FAR has an effect outside the four tables. If path
monitoring is on, `addFAR` registers the gNB address of the FAR with the
`gtpuPathMonitoring` module, and `delFAR` removes it. The module counts registrations
per address, so each FAR must register once. The adapter keeps this, and the map of
registered addresses that goes with it (`pathMonitoringGnbs`). It moves the registration
when BESS has answered the write or deletion of the FAR entry. A FAR entry that is not
written again needs no change. As today, a registration that fails is logged and not
retried, and a gNB is not registered again after BESS restarts. Only measurements
depend on this, not traffic.

Skipping unchanged entries has one visible effect: a modification no longer
restarts the meter of a QER it did not change.

`upf_datapath_write_duration_seconds` keeps its labels: an `Apply` counts as an add if
the session had no entries before, a delete if it now has no rules, and a modify
otherwise. A modification that removes rules is then one modify, where today it is a
modify and a delete.

**Cost.** The record holds one key and value per entry. Its size is of the order
of the rules the session store already keeps (a `pdr` value is 184 bytes and each
session allocates room for ten). PR 3 measures it, along with the time to compile
and compare.

### 4. Lawful interception

Interception tasking changes FARs outside any PFCP message. This code has three
requirements that the new call has to keep:

- **Its writes leave no trace** in the general log or in
  `upf_datapath_write_duration_seconds`. The quiet marker is already carried in
  the context (`withoutGeneralLog`), so `Apply` takes it from there, for both.
- **Only the interception code decides `Duplicate`.** A pass writes it to BESS, but not
  to the stored session, so the stored value may be out of date. Today this does no
  harm to the quota poll, which writes only QERs. With `Apply`, a poll or a rollback
  that used the stored value could turn an interception off, or a withdrawn one on
  again. So `applySession` never uses the stored value. For the handlers, also when they
  roll back, it takes the current tasking (`applyTasking`), and for the poll, the record
  of what the interception code last wrote. The poll does not take `lockSession` today,
  so PR 5 adds it, after `sessionsMu` as in the handlers.
- **A pass must not undo a newer modification.** Today it pushes only the FARs it
  changed, from a copy of the session that may be old. `Apply` takes the whole
  session, so an old copy could put back old PDRs. The pass therefore has to read
  the session again once it holds the session's lock (`lockSession`), and pass the
  duplication it wants to `applySession`.

Its own record of which FARs are duplicating stays as it is. It answers questions
from the administration function, which this plan does not touch.

### 5. The other BESS users

`Datapath` keeps its slice, end marker, connection and setup methods until the
last step. The metrics interfaces were split off in #1432. Three other parts of
`pfcpiface` use BESS protobuf types directly: the usage monitor, the session
statistics, and interception's shipper and drop monitor. They get small
interfaces with plain types when `bess.go` moves.

The simulator (`grpcsim.go`) also uses `SendMsgToUPF`. `simulate create` moves to
`Apply`. `simulate delete` runs in a separate process, whose record is empty, so `Apply`
would find nothing to delete. It clears the tables instead, as the agent does when it
starts. That removes the entries of any other session too, but `simulate create` already
clears the tables when it starts, so the simulator is not for a BESS instance with real
sessions today either. It no longer deletes the sessions one by one, and its special
case in the path monitoring code goes.

## Alternatives considered

**Pass the old and the new session: `Apply(ctx, old, new)`.** The adapter would
keep nothing. But the old session does not say what a refused or unanswered write
left, so the callers would still have to track it.

**Read the tables back from BESS.** This needs a list command in `Qos`, and a way
to ask all three modules about one session. It is the better answer after a
`bessd` restart, and can be added behind `Apply` later. It is not needed to fix
the problems above.

**Finish late commands in the background.** The adapter would keep waiting for the
answers after `Apply` returns, and then correct the entries they could have changed. A
late write would be corrected without another message for the session. But commands
would have to outlive the call that sent them, with a limit on how many can pile up
and rules for a lost connection and for shutdown. This can be added behind `Apply` later
if late writes turn out to matter.

**Fix the two open cases in the current code.** Each is a small change: add the
old keys to a modification's deletions. That would be the tenth and eleventh fix
of the same kind, and the rollback would have to learn about both.

**Write every entry on each modification, without comparing.** Simpler, but it
restarts every meter in the session on each message, and still needs a record to
know what to delete.

## Open questions

References are to TS 29.244 V18.10.0 (Release 18). It says what a session's rules mean,
but not how a UPF should program them.

1. **A PDR whose only QER is the session QER.** Its entry names that QER, which has
   no `appQERLookup` entry, so its packets are dropped. If the QER was an
   application QER earlier, the entry it left behind lets them through. So today
   the outcome depends on the session's history. Removing that leftover entry
   without answering this question would stop traffic that passes now.

   *Proposed:* write an `appQERLookup` entry for it that carries the QoS flow ID and
   passes traffic on without metering it. The session QER then applies the rate. This
   is what the control plane asked for, and it depends only on the session's rules.

   A PDR with no QER is dropped today for the same reason, though the specification
   allows it (clause 5.2.1). It is treated the same way: its entry names a second
   reserved QER ID, `0xFFFFFFFE`, with an `appQERLookup` entry that passes traffic
   without metering it. The QoS flow ID in that entry is 0, as it is today for a QER
   that comes without one.

2. **Choosing the session QER.** `MarkSessionQer` picks the QER that every PDR
   shares, with no guaranteed rate and the highest uplink rate. When a
   modification leaves no such QER, the old choice stays.

   *Proposed:* move the choice into the adapter, since the two meter tables are a BESS
   detail, and make it from the current rules each time. If no QER qualifies, there is
   no session QER, and each one is an application QER. A session with only one QER has
   no session QER, as in a new session today; a session that goes from two QERs to one
   can keep the old choice today. If several QERs qualify with the same uplink rate, the
   one with the lowest ID is chosen; today it is the last in the list, which depends on
   the order they arrived in. PFCP has no label for a session QER either: only the PDRs
   that refer to it show what it is for.

   *Flows with a guaranteed rate.* Clause 5.4.4 attaches the session QER to all the PDRs
   of the session, but for 5G clause 7.5.2.5 describes the session limit
   (`Session-AMBR`) as that of a QER shared by the PDRs of the flows without a
   guaranteed rate. The omec-project SMF attaches it to every PDR, with or without a
   guaranteed rate, also when it adds a flow to an existing session. As far as we know,
   it is the only SMF used with this UPF, so the choice works.

   With another SMF that left the session QER off some PDRs, no QER would be shared by
   every PDR, and the session would have no session limit. Today that is so if the
   session starts that way, but if such a flow is added later, the old choice stays. The
   plan accepts this difference.

3. **A write that lands late.** A write that got no answer may take effect after a
   later command for the same entry has been answered, and undo it: a deleted entry
   comes back, or a restored one gets the refused value. The establishment handler
   allows for the first: it keeps the session, and releasing the association deletes
   its rules again. Nothing allows for the second.

   *Proposed:* do not count an entry as settled until two commands after the unanswered
   one have been answered, as section 3 describes. A deletion, or undoing a refused
   request, makes both attempts itself, at the cost of waiting for a second `Apply`, of
   up to two rounds of commands. After an accepted modification, a late write can stay
   wrong until the next message for the session, as today.

## Testing

**Session scenarios.** The first PR adds tests that send PFCP messages to the
handlers, with the real BESS adapter and `fake_bess` behind them, and compare the
four tables with what is expected after each message. They run on today's code
first. The two open cases are recorded there as known differences, as the route
control scenarios do for the Python.

**History does not matter.** One property covers most of this plan: after any
accepted sequence of messages, the tables hold what a new session with the same
rules would have written. A test generates random sequences, with refused and
unanswered commands among them, and checks this once a clean `Apply` has
succeeded. Deleting the session must leave the tables empty. Until PR 5, sequences
that change the session QER are left out, because the old choice can stay.

**Late commands and shared keys.** The same test runs with commands that `fake_bess`
holds back and runs after the next one for the same key, and with sessions that share a
`pdrLookup` key. Once every session has had an `Apply` that is neither refused nor
unsettled, the tables must hold what the sessions call for. Cases with a shared key
include modifying the older session, which must leave the entry alone. The race detector
runs on a test that calls `Apply` for many sessions at once.

**Interception.** With a task activated or withdrawn after the session was stored, a
quota poll must not change duplication, and a refused modification must leave it as the
tasking wants it.

**Quota drops.** The `appQERLookup` entry of a blocked PDR must use the quota gate, so
that `appQERQuotaDrop` counts its packets.

**Path monitoring.** After each scenario, the module must have one registration for each
FAR that points to a gNB, and none after the sessions are deleted.

**UE addresses.** When an association is released and BESS refuses a deletion, the UE
address must not go to another session.

A separate test starts the agent with leftover entries and a clear that fails at first.

**Pure functions.** Compiling and comparing need no BESS, so they are tested with
tables of cases, such as a session QER that comes first in the list of a PDR, a PDR
with no QER, and a change to only a rate, a burst size, a gate or a precedence. The
existing tests of rule translation move to them.

**Existing tests.** 21 test files use `SendMsgToUPF`, many to check the order of
the rollback's calls. Each PR moves the ones for the handler it changes. Tests of
call order are replaced by checks of the resulting tables; what the tests say
about PFCP answers and UE addresses must stay the same.

**Hardware.** PRs 3 and 4 change how every session is programmed, so each is
compared with main on [upf-testbed](https://github.com/andybavier/upf-testbed),
with the unary and linerate suites.

## Delivery sequence

Each step leaves the agent working and can be released.

1. **This plan.**
2. **PR 1: session scenarios** on the current code. Tests only.
3. **PR 2: the session model.** `pkg/datapath` types, and `bess.go` translating
   from them. The handlers and `SendMsgToUPF` stay. Until PR 5 the handlers still
   choose the session QER, and the model says which it is. No change in behavior.
4. **PR 3: `Apply`.** Compiling, comparing and the record, used by establishment,
   deletion and association release. `SendMsgToUPF` writes through the same record,
   under the same lock, so the handlers can move one at a time. Compiling includes the
   answer to open question 1, so no traffic depends on a leftover entry when PR 4
   removes them.
5. **PR 4: modification.** The rollback and its helpers go. This fixes the two open
   cases.
6. **PR 5: quota gates and the session QER.** The quota code sets `PDR.Blocked`, and
   the adapter chooses the session QER (open question 2). They go together because
   today's quota code depends on that choice. The poll takes `lockSession` from here on.
   A used-up quota no longer stops the other traffic of a session, so
   `docs/configuration-guide.md` changes too.
7. **PR 6: lawful interception.**
8. **PR 7: remove `SendMsgToUPF`** and `upfMsgType`. `simulate create` moves to `Apply`,
   and `simulate delete` clears the tables.
9. **PR 8: move the adapter** to `pkg/datapath/bess`, with plain types for its other
   users and `Start` and `Close` in place of `SetUpfInfo` and `Exit`.

Open questions 1 and 3 have to be settled before PR 3, and question 2 before PR 5.

## Risks

- **Other work in the same files.** `messages_session.go` and `bess.go` changed in
  11 and 16 commits in the last two months. The PRs are kept small and each covers
  one handler, so a conflict stays local. PR 8, which moves files, waits for a quiet
  moment.
- **A wrong record.** If the record says an entry is in place and it is not,
  `Apply` will not write it. Today a modification rewrites the rules it names, which
  can hide such a fault. The random-sequence test is aimed at this.
- **A `bessd` restart.** BESS comes back empty while the record is full. Sessions
  are lost today as well, since nothing programs them again, but modifying one
  would now write only what changed. On reconnecting, the adapter marks every entry
  unknown, so the next `Apply` of a session writes all of it. PR 3 includes this, and
  the retried clear at startup.
- **A write that lands very late.** If an unanswered command lands after two later ones
  for the same key have been answered, the record is wrong. The first of these is sent
  at least a second after the unanswered one, when its time limit has passed, so `bessd`
  would have to hold the old command back for longer than that. The same is true of a
  command `bessd` received before the connection was lost. This should be rare, and it
  can happen today as well. The plan accepts it. Closing the gap needs a way to tell old
  commands from new in `bessd`, or to read the tables back (see "Alternatives
  considered").

## Definition of done

- [ ] `SendMsgToUPF`, `SendMsgToUPFWithCompletion` and `upfMsgType` are gone.
- [ ] The PFCP handlers contain no rollback ordering and no knowledge of BESS keys.
- [ ] After any accepted sequence of messages, once an `Apply` is neither refused nor
      unsettled, the tables match those of a new session with the same rules, and
      deleting the session leaves none of its entries. The exception is a write that
      lands very late (see "Risks").
- [ ] No file in `pfcpiface` imports `bess_pb`.
- [ ] The unary and linerate suites match main on hardware.
