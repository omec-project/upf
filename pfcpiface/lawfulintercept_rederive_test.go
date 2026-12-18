// SPDX-FileCopyrightText: 2026 Forsway Scandinavia AB
// SPDX-License-Identifier: Apache-2.0

package pfcpiface

import (
	"net"
	"sync"
	"testing"

	"github.com/omec-project/util/li/store"
	"github.com/omec-project/util/li/types"
	"github.com/omec-project/util/li/x1"
	"github.com/wmnsk/go-pfcp/ie"
	"github.com/wmnsk/go-pfcp/message"
)

// TestAPassDoesNotPushAPlanForASessionModifiedSinceItRead: a modification that replaces a PDR
// and restates no FAR stamps no FAR, so the per-FAR test a pass makes before its push cannot see
// it. Here it moves the uplink PDR's F-TEID, so the task's F-TEID criterion no longer selects the
// session, between the pass's plan and its push. The pass must not push the duplication it
// planned from the session as it was: that would copy a session no task covers, and when
// duplication had never been on, the modification asks for no pass that would turn it off.
func TestAPassDoesNotPushAPlanForASessionModifiedSinceItRead(t *testing.T) {
	const seid = 600
	sessions := NewInMemoryStore()
	if err := sessions.PutSession(liStoredSession(seid, "10.250.0.16")); err != nil {
		t.Fatal(err)
	}

	dp := newRecordingDP()

	var (
		mu       sync.Mutex
		modified bool
		stale    bool
	)
	tasks := store.New()
	e := newCCEnabler(tasks, confirmedPush(func(all, updated PacketForwardingRules) uint8 {
		mu.Lock()
		for _, f := range updated.fars {
			if f.farID == 1 && f.liDuplicate && modified {
				stale = true
			}
		}
		mu.Unlock()

		return dp.SendMsgToUPF(upfMsgTypeMod, all, updated)
	}), nil)
	t.Cleanup(e.stop)
	e.addSource(sessions)

	pConn := &PFCPConn{Conn: nil, store: sessions, upf: &upf{Datapath: dp, ccEnabler: e}}

	var once sync.Once
	beforeTransactPush = func() {
		once.Do(func() {
			rsp, err := pConn.handleSessionModificationRequest(
				message.NewSessionModificationRequest(0, 0, seid, 1, 0,
					ie.NewUpdatePDR(
						ie.NewPDRID(1),
						ie.NewPrecedence(0),
						ie.NewPDI(
							ie.NewSourceInterface(ie.SrcInterfaceAccess),
							ie.NewFTEID(0x01, 0x9999, net.ParseIP("10.76.0.2"), nil, 0),
							ie.NewUEIPAddress(0x02, "10.250.0.16", "", 0, 0),
						),
						ie.NewFARID(1),
					),
				))
			if err != nil {
				t.Errorf("the modification failed, so nothing raced the pass: %v", err)

				return
			}
			smres, ok := rsp.(*message.SessionModificationResponse)
			if !ok || smres.Cause == nil {
				t.Error("the modification produced no cause, so nothing raced the pass")

				return
			}
			if cause, err := smres.Cause.Cause(); err != nil || cause != ie.CauseRequestAccepted {
				t.Errorf("the modification was refused (cause %d), so nothing raced the pass", cause)

				return
			}
			mu.Lock()
			modified = true
			mu.Unlock()
		})
	}
	// The enabler's own passes read the hook, so it is stopped before the hook is cleared.
	t.Cleanup(func() { e.stop(); beforeTransactPush = nil })

	// The F-TEID the fixture gives the uplink PDR: seid + 0x1000.
	if !tasks.Activate(ccTask("W1", types.TargetIdentifier{Type: types.TargetFTEID, Value: "4696"})) {
		t.Fatal("Activate failed")
	}
	e.retaskAndWait()
	// And a pass after it. In this seam the plan has already marked the FAR ever duplicated, so
	// the modification asks for one too: the pass the skipped session asks for is not what this
	// test pins.
	e.retaskAndWait()

	mu.Lock()
	defer mu.Unlock()
	if !modified {
		t.Fatal("the modification did not run between the plan and the push; this test asserts nothing")
	}
	if stale {
		t.Error("the pass pushed FAR 1 duplicating after a modification had taken its session out of " +
			"the task's selection: the plan was the session's as it was when the pass read it")
	}
	dp.mu.Lock()
	left, ok := dp.last[1]
	dp.mu.Unlock()
	if ok && left.liDuplicate {
		t.Error("the datapath was left duplicating FAR 1 of a session no task selects")
	}
}

