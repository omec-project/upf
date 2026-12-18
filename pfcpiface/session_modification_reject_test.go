// SPDX-FileCopyrightText: 2026 Forsway Scandinavia AB
// SPDX-License-Identifier: Apache-2.0

package pfcpiface

import (
	"errors"
	"net"
	"slices"
	"testing"

	"github.com/wmnsk/go-pfcp/ie"
	"github.com/wmnsk/go-pfcp/message"
)

// A Session Modification Request is parsed rule by rule into the session the store
// already holds, and any rule that fails to parse refuses the whole message. The
// control plane is then told the session is unchanged -- so the store has to say the
// same thing.

const (
	establishedPrecedence = 0
	modifiedPrecedence    = 42
	secondPDRID           = downlinkPDRID + 1
	unknownFARID          = 99
	testRemoteSEID        = 0xC0FFEE
	applicationQERID      = 1
	sessionQERID          = 2
	lowerMBR              = 100
	higherMBR             = 200
	highestMBR            = 300
	firstUEAddress        = "10.250.0.1"
	secondUEAddress       = "10.250.0.2"
	thirdUEAddress        = "10.250.0.3"
)

// corePDR is a downlink PDR whose UE address the control plane assigned, so nothing in
// this file depends on the UPF's address pool.
func corePDR(pdrID uint16, ueAddress string, extra ...*ie.IE) *ie.IE {
	ies := []*ie.IE{
		ie.NewPDRID(pdrID),
		ie.NewPrecedence(establishedPrecedence),
		ie.NewPDI(
			ie.NewSourceInterface(ie.SrcInterfaceCore),
			ie.NewUEIPAddress(0x2, ueAddress, "", 0, 0),
		),
		ie.NewFARID(downlinkFARID),
	}

	return ie.NewCreatePDR(append(ies, extra...)...)
}

// establishStaticSession establishes a session with the given rules and returns the
// local SEID the store is keyed by.
func establishStaticSession(t *testing.T, pConn *PFCPConn, rules ...*ie.IE) uint64 {
	t.Helper()

	ies := []*ie.IE{
		ie.NewNodeID("", "", testRemoteNodeID),
		ie.NewFSEID(testRemoteSEID, net.ParseIP("127.0.0.1"), nil),
	}
	ies = append(ies, rules...)

	rsp, err := pConn.handleSessionEstablishmentRequest(
		message.NewSessionEstablishmentRequest(0, 0, 0, 1, 0, ies...))
	if err != nil {
		t.Fatalf("establishment refused: %v", err)
	}

	seres, ok := rsp.(*message.SessionEstablishmentResponse)
	if !ok {
		t.Fatalf("expected a Session Establishment Response, got %T", rsp)
	}

	assertAccepted(t, seres.Cause, "establishment")

	fseid, err := seres.UPFSEID.FSEID()
	if err != nil {
		t.Fatalf("could not read the UP F-SEID: %v", err)
	}

	return fseid.SEID
}

