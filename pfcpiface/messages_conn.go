// SPDX-License-Identifier: Apache-2.0
// Copyright 2021 Intel Corporation

package pfcpiface

import (
	"errors"
	"fmt"
	"time"

	"github.com/omec-project/upf-epc/logger"
	"github.com/wmnsk/go-pfcp/ie"
	"github.com/wmnsk/go-pfcp/message"
)

const msgAssociationSetupResponseFrom = "association Setup Response from"

var (
	errFlowDescAbsent           = errors.New("flow description not present")
	errDatapathDown             = errors.New("datapath down")
	errReqRejected              = errors.New("request rejected")
	errNodeIDMissing            = errors.New("mandatory NodeID IE missing")
	errRecoveryTimeStampMissing = errors.New("mandatory Recovery Time Stamp IE missing")
)

func (pConn *PFCPConn) sendAssociationRequest() {
	// Build request message
	asreq := message.NewAssociationSetupRequest(pConn.getSeqNum(),
		pConn.associationIEs()...,
	)

	r := newRequest(asreq)
	reply, timeout := pConn.sendPFCPRequestMessage(r)

	if reply != nil {
		err := pConn.handleAssociationSetupResponse(reply)
		if err != nil {
			logger.PfcpLog.Errorln("handling of Assoc Setup Response Failed", pConn.RemoteAddr())
			pConn.Shutdown()

			return
		}

		if pConn.upf.enableHBTimer {
			go pConn.startHeartBeatMonitor()
		}
	} else if timeout {
		pConn.Shutdown()
	}
}

func (pConn *PFCPConn) getHeartBeatRequest() *Request {
	seq := pConn.getSeqNum()

	hbreq := message.NewHeartbeatRequest(
		seq,
		ie.NewRecoveryTimeStamp(pConn.ts.local),
		nil,
	)

	return newRequest(hbreq)
}

func (pConn *PFCPConn) handleHeartbeatRequest(msg message.Message) (message.Message, error) {
	hbreq, ok := msg.(*message.HeartbeatRequest)
	if !ok {
		return nil, errUnmarshal(errMsgUnexpectedType)
	}

	if pConn.upf.enableHBTimer {
		// reset heartbeat expiry timer
		// non-blocking write to channel
		select {
		case pConn.hbReset <- struct{}{}:
			// timer reset
		default:
			// channel full, log warning and ignore
			logger.PfcpLog.Warnln("failed to reset heartbeat timer")
		}
	}

	// TODO: Check and update remote recovery timestamp

	// Build response message
	hbres := message.NewHeartbeatResponse(hbreq.SequenceNumber,
		ie.NewRecoveryTimeStamp(pConn.ts.local), /* ts */
	)

	return hbres, nil
}

func (pConn *PFCPConn) handleIncomingResponse(msg message.Message) {
	req, ok := pConn.pendingReqs.Load(msg.Sequence())

	if ok {
		req.(*Request).reply <- msg
		pConn.pendingReqs.Delete(msg.Sequence())
	}
}

func (pConn *PFCPConn) associationIEs() []*ie.IE {
	upf := pConn.upf
	networkInstance := string(ie.NewNetworkInstanceFQDN(upf.dnn).Payload)
	flags := uint8(0x41)

	if len(upf.dnn) != 0 {
		logger.PfcpLog.Infoln("association Setup with DNN:", upf.dnn)
		// add ASSONI flag to set network instance.
		flags = uint8(0x61)
	}

	features := make([]uint8, 4)

	if upf.enableUeIPAlloc {
		setUeipFeature(features...)
	}

	setFTUPFeature(features...)

	if upf.enableEndMarker {
		setEndMarkerFeature(features...)
	}

	ies := []*ie.IE{
		ie.NewRecoveryTimeStamp(pConn.ts.local),
		pConn.nodeID.localIE,
		// 0x41 = Spare (0) | Assoc Src Inst (1) | Assoc Net Inst (0) | Tied Range (000) | IPV6 (0) | IPV4 (1)
		//      = 01000001
		ie.NewUserPlaneIPResourceInformation(flags, 0, upf.accessIP.String(), "", networkInstance, ie.SrcInterfaceAccess),
		// ie.NewUserPlaneIPResourceInformation(0x41, 0, coreIP, "", "", ie.SrcInterfaceCore),
		ie.NewUPFunctionFeatures(features...),
	}

	return ies
}

// psrei is the PSREI (PFCP Session Retained Indication) bit of the PFCP Association Setup Response
// Flags IE, TS 29.244 clause 8.2.134 (bit 1 of octet 5).
const psrei = 0x01