// TestAFaultAnsweredDuringAPushIsNotServedAfterIt: taskFaults memoises its answer against the
// tasking epoch and the record's write counter. A query while a pass's push is pending finds the
// record not yet duplicating and answers duplicationNotProgrammed. The pass then publishes a
// record that is, and the answer must follow it rather than be served from the memo until some
// unrelated write moves the counter.
func TestAFaultAnsweredDuringAPushIsNotServedAfterIt(t *testing.T) {
	sessions := NewInMemoryStore()
	if err := sessions.PutSession(liStoredSession(700, "10.250.0.18")); err != nil {
		t.Fatal(err)
	}
	dp := newRecordingDP()
	tasks := store.New()
	e := newCCEnabler(tasks, confirmedPush(func(all, updated PacketForwardingRules) uint8 {
		return dp.SendMsgToUPF(upfMsgTypeMod, all, updated)
	}), nil)
	t.Cleanup(e.stop)
	e.addSource(sessions)

	var during []x1.X1Error
	var once sync.Once
	beforeTransactPush = func() { once.Do(func() { during = e.taskFaults("W1") }) }
	// The enabler's own passes read the hook, so it is stopped before the hook is cleared.
	t.Cleanup(func() { e.stop(); beforeTransactPush = nil })

	if !tasks.Activate(ccTask("W1", ueAddr("10.250.0.18"))) {
		t.Fatal("Activate failed")
	}
	e.retaskAndWait()

	if !hasCondition(during, x1.TaskIssueDuplicationNotProgrammed) {
		t.Fatalf("the query before the push answered %v, not %s; this test asserts nothing",
			during, x1.TaskIssueDuplicationNotProgrammed)
	}
	if got := e.taskFaults("W1"); hasCondition(got, x1.TaskIssueDuplicationNotProgrammed) {
		t.Errorf("after the push was confirmed the task still reads %v: the answer from before it was "+
			"served from the memo", got)
	}
}

// TestAnotherSessionsChangeDoesNotCostAnAttribution: an attribution answer computed across a
// change to another session is still this session's answer. Discarding it would cost the fragment
// memo it carries, so a datagram whose first fragment was classified into it would have its
// later fragments looked up in a new one and dropped.
func TestAnotherSessionsChangeDoesNotCostAnAttribution(t *testing.T) {
	const target, other = 800, 801
	sessions := NewInMemoryStore()
	for seid, ue := range map[uint64]string{target: "10.250.0.20", other: "10.250.0.21"} {
		if err := sessions.PutSession(liStoredSession(seid, ue)); err != nil {
			t.Fatal(err)
		}
	}
	tasks := store.New()
	e := newCCEnabler(tasks, nil, nil)
	t.Cleanup(e.stop)
	src := &interruptedSource{SessionsStore: sessions}
	e.addSource(src)

	if !tasks.Activate(ccTask("W1", ueAddr("10.250.0.20"))) {
		t.Fatal("Activate failed")
	}
	e.retaskAndWait()

	src.afterRead = func() { e.forgetCovered(other) }
	if len(e.tasksCovering(target)) == 0 {
		t.Fatal("no task covers the session; this test asserts nothing")
	}
	if src.afterRead != nil {
		t.Fatal("the other session did not change during the lookup; this test asserts nothing")
	}

	e.coveredMu.Lock()
	_, kept := e.covered[target]
	e.coveredMu.Unlock()
	if !kept {
		t.Error("the answer for a session was discarded because another session changed while it " +
			"was computed")
	}
}