// refuseModification sends a modification that must be refused at the parse loop the
// caller names.
//
// The error alone does not say where the refusal came from: the session lookup's wraps
// the same errNotFound a Remove of an absent rule does. What separates them is the
// response -- the lookup answers "Session context not found" under SEID 0, every return
// after it the cause refusalCause gives its error under the session's SEID: "Rule
// creation/modification Failure" for a rule the session does not hold, "Mandatory IE
// missing" or "Mandatory IE incorrect" for a rule an IE of which is missing or malformed,
// "Request rejected" otherwise. Both are asserted, because a test whose fixture stopped
// reaching the loops would otherwise find the store unchanged for the wrong reason and
// pass.
func refuseModification(t *testing.T, pConn *PFCPConn, localSEID uint64, at error, ies ...*ie.IE) {
	t.Helper()

	rsp, refusal := pConn.handleSessionModificationRequest(
		message.NewSessionModificationRequest(0, 0, localSEID, nextTestSeq(), 0, ies...))
	if refusal == nil {
		t.Fatal("the modification was accepted, so this test proves nothing")
	}

	if !errors.Is(refusal, at) {
		t.Fatalf("the modification was refused with %q, expected a refusal at %q", refusal, at)
	}

	smres, ok := rsp.(*message.SessionModificationResponse)
	if !ok {
		t.Fatalf("expected a Session Modification Response, got %T", rsp)
	}

	if smres.SEID() != testRemoteSEID {
		t.Fatalf("the rejection carries SEID %#x, expected %#x; the handler refused the "+
			"message before it found the session, so it reached none of the parse loops",
			smres.SEID(), uint64(testRemoteSEID))
	}

	if smres.Cause == nil {
		t.Fatal("the rejection carries no Cause IE")
	}

	cause, err := smres.Cause.Cause()
	if err != nil {
		t.Fatalf("could not read the Cause of the rejection: %v", err)
	}

	if want := refusalCause(refusal); cause != want || cause == ie.CauseSessionContextNotFound {
		t.Fatalf("the modification was refused with cause %d, expected %d", cause, want)
	}
}

// TestAModificationOfAnUnknownSessionIsAnsweredContextNotFound: 29.244 clause 7.2.2.4.2
// answers a message for a session the node has no context for with "Session context not
// found" under header SEID 0.
func TestAModificationOfAnUnknownSessionIsAnsweredContextNotFound(t *testing.T) {
	pConn := establishingConn(t, nil)
	localSEID := establishStaticSession(t, pConn,
		corePDR(downlinkPDRID, firstUEAddress), downlinkFAR())

	rsp, err := pConn.handleSessionModificationRequest(
		message.NewSessionModificationRequest(0, 0, localSEID+1, 2, 0))
	if !errors.Is(err, errNotFound) {
		t.Fatalf("a modification of a session this UPF does not hold was refused with %v, "+
			"expected a not-found error", err)
	}

	smres, ok := rsp.(*message.SessionModificationResponse)
	if !ok {
		t.Fatalf("expected a Session Modification Response, got %T", rsp)
	}

	if smres.SEID() != 0 {
		t.Fatalf("the response carries SEID %#x, expected 0", smres.SEID())
	}

	if smres.Cause == nil {
		t.Fatal("the response carries no Cause IE")
	}

	cause, err := smres.Cause.Cause()
	if err != nil {
		t.Fatalf("could not read the Cause of the response: %v", err)
	}

	if cause != ie.CauseSessionContextNotFound {
		t.Fatalf("the modification was answered with cause %d, expected %d",
			cause, ie.CauseSessionContextNotFound)
	}
}

func storedSession(t *testing.T, pConn *PFCPConn, localSEID uint64) PFCPSession {
	t.Helper()

	session, ok := pConn.store.GetSession(localSEID)
	if !ok {
		t.Fatal("the session is not in the store")
	}

	return session
}

