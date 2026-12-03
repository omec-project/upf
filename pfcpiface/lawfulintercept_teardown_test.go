// SPDX-FileCopyrightText: 2026 Forsway Scandinavia AB
// SPDX-License-Identifier: Apache-2.0

package pfcpiface

import (
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/omec-project/upf-epc/pfcpiface/metrics"
	"github.com/omec-project/util/li/types"
	"github.com/omec-project/util/li/x1"
	"github.com/wmnsk/go-pfcp/ie"
	"github.com/wmnsk/go-pfcp/message"
)

// teardownSEID is the session these tests tear down. Arbitrary, but fixed: the warrant names it.
const teardownSEID = uint64(0x51a7e5ea10c0ffee)

// deleteAnswer is one answer to a deletion batch: the cause, and whether the batch finished.
type deleteAnswer struct {
	cause    uint8
	finished bool
}

var (
	deleteRefused    = deleteAnswer{cause: ie.CauseRequestRejected, finished: true}
	deleteUnfinished = deleteAnswer{cause: ie.CauseRequestAccepted, finished: false}
	deleteDone       = deleteAnswer{cause: ie.CauseRequestAccepted, finished: true}
	// deleteUnanswered is what BESS gives for a FAR delete whose RPC returned Unavailable or
	// DeadlineExceeded: the worker reports it unanswered, so the batch is accepted and does not
	// finish -- the same answer as a batch that ran out of time.
	deleteUnanswered = deleteUnfinished
)

// scriptedLIDeleteDP answers deletion batches from a script, in order, and leaves what the
// datapath duplicates untouched by any delete that did not finish cleanly -- a refused or
// unfinished removal is exactly the one whose rules may survive. Everything else, including the
// enabler's pushes, goes to the refusing datapath it wraps. The teardown retry sends its batches
// concurrently, so the script is locked.
type scriptedLIDeleteDP struct {
	*liRefusingDP

	scriptMu sync.Mutex
	deletes  []deleteAnswer
	// asked counts the deletion batches, so a test can tell a retry from none.
	asked int
}

func (d *scriptedLIDeleteDP) SendMsgToUPFWithCompletion(
	method upfMsgType, all, updated PacketForwardingRules,
) (uint8, bool) {
	if method != upfMsgTypeDel {
		return d.liRefusingDP.SendMsgToUPFWithCompletion(method, all, updated)
	}

	answer := d.next()

	return answer.cause, answer.finished
}

func (d *scriptedLIDeleteDP) next() deleteAnswer {
	d.scriptMu.Lock()
	defer d.scriptMu.Unlock()

	d.asked++

	answer := deleteDone
	if len(d.deletes) > 0 {
		answer, d.deletes = d.deletes[0], d.deletes[1:]
	}

	return answer
}

func (d *scriptedLIDeleteDP) deletesAsked() int {
	d.scriptMu.Lock()
	defer d.scriptMu.Unlock()

	return d.asked
}

// teardownWithDuplicationTurnedOnLater is an association holding one session that was
// established with no warrant covering it, and that a warrant activated afterwards turned on --
// so duplication was enabled by a re-derivation pass, which writes the element's record and not
// the session store. That is the ordinary operational order (the UE attaches, then the warrant
// arrives), and it is the one where the stored session's FARs all still say liDuplicate=false
// while the datapath duplicates.
//
// The precondition is asserted rather than assumed: if a later change makes the pass write the
// store too, these tests would otherwise go on passing without exercising the gap they exist for.
func teardownWithDuplicationTurnedOnLater(
	t *testing.T, deletes ...deleteAnswer,
) (*PFCPConn, *[]string, *[]string) {
	t.Helper()

	pConn, dp, e, reported, described := rejectionConnDescribed(t)

	// executeShutdown reads the peer address and closes the socket, and RemoveSession saves
	// the session's metrics.
	pConn.Conn = teardownConn(t, nil).Conn
	pConn.shutdown = make(chan struct{})
	pConn.InstrumentPFCP = noopMetrics{}
	pConn.upf.datapath = &scriptedLIDeleteDP{liRefusingDP: dp, deletes: deletes}

	s := unmarkedSession(teardownSEID, testUEIPv4)
	s.metrics = &metrics.Session{}

	if err := pConn.store.PutSession(s); err != nil {
		t.Fatal(err)
	}

	if !e.tasks.Activate(types.InterceptTask{
		XID:      testXIDPrimary,
		Products: []types.ProductType{types.ProductCC},
		Targets: []types.TargetIdentifier{
			{Type: types.TargetFSEID, Value: strconv.FormatUint(teardownSEID, 10)},
		},
	}) {
		t.Fatal("Activate failed")
	}

	e.retaskAndWait()

	dp.mu.Lock()
	duplicating := dp.duplicating[1] || dp.duplicating[2]
	dp.mu.Unlock()

	if !duplicating {
		t.Fatal("precondition: the warrant did not turn duplication on, so nothing here " +
			"would test a teardown of a duplicating session")
	}

	stored, ok := pConn.store.GetSession(teardownSEID)
	if !ok {
		t.Fatal("precondition: the session is not stored")
	}

	for _, f := range stored.fars {
		if f.liDuplicate {
			t.Fatal("precondition: the stored session says it is duplicating, so this is not " +
				"the case where only the element's record knows")
		}
	}

	*reported, *described = nil, nil

	return pConn, reported, described
}

