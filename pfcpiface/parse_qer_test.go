// SPDX-License-Identifier: Apache-2.0
// Copyright 2022-present Open Networking Foundation

package pfcpiface

import (
	"reflect"
	"testing"

	pfcpsimLib "github.com/omec-project/pfcpsim/pkg/pfcpsim/session"
	"github.com/wmnsk/go-pfcp/ie"
	"github.com/wmnsk/go-pfcp/message"
)

type qerTestCase struct {
	input       *ie.IE
	expected    *qer
	description string
}

func TestParseQER(t *testing.T) {
	FSEID := uint64(100)

	for _, scenario := range []qerTestCase{
		{
			input: pfcpsimLib.NewQERBuilder().
				WithID(999).
				WithMethod(pfcpsimLib.Create).
				WithQFI(0x09).Build(),
			expected: &qer{
				qerID: 999,
				qfi:   0x09,
				fseID: FSEID,
			},
			description: "Valid Create QER input",
		},
		{
			input: ie.NewCreateQER(
				ie.NewQERID(999),
				ie.NewGateStatus(ie.GateStatusClosed, ie.GateStatusOpen),
				ie.NewMBR(100, 200),
			),
			expected: &qer{
				qerID:    999,
				ulStatus: ie.GateStatusClosed,
				dlStatus: ie.GateStatusOpen,
				ulMbr:    100,
				dlMbr:    200,
				fseID:    FSEID,
			},
			description: "Valid Create QER input without QFI or GBR (non-GBR flow)",
		},
	} {
		t.Run(scenario.description, func(t *testing.T) {
			mockQER := &qer{}

			err := mockQER.parseQER(scenario.input, FSEID)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			if !reflect.DeepEqual(mockQER, scenario.expected) {
				t.Errorf("expected %+v, got %+v", scenario.expected, mockQER)
			}
		})
	}
}

// A Create QER is refused for a missing mandatory IE or one it cannot decode, and the
// refusal names the IE: TS 29.244 clause 7.6 answers "Mandatory IE missing" or "Mandatory
// IE incorrect", with the IE's type as the Offending IE.
func TestParseQERShouldError(t *testing.T) {
	FSEID := uint64(100)

	for _, scenario := range []struct {
		input         *ie.IE
		wantCause     uint8
		wantOffending uint16
		description   string
	}{
		{
			input: ie.NewCreateQER(
				ie.NewQFI(64),
				ie.NewGateStatus(0, 0),
				ie.NewMBR(0, 1),
				ie.NewGBR(2, 3),
			),
			wantCause:     ie.CauseMandatoryIEMissing,
			wantOffending: ie.QERID,
			description:   "Invalid QER input: no QER ID provided",
		},
		{
			input: ie.NewCreateQER(
				ie.NewQERID(999),
				ie.NewMBR(0, 1),
			),
			wantCause:     ie.CauseMandatoryIEMissing,
			wantOffending: ie.GateStatus,
			description:   "Invalid QER input: no Gate Status provided",
		},
		{
			input: ie.NewCreateQER(
				ie.NewQERID(999),
				openGates(),
				ie.New(ie.MBR, []byte{0, 0, 1}),
			),
			wantCause:     ie.CauseMandatoryIEIncorrect,
			wantOffending: ie.MBR,
			description:   "Invalid QER input: malformed MBR",
		},
		{
			input:         ie.NewUpdateQER(ie.NewQERID(999), openGates()),
			wantCause:     ie.CauseMandatoryIEIncorrect,
			wantOffending: ie.CreateQER,
			description:   "Invalid QER input: an Update QER is not a Create QER",
		},
	} {
		t.Run(scenario.description, func(t *testing.T) {
			mockQER := &qer{}

			err := mockQER.parseQER(scenario.input, FSEID)
			if err == nil {
				t.Fatal("expected an error, but got nil")
			}

			assertInvalidIE(t, err, scenario.wantCause, scenario.wantOffending)

			if !reflect.DeepEqual(mockQER, &qer{}) {
				t.Errorf("a refused QER was written: %+v", mockQER)
			}
		})
	}
}

// assertInvalidIE checks the cause a refusal for err is answered with, and the Offending
// IE it carries.
func assertInvalidIE(t *testing.T, err error, wantCause uint8, wantOffending uint16) {
	t.Helper()

	if cause := refusalCause(err); cause != wantCause {
		t.Errorf("%v is answered with cause %d, expected %d", err, cause, wantCause)
	}

	assertOffendingIE(t, offendingIE(err), wantOffending)
}

func TestParseQERUpdateRecordsOnlyTheFieldsItCarries(t *testing.T) {
	u, err := parseQERUpdate(ie.NewUpdateQER(ie.NewQERID(7), ie.NewMBR(300, 400)))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	want := qerUpdate{values: qer{qerID: 7, ulMbr: 300, dlMbr: 400}, fields: qerFields{mbr: true}}
	if u != want {
		t.Fatalf("expected %+v, got %+v", want, u)
	}
}