// TestARefusedModificationDoesNotApplyTheUpdatesItParsed covers the update loops. The
// PDR and the FAR parse and are applied; the QER after them carries no QER ID, so the
// message is refused before any of it reaches the datapath.
func TestARefusedModificationDoesNotApplyTheUpdatesItParsed(t *testing.T) {
	pConn := establishingConn(t, nil)
	localSEID := establishStaticSession(t, pConn,
		corePDR(downlinkPDRID, firstUEAddress), downlinkFAR())

	refuseModification(t, pConn, localSEID, ie.ErrIENotFound,
		ie.NewUpdatePDR(
			ie.NewPDRID(downlinkPDRID),
			ie.NewPrecedence(modifiedPrecedence),
			ie.NewPDI(
				ie.NewSourceInterface(ie.SrcInterfaceCore),
				ie.NewUEIPAddress(0x2, firstUEAddress, "", 0, 0),
			),
			ie.NewFARID(downlinkFARID),
		),
		ie.NewUpdateFAR(ie.NewFARID(downlinkFARID), ie.NewApplyAction(ActionDrop)),
		// No QER ID: parseQER fails on the first field it reads.
		ie.NewUpdateQER(ie.NewQFI(1)),
	)

	session := storedSession(t, pConn, localSEID)

	if len(session.pdrs) != 1 || len(session.fars) != 1 {
		t.Fatalf("expected the session's 1 PDR and 1 FAR, got %d and %d",
			len(session.pdrs), len(session.fars))
	}

	if session.pdrs[0].precedence != establishedPrecedence {
		t.Fatalf("the stored PDR has precedence %d, expected %d; the refused "+
			"modification was applied to the session the UPF says it did not change",
			session.pdrs[0].precedence, establishedPrecedence)
	}

	if session.fars[0].applyAction != ActionForward {
		t.Fatalf("the stored FAR applies action %d, expected %d; the refused "+
			"modification was applied to the session the UPF says it did not change",
			session.fars[0].applyAction, ActionForward)
	}
}

// TestARefusedModificationDoesNotRemoveTheRulesItParsed covers the removal loops, which
// splice the session's slice rather than assigning into it. Two PDRs are needed for the
// splice to move anything: removing the only one leaves the array untouched. The refusal
// has to come after the loops have run, so it is the datapath's rejection of the deletion
// batch they build.
func TestARefusedModificationDoesNotRemoveTheRulesItParsed(t *testing.T) {
	pConn := establishingConn(t, nil)
	localSEID := establishStaticSession(t, pConn,
		corePDR(downlinkPDRID, firstUEAddress),
		corePDR(secondPDRID, secondUEAddress), downlinkFAR())

	pConn.upf.Datapath = &recordingDP{refuseNextDelete: true}

	refuseModification(t, pConn, localSEID, ErrWriteToDatapath,
		ie.NewRemovePDR(ie.NewPDRID(downlinkPDRID)))

	session := storedSession(t, pConn, localSEID)

	if len(session.pdrs) != 2 {
		t.Fatalf("expected the session's 2 PDRs, got %d", len(session.pdrs))
	}

	for i, want := range []uint32{downlinkPDRID, secondPDRID} {
		if session.pdrs[i].pdrID != want {
			t.Fatalf("stored PDR %d has ID %d, expected %d; the refused modification "+
				"removed a rule from the session the UPF says it did not change",
				i, session.pdrs[i].pdrID, want)
		}
	}
}

// TestARefusedModificationDoesNotReorderAStoredQERList covers the one field of a rule
// that is a slice of its own. MarkSessionQer moves the session QER to the end of every
// PDR's QER list, in place, and a modification that changes which QER that is reorders
// the list of a PDR the message never mentioned.
func TestARefusedModificationDoesNotReorderAStoredQERList(t *testing.T) {
	pConn := establishingConn(t, nil)
	localSEID := establishStaticSession(t, pConn,
		corePDR(downlinkPDRID, firstUEAddress,
			ie.NewQERID(applicationQERID), ie.NewQERID(sessionQERID)),
		downlinkFAR(),
		ie.NewCreateQER(ie.NewQERID(applicationQERID), openGates(), ie.NewMBR(lowerMBR, lowerMBR)),
		ie.NewCreateQER(ie.NewQERID(sessionQERID), openGates(), ie.NewMBR(higherMBR, higherMBR)),
	)

	// The session QER is the one with the larger MBR, so raising the other one's makes
	// it the session QER instead -- and MarkSessionQer then has a list to reorder.
	refuseModification(t, pConn, localSEID, errNotFound,
		ie.NewUpdateQER(ie.NewQERID(applicationQERID), ie.NewMBR(highestMBR, highestMBR)),
		// A FAR the session does not hold, which the handler refuses.
		ie.NewRemoveFAR(ie.NewFARID(unknownFARID)),
	)

	session := storedSession(t, pConn, localSEID)

	if len(session.pdrs) != 1 {
		t.Fatalf("expected the session's 1 PDR, got %d", len(session.pdrs))
	}

	want := []uint32{applicationQERID, sessionQERID}
	if !slices.Equal(session.pdrs[0].qerIDList, want) {
		t.Fatalf("the stored PDR's QER list is %v, expected %v; the refused "+
			"modification reordered a rule the UPF says it did not change",
			session.pdrs[0].qerIDList, want)
	}

	if session.qers[0].ulMbr != lowerMBR {
		t.Fatalf("the stored QER has an uplink MBR of %d, expected %d; the refused "+
			"modification was applied to the session the UPF says it did not change",
			session.qers[0].ulMbr, lowerMBR)
	}
}