// TestATeardownReportsARefusedRemovalOfDuplicationTurnedOnLater is the gap: a warrant activated
// after attach, an association teardown, and a datapath that refuses the delete. The rules stay,
// the session is forgotten, and nothing can stop the copies -- which is what the report exists to
// say. Gating it on the stored session's flag kept it silent for exactly this session.
func TestATeardownReportsARefusedRemovalOfDuplicationTurnedOnLater(t *testing.T) {
	pConn, reported, described := teardownWithDuplicationTurnedOnLater(t, deleteRefused)

	pConn.executeShutdown()

	assertOneAbandonedReport(t, *reported, *described, "a refused teardown removal", refusedWording)
}

// TestATeardownReportsARefusedRetryOfDuplicationTurnedOnLater: the first removal ran out of time,
// and the retry was refused. Same gap, on the second pass.
func TestATeardownReportsARefusedRetryOfDuplicationTurnedOnLater(t *testing.T) {
	pConn, reported, described := teardownWithDuplicationTurnedOnLater(t, deleteUnfinished, deleteRefused)

	pConn.executeShutdown()

	assertOneAbandonedReport(t, *reported, *described, "a refused teardown retry", refusedWording)
}

// TestATeardownReportsARemovalOfDuplicationThatNeverFinished: neither the removal nor its retry
// finished. The address is held because a surviving rule may still match it; a surviving
// duplication rule is the same uncertainty, and once the session is forgotten it has no other
// representation anywhere.
func TestATeardownReportsARemovalOfDuplicationThatNeverFinished(t *testing.T) {
	pConn, reported, described := teardownWithDuplicationTurnedOnLater(t, deleteUnfinished, deleteUnfinished)

	pConn.executeShutdown()

	assertOneAbandonedReport(t, *reported, *described, "a teardown removal that never finished",
		unconfirmedWording)
}

// TestATeardownRetriesAFARDeleteThatWasNotAnswered: the delete of a FAR that may be duplicating
// was not answered, so the removal did not finish. The teardown retries it rather than forgetting
// the session, and a retry that removes the rule leaves nothing to report.
func TestATeardownRetriesAFARDeleteThatWasNotAnswered(t *testing.T) {
	pConn, reported, _ := teardownWithDuplicationTurnedOnLater(t, deleteUnanswered, deleteDone)
	dp := pConn.upf.datapath.(*scriptedLIDeleteDP)

	pConn.executeShutdown()

	if n := dp.deletesAsked(); n != 2 {
		t.Errorf("the teardown asked for %d removals, want 2: a removal whose FAR delete was "+
			"not answered was taken as done, and the session forgotten while its duplication "+
			"rule may still be in the datapath", n)
	}

	if len(*reported) != 0 {
		t.Errorf("a retry that removed the rule still reported %v", *reported)
	}
}

