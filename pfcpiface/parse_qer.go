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

func (q *qer) parseQER(ie1 *ie.IE, seid uint64) error {
	qerID, err := ie1.QERID()
	if err != nil {
		logger.PfcpLog.Errorln("could not read QER ID")
		return err
	}

	qfi, err := ie1.QFI()
	if err != nil {
		logger.PfcpLog.Errorln("could not read QFI")
	}

	gsUL, err := ie1.GateStatusUL()
	if err != nil {
		logger.PfcpLog.Errorln("could not read Gate status uplink")
	}

	gsDL, err := ie1.GateStatusDL()
	if err != nil {
		logger.PfcpLog.Errorln("could not read Gate status downlink")
	}

	mbrUL, err := ie1.MBRUL()
	if err != nil {
		logger.PfcpLog.Errorln("could not read MBRUL")
	}

	mbrDL, err := ie1.MBRDL()
	if err != nil {
		logger.PfcpLog.Errorln("could not read MBRDL")
	}

	gbrUL, err := ie1.GBRUL()
	if err != nil {
		logger.PfcpLog.Warnln("could not read GBRUL. It might be because of non-GBR flow")
	}

	gbrDL, err := ie1.GBRDL()
	if err != nil {
		logger.PfcpLog.Warnln("could not read GBRDL. It might be because of non-GBR flow")
	}

	q.qerID = qerID
	q.qfi = qfi
	q.ulStatus = gsUL
	q.dlStatus = gsDL
	q.ulMbr = mbrUL
	q.dlMbr = mbrDL
	q.ulGbr = gbrUL
	q.dlGbr = gbrDL
	q.fseID = seid

	return nil
}