// TestAnUpdatePDRWithoutQERIDsKeepsThePDRsQERs: an Update PDR carries QER IDs only when
// the PDR's QERs change (TS 29.244 clause 7.5.4.2). A control plane that restates the
// downlink PDR without them once the access tunnel is known, as free5GC does, leaves the
// PDR applying the QERs it had. Losing them wrote the PDR with QER ID 0, and every
// downlink packet missed the application QER table (omec-project/upf#873).
func TestAnUpdatePDRWithoutQERIDsKeepsThePDRsQERs(t *testing.T) {
	dp := &recordingDP{}
	pConn := establishingConn(t, nil)
	pConn.upf.Datapath = dp

	localSEID := establishStaticSession(t, pConn,
		corePDR(downlinkPDRID, firstUEAddress,
			ie.NewQERID(applicationQERID), ie.NewQERID(sessionQERID)),
		downlinkFAR(),
		ie.NewCreateQER(ie.NewQERID(applicationQERID), openGates(), ie.NewMBR(lowerMBR, lowerMBR)),
		ie.NewCreateQER(ie.NewQERID(sessionQERID), openGates(), ie.NewMBR(higherMBR, higherMBR)),
	)

	dp.calls = nil

	rsp, err := pConn.handleSessionModificationRequest(message.NewSessionModificationRequest(
		0, 0, localSEID, nextTestSeq(), 0,
		ie.NewUpdatePDR(
			ie.NewPDRID(downlinkPDRID),
			ie.NewPrecedence(establishedPrecedence),
			ie.NewPDI(
				ie.NewSourceInterface(ie.SrcInterfaceCore),
				ie.NewUEIPAddress(0x2, firstUEAddress, "", 0, 0),
			),
			ie.NewFARID(downlinkFARID),
		)))
	if err != nil {
		t.Fatalf("modification refused: %v", err)
	}

	smres, ok := rsp.(*message.SessionModificationResponse)
	if !ok {
		t.Fatalf("expected a Session Modification Response, got %T", rsp)
	}

	assertAccepted(t, smres.Cause, "modification")

	want := []uint32{applicationQERID, sessionQERID}
	if got := storedSession(t, pConn, localSEID).pdrs[0].qerIDList; !slices.Equal(got, want) {
		t.Fatalf("the stored PDR's QER list is %v after an Update PDR that named no QER, "+
			"expected %v", got, want)
	}

	var written []pdr
	for _, c := range dp.calls {
		if c.method == upfMsgTypeMod {
			written = append(written, c.updated.pdrs...)
		}
	}

	if len(written) != 1 {
		t.Fatalf("the modification wrote %d PDRs, expected the 1 it updated: %v", len(written), written)
	}

	if got := firstQERID(written[0]); got != applicationQERID {
		t.Fatalf("the updated PDR was written with QER ID %d, expected the application QER %d: "+
			"its packets would miss the application QER table", got, applicationQERID)
	}
}