// A repeated IE is read once, from its first copy: TS 29.244 clause 7.6.10 has the later
// ones ignored, so they neither override it nor refuse the QER when malformed.
func TestParseQERReadsOnlyTheFirstOfARepeatedIE(t *testing.T) {
	var q qer

	err := q.parseQER(ie.NewCreateQER(
		ie.NewQERID(7),
		ie.NewGateStatus(ie.GateStatusClosed, ie.GateStatusClosed),
		ie.NewMBR(100, 200),
		ie.NewQERID(8),
		ie.NewGateStatus(ie.GateStatusOpen, ie.GateStatusOpen),
		ie.New(ie.MBR, []byte{1}),
	), 1)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	want := qer{
		qerID:    7,
		ulStatus: ie.GateStatusClosed,
		dlStatus: ie.GateStatusClosed,
		ulMbr:    100,
		dlMbr:    200,
		fseID:    1,
	}
	if q != want {
		t.Fatalf("expected %+v, got %+v", want, q)
	}
}

func TestParseQERUpdateShouldError(t *testing.T) {
	for _, scenario := range []struct {
		input         *ie.IE
		wantCause     uint8
		wantOffending uint16
		description   string
	}{
		{
			ie.NewUpdateQER(ie.NewMBR(300, 400)),
			ie.CauseMandatoryIEMissing, ie.QERID, "no QER ID provided",
		},
		{
			ie.NewUpdateQER(ie.NewQERID(7), ie.New(ie.GBR, []byte{1})),
			ie.CauseMandatoryIEIncorrect, ie.GBR, "malformed GBR",
		},
		{
			ie.NewCreateQER(ie.NewQERID(7), ie.NewGateStatus(0, 0)),
			ie.CauseMandatoryIEIncorrect, ie.UpdateQER, "a Create QER is not an Update QER",
		},
	} {
		t.Run(scenario.description, func(t *testing.T) {
			_, err := parseQERUpdate(scenario.input)
			if err == nil {
				t.Fatal("expected an error, but got nil")
			}

			assertInvalidIE(t, err, scenario.wantCause, scenario.wantOffending)
		})
	}
}

// An Update QER carries only what changes (TS 29.244 Table 7.5.4.5-1, NOTE 1): the fields it
// leaves out keep their values. Read as replacing the rule, an update raising the MBR of
// a QER the control plane closed would open its gates, and one closing the gates would
// lift its MBR.
func TestQERUpdateKeepsTheFieldsItLeavesOut(t *testing.T) {
	stored := qer{
		qerID:    7,
		qosLevel: SessionQos,
		qfi:      9,
		ulStatus: ie.GateStatusClosed,
		dlStatus: ie.GateStatusClosed,
		ulMbr:    100,
		dlMbr:    200,
		ulGbr:    10,
		dlGbr:    20,
		fseID:    1,
		fseidIP:  2,

		quotaClosed:          true,
		quotaGateUnconfirmed: true,
	}

	for _, tc := range []struct {
		name   string
		update *ie.IE
		want   func(q *qer)
	}{
		{
			"an MBR alone keeps the gates closed",
			ie.NewUpdateQER(ie.NewQERID(7), ie.NewMBR(300, 400)),
			func(q *qer) { q.ulMbr, q.dlMbr = 300, 400 },
		},
		{
			"a gate status alone keeps the MBR and GBR",
			ie.NewUpdateQER(ie.NewQERID(7), ie.NewGateStatus(ie.GateStatusOpen, ie.GateStatusClosed)),
			func(q *qer) { q.ulStatus = ie.GateStatusOpen },
		},
		{
			"a GBR and QFI alone",
			ie.NewUpdateQER(ie.NewQERID(7), ie.NewGBR(30, 40), ie.NewQFI(5)),
			func(q *qer) { q.ulGbr, q.dlGbr, q.qfi = 30, 40, 5 },
		},
		{
			"no field changes nothing",
			ie.NewUpdateQER(ie.NewQERID(7)),
			func(*qer) {},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u, err := parseQERUpdate(tc.update)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			want := stored
			tc.want(&want)

			if got := u.applyTo(stored); got != want {
				t.Fatalf("expected %+v, got %+v", want, got)
			}
		})
	}
}

// The handlers, end to end: an establishment whose Create QER has no Gate Status is
// refused with "Mandatory IE missing" naming the Gate Status (TS 29.244 clause 7.6), and
// a modification whose Update QER only raises the MBR leaves the gates the control plane
// closed closed.
func TestACreateQERWithoutGateStatusIsRefused(t *testing.T) {
	pConn := establishingConn(t, nil)

	seres := rejectEstablishment(t, pConn, ie.CauseMandatoryIEMissing,
		corePDR(downlinkPDRID, firstUEAddress, ie.NewQERID(applicationQERID)),
		downlinkFAR(),
		ie.NewCreateQER(ie.NewQERID(applicationQERID), ie.NewMBR(lowerMBR, lowerMBR)),
	)

	assertOffendingIE(t, seres.OffendingIE, ie.GateStatus)
}

