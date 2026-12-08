// SPDX-License-Identifier: Apache-2.0
// Copyright 2020 Intel Corporation

package pfcpiface

import (
	"fmt"

	"github.com/omec-project/upf-epc/logger"
	"github.com/wmnsk/go-pfcp/ie"
)

var qosLevelName = map[QosLevel]string{
	ApplicationQos: "application",
	SessionQos:     "session",
}

type qer struct {
	qerID    uint32
	qosLevel QosLevel
	qfi      uint8
	ulStatus uint8
	dlStatus uint8
	ulMbr    uint64 // in kilobits/sec
	dlMbr    uint64 // in kilobits/sec
	ulGbr    uint64 // in kilobits/sec
	dlGbr    uint64 // in kilobits/sec
	fseID    uint64
	fseidIP  uint32

	// quotaClosed closes both gates for as long as a URR whose traffic the QER applies to
	// has exhausted its Volume Quota. It is this UPF's, not the control plane's: the
	// gate statuses above stay as the control plane set them, and the datapath drops the
	// traffic when either says so.
	quotaClosed bool
	// quotaGateUnconfirmed is set when the datapath did not confirm the last write of
	// quotaClosed: it may hold the gate either way, so the next applyQuotaGates writes it
	// again, whatever the URRs say. It is cleared when the gate is written, and set again
	// if that write does not finish.
	quotaGateUnconfirmed bool
}

// occupiesSameEntryAs reports whether both rules would land on the same datapath entry.
//
// A QER's level picks the table delQER removes it from (bess.go): the application and
// session QERs are separate lookups. The application key is the session and the rule's
// own ID; the session key is the session alone. An update changes neither, so the level
// is the only way a QER can move.
func (q qer) occupiesSameEntryAs(other qer) bool {
	return q.qosLevel == other.qosLevel
}

// sharesEntryWith reports whether two QERs of one session land on the same datapath
// entry: an application QER is keyed by its ID, and the session QER by the session alone.
func (q qer) sharesEntryWith(other qer) bool {
	return q.qosLevel == other.qosLevel && (q.qosLevel == SessionQos || q.qerID == other.qerID)
}

func (q qer) String() string {
	qosLevel, ok := qosLevelName[q.qosLevel]
	if !ok {
		qosLevel = "invalid"
	}

	return fmt.Sprintf("QER(id=%v, F-SEID=%v, F-SEID IP=%v, QFI=%v, "+
		"uplinkMBR=%v, downlinkMBR=%v, uplinkGBR=%v, downlinkGBR=%v, type=%s, "+
		"uplinkStatus=%v, downlinkStatus=%v)",
		q.qerID, q.fseID, q.fseidIP, q.qfi, q.ulMbr, q.dlMbr, q.ulGbr, q.dlGbr,
		qosLevel, q.ulStatus, q.dlStatus)
}

// qerFields records which of a QER's conditional fields a Create or Update QER carried.
type qerFields struct {
	qfi, gateStatus, mbr, gbr bool
}

// parseQERFields reads the fields of a Create or Update QER. A field that is present
// but malformed is refused as incorrect; one that is absent is left zero and unmarked in
// fields. The QER ID is mandatory in both, and refused as missing. Only the first of
// a repeated IE is read: TS 29.244 clause 7.6.10 has the repetitions ignored, malformed
// or not.
func parseQERFields(ies []*ie.IE) (q qer, fields qerFields, err error) {
	var hasID bool

	for _, x := range ies {
		switch {
		case x.Type == ie.QERID && !hasID:
			if q.qerID, err = x.QERID(); err != nil {
				return qer{}, qerFields{}, errIncorrectIE(ie.QERID, err)
			}

			hasID = true
		case x.Type == ie.QFI && !fields.qfi:
			if q.qfi, err = x.QFI(); err != nil {
				return qer{}, qerFields{}, errIncorrectIE(ie.QFI, err)
			}

			fields.qfi = true
		case x.Type == ie.GateStatus && !fields.gateStatus:
			if q.ulStatus, q.dlStatus, err = x.GateStatusULDL(); err != nil {
				return qer{}, qerFields{}, errIncorrectIE(ie.GateStatus, err)
			}

			fields.gateStatus = true
		case x.Type == ie.MBR && !fields.mbr:
			if q.ulMbr, err = x.MBRUL(); err == nil {
				q.dlMbr, err = x.MBRDL()
			}

			if err != nil {
				return qer{}, qerFields{}, errIncorrectIE(ie.MBR, err)
			}

			fields.mbr = true
		case x.Type == ie.GBR && !fields.gbr:
			if q.ulGbr, err = x.GBRUL(); err == nil {
				q.dlGbr, err = x.GBRDL()
			}

			if err != nil {
				return qer{}, qerFields{}, errIncorrectIE(ie.GBR, err)
			}

			fields.gbr = true
		}
	}

	if !hasID {
		return qer{}, qerFields{}, errMissingIE(ie.QERID)
	}

	return q, fields, nil
}

// parseQER reads a Create QER. The QER ID and the Gate Status are mandatory (TS 29.244
// Table 7.5.2.5-1); the QFI, MBR and GBR are conditional, and absent are zero: a non-GBR
// flow carries no GBR. A Create QER without a Gate Status is refused rather than read as
// one with both gates open (0), which would let through traffic the control plane may
// have meant to stop.
func (q *qer) parseQER(ie1 *ie.IE, seid uint64) error {
	ies, err := ie1.CreateQER()
	if err != nil {
		return errIncorrectIE(ie.CreateQER, err)
	}

	parsed, fields, err := parseQERFields(ies)
	if err != nil {
		logger.PfcpLog.Errorln("could not parse Create QER:", err)
		return err
	}

	if !fields.gateStatus {
		err = errMissingIE(ie.GateStatus)
		logger.PfcpLog.Errorln("could not parse Create QER:", err)

		return err
	}

	parsed.fseID = seid
	*q = parsed

	return nil
}

// qerUpdate is an Update QER: the fields it carries replace those of the QER it names,
// and the fields it leaves out keep their values. TS 29.244 Table 7.5.4.5-1, NOTE 1: the
// control plane includes only the IEs that change, and the UP function continues to
// apply the values previously received for the IEs not present.
type qerUpdate struct {
	values qer
	fields qerFields
}

// parseQERUpdate reads an Update QER. Only the QER ID is mandatory.
func parseQERUpdate(ie1 *ie.IE) (qerUpdate, error) {
	ies, err := ie1.UpdateQER()
	if err != nil {
		return qerUpdate{}, errIncorrectIE(ie.UpdateQER, err)
	}

	values, fields, err := parseQERFields(ies)
	if err != nil {
		logger.PfcpLog.Errorln("could not parse Update QER:", err)
		return qerUpdate{}, err
	}

	return qerUpdate{values: values, fields: fields}, nil
}

// applyTo returns q with the fields the update carries replaced. Everything else, the
// UPF's own state included -- its level and its quota gate -- is q's.
func (u qerUpdate) applyTo(q qer) qer {
	if u.fields.qfi {
		q.qfi = u.values.qfi
	}

	if u.fields.gateStatus {
		q.ulStatus, q.dlStatus = u.values.ulStatus, u.values.dlStatus
	}

	if u.fields.mbr {
		q.ulMbr, q.dlMbr = u.values.ulMbr, u.values.dlMbr
	}

	if u.fields.gbr {
		q.ulGbr, q.dlGbr = u.values.ulGbr, u.values.dlGbr
	}

	return q
}