// TestAnUpdatePDRWithAnIEThatDoesNotDecodeIsRefused: a modification whose Update PDR
// carries an Outer Header Removal or a QER ID that does not decode is refused with
// "Mandatory IE incorrect" naming that IE (TS 29.244 clause 7.6.8), and the session keeps
// the PDR as it was.
func TestAnUpdatePDRWithAnIEThatDoesNotDecodeIsRefused(t *testing.T) {
	for name, bad := range map[string]*ie.IE{
		"Outer Header Removal": ie.New(ie.OuterHeaderRemoval, nil),
		"QER ID":               ie.New(ie.QERID, []byte{1}),
	} {
		t.Run(name, func(t *testing.T) {
			pConn := establishingConn(t, nil)
			localSEID := establishStaticSession(t, pConn,
				corePDR(downlinkPDRID, firstUEAddress, ie.NewQERID(applicationQERID)),
				downlinkFAR(),
				ie.NewCreateQER(ie.NewQERID(applicationQERID), openGates(), ie.NewMBR(lowerMBR, lowerMBR)),
			)

			rsp, err := pConn.handleSessionModificationRequest(message.NewSessionModificationRequest(
				0, 0, localSEID, nextTestSeq(), 0,
				ie.NewUpdatePDR(ie.NewPDRID(downlinkPDRID), ie.NewPrecedence(modifiedPrecedence), bad)))
			if err == nil {
				t.Fatal("the modification was accepted")
			}

			smres, ok := rsp.(*message.SessionModificationResponse)
			if !ok {
				t.Fatalf("expected a Session Modification Response, got %T", rsp)
			}

			if smres.Cause == nil {
				t.Fatal("the rejection carries no Cause IE")
			}

			if cause, err := smres.Cause.Cause(); err != nil || cause != ie.CauseMandatoryIEIncorrect {
				t.Fatalf("the modification was refused with cause %d (%v), expected Mandatory IE incorrect",
					cause, err)
			}

			assertOffendingIE(t, smres.OffendingIE, bad.Type)

			p := storedSession(t, pConn, localSEID).pdrs[0]
			if p.precedence != establishedPrecedence || !slices.Equal(p.qerIDList, []uint32{applicationQERID}) {
				t.Fatalf("the stored PDR is %v after a refused modification, expected it unchanged", p)
			}
		})
	}
}

// TestAnUpdatePDRStoppingEveryQERIsRefused: a QER ID with a length of 0 asks the UPF to
// stop applying QERs to the PDR (TS 29.244 clause 5.6.3), but the datapath drops a PDR's
// packets without an application QER. The modification is refused with "Rule
// creation/modification Failure" naming the PDR, and the PDR keeps its QERs, rather than
// the UPF acknowledging an update whose traffic it then drops.
func TestAnUpdatePDRStoppingEveryQERIsRefused(t *testing.T) {
	pConn := establishingConn(t, nil)
	localSEID := establishStaticSession(t, pConn,
		corePDR(downlinkPDRID, firstUEAddress, ie.NewQERID(applicationQERID)),
		downlinkFAR(),
		ie.NewCreateQER(ie.NewQERID(applicationQERID), openGates(), ie.NewMBR(lowerMBR, lowerMBR)),
	)

	rsp, err := pConn.handleSessionModificationRequest(message.NewSessionModificationRequest(
		0, 0, localSEID, nextTestSeq(), 0,
		ie.NewUpdatePDR(ie.NewPDRID(downlinkPDRID), ie.New(ie.QERID, nil))))
	if !errors.Is(err, errPDRNotProgrammable) {
		t.Fatalf("the modification was answered with %v, expected a refusal of the PDR", err)
	}

	smres, ok := rsp.(*message.SessionModificationResponse)
	if !ok {
		t.Fatalf("expected a Session Modification Response, got %T", rsp)
	}

	if smres.Cause == nil {
		t.Fatal("the rejection carries no Cause IE")
	}

	if cause, err := smres.Cause.Cause(); err != nil || cause != ie.CauseRuleCreationModificationFailure {
		t.Fatalf("the modification was refused with cause %d (%v), expected %d",
			cause, err, ie.CauseRuleCreationModificationFailure)
	}

	if smres.FailedRuleID == nil {
		t.Fatal("the rejection carries no Failed Rule ID")
	}

	if typ, err := smres.FailedRuleID.RuleIDType(); err != nil || typ != ie.RuleIDTypePDR {
		t.Fatalf("the Failed Rule ID has type %d (%v), expected a PDR", typ, err)
	}

	if id, err := smres.FailedRuleID.FailedRuleID(); err != nil || id != downlinkPDRID {
		t.Fatalf("the Failed Rule ID is %d (%v), expected %d", id, err, downlinkPDRID)
	}

	want := []uint32{applicationQERID}
	if got := storedSession(t, pConn, localSEID).pdrs[0].qerIDList; !slices.Equal(got, want) {
		t.Fatalf("the stored PDR applies QERs %v after a refused update, expected %v", got, want)
	}
}