func (pConn *PFCPConn) handleAssociationSetupRequest(msg message.Message) (message.Message, error) {
	addr := pConn.RemoteAddr().String()
	upf := pConn.upf

	asreq, ok := msg.(*message.AssociationSetupRequest)
	if !ok {
		return nil, errUnmarshal(errMsgUnexpectedType)
	}

	// Build response message
	asres := message.NewAssociationSetupResponse(asreq.SequenceNumber,
		pConn.associationIEs()...)

	if asreq.NodeID == nil {
		// Reject requests that omit the mandatory Node ID to avoid nil deref on malformed PFCP messages.
		asres.Cause = ie.NewCause(ie.CauseMandatoryIEMissing)
		logger.PfcpLog.Warnln("association Setup Request without NodeID from", addr)
		return asres, errProcess(errNodeIDMissing)
	}

	nodeID, err := asreq.NodeID.NodeID()
	if err != nil {
		asres.Cause = ie.NewCause(ie.CauseMandatoryIEIncorrect)
		return asres, errUnmarshal(err)
	}

	if asreq.RecoveryTimeStamp == nil {
		// Reject requests missing Recovery Time Stamp to avoid nil deref on malformed PFCP messages.
		asres.Cause = ie.NewCause(ie.CauseMandatoryIEMissing)
		logger.PfcpLog.Warnln("association Setup Request without Recovery Time Stamp from", addr)
		return asres, errProcess(errRecoveryTimeStampMissing)
	}

	ts, err := asreq.RecoveryTimeStamp.RecoveryTimeStamp()
	if err != nil {
		asres.Cause = ie.NewCause(ie.CauseMandatoryIEIncorrect)
		return asres, errUnmarshal(err)
	}

	if !upf.isConnected() {
		asres.Cause = ie.NewCause(ie.CauseRequestRejected)
		return asres, errProcess(errDatapathDown)
	}

	// TS 29.244 clause 6.2.6.2.2: a request for a node ID that already has an association replaces
	// it, and the UP function deletes that association's sessions unless the request asks for them
	// to be retained. This UPF does not delete a connection's sessions when that connection
	// re-associates; they go only when the connection is torn down. So where they were asked for,
	// it says so with PSREI, and a CP function that has to assume otherwise can act on sessions it
	// established before the request. The remote node ID is set only by an association, so
	// matching it is what says one already exists for this node ID.
	if asreq.PFCPSessionRetentionInformation != nil && pConn.nodeID.remote == nodeID {
		asres.PFCPASRspFlags = ie.NewPFCPASRspFlags(psrei)
	}

	pConn.forgetResponsesToAnotherPeer(nodeID, ts)

	// Another node's recovery time stamp is its own, even if older than the last node's:
	// a restart of this node is then measured against it.
	if pConn.ts.remote.IsZero() || nodeID != pConn.nodeID.remote {
		pConn.ts.remote = ts
		logger.PfcpLog.Infoln("association Setup Request from", addr,
			"with recovery timestamp:", ts)
	} else if ts.After(pConn.ts.remote) {
		old := pConn.ts.remote
		pConn.ts.remote = ts
		logger.PfcpLog.Warnln("association Setup Request from", addr,
			"with newer recovery timestamp:", ts, "older:", old)
	}

	pConn.nodeID.remote = nodeID
	asres.Cause = ie.NewCause(ie.CauseRequestAccepted)

	logger.PfcpLog.Infoln("association setup done between nodes",
		"local:", pConn.nodeID.local, "remote:", pConn.nodeID.remote)

	return asres, nil
}

// forgetResponsesToAnotherPeer drops the responses kept for retransmitted requests when
// an association is with another node ID than the connection's, or with the same node
// after a restart (a newer recovery time stamp). A peer numbers its requests from its own
// start, so its first requests can repeat the sequence numbers of ones answered before,
// for sessions the connection kept; answered from the cache, such a request would be
// reported accepted without being applied. Re-associating without a restart keeps them:
// the peer may still retransmit a request it sent before.
func (pConn *PFCPConn) forgetResponsesToAnotherPeer(nodeID string, ts time.Time) {
	if nodeID == pConn.nodeID.remote && !ts.After(pConn.ts.remote) {
		return
	}

	pConn.sessionsMu.Lock()
	pConn.responses = responseCache{}
	pConn.sessionsMu.Unlock()
}