// TestASessionDeletionKeepsASessionWhoseFARDeleteWasNotAnswered: the SMF deletes a duplicating
// session and the FAR delete is not answered. The removal did not finish, so the deletion is
// refused and the session stays, with the record that describes its duplication, for the SMF's
// retry. Nothing is abandoned, so the ADMF hears nothing.
func TestASessionDeletionKeepsASessionWhoseFARDeleteWasNotAnswered(t *testing.T) {
	pConn, reported, _ := teardownWithDuplicationTurnedOnLater(t, deleteUnanswered)

	if _, err := pConn.handleSessionDeletionRequest(
		message.NewSessionDeletionRequest(0, 0, teardownSEID, 3, 0)); err == nil {
		t.Fatal("a deletion whose FAR delete was not answered was accepted")
	}

	if _, held := pConn.store.GetSession(teardownSEID); !held {
		t.Error("the session was forgotten although its duplication rule may still be in the " +
			"datapath")
	}

	if len(*reported) != 0 {
		t.Errorf("a deletion that kept its session reported %v", *reported)
	}
}

// TestALocalDeletionReportsAFARDeleteThatWasNotAnswered: the session-report-response path deletes
// the session locally, with the same consequence as the SMF's deletion.
func TestALocalDeletionReportsAFARDeleteThatWasNotAnswered(t *testing.T) {
	pConn, reported, described := teardownWithDuplicationTurnedOnLater(t, deleteUnanswered)

	if err := pConn.handleSessionReportResponse(message.NewSessionReportResponse(0, 0, teardownSEID, 1, 0,
		ie.NewCause(ie.CauseSessionContextNotFound))); err != nil {
		t.Fatalf("the local deletion was refused: %v", err)
	}

	if _, held := pConn.store.GetSession(teardownSEID); held {
		t.Fatal("precondition: the session was not deleted locally")
	}

	assertOneAbandonedReport(t, *reported, *described, "a local deletion whose FAR delete "+
		"was not answered", unconfirmedWording)
}

// TestARemoveFARWhoseDeleteWasNotAnsweredIsReported: a modification removes a FAR this element
// believes is duplicating, and the delete is not answered. The modification is accepted, as
// before, and farsRemoved drops the record, so the ADMF is told first.
func TestARemoveFARWhoseDeleteWasNotAnsweredIsReported(t *testing.T) {
	pConn, dp, e, reported, described := rejectionConnDescribed(t)

	const seid = 405

	if err := pConn.store.PutSession(liStoredSession(seid, "10.250.0.18")); err != nil {
		t.Fatal(err)
	}

	// The element believes FAR 4 is duplicating.
	e.recordFARs(seid, []far{{farID: 4, fseID: seid, liDuplicate: true}}, true)

	pConn.upf.datapath = &scriptedLIDeleteDP{liRefusingDP: dp, deletes: []deleteAnswer{deleteUnanswered}}

	if _, err := pConn.handleSessionModificationRequest(
		message.NewSessionModificationRequest(0, 0, seid, 1, 0, ie.NewRemoveFAR(ie.NewFARID(4)))); err != nil {
		t.Fatalf("the modification was refused: %v", err)
	}

	if _, held := programmedFor(e, seid, 4); held {
		t.Fatal("precondition: the removed FAR's record was not dropped, so this is not the " +
			"case where the report is all that is left")
	}

	assertOneAbandonedReport(t, *reported, *described, "a Remove FAR whose delete was not "+
		"answered", unconfirmedWording)

	if !strings.Contains((*described)[0], "a session modification") {
		t.Errorf("the report does not say it came from a modification: %q", (*described)[0])
	}
}