// TestAnUpdatePDRKeepsWhatItLeavesOut: an Update PDR carries Outer Header Removal, PDI and
// FAR ID only when they change (TS 29.244 clause 7.5.4.2). One that changes only the
// precedence of an uplink PDR leaves it matching the tunnel it did, removing the GTP-U
// header, and forwarding by the FAR it had -- in the session and in the datapath.
func TestAnUpdatePDRKeepsWhatItLeavesOut(t *testing.T) {
	const (
		uplinkPDRID = downlinkPDRID + 10
		uplinkTEID  = 0x1001
	)

	dp := &recordingDP{}
	pConn := establishingConn(t, nil)
	pConn.upf.Datapath = dp

	localSEID := establishStaticSession(t, pConn,
		ie.NewCreatePDR(
			ie.NewPDRID(uplinkPDRID),
			ie.NewPrecedence(establishedPrecedence),
			ie.NewPDI(
				ie.NewSourceInterface(ie.SrcInterfaceAccess),
				ie.NewFTEID(0x01, uplinkTEID, net.ParseIP("10.76.0.2"), nil, 0),
				ie.NewUEIPAddress(0x2, firstUEAddress, "", 0, 0),
			),
			ie.NewOuterHeaderRemoval(0, 0),
			ie.NewFARID(downlinkFARID),
			ie.NewQERID(applicationQERID),
		),
		downlinkFAR(),
		ie.NewCreateQER(ie.NewQERID(applicationQERID), openGates(), ie.NewMBR(lowerMBR, lowerMBR)),
	)

	established := storedSession(t, pConn, localSEID).pdrs[0]
	if established.needDecap != 1 || established.tunnelTEID != uplinkTEID {
		t.Fatalf("the established PDR is %v, expected one that removes the header of TEID %#x; "+
			"this test asserts nothing", established, uplinkTEID)
	}

	dp.calls = nil

	rsp, err := pConn.handleSessionModificationRequest(message.NewSessionModificationRequest(
		0, 0, localSEID, nextTestSeq(), 0,
		ie.NewUpdatePDR(ie.NewPDRID(uplinkPDRID), ie.NewPrecedence(modifiedPrecedence))))
	if err != nil {
		t.Fatalf("modification refused: %v", err)
	}

	smres, ok := rsp.(*message.SessionModificationResponse)
	if !ok {
		t.Fatalf("expected a Session Modification Response, got %T", rsp)
	}

	assertAccepted(t, smres.Cause, "modification")

	want := established
	want.precedence = modifiedPrecedence

	check := func(what string, got pdr) {
		t.Helper()

		if !sameRule(got, want) {
			t.Fatalf("%s is %v after an Update PDR that changed only its precedence, expected %v",
				what, got, want)
		}
	}

	check("the stored PDR", storedSession(t, pConn, localSEID).pdrs[0])

	var written []pdr
	for _, c := range dp.calls {
		if c.method == upfMsgTypeMod {
			written = append(written, c.updated.pdrs...)
		}
	}

	if len(written) != 1 {
		t.Fatalf("the modification wrote %d PDRs, expected the 1 it updated: %v", len(written), written)
	}

	check("the PDR written to the datapath", written[0])
}