// A modification is refused the same way, for an Update QER without its QER ID or a
// Create QER whose MBR cannot be decoded.
func TestAModificationWithAnInvalidQERNamesTheOffendingIE(t *testing.T) {
	for _, tc := range []struct {
		name          string
		qer           *ie.IE
		wantCause     uint8
		wantOffending uint16
	}{
		{
			"an Update QER without QER ID", ie.NewUpdateQER(ie.NewMBR(higherMBR, higherMBR)),
			ie.CauseMandatoryIEMissing, ie.QERID,
		},
		{
			"a Create QER with a malformed MBR",
			ie.NewCreateQER(ie.NewQERID(applicationQERID), openGates(), ie.New(ie.MBR, []byte{1})),
			ie.CauseMandatoryIEIncorrect, ie.MBR,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pConn := establishingConn(t, nil)
			localSEID := establishStaticSession(t, pConn,
				corePDR(downlinkPDRID, firstUEAddress), downlinkFAR())

			rsp, err := pConn.handleSessionModificationRequest(
				message.NewSessionModificationRequest(0, 0, localSEID, nextTestSeq(), 0, tc.qer))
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

			cause, err := smres.Cause.Cause()
			if err != nil {
				t.Fatalf("could not read the Cause of the rejection: %v", err)
			}

			if cause != tc.wantCause {
				t.Fatalf("the modification was refused with cause %d, expected %d", cause, tc.wantCause)
			}

			assertOffendingIE(t, smres.OffendingIE, tc.wantOffending)
		})
	}
}

// assertOffendingIE checks that a response names the IE of type want as offending.
func assertOffendingIE(t *testing.T, offending *ie.IE, want uint16) {
	t.Helper()

	if offending == nil {
		t.Fatal("the rejection carries no Offending IE")
	}

	if got, err := offending.OffendingIE(); err != nil || got != want {
		t.Fatalf("the rejection names IE type %d as offending (%v), expected %d", got, err, want)
	}
}

func TestAnUpdateQERRaisingTheMBRKeepsClosedGatesClosed(t *testing.T) {
	pConn := establishingConn(t, nil)
	localSEID := establishStaticSession(t, pConn,
		corePDR(downlinkPDRID, firstUEAddress, ie.NewQERID(applicationQERID)),
		downlinkFAR(),
		ie.NewCreateQER(ie.NewQERID(applicationQERID),
			ie.NewGateStatus(ie.GateStatusClosed, ie.GateStatusClosed), ie.NewMBR(lowerMBR, lowerMBR)),
	)

	rsp, err := pConn.handleSessionModificationRequest(message.NewSessionModificationRequest(
		0, 0, localSEID, nextTestSeq(), 0,
		ie.NewUpdateQER(ie.NewQERID(applicationQERID), ie.NewMBR(higherMBR, higherMBR))))
	if err != nil {
		t.Fatalf("modification refused: %v", err)
	}

	smres, ok := rsp.(*message.SessionModificationResponse)
	if !ok {
		t.Fatalf("expected a Session Modification Response, got %T", rsp)
	}

	assertAccepted(t, smres.Cause, "modification")

	q := storedSession(t, pConn, localSEID).qers[0]
	if q.ulStatus != ie.GateStatusClosed || q.dlStatus != ie.GateStatusClosed {
		t.Fatalf("the stored QER's gates are %d/%d after an update that did not name them, "+
			"expected both closed", q.ulStatus, q.dlStatus)
	}

	if q.ulMbr != higherMBR || q.dlMbr != higherMBR {
		t.Fatalf("the stored QER's MBR is %d/%d, expected the updated %d",
			q.ulMbr, q.dlMbr, higherMBR)
	}
}

// openGates is the Gate Status every Create QER must carry, with both gates open.
func openGates() *ie.IE {
	return ie.NewGateStatus(ie.GateStatusOpen, ie.GateStatusOpen)
}

// A modification that updates a QER the session does not hold is refused (TS 29.244
// clause 6.3.3.3) with "Rule creation/modification Failure" naming the QER as the Failed
// Rule ID (Table 7.5.5.1-1), and the session is left as it was: the update of the QER it
// does hold, earlier in the same message, is not kept.
func TestAnUpdateOfAnUnknownQERIsRefused(t *testing.T) {
	const unknownQERID = applicationQERID + 40

	pConn := establishingConn(t, nil)
	localSEID := establishStaticSession(t, pConn,
		corePDR(downlinkPDRID, firstUEAddress, ie.NewQERID(applicationQERID)),
		downlinkFAR(),
		ie.NewCreateQER(ie.NewQERID(applicationQERID), openGates(), ie.NewMBR(lowerMBR, lowerMBR)),
	)

	refuseUnknownRule(t, pConn, localSEID, ie.RuleIDTypeQER, unknownQERID,
		ie.NewUpdateQER(ie.NewQERID(applicationQERID), ie.NewMBR(higherMBR, higherMBR)),
		ie.NewUpdateQER(ie.NewQERID(unknownQERID), ie.NewMBR(higherMBR, higherMBR)))

	if q := storedSession(t, pConn, localSEID).qers[0]; q.ulMbr != lowerMBR || q.dlMbr != lowerMBR {
		t.Fatalf("the stored QER's MBR is %d/%d after a refused modification, expected %d",
			q.ulMbr, q.dlMbr, lowerMBR)
	}
}