// TestARolledBackCreatedFARWhoseDeleteWasNotAnsweredIsReported: a warrant covers the UE, a
// modification creates a FAR that duplicates and is then refused after its push, and the
// rollback's delete of the created FAR is not answered. The session the store keeps does not hold
// that FAR, so no re-derivation will walk it again.
func TestARolledBackCreatedFARWhoseDeleteWasNotAnsweredIsReported(t *testing.T) {
	pConn, dp, e, _, described := rejectionConnDescribed(t)

	const (
		seid = 406
		ue   = "10.250.0.19"
	)

	if err := pConn.store.PutSession(liStoredSession(seid, ue)); err != nil {
		t.Fatal(err)
	}

	if !e.tasks.Activate(types.InterceptTask{
		XID:      testXIDPrimary,
		Products: []types.ProductType{types.ProductCC},
		Targets:  []types.TargetIdentifier{ueAddr(ue)},
	}) {
		t.Fatal("Activate failed")
	}

	e.reparse()
	e.retaskAndWait()

	// The Remove FAR's delete is refused, after the push, and the rollback's delete of the
	// created rules is not answered.
	pConn.upf.datapath = &scriptedLIDeleteDP{
		liRefusingDP: dp,
		deletes:      []deleteAnswer{deleteRefused, deleteUnanswered},
	}

	// A created downlink rule for the target, then a Remove FAR the datapath refuses, which
	// fails after the push and rolls the created rules back.
	if _, err := pConn.handleSessionModificationRequest(
		message.NewSessionModificationRequest(0, 0, seid, 1, 0,
			ie.NewCreatePDR(
				ie.NewPDRID(5),
				ie.NewPrecedence(10),
				ie.NewPDI(
					ie.NewSourceInterface(ie.SrcInterfaceCore),
					ie.NewUEIPAddress(0x2, ue, "", 0, 0),
				),
				ie.NewFARID(5),
			),
			ie.NewCreateFAR(
				ie.NewFARID(5),
				ie.NewApplyAction(ActionForward),
				ie.NewForwardingParameters(ie.NewDestinationInterface(ie.DstInterfaceAccess)),
			),
			ie.NewRemoveFAR(ie.NewFARID(4)),
		)); err == nil {
		t.Fatal("a modification whose Remove FAR the datapath refused was reported as succeeding")
	}

	if pushed := dp.sawDuplicating(5); !pushed {
		t.Fatal("precondition: the created FAR was not pushed as duplicating, so its rollback " +
			"has nothing a report could be about")
	}

	for _, d := range *described {
		if strings.Contains(d, unconfirmedWording) && strings.Contains(d, "a refused session modification") {
			return
		}
	}

	t.Errorf("a created duplicating FAR whose rollback delete was not answered was left without "+
		"a report. Reported: %v", *described)
}

// rolledBackDuplicationLeftUnconfirmed is a session holding, in unconfirmed, a duplicating FAR a
// refused modification created and whose rollback delete was not answered -- while none of the
// session's own FARs is duplicating. The warrant names an address only the created PDR matches,
// so a report about this session's removal can only come from the FAR its removal names from
// unconfirmed. The deletion batches after the rollback's are answered from deletes.
func rolledBackDuplicationLeftUnconfirmed(
	t *testing.T, deletes ...deleteAnswer,
) (*PFCPConn, *ccEnabler, *[]string, *[]string) {
	t.Helper()

	pConn, dp, e, reported, described := rejectionConnDescribed(t)

	const (
		seid    = teardownSEID
		ownUE   = "10.250.0.21"
		addedUE = "10.250.0.22"
	)

	// executeShutdown reads the peer address and closes the socket, and RemoveSession saves
	// the session's metrics.
	pConn.Conn = teardownConn(t, nil).Conn
	pConn.shutdown = make(chan struct{})
	pConn.InstrumentPFCP = noopMetrics{}

	s := liStoredSession(seid, ownUE)
	s.metrics = &metrics.Session{}

	if err := pConn.store.PutSession(s); err != nil {
		t.Fatal(err)
	}

	if !e.tasks.Activate(types.InterceptTask{
		XID:      testXIDPrimary,
		Products: []types.ProductType{types.ProductCC},
		Targets:  []types.TargetIdentifier{ueAddr(addedUE)},
	}) {
		t.Fatal("Activate failed")
	}

	e.reparse()
	e.retaskAndWait()

	pConn.upf.datapath = &scriptedLIDeleteDP{
		liRefusingDP: dp,
		deletes:      append([]deleteAnswer{deleteRefused, deleteUnanswered}, deletes...),
	}

	// As in TestARolledBackCreatedFARWhoseDeleteWasNotAnsweredIsReported: a created downlink
	// rule the warrant selects, then a Remove FAR the datapath refuses, which fails after the
	// push and rolls the created rules back.
	if _, err := pConn.handleSessionModificationRequest(
		message.NewSessionModificationRequest(0, 0, seid, 1, 0,
			ie.NewCreatePDR(
				ie.NewPDRID(5),
				ie.NewPrecedence(10),
				ie.NewPDI(
					ie.NewSourceInterface(ie.SrcInterfaceCore),
					ie.NewUEIPAddress(0x2, addedUE, "", 0, 0),
				),
				ie.NewFARID(5),
			),
			ie.NewCreateFAR(
				ie.NewFARID(5),
				ie.NewApplyAction(ActionForward),
				ie.NewForwardingParameters(ie.NewDestinationInterface(ie.DstInterfaceAccess)),
			),
			ie.NewRemoveFAR(ie.NewFARID(4)),
		)); err == nil {
		t.Fatal("a modification whose Remove FAR the datapath refused was reported as succeeding")
	}

	if !dp.sawDuplicating(5) {
		t.Fatal("precondition: the created FAR was not pushed as duplicating")
	}

	stored, ok := pConn.store.GetSession(seid)
	if !ok {
		t.Fatal("precondition: the session is not stored")
	}

	if !slices.ContainsFunc(stored.unconfirmed.fars, func(f far) bool { return f.farID == 5 }) {
		t.Fatalf("precondition: the created FAR is not kept for the session's removal: %v",
			stored.unconfirmed)
	}

	if e.mayBeDuplicating(seid, stored.fars) {
		t.Fatal("precondition: one of the session's own FARs may be duplicating, so a report " +
			"would not show that the FAR kept in unconfirmed was considered")
	}

	*reported, *described = nil, nil

	return pConn, e, reported, described
}