// refuseUnknownRule sends a modification that names a rule the session does not hold, and
// asserts the refusal TS 29.244 clause 6.3.3.3 asks for: "Rule creation/modification
// Failure", with that rule as the Failed Rule ID (Table 7.5.5.1-1).
func refuseUnknownRule(t *testing.T, pConn *PFCPConn, localSEID uint64, ruleType uint8, ruleID uint32,
	ies ...*ie.IE,
) {
	t.Helper()

	rsp, err := pConn.handleSessionModificationRequest(
		message.NewSessionModificationRequest(0, 0, localSEID, nextTestSeq(), 0, ies...))
	if !errors.Is(err, errNotFound) {
		t.Fatalf("the modification was answered with %v, expected a refusal of the unknown rule", err)
	}

	smres, ok := rsp.(*message.SessionModificationResponse)
	if !ok {
		t.Fatalf("expected a Session Modification Response, got %T", rsp)
	}

	if smres.SEID() != testRemoteSEID {
		t.Fatalf("the rejection carries SEID %#x, expected %#x", smres.SEID(), uint64(testRemoteSEID))
	}

	if smres.Cause == nil {
		t.Fatal("the rejection carries no Cause IE")
	}

	if cause, err := smres.Cause.Cause(); err != nil || cause != ie.CauseRuleCreationModificationFailure {
		t.Fatalf("the modification was refused with cause %d (%v), expected %d",
			cause, err, ie.CauseRuleCreationModificationFailure)
	}

	if smres.FailedRuleID == nil {
		t.Fatal("the rejection carries no Failed Rule ID")
	}

	if typ, err := smres.FailedRuleID.RuleIDType(); err != nil || typ != ruleType {
		t.Fatalf("the Failed Rule ID has type %d (%v), expected %d", typ, err, ruleType)
	}

	if id, err := smres.FailedRuleID.FailedRuleID(); err != nil || id != ruleID {
		t.Fatalf("the Failed Rule ID is %d (%v), expected %d", id, err, ruleID)
	}
}

// TestAModificationOfAnUnknownRuleIsRefused: an Update or Remove naming a PDR, FAR, QER or
// URR the session does not hold refuses the whole message (TS 29.244 clause 6.3.3.3),
// rather than skipping the IE and accepting the rest. The PDR the same message creates
// first is not kept.
func TestAModificationOfAnUnknownRuleIsRefused(t *testing.T) {
	const (
		unknownPDRID = downlinkPDRID + 40
		unknownQERID = applicationQERID + 40
		unknownURRID = testURRID + 40
	)

	for _, tc := range []struct {
		name     string
		ruleType uint8
		ruleID   uint32
		named    *ie.IE
	}{
		{"Update unknown PDR", ie.RuleIDTypePDR, unknownPDRID, ie.NewUpdatePDR(
			ie.NewPDRID(unknownPDRID),
			ie.NewPrecedence(establishedPrecedence),
			ie.NewPDI(
				ie.NewSourceInterface(ie.SrcInterfaceCore),
				ie.NewUEIPAddress(0x2, thirdUEAddress, "", 0, 0),
			),
			ie.NewFARID(downlinkFARID),
		)},
		{
			"Update unknown FAR", ie.RuleIDTypeFAR, unknownFARID,
			ie.NewUpdateFAR(ie.NewFARID(unknownFARID), ie.NewApplyAction(ActionDrop)),
		},
		{
			"Update unknown QER", ie.RuleIDTypeQER, unknownQERID,
			ie.NewUpdateQER(ie.NewQERID(unknownQERID), ie.NewMBR(higherMBR, higherMBR)),
		},
		{
			"Update unknown URR", ie.RuleIDTypeURR, unknownURRID,
			ie.NewUpdateURR(ie.NewURRID(unknownURRID), ie.NewVolumeThreshold(volumeTOVOL, 5000, 0, 0)),
		},
		{"Remove unknown PDR", ie.RuleIDTypePDR, unknownPDRID, ie.NewRemovePDR(ie.NewPDRID(unknownPDRID))},
		{"Remove unknown FAR", ie.RuleIDTypeFAR, unknownFARID, ie.NewRemoveFAR(ie.NewFARID(unknownFARID))},
		{"Remove unknown QER", ie.RuleIDTypeQER, unknownQERID, ie.NewRemoveQER(ie.NewQERID(unknownQERID))},
		{"Remove unknown URR", ie.RuleIDTypeURR, unknownURRID, ie.NewRemoveURR(ie.NewURRID(unknownURRID))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pConn := reportingConn(t)
			localSEID := establishStaticSession(t, pConn,
				corePDR(downlinkPDRID, firstUEAddress, ie.NewQERID(applicationQERID)),
				downlinkFAR(),
				ie.NewCreateQER(ie.NewQERID(applicationQERID), openGates(), ie.NewMBR(lowerMBR, lowerMBR)),
				volumeURR(testURRID),
			)

			refuseUnknownRule(t, pConn, localSEID, tc.ruleType, tc.ruleID,
				corePDR(secondPDRID, secondUEAddress), tc.named)

			if pdrs := storedSession(t, pConn, localSEID).pdrs; len(pdrs) != 1 || pdrs[0].pdrID != downlinkPDRID {
				t.Fatalf("the session holds PDRs %v after a refused modification, expected only PDR %d",
					pdrs, downlinkPDRID)
			}
		})
	}
}

