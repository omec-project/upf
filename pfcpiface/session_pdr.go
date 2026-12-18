// SPDX-License-Identifier: Apache-2.0
// Copyright 2020 Intel Corporation

package pfcpiface

import (
	"github.com/omec-project/upf-epc/logger"
	"github.com/wmnsk/go-pfcp/ie"
	"github.com/wmnsk/go-pfcp/message"
)

func addPdrInfo(msg *message.SessionEstablishmentResponse, pdrs []pdr) {
	logger.PfcpLog.Infoln("add PDRs with UPF alloc IPs to Establishment response")
	logger.PfcpLog.Infoln("PDRs:", pdrs)
	for _, pdr := range pdrs {
		logger.PfcpLog.Infoln("pdrID:", pdr.pdrID)
		if pdr.UPAllocateFteid {
			logger.PfcpLog.Infoln("adding PDR with tunnel TEID:", pdr.tunnelTEID)
			msg.CreatedPDR = append(msg.CreatedPDR,
				ie.NewCreatedPDR(
					ie.NewPDRID(uint16(pdr.pdrID)),
					ie.NewFTEID(0x01, pdr.tunnelTEID, int2ip(pdr.tunnelIP4Dst), nil, 0),
				))
		}
		if pdr.allocIPFlag && (pdr.srcIface == core) {
			logger.PfcpLog.Debugln("pdrID:", pdr.pdrID)
			var flags uint8 = 0x02
			ueIP := int2ip(pdr.ueAddress)
			logger.PfcpLog.Debugln("ueIP:", ueIP.String())
			msg.CreatedPDR = append(msg.CreatedPDR,
				ie.NewCreatedPDR(
					ie.NewPDRID(uint16(pdr.pdrID)),
					ie.NewUEIPAddress(flags, ueIP.String(), "", 0, 0),
				))
		}
	}
}

// CreatePDR appends pdr to existing list of PDRs in the session.
func (s *PFCPSession) CreatePDR(p pdr) {
	s.pdrs = append(s.pdrs, p)
}

// UpdatePDR updates existing pdr in the session. An update of a PDR the session does not
// hold is a ruleNotFound.
//
// An Update PDR carries Outer Header Removal, Precedence, PDI and FAR ID only when they
// change, a PDI that replaces the stored one whole, and QER IDs and URR IDs only when the
// PDR's list changes, then the whole list (TS 29.244 clause 7.5.4.2). Each one the update
// leaves out keeps the PDR's own. Dropping the QERs, for one, would write the PDR to the
// datapath with no QER ID, and its packets would miss the application QER table.
func (s *PFCPSession) UpdatePDR(p pdr) error {
	for idx, v := range s.pdrs {
		if v.pdrID == p.pdrID {
			if !p.given.precedence {
				p.precedence = v.precedence
			}

			if !p.given.pdi {
				p.keepPDIOf(v)
			}

			if !p.given.outerHeaderRemoval {
				p.needDecap = v.needDecap
			}

			if !p.given.farID {
				p.farID = v.farID
			}

			if !p.hasQERIDs {
				p.qerIDList = v.qerIDList
			}

			if !p.hasURRIDs {
				p.urrIDList = v.urrIDList
			}

			s.pdrs[idx] = p

			return nil
		}
	}

	return &ruleNotFound{ruleType: ie.RuleIDTypePDR, ruleID: p.pdrID}
}

// keepPDIOf sets every field of p that its PDI sets to the value v has, for an update
// that left the PDI out. A field the PDI parse gains has to be copied here too.
func (p *pdr) keepPDIOf(v pdr) {
	p.UPAllocateFteid = v.UPAllocateFteid
	p.srcIface, p.srcIfaceMask = v.srcIface, v.srcIfaceMask
	p.tunnelIP4Dst, p.tunnelIP4DstMask = v.tunnelIP4Dst, v.tunnelIP4DstMask
	p.tunnelTEID, p.tunnelTEIDMask = v.tunnelTEID, v.tunnelTEIDMask
	p.ueAddress = v.ueAddress
	p.allocIPFlag = v.allocIPFlag
	p.appFilter = v.appFilter
	p.networkInstance = v.networkInstance
	p.chooseID, p.hasChooseID = v.chooseID, v.hasChooseID
}

// RemovePDR removes pdr from existing list of PDRs in the session. A removal of a PDR the
// session does not hold is a ruleNotFound.
func (s *PFCPSession) RemovePDR(id uint32) (*pdr, error) {
	for idx, v := range s.pdrs {
		if v.pdrID == id {
			s.pdrs = append(s.pdrs[:idx], s.pdrs[idx+1:]...)
			return &v, nil
		}
	}

	return nil, &ruleNotFound{ruleType: ie.RuleIDTypePDR, ruleID: id}
}