// TestARemovalReportNamesTheFARsARefusedModificationLeft: a duplicating FAR a refused modification
// created, whose rollback delete was not answered, is kept for the session's removal, which names
// it. When that removal is refused or not confirmed and the session is forgotten, the report has
// to consider that FAR too -- it is the one rule of the session that was duplicating, and nothing
// will name it again.
func TestARemovalReportNamesTheFARsARefusedModificationLeft(t *testing.T) {
	for _, tc := range []struct {
		name    string
		deletes []deleteAnswer
		wording string
	}{
		{"teardown removal refused", []deleteAnswer{deleteRefused}, refusedWording},
		{"teardown retry refused", []deleteAnswer{deleteUnanswered, deleteRefused}, refusedWording},
		{"teardown retry unanswered", []deleteAnswer{deleteUnanswered, deleteUnanswered}, unconfirmedWording},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pConn, _, reported, described := rolledBackDuplicationLeftUnconfirmed(t, tc.deletes...)

			pConn.executeShutdown()

			assertOneAbandonedReport(t, *reported, *described, tc.name, tc.wording)
		})
	}

	t.Run("local deletion unanswered", func(t *testing.T) {
		pConn, _, reported, described := rolledBackDuplicationLeftUnconfirmed(t, deleteUnanswered)

		if err := pConn.handleSessionReportResponse(message.NewSessionReportResponse(0, 0, teardownSEID,
			1, 0, ie.NewCause(ie.CauseSessionContextNotFound))); err != nil {
			t.Fatalf("the local deletion was refused: %v", err)
		}

		if _, held := pConn.store.GetSession(teardownSEID); held {
			t.Fatal("precondition: the session was not deleted locally")
		}

		assertOneAbandonedReport(t, *reported, *described, "a local deletion whose FAR delete "+
			"was not answered", unconfirmedWording)
	})
}

// TestATeardownWithoutLIRetriesAnUnansweredDeleteWithoutAnEnabler: a UPF with no li block has no
// enabler. An unanswered FAR delete at teardown did not finish, so it is retried as every such
// removal is, and the nil enabler is not touched.
func TestATeardownWithoutLIRetriesAnUnansweredDeleteWithoutAnEnabler(t *testing.T) {
	pConn, dp, _, _ := rejectionConn(t)

	pConn.upf.ccEnabler = nil
	pConn.Conn = teardownConn(t, nil).Conn
	pConn.shutdown = make(chan struct{})
	pConn.InstrumentPFCP = noopMetrics{}
	scripted := &scriptedLIDeleteDP{liRefusingDP: dp, deletes: []deleteAnswer{deleteUnanswered}}
	pConn.upf.datapath = scripted

	s := unmarkedSession(teardownSEID, testUEIPv4)
	s.metrics = &metrics.Session{}

	if err := pConn.store.PutSession(s); err != nil {
		t.Fatal(err)
	}

	pConn.executeShutdown()

	if n := scripted.deletesAsked(); n != 2 {
		t.Errorf("a teardown without LI asked for %d removals, want 2: the removal and its retry", n)
	}
}