// TestTheRulesOfAModificationWithoutCPFSEIDKeepTheSessionsFSEIDIP: a modification that
// carries no CP F-SEID records the rules it creates and updates with the CP F-SEID IP the
// session already has, not with 0.
func TestTheRulesOfAModificationWithoutCPFSEIDKeepTheSessionsFSEIDIP(t *testing.T) {
	pConn := establishingConn(t, nil)
	localSEID := establishStaticSession(t, pConn,
		corePDR(downlinkPDRID, firstUEAddress), downlinkFAR())

	modifySession(t, pConn, localSEID,
		corePDR(secondPDRID, secondUEAddress, ie.NewQERID(applicationQERID)),
		ie.NewCreateFAR(
			ie.NewFARID(secondFARID),
			ie.NewApplyAction(ActionForward),
			ie.NewForwardingParameters(ie.NewDestinationInterface(ie.DstInterfaceCore)),
		),
		ie.NewCreateQER(ie.NewQERID(applicationQERID), openGates(), ie.NewMBR(lowerMBR, lowerMBR)),
		ie.NewUpdateFAR(ie.NewFARID(downlinkFARID), ie.NewApplyAction(ActionDrop)),
	)

	want := ip2int(net.ParseIP("127.0.0.1"))
	session := storedSession(t, pConn, localSEID)

	for _, p := range session.pdrs {
		if p.fseidIP != want {
			t.Errorf("PDR %d has F-SEID IP %v, expected %v", p.pdrID, int2ip(p.fseidIP), int2ip(want))
		}
	}

	for _, f := range session.fars {
		if f.fseidIP != want {
			t.Errorf("FAR %d has F-SEID IP %v, expected %v", f.farID, int2ip(f.fseidIP), int2ip(want))
		}
	}

	for _, q := range session.qers {
		if q.fseidIP != want {
			t.Errorf("QER %d has F-SEID IP %v, expected %v", q.qerID, int2ip(q.fseidIP), int2ip(want))
		}
	}

	if len(session.pdrs) != 2 || len(session.fars) != 2 || len(session.qers) != 1 {
		t.Fatalf("the session holds %d PDRs, %d FARs and %d QERs, expected 2, 2 and 1",
			len(session.pdrs), len(session.fars), len(session.qers))
	}
}