func (pConn *PFCPConn) handleAssociationSetupResponse(msg message.Message) error {
	addr := pConn.RemoteAddr().String()

	asres, ok := msg.(*message.AssociationSetupResponse)
	if !ok {
		return errUnmarshal(errMsgUnexpectedType)
	}

	cause, err := asres.Cause.Cause()
	if err != nil {
		return errUnmarshal(err)
	}

	if cause != ie.CauseRequestAccepted {
		logger.PfcpLog.Errorln(msgAssociationSetupResponseFrom, addr,
			"with Cause:", cause)
		return errReqRejected
	}

	if asres.NodeID == nil {
		// Abort association if peer omits Node ID, matching request-side validation.
		return errUnmarshal(errNodeIDMissing)
	}

	nodeID, err := asres.NodeID.NodeID()
	if err != nil {
		return errUnmarshal(err)
	}

	if asres.RecoveryTimeStamp == nil {
		// Abort association if peer omits Recovery Time Stamp to keep state consistent with request handling.
		return errUnmarshal(errRecoveryTimeStampMissing)
	}

	ts, err := asres.RecoveryTimeStamp.RecoveryTimeStamp()
	if err != nil {
		return errUnmarshal(err)
	}

	pConn.forgetResponsesToAnotherPeer(nodeID, ts)

	// Another node's recovery time stamp is its own, even if older than the last node's:
	// a restart of this node is then measured against it.
	if pConn.ts.remote.IsZero() || nodeID != pConn.nodeID.remote {
		pConn.ts.remote = ts
		logger.PfcpLog.Infoln(msgAssociationSetupResponseFrom, addr,
			"with recovery timestamp:", ts)
	} else if ts.After(pConn.ts.remote) {
		old := pConn.ts.remote
		pConn.ts.remote = ts
		logger.PfcpLog.Warnln(msgAssociationSetupResponseFrom, addr,
			"with newer recovery timestamp:", ts, "older:", old)
	}

	pConn.nodeID.remote = nodeID
	logger.PfcpLog.Infoln("association setup done between nodes",
		"local:", pConn.nodeID.local, "remote:", pConn.nodeID.remote)

	return nil
}

func (pConn *PFCPConn) handleAssociationReleaseRequest(msg message.Message) (message.Message, error) {
	arreq, ok := msg.(*message.AssociationReleaseRequest)
	if !ok {
		return nil, errUnmarshal(errMsgUnexpectedType)
	}

	// Build response message
	arres := message.NewAssociationReleaseResponse(arreq.SequenceNumber,
		ie.NewRecoveryTimeStamp(pConn.ts.local),
		pConn.nodeID.localIE,
		ie.NewCause(ie.CauseRequestAccepted),
	)

	return arres, nil
}

// parsePFDContents wraps pfdContent.PFDContents() to convert the go-pfcp ≤ v0.0.24
// slice-bounds panic into an ordinary error. PFDContentsFields.UnmarshalBinary checks
// bounds before reading the length fields, so the check always uses the zero value and
// fails to catch FDLength/URLLength/etc. values that exceed the remaining payload bytes.
func parsePFDContents(pfdContent *ie.IE) (fields *ie.PFDContentsFields, retErr error) {
	defer func() {
		if r := recover(); r != nil {
			retErr = fmt.Errorf("PFD Contents IE malformed (panic while parsing): %v", r)
		}
	}()
	return pfdContent.PFDContents()
}

func (pConn *PFCPConn) handlePFDMgmtRequest(msg message.Message) (message.Message, error) {
	pfdmreq, ok := msg.(*message.PFDManagementRequest)
	if !ok {
		return nil, errUnmarshal(errMsgUnexpectedType)
	}

	currentAppPFDs := pConn.appPFDs

	// On every PFD management request reset existing contents
	// TODO: Analyse impact on PDRs referencing these IDs
	pConn.ResetAppPFDs()

	errUnmarshalReply := func(err error, offendingIE *ie.IE) (message.Message, error) {
		// Revert the map to original contents
		pConn.appPFDs = currentAppPFDs
		// Build response message
		pfdres := message.NewPFDManagementResponse(pfdmreq.SequenceNumber,
			ie.NewCause(ie.CauseRequestRejected),
			offendingIE,
		)

		return pfdres, errUnmarshal(err)
	}

	for _, appIDPFD := range pfdmreq.ApplicationIDsPFDs {
		id, err := appIDPFD.ApplicationID()
		if err != nil {
			return errUnmarshalReply(err, appIDPFD)
		}

		pConn.NewAppPFD(id)
		applicationPFD := pConn.appPFDs[id]

		pfdCtx, err := appIDPFD.PFDContext()
		if err != nil {
			pConn.RemoveAppPFD(id)
			return errUnmarshalReply(err, appIDPFD)
		}

		for _, pfdContent := range pfdCtx {
			fields, err := parsePFDContents(pfdContent)
			if err != nil {
				pConn.RemoveAppPFD(id)
				return errUnmarshalReply(err, appIDPFD)
			}

			if fields.FlowDescription == "" {
				return errUnmarshalReply(errFlowDescAbsent, appIDPFD)
			}

			applicationPFD.flowDescs = append(applicationPFD.flowDescs, fields.FlowDescription)
		}

		pConn.appPFDs[id] = applicationPFD
		logger.PfcpLog.Debugf("flow descriptions for AppID %v: %v", id, applicationPFD.flowDescs)
	}

	// Build response message
	pfdres := message.NewPFDManagementResponse(pfdmreq.SequenceNumber,
		ie.NewCause(ie.CauseRequestAccepted),
		nil,
	)

	return pfdres, nil
}