// TestAModificationRemovalWithoutLIIsAnsweredAsBefore: on a UPF with no li block a Remove FAR whose
// delete is not answered touches no enabler, and the SMF is told the modification was accepted,
// as it was before.
func TestAModificationRemovalWithoutLIIsAnsweredAsBefore(t *testing.T) {
	pConn, dp, _, _ := rejectionConn(t)

	const seid = 407

	pConn.upf.ccEnabler = nil
	pConn.upf.datapath = &scriptedLIDeleteDP{liRefusingDP: dp, deletes: []deleteAnswer{deleteUnanswered}}

	if err := pConn.store.PutSession(liStoredSession(seid, "10.250.0.20")); err != nil {
		t.Fatal(err)
	}

	rsp, err := pConn.handleSessionModificationRequest(
		message.NewSessionModificationRequest(0, 0, seid, 1, 0, ie.NewRemoveFAR(ie.NewFARID(4))))
	if err != nil {
		t.Fatalf("the modification was refused: %v", err)
	}

	cause, err := rsp.(*message.SessionModificationResponse).Cause.Cause()
	if err != nil || cause != ie.CauseRequestAccepted {
		t.Errorf("the SMF was answered cause %d (%v), want accepted", cause, err)
	}
}

// TestATeardownThatRemovedTheDuplicationReportsNothing: the removal finished, late or not, so
// nothing was abandoned and the ADMF hears nothing.
func TestATeardownThatRemovedTheDuplicationReportsNothing(t *testing.T) {
	for _, tt := range []struct {
		name    string
		deletes []deleteAnswer
	}{
		{"removed at once", []deleteAnswer{deleteDone}},
		{"removed on the retry", []deleteAnswer{deleteUnfinished, deleteDone}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			pConn, reported, _ := teardownWithDuplicationTurnedOnLater(t, tt.deletes...)

			pConn.executeShutdown()

			if len(*reported) != 0 {
				t.Errorf("a teardown whose removal finished reported %v", *reported)
			}
		})
	}
}

// TestATeardownOfAnUntaskedSessionReportsNothing: a refused or unanswered delete of a session no
// warrant ever covered is the datapath's business, not the ADMF's -- reading the record must not
// turn routine PFCP churn into LI faults. A refused one is not retried; an unanswered one did not
// finish and is retried once, as for any session.
func TestATeardownOfAnUntaskedSessionReportsNothing(t *testing.T) {
	for _, tc := range []struct {
		answer deleteAnswer
		asks   int
	}{{deleteRefused, 1}, {deleteUnanswered, 2}} {
		answer := tc.answer

		pConn, dp, _, reported := rejectionConn(t)

		pConn.Conn = teardownConn(t, nil).Conn
		pConn.shutdown = make(chan struct{})
		pConn.InstrumentPFCP = noopMetrics{}
		scripted := &scriptedLIDeleteDP{liRefusingDP: dp, deletes: []deleteAnswer{answer}}
		pConn.upf.datapath = scripted

		s := unmarkedSession(teardownSEID, testUEIPv4)
		s.metrics = &metrics.Session{}

		if err := pConn.store.PutSession(s); err != nil {
			t.Fatal(err)
		}

		pConn.executeShutdown()

		if len(*reported) != 0 {
			t.Errorf("%+v: a removal of a session no warrant covered reported %v", answer, *reported)
		}

		if n := scripted.deletesAsked(); n != tc.asks {
			t.Errorf("%+v: an untasked session's removal was asked %d times, want %d", answer, n, tc.asks)
		}
	}
}

// The two reports differ only in what they say happened, and an operator acts on that: a
// refusal and a removal that ran out of time point at different faults.
const (
	refusedWording     = "did not accept the removal of a duplication rule"
	unconfirmedWording = "did not confirm the removal of a duplication rule"
)

func assertOneAbandonedReport(t *testing.T, reported, described []string, what, wording string) {
	t.Helper()

	if len(reported) != 1 {
		t.Fatalf("%s of a duplicating session reported %v, want exactly one %q: the session "+
			"is forgotten and its rules may still be copying a subscriber's traffic with "+
			"nothing able to stop them", what, reported, x1.NEIssueDuplicationRefused)
	}

	if reported[0] != x1.NEIssueDuplicationRefused {
		t.Errorf("%s reported %q, want %q", what, reported[0], x1.NEIssueDuplicationRefused)
	}

	if !strings.Contains(described[0], wording) {
		t.Errorf("%s was described as %q, want it to say it %q", what, described[0], wording)
	}
}
