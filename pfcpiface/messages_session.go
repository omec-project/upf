// SPDX-License-Identifier: Apache-2.0
// Copyright 2021 Intel Corporation

package pfcpiface

import (
	"errors"
	"fmt"
	"net"
	"slices"
	"strings"
	"time"

	"github.com/omec-project/upf-epc/logger"
	"github.com/wmnsk/go-pfcp/ie"
	"github.com/wmnsk/go-pfcp/message"
)

// errors
var (
	ErrWriteToDatapath = errors.New("write to datapath failed")
	ErrAssocNotFound   = errors.New("no association found for NodeID")
	ErrAllocateSession = errors.New("unable to allocate new PFCP session")
	ErrNodeIDMissing   = errors.New("mandatory Node ID IE missing")
	ErrCPFSEIDMissing  = errors.New("mandatory CPF-SEID IE missing")
	ErrCauseMissing    = errors.New("mandatory Cause IE missing")
	ErrAssocReleasing  = errors.New("the PFCP association is being released")
)

func (pConn *PFCPConn) handleSessionEstablishmentRequest(msg message.Message) (message.Message, error) {
	upf := pConn.upf

	// Taken before the deferred cleanup below is registered, so that it is released
	// after the cleanup has run: the cleanup writes the store too.
	pConn.sessionsMu.Lock()
	defer pConn.sessionsMu.Unlock()

	sereq, ok := msg.(*message.SessionEstablishmentRequest)
	if !ok {
		return nil, errUnmarshal(errMsgUnexpectedType)
	}

	errUnmarshalReply := func(err error, offendingIE *ie.IE) (message.Message, error) {
		// Build response message
		pfdres := message.NewSessionEstablishmentResponse(0,
			0,
			0,
			sereq.SequenceNumber,
			0,
			ie.NewCause(ie.CauseRequestRejected),
			offendingIE,
		)

		return pfdres, errUnmarshal(err)
	}

	if sereq.NodeID == nil {
		logger.PfcpLog.Warnln("Session Establishment Request missing mandatory NodeID IE")
		pfdres := message.NewSessionEstablishmentResponse(0,
			0,
			0,
			sereq.SequenceNumber,
			0,
			ie.NewCause(ie.CauseMandatoryIEMissing),
			ie.NewOffendingIE(ie.NodeID),
		)
		return pfdres, errUnmarshal(ErrNodeIDMissing)
	}

	nodeID, err := sereq.NodeID.NodeID()
	if err != nil {
		return errUnmarshalReply(err, sereq.NodeID)
	}

	/* Read fseid from the IE */
	if sereq.CPFSEID == nil {
		logger.PfcpLog.Warnln("Session Establishment Request without CPF-SEID from nodeID:", nodeID)
		pfdres := message.NewSessionEstablishmentResponse(0,
			0,
			0,
			sereq.SequenceNumber,
			0,
			ie.NewCause(ie.CauseMandatoryIEMissing),
			ie.NewOffendingIE(ie.FSEID),
		)
		return pfdres, errUnmarshal(ErrCPFSEIDMissing)
	}

	fseid, err := sereq.CPFSEID.FSEID()
	if err != nil {
		return errUnmarshalReply(err, sereq.CPFSEID)
	}

	remoteSEID := fseid.SEID
	fseidIP := ip2int(fseid.IPv4Address)

	errProcessReply := func(err error, cause uint8) (message.Message, error) {
		// Build response message
		seres := message.NewSessionEstablishmentResponse(0, /* MO?? <-- what's this */
			0,                    /* FO <-- what's this? */
			remoteSEID,           /* seid */
			sereq.SequenceNumber, /* seq # */
			0,                    /* priority */
			pConn.nodeID.localIE,
			ie.NewCause(cause),
		)
		seres.FailedRuleID = failedRuleID(err)
		seres.OffendingIE = offendingIE(err)

		return seres, errProcess(err)
	}

	if strings.Compare(nodeID, pConn.nodeID.remote) != 0 {
		logger.PfcpLog.Warnln("association not found for Establishment request",
			"with nodeID:", nodeID, ", association NodeID:", pConn.nodeID.remote)
		return errProcessReply(ErrAssocNotFound, ie.CauseNoEstablishedPFCPAssociation)
	}

	// Checked before the first side effect: NewPFCPSession counts the session, and
	// parsing a CHOOSE PDR allocates an address.
	if pConn.IsShutdown() {
		return errProcessReply(ErrAssocReleasing, ie.CauseNoEstablishedPFCPAssociation)
	}

	session, ok := pConn.NewPFCPSession(remoteSEID)
	if !ok {
		return errProcessReply(ErrAllocateSession,
			ie.CauseNoResourcesAvailable)
	}

	session.remoteIP = fseidIP

	// Lawful Interception: the session's stripe, from before the first datapath write until
	// this handler returns -- after the cleanup below on a refusal, which runs first because
	// it is deferred later. See ccEnabler.sessionLocks.
	unlockSession := upf.ccEnabler.lockSession(session.localSEID)
	defer unlockSession()

	// From here the session holds resources before it is known whether it will exist:
	// NewPFCPSession has counted it, and parsing a CHOOSE PDR allocates the UE address
	// (parse_pdr.go) as a side effect of reading it. A rejected establishment is not
	// stored and the control plane is handed no F-SEID for it, so nothing else will
	// give either back -- not a deletion request, not the association teardown. The one
	// rejection that is stored, a rollback that did not finish, is below. Every way out
	// of this function short of storing the session is a return, and several of
	// them are inside the parse loops below, so the cleanup is deferred rather than
	// repeated.
	stored := false

	defer func() {
		if stored {
			return
		}

		upf.ippool.Release(session.localSEID)
		pConn.RemoveSession(session)
	}()

	addPDRs := make([]pdr, 0, MaxItems)
	addFARs := make([]far, 0, MaxItems)
	addQERs := make([]qer, 0, MaxItems)

	// The F-TEID allocated for each CHOOSE ID in this request. PDRs that carry the same
	// CHOOSE ID share one F-TEID; the clauses group by the value alone and set no interface
	// condition (TS 29.244 clauses 5.5.3 and 8.2.3). The scope is one request, and only
	// Establishment allocates here. It is how a control plane gives the uplink PDRs of a PDU
	// session the one TEID it tells the RAN.
	chosen := make(map[uint8]uint32)

	for _, cPDR := range sereq.CreatePDR {
		var p pdr
		if err = p.parsePDR(cPDR, session.localSEID, pConn.appPFDs, upf.ippool); err != nil {
			return errProcessReply(err, refusalCause(err))
		}

		if p.UPAllocateFteid {
			fteid, shared := uint32(0), false
			if p.hasChooseID {
				fteid, shared = chosen[p.chooseID]
			}

			if !shared {
				fteid, err = pConn.upf.fteidGenerator.Allocate()
				if err != nil {
					return errProcessReply(err, ie.CauseNoResourcesAvailable)
				}

				if p.hasChooseID {
					chosen[p.chooseID] = fteid
				}
			}

			p.tunnelTEID = fteid
			p.tunnelTEIDMask = 0xFFFFFFFF
			p.tunnelIP4Dst = ip2int(upf.accessIP)
			p.tunnelIP4DstMask = 0xFFFFFFFF
		}

		p.fseidIP = fseidIP
		session.CreatePDR(p)
		addPDRs = append(addPDRs, p)
	}

	for _, cFAR := range sereq.CreateFAR {
		var f far
		if err = f.parseFAR(cFAR, session.localSEID, upf, create); err != nil {
			return errProcessReply(err, refusalCause(err))
		}

		f.fseidIP = fseidIP
		session.CreateFAR(f)
		addFARs = append(addFARs, f)
	}

	for _, cQER := range sereq.CreateQER {
		var q qer
		if err = q.parseQER(cQER, session.localSEID); err != nil {
			return errProcessReply(err, refusalCause(err))
		}

		q.fseidIP = fseidIP
		session.CreateQER(q)
		addQERs = append(addQERs, q)
	}

	// URRs are measured and reported by this agent, not written to the datapath. A
	// UPF that does not report usage ignores them, as it always has.
	if upf.enableUsageReporting {
		now := time.Now()

		for _, cURR := range sereq.CreateURR {
			var u urr
			if u, _, err = parseURR(cURR, true); err != nil {
				return errProcessReply(err, refusalCause(err))
			}

			session.CreateURR(u, now)
		}
	}

	session.MarkSessionQer(session.qers)
	// TODO: since PacketForwardingRules doesn't store pointers,
	//  we must also mark session QERs in addQERs.
	//  We need a kind of refactoring to clean it up.
	session.MarkSessionQer(addQERs)

	// A URR provisioned with a zero quota stops its traffic from the start (TS 29.244
	// clause 5.2.2.3.1 NOTE 3). The establishment writes the session's own QERs.
	var gated []qer
	if upf.enableUsageReporting {
		gated = session.applyQuotaGates()
	}

	// session.PacketForwardingRules stores all PFCP rules that has been installed so far,
	// while 'updated' stores only the PFCP rules that have been provided in this particular message.
	updated := PacketForwardingRules{
		pdrs: addPDRs,
		fars: addFARs,
		qers: addQERs,
	}

	// Lawful Interception: a criterion may identify traffic in a session that did not
	// exist when the task was activated, so the tasking is resolved against every new
	// session as it is established rather than only at tasking time. Without this,
	// coverage would depend on the triggering function noticing each new session — and
	// a missed one is an interception silently producing nothing.
	upf.ccEnabler.applyTasking(&session, &updated)

	cause, addFinished, confirmed := upf.sendDuplicationWrite(upfMsgTypeAdd, session.PacketForwardingRules, updated)
	if cause == ie.CauseRequestRejected {
		// The batch reported a failure, which means it completed and some of its rules
		// may be programmed. Take them out before forgetting the session: nothing else
		// will, because the session is not stored on this path unless this removal fails
		// to finish, and the SMF has no F-SEID to release. Best effort -- a datapath that
		// just refused a write may refuse this one too.
		//
		// Where the session is not stored, recording the abandonment is no remedy: no
		// re-derivation will ever walk it and no record written here could be read again.
		// Where the datapath will not take the delete either, the ADMF is told instead,
		// because a subscriber's traffic may then be copied with nothing in this element
		// able to stop it.
		delCause, finished, _ := upf.sendRemoval(session.PacketForwardingRules)
		if !addFinished || !finished {
			// A removal that did not finish may have left any of the rules the refused
			// batch programmed, and once the session is forgotten nothing names them: the
			// control plane has no F-SEID to delete. Nor does a finished one help when the
			// batch itself did not finish: a rule whose RPC failed can still land after
			// the removal has. So the session is stored after all, holding its rules and
			// -- where this UPF allocates it -- its UE address, and the association
			// teardown removes it like any other. The establishment is still refused.
			logger.PfcpLog.Warnln("the rollback of a rejected session did not finish; " +
				"keeping the session until the association is torn down")

			// Set whether or not the store takes the session. If it refuses -- which it
			// does only for a local SEID of zero -- nothing names the rules either way,
			// and letting the cleanup run would hand the address to another UE while a
			// rule the rollback did not remove may still match it. Holding it is the
			// cheaper failure.
			stored = true

			// It is kept for its rules, and holds no URRs: the establishment was refused,
			// so no usage is reported for it.
			session.urrs = nil

			err = pConn.store.PutSession(session)
			if err != nil {
				logger.PfcpLog.Errorf("failed to put PFCP session to store: %v", err)
			}

			// Lawful Interception: stored, this session is now one a re-derivation walks,
			// so its rules are recorded -- as attempted, because neither the refused add
			// nor the unfinished removal says what the datapath holds. Recorded after the
			// store, for the reason sessionProgrammed is below. See farsAttempted.
			upf.ccEnabler.farsAttempted(session.localSEID, session.fars)

			return errProcessReply(ErrWriteToDatapath, ie.CauseRequestRejected)
		}

		if delCause == ie.CauseRequestRejected {
			// A rule that could not be translated (`CreatePortRangeCartesianProduct`)
			// or marshalled was never programmed either, so there is nothing to strand,
			// and that is exactly what happens when the add was refused for the same
			// reason. Still the only thing that reaches here after this change: every
			// non-ENOENT answer the three CommandDelete implementations can give is an
			// EINVAL about argument shape, which is static and would have failed the
			// matching add long before, and none of them can refuse to remove a rule
			// they do hold -- WildcardMatch's DelEntry cannot report failure at all and
			// Qos discards its table's result.
			//
			// If one ever can, the deferred cleanup above stops being safe to run
			// unconditionally on this return: the address would go back to the pool
			// while a PDR still matched it, and no stored session would be left to
			// delete that PDR. The returns before the datapath is reached are not
			// exposed to it -- nothing was programmed for them to strand.
			// Fixing either module to report a refused delete has to come with a way to
			// hold the allocation back here.
			logger.PfcpLog.Warnln("the rollback of a rejected session reported a failure; " +
				"no rule the datapath holds is known to be stranded")

			upf.ccEnabler.abandonedDuplication(session.localSEID, session.fars, "a refused session establishment")
		}

		return errProcessReply(ErrWriteToDatapath,
			ie.CauseRequestRejected)
	}

	// A quota gate whose write did not finish may not be in place, and the message is
	// answered as accepted all the same; marked, it is written again at the next poll.
	if !addFinished {
		session.markQuotaGatesUnconfirmed(gated)
	}

	stored = true

	err = pConn.store.PutSession(session)
	if err != nil {
		logger.PfcpLog.Errorf("failed to put PFCP session to store: %v", err)
	}

	// Lawful Interception: record what was programmed only now the session is
	// visible to a re-derivation. Recorded before the store, it would say a
	// session's traffic is being duplicated while GetAllSessions still did not
	// return the session — and a re-derivation running in that interval publishes a
	// conclusion drawn without it, leaving duplication nothing will turn off.
	//
	// All of the session's FARs, because for a new session that is what was pushed: the
	// SendMsgToUPF above carries session.PacketForwardingRules, and a session being
	// established has no rules older than this message.
	upf.ccEnabler.sessionProgrammed(&session, session.fars, confirmed)

	var localFSEID *ie.IE

	localIP := pConn.LocalAddr().(*net.UDPAddr).IP
	if localIP.To4() != nil {
		localFSEID = ie.NewFSEID(session.localSEID, localIP, nil)
	} else {
		localFSEID = ie.NewFSEID(session.localSEID, nil, localIP)
	}

	// Build response message
	seres := message.NewSessionEstablishmentResponse(0, /* MO?? <-- what's this */
		0,                                    /* FO <-- what's this? */
		session.remoteSEID,                   /* seid */
		sereq.SequenceNumber,                 /* seq # */
		0,                                    /* priority */
		pConn.nodeID.localIE,                 /* node id */
		ie.NewCause(ie.CauseRequestAccepted), /* accept it blindly for the time being */
		localFSEID,
	)
	addPdrInfo(seres, addPDRs)

	return seres, nil
}

func (pConn *PFCPConn) handleSessionModificationRequest(msg message.Message) (message.Message, error) {
	upf := pConn.upf

	// End markers are sent once sessionsMu is released, by a defer registered before it.
	// A send can block -- bess queues them on a bounded channel whose drain loop may not
	// be running -- and nothing about them needs the store, so a send that blocks stalls
	// this association's reader, as it always could, but not its teardown.
	var endMarkers [][]byte

	defer func() {
		if len(endMarkers) == 0 {
			return
		}

		if err := upf.SendEndMarkers(&endMarkers); err != nil {
			logger.PfcpLog.Errorln("sending End Markers Failed:", err)
		}
	}()

	smreq, ok := msg.(*message.SessionModificationRequest)
	if !ok {
		return nil, errUnmarshal(errMsgUnexpectedType)
	}

	// A retransmission of a request this association accepted is answered with its
	// response, before the usage read below: handled again, it would meet the session it
	// already modified, and the read can take long enough for the control plane to
	// retransmit again.
	retransmission := responseKey{
		msgType:   message.MsgTypeSessionModificationRequest,
		localSEID: smreq.SEID(),
		seq:       smreq.SequenceNumber,
	}

	pConn.sessionsMu.Lock()
	rsp, answered := pConn.responses.get(retransmission, time.Now())
	pConn.sessionsMu.Unlock()

	if answered {
		logger.PfcpLog.Debugln("answering a retransmitted Session Modification Request for session",
			retransmission.localSEID, "with its response")

		return rsp, nil
	}

	// Usage is credited to URRs through the PDRs that measure them. A message that
	// removes a URR, or leaves one without a PDR, reports its usage in the response, and
	// one that removes or updates a PDR changes which URR the PDR's traffic is credited
	// to, so the counts the datapath holds are credited first, under the rules they were
	// counted under. The read credits
	// every session, under each association's sessionsMu, so it is done before this
	// one's is taken. The session is looked up without the lock only to skip the read when
	// it has no URRs.
	if upf.enableUsageReporting && len(smreq.RemoveURR)+len(smreq.RemovePDR)+len(smreq.UpdatePDR) > 0 {
		if s, held := pConn.store.GetSession(smreq.SEID()); held && len(s.urrs) > 0 {
			pConn.drainUsage()
		}
	}

	pConn.sessionsMu.Lock()
	defer pConn.sessionsMu.Unlock()

	var remoteSEID uint64

	// Set just before the modification is written to the datapath, and consulted by
	// every refusal after it. Nil until then, because a message refused while it is
	// still being parsed has changed nothing to put back. It returns the rules it
	// removed, and whether the datapath is known to hold none of them: the message's own
	// write finished, and both of the rollback's were confirmed -- finished, and neither
	// refused.
	var rollBack func() (PacketForwardingRules, bool)

	// Whether the session held a UE address before this message, set once it is found.
	// Parsing a CHOOSE PDR reserves one for a session that has none, and a refused
	// message has to leave the session as if it had not been received (TS 29.244 clause
	// 6.3.3.3). Kept, the address is one the control plane was never told of -- and, with
	// a pool per DNN, one from the pool of a Network Instance the retry may not name,
	// which Allocate then refuses.
	heldAddress := true

	sendError := func(err error) (message.Message, error) {
		// Before the datapath was written there is nothing to undo. After it, the
		// address goes back only if the rollback is confirmed: a rule it did not remove
		// may still match the address, and handing that to another UE is the worse
		// failure, so the session keeps it until it is deleted -- and keeps the rules
		// too, since the session's own rules do not name them and its deletion would
		// otherwise release the address while they survive.
		rolledBack := true
		if rollBack != nil {
			var removed PacketForwardingRules

			removed, rolledBack = rollBack()
			if !rolledBack {
				pConn.keepUnconfirmedRules(smreq.SEID(), removed)
			}
		}

		if !heldAddress && rolledBack {
			upf.ippool.Release(smreq.SEID())
		}

		logger.PfcpLog.Errorln(err)

		smres := message.NewSessionModificationResponse(0, /* MO?? <-- what's this */
			0,                    /* FO <-- what's this? */
			remoteSEID,           /* seid */
			smreq.SequenceNumber, /* seq # */
			0,                    /* priority */
			ie.NewCause(refusalCause(err)),
		)
		smres.FailedRuleID = failedRuleID(err)
		smres.OffendingIE = offendingIE(err)

		return smres, err
	}

	localSEID := smreq.SEID()

	session, ok := pConn.store.GetSession(localSEID)
	if !ok {
		// Teardown removes sessions after releasing sessionsMu, so while the association
		// is shutting down a miss may be a session it has just removed.
		if pConn.IsShutdown() {
			return message.NewSessionModificationResponse(0, 0, 0, smreq.SequenceNumber, 0,
				ie.NewCause(ie.CauseNoEstablishedPFCPAssociation)), ErrAssocReleasing
		}

		// 29.244 clause 7.2.2.4.2: a message for a session this node has no context for
		// is answered "Session context not found", under header SEID 0.
		err := ErrNotFoundWithParam("PFCP session", "localSEID", localSEID)
		logger.PfcpLog.Errorln(err)

		return message.NewSessionModificationResponse(0, 0, 0, smreq.SequenceNumber, 0,
			ie.NewCause(ie.CauseSessionContextNotFound)), err
	}

	// Parse into rules of our own. Every loop below can still refuse the message, and a
	// refusal tells the control plane the session is unchanged -- which it is not if
	// the rules that did parse have already been written through the slices this copy
	// shares with the store. The PutSession at the end is what publishes them, and
	// before keeps what the session had for the rollback.
	//
	// Lawful Interception: the copy is also what keeps this handler's in-place writes --
	// UpdateFAR, RemoveFAR, applyTasking setting liDuplicate -- off the arrays the
	// interception plane reads concurrently: ccEnabler.transact on the enabler's worker,
	// and resolveCovering from a framing worker.
	before := session.PacketForwardingRules
	session.PacketForwardingRules = before.Clone()

	if smreq.CPFSEID != nil {
		fseid, err := smreq.CPFSEID.FSEID()
		if err == nil {
			session.remoteSEID = fseid.SEID
			session.remoteIP = ip2int(fseid.IPv4Address)

			logger.PfcpLog.Debugln("updated FSEID from session modification request")
		}
	}

	fseidIP := session.remoteIP

	remoteSEID = session.remoteSEID
	heldAddress = upf.ippool.Holds(localSEID)

	// Checked before the first side effect: parsing a CHOOSE PDR allocates an address.
	if pConn.IsShutdown() {
		return message.NewSessionModificationResponse(0, 0, remoteSEID, smreq.SequenceNumber, 0,
			ie.NewCause(ie.CauseNoEstablishedPFCPAssociation)), ErrAssocReleasing
	}

	// A query asks for usage reports in the response (clause 5.2.2.3.1), which this UPF
	// does not send. HasQAURR reads flags it cannot read as unset, so they are read first.
	if upf.enableUsageReporting {
		if smreq.PFCPSMReqFlags != nil {
			if _, err := smreq.PFCPSMReqFlags.PFCPSMReqFlags(); err != nil {
				return sendError(fmt.Errorf("could not read PFCPSMReq-Flags: %w", err))
			}
		}

		if len(smreq.QueryURR) > 0 || smreq.PFCPSMReqFlags != nil && smreq.PFCPSMReqFlags.HasQAURR() {
			return sendError(errQueryNotSupported)
		}
	}

	addPDRs := make([]pdr, 0, MaxItems)
	addFARs := make([]far, 0, MaxItems)
	addQERs := make([]qer, 0, MaxItems)
	endMarkerList := make([][]byte, 0, MaxItems)

	for _, cPDR := range smreq.CreatePDR {
		var p pdr
		if err := p.parsePDR(cPDR, localSEID, pConn.appPFDs, upf.ippool); err != nil {
			return sendError(err)
		}

		p.fseidIP = fseidIP

		session.CreatePDR(p)
		addPDRs = append(addPDRs, p)
	}
	logger.PfcpLog.Debugln("PDRs added:", addPDRs)

	for _, cFAR := range smreq.CreateFAR {
		var f far
		if err := f.parseFAR(cFAR, localSEID, upf, create); err != nil {
			return sendError(err)
		}

		f.fseidIP = fseidIP

		session.CreateFAR(f)
		addFARs = append(addFARs, f)
	}

	for _, cQER := range smreq.CreateQER {
		var q qer
		if err := q.parseQER(cQER, localSEID); err != nil {
			return sendError(err)
		}

		q.fseidIP = fseidIP

		session.CreateQER(q)
		addQERs = append(addQERs, q)
	}

	now := time.Now()

	if upf.enableUsageReporting {
		for _, cURR := range smreq.CreateURR {
			u, _, err := parseURR(cURR, true)
			if err != nil {
				return sendError(err)
			}

			session.CreateURR(u, now)
		}

		for _, uURR := range smreq.UpdateURR {
			u, has, err := parseURR(uURR, false)
			if err != nil {
				return sendError(err)
			}

			// A modification of a URR the session does not hold is refused (clause 6.3.3.3).
			if err = session.UpdateURR(u, has, now); err != nil {
				return sendError(err)
			}
		}
	}

	// The final reports of the URRs this message removes, or leaves without a PDR (clause
	// 5.2.2.3.1). They are built from the session's copy, so a refusal below leaves the
	// URRs and their usage in the store for the control plane's retry.
	var finalReports []usageReport

	if upf.enableUsageReporting {
		for _, rURR := range smreq.RemoveURR {
			urrID, err := rURR.URRID()
			if err != nil {
				return sendError(err)
			}

			removed, err := session.RemoveURR(urrID)
			if err != nil {
				return sendError(err)
			}

			finalReports = append(finalReports, removed.finalReports(now)...)
		}
	}

	// Everything appended so far was created by this message and did not exist before
	// it; everything the update loops append replaces a rule that did.
	createdPDRs, createdFARs, createdQERs := len(addPDRs), len(addFARs), len(addQERs)

	for _, uPDR := range smreq.UpdatePDR {
		var (
			p   pdr
			err error
		)

		if err = p.parsePDR(uPDR, localSEID, pConn.appPFDs, upf.ippool); err != nil {
			return sendError(err)
		}

		p.fseidIP = fseidIP

		// A modification of a PDR the session does not hold is refused (clause 6.3.3.3).
		if err = session.UpdatePDR(p); err != nil {
			return sendError(err)
		}

		addPDRs = append(addPDRs, p)
	}

	for _, uFAR := range smreq.UpdateFAR {
		var (
			f   far
			err error
		)

		if err = f.parseFAR(uFAR, localSEID, upf, update); err != nil {
			return sendError(err)
		}

		f.fseidIP = fseidIP

		// A modification of a FAR the session does not hold is refused (clause 6.3.3.3).
		if err = session.UpdateFAR(&f, &endMarkerList); err != nil {
			return sendError(err)
		}

		addFARs = append(addFARs, f)
	}

	for _, uQER := range smreq.UpdateQER {
		u, err := parseQERUpdate(uQER)
		if err != nil {
			return sendError(err)
		}

		// A modification of a QER the session does not hold is refused (clause 6.3.3.3).
		q, err := session.UpdateQER(u)
		if err != nil {
			return sendError(err)
		}

		addQERs = append(addQERs, q)
	}

	session.MarkSessionQer(session.qers)

	// A quota gate follows the URRs: a new quota reopens it, a zero one closes it, and an
	// Update QER, which changes only the control plane's fields, keeps it as the URRs
	// say. The QERs whose gate changed are written with the message's updates, after the
	// selection below.
	var gated []qer
	if upf.enableUsageReporting {
		gated = session.applyQuotaGates()
	}

	// The marking can make another QER the session QER. That moves it and the QER it
	// replaces between the application and the session table, and changes the first QER of
	// the PDRs that name it. BESS keeps what it was last given, a PDR's first QER and a
	// QER's level included, so those rules are written too, whether the message named them
	// or not.
	remarkedPDRs, remarkedQERs := session.remarked(before)

	// Write what the session now holds of the rules this message touched. That is not
	// the same as what the loops above parsed: an Update following a Create of the same
	// ID replaces the rule the Create just added, so both versions are among the parsed
	// rules -- and written together they race, because one batch programs its rules
	// concurrently, while the session keeps only the second. And a QER's level is the
	// one the session's marking gave it: marked on the message's own QERs instead, a
	// message updating one QER alone, or carrying two versions of one, is written to a
	// table the session does not record it in.
	addPDRs, createdPDRs = heldVersions(session.pdrs, len(before.pdrs), addPDRs[createdPDRs:],
		func(p pdr) uint32 { return p.pdrID })
	addFARs, createdFARs = heldVersions(session.fars, len(before.fars), addFARs[createdFARs:],
		func(f far) uint32 { return f.farID })
	addQERs, createdQERs = heldVersions(session.qers, len(before.qers), addQERs[createdQERs:],
		func(q qer) uint32 { return q.qerID })
	addPDRs = withPDRs(addPDRs, remarkedPDRs)
	addQERs = withQERs(withQERs(addQERs, gated), remarkedQERs)

	// A Remove of a rule the session does not hold is refused (clause 6.3.3.3). The removal
	// loops run after the write, so it is looked for here: found there, the refusal would
	// first have to take the message back out of the datapath.
	if err := session.checkRemovals(smreq); err != nil {
		return sendError(err)
	}

	updated := PacketForwardingRules{
		pdrs: addPDRs,
		fars: addFARs,
		qers: addQERs,
	}

	// From here the datapath has been asked to change, so every refusal below has to put
	// it back. A batch that was rejected programmed an unknown subset of its rules
	// before it was, and the deletion batch further down an unknown subset of the
	// removals.
	//
	// Remove what this message created, then write the rules the session had. The order
	// is what makes this safe against a Create naming a rule the session already holds:
	// nothing rejects one, so the created rule can share a datapath key with a rule in
	// before, and removing it after the restore would take the restored rule with it.
	// Restoring second cannot go wrong that way, because it re-writes every rule the
	// session had -- an overwrite for the ones this message never touched, and the way
	// back for anything the removal above or a rejected deletion batch took out.
	//
	// The cost is a window rather than a wrong state: an updated rule that points at a
	// rule this message created is left pointing at nothing until the restore lands one
	// batch later, and a packet reaching it is dropped for that moment.
	//
	// writeFinished is whether the message's own write finished. One that did not may
	// still have a PDR add in flight, which can land after both rollback batches have
	// finished -- and install a rule matching an address this message reserved.
	var writeFinished bool

	rollBack = func() (PacketForwardingRules, bool) {
		// What the rollback removes: the rules this message created, and the rules it
		// updated onto a datapath entry other than the one the session's own version
		// occupies -- or that have no version of their own before the message at all.
		// UpdatePDR and UpdateQER find their rule in the session as the message has built
		// it so far, so an Update following a Create of the same ID replaces the rule that
		// Create just added, and only that final version is written. The restore writes
		// nothing for such a rule, so removing it cannot take out anything the restore
		// puts back.
		//
		// The second set is the one nothing else would ever reach. The restore below
		// re-adds the old key; it does not remove the new one, and the session's later
		// deletion names the rules the store describes, which are the old ones -- so a
		// moved entry would sit there for the life of the process, and with a FAR this
		// message created it would point at a rule the removal is about to take out.
		//
		// Only rules that actually moved may go. One whose key did not move occupies the
		// very entry the restore is about to write, so removing it would blackhole a flow
		// this message never changed, for the length of two datapath batches. A rule is
		// compared with every rule of its ID the session had, not with the first alone: a
		// quota gate or the session QER marking writes the rule it changed, and two rules
		// of one ID can sit on different entries.
		//
		// The created rules are copied out rather than appended to in place. They are the
		// front of addPDRs and addQERs, whose tails are the updates the loops below walk,
		// so appending would write into the range being read. As the loops stand that is
		// harmless -- an append never reaches past the element just read -- but the copy
		// is what makes it so a reader does not have to establish that.
		removePDRs := append([]pdr(nil), addPDRs[:createdPDRs]...)
		removeQERs := append([]qer(nil), addQERs[:createdQERs]...)

		for _, p := range addPDRs[createdPDRs:] {
			if !before.holdsPDREntry(p) {
				removePDRs = append(removePDRs, p)
			}
		}

		for _, q := range addQERs[createdQERs:] {
			if !before.holdsQEREntry(q) {
				removeQERs = append(removeQERs, q)
			}
		}

		// A FAR is keyed by its own ID and the session's, so an update cannot move one.
		remove := PacketForwardingRules{
			pdrs: removePDRs,
			fars: addFARs[:createdFARs],
			qers: removeQERs,
		}

		// A refused removal of a created rule does not mean the datapath kept it.
		// commandOutcome would pass a module's refusal of a delete straight through, and
		// TestSendMsgToUPFRejectsADeleteTheModuleRefused shows that it does -- but no
		// module produces one for a rule it holds: the codes the three delete paths
		// return are ENOENT, which counts as success here, and EINVAL for an argument no
		// stored rule can make. So what reaches here is a rule that could not be
		// translated or marshalled, which was never programmed either -- the reasoning
		// the establishment rollback records. A module that learns to refuse a delete of
		// a rule it holds changes that, and this line with it.
		//
		// Whether the removal finished is what sendError needs to give back an address
		// this message reserved, and a refusal counts against it too: a rule nothing
		// produces a refusal for today is still not one this code has seen removed.
		delCause, delFinished, delConfirmed := upf.sendRemoval(remove)
		if delCause == ie.CauseRequestRejected {
			logger.PfcpLog.Warnln("could not translate a rule a refused modification created "+
				"in order to remove it; it was not programmed either, F-SEID:", localSEID)
		} else if !delConfirmed {
			// Lawful Interception: a created FAR whose delete was not answered may still be in
			// the datapath, and the session the store keeps names it only for its removal
			// (keepUnconfirmedRules), so no re-derivation will walk it again. recordRolledBack
			// has run, so a created FAR that was to duplicate counts as possibly duplicating.
			upf.ccEnabler.removalUnconfirmed(localSEID, remove.fars, "a refused session modification")
		}

		// Lawful Interception: the restore needs no interception confirmation here.
		// recordRolledBack has already recorded every FAR it writes as attempted -- not
		// duplicating -- and the session stays in the store with those FARs, so whatever the
		// restore left, the record claims no duplication, a FAR the tasking wants duplicating
		// disagrees with it, and a FAR this element ever turned on is pushed again by the next
		// pass whatever the record says (everDuplicated). Nothing is forgotten that a removal
		// report would be the only remedy for.
		modCause, modFinished := upf.SendMsgToUPFWithCompletion(upfMsgTypeMod, before, before)
		if modCause == ie.CauseRequestRejected {
			logger.PfcpLog.Warnln("datapath refused to restore the rules of a refused "+
				"modification; it may be missing rules this session describes, or holding "+
				"the refused modification's version of them, F-SEID:", localSEID)
		}

		return remove, writeFinished && delFinished && modFinished &&
			delCause != ie.CauseRequestRejected && modCause != ie.CauseRequestRejected
	}

	// Lawful Interception: the SMF's FARs above carry the SMF's view of each apply
	// action, which knows nothing of interception tasking. Re-deriving here is what
	// stops a routine modification from ending an interception mid-session — silently,
	// with the triggering function still believing it is running.
	//
	// The session's stripe is held from here, before the first datapath write, until this
	// handler returns, so a tasking pass pushing this session's FARs either sees whatever
	// stamp the handler made -- sessionProgrammed, farsRemoved or farsAttempted -- and leaves
	// them alone, or has pushed before this handler's writes reach the datapath. See
	// ccEnabler.sessionLocks.
	unlockSession := upf.ccEnabler.lockSession(localSEID)
	defer unlockSession()

	upf.ccEnabler.applyTasking(&session, &updated)

	// Lawful Interception: every refusal below runs sendError, and with it the rollback, which
	// re-writes every FAR the session held before this message as the store describes it. A
	// re-derivation records duplication without writing the store, so that copy can turn
	// duplication off on FARs this message never named. Both sets are recorded as *attempted*:
	// the pushed FARs, whose outcome is unknown, and the restored ones, which the rollback may
	// have turned off. A record claiming either still duplicates would agree with the tasking,
	// and a later pass would skip it. See farsAttempted.
	recordRolledBack := func() {
		upf.ccEnabler.farsAttempted(localSEID, updated.fars)
		upf.ccEnabler.farsAttempted(localSEID, before.fars)
	}

	cause, finished, confirmed := upf.sendDuplicationWrite(upfMsgTypeMod, session.PacketForwardingRules, updated)
	writeFinished = finished

	if cause == ie.CauseRequestRejected {
		// **A refusal does not mean the datapath is untouched**, so the rules this element was
		// told to push are recorded whatever the answer was. The same reasoning the deletion
		// stage below already carries, on the branch that reaches the datapath first: this
		// return is before PutSession, so sessionProgrammed — the only other thing that records
		// a push — never runs, and without this the datapath duplicates with nothing in this
		// element able to say so.
		//
		// Unlike the establishment branch, recording is the right remedy here: the session is in
		// the store, so the next re-derivation walks it and finds the entry.
		//
		// Recorded as *attempted*, not pushed. The outcome is unknown on this path, and a
		// record claiming the rules are duplicating would agree with the tasking — which is
		// what makes a later pass skip them, permanently, leaving an accepted warrant
		// producing nothing. See recordRolledBack.
		recordRolledBack()

		return sendError(ErrWriteToDatapath)
	}

	// A QER whose write did not finish may hold its gate either way, and the message is
	// answered as accepted all the same; marked, it is written again at the next poll.
	// That is every QER the message wrote, not only those whose gate changed: a QER the
	// marking moved keeps its closed gate but has it written to another entry, and an
	// Update QER the same message's grant reopens is open in the session already.
	if !finished && upf.enableUsageReporting {
		session.markQuotaGatesUnconfirmed(updated.qers)
	}

	// Every refusal from here on runs the rollback after the push above. See recordRolledBack.
	failAfterPush := func(err error) (message.Message, error) {
		recordRolledBack()

		return sendError(err)
	}

	if upf.enableEndMarker {
		endMarkers = endMarkerList
	}

	delPDRs := make([]pdr, 0, MaxItems)
	delFARs := make([]far, 0, MaxItems)
	delQERs := make([]qer, 0, MaxItems)

	// checkRemovals has found every rule these loops remove, so their refusals are not
	// expected; they are kept so that a removal the check missed is still refused, and
	// rolled back, rather than written.
	for _, rPDR := range smreq.RemovePDR {
		pdrID, err := rPDR.PDRID()
		if err != nil {
			return failAfterPush(err)
		}

		p, err := session.RemovePDR(uint32(pdrID))
		if err != nil {
			return failAfterPush(err)
		}

		delPDRs = append(delPDRs, *p)
	}

	for _, dFAR := range smreq.RemoveFAR {
		farID, err := dFAR.FARID()
		if err != nil {
			return failAfterPush(err)
		}

		f, err := session.RemoveFAR(farID)
		if err != nil {
			return failAfterPush(err)
		}

		delFARs = append(delFARs, *f)
	}

	for _, dQER := range smreq.RemoveQER {
		qerID, err := dQER.QERID()
		if err != nil {
			return failAfterPush(err)
		}

		q, err := session.RemoveQER(qerID)
		if err != nil {
			return failAfterPush(err)
		}

		delQERs = append(delQERs, *q)
	}

	// URR removal is done above, before the quota gates are applied; a URR left without a
	// PDR is known only once the PDRs are removed.
	if upf.enableUsageReporting {
		finalReports = append(finalReports, session.reportDissociated(before.pdrs, now)...)
	}

	deleted := PacketForwardingRules{
		pdrs: delPDRs,
		fars: delFARs,
		qers: delQERs,
	}

	cause, removalConfirmed := upf.sendRulesRemoval(deleted)
	if cause == ie.CauseRequestRejected {
		// Lawful Interception: the created and updated rules above were pushed to the
		// datapath before this stage ran, and this return is before PutSession — so
		// sessionProgrammed, the only thing that records a push, never happens. Record it
		// here or the datapath duplicates with nothing in this element able to say so, and
		// nothing able to turn it off.
		//
		// Recorded as *attempted* even when the push was confirmed: sendError runs the
		// rollback, which removes what this message created and restores the session's own
		// rules, so the datapath no longer holds what was pushed -- and the restore is
		// itself unconfirmed. Recording the push would claim duplication the rollback may
		// have turned off, and a claim that agrees with the tasking is one every later pass
		// skips. See recordRolledBack.
		recordRolledBack()

		return sendError(ErrWriteToDatapath)
	}

	// Lawful Interception: a Remove FAR whose delete was not answered is accepted all the same,
	// as before, and farsRemoved below drops the only record that it may be duplicating. So the
	// ADMF is told first, as on the deletion path.
	if !removalConfirmed {
		upf.ccEnabler.removalUnconfirmed(localSEID, delFARs, "a session modification")
	}

	// Lawful Interception: the removed FARs are gone from the session, so nothing that walks
	// it will ever reclaim what this element recorded about them — and a FAR re-created under
	// the same identifier would inherit the stale claim and never be programmed. See
	// farsRemoved.
	upf.ccEnabler.farsRemoved(localSEID, delFARs)

	err := pConn.store.PutSession(session)
	if err != nil {
		logger.PfcpLog.Errorf("failed to put PFCP session to store: %v", err)
	}

	// Lawful Interception: as in the establishment handler, and for the sharper
	// reason. Recorded before the store, a modification that brings a session within
	// a criterion hands a re-derivation still holding the pre-modification copy a
	// newer value to compare against — and that pass then pushes the FAR off, ending
	// an interception the tasking still requires.
	//
	// Only the updated FARs, because only those were pushed. The session's other rules are
	// whatever the datapath was told about them earlier, which is what the record already
	// says; restating them from this element's intent would replace an account of the
	// datapath with a copy of our own wishes for every rule this message did not touch.
	upf.ccEnabler.sessionProgrammed(&session, updated.fars, confirmed)

	// Build response message
	smres := message.NewSessionModificationResponse(0, /* MO?? <-- what's this */
		0,                                    /* FO <-- what's this? */
		remoteSEID,                           /* seid */
		smreq.SequenceNumber,                 /* seq # */
		0,                                    /* priority */
		ie.NewCause(ie.CauseRequestAccepted), /* accept it blindly for the time being */
	)

	for _, r := range finalReports {
		smres.UsageReport = append(smres.UsageReport, r.inSessionModificationResponse())
	}

	pConn.responses.put(retransmission, smres, time.Now())

	return smres, nil
}

func (pConn *PFCPConn) handleSessionDeletionRequest(msg message.Message) (message.Message, error) {
	upf := pConn.upf

	// The session's URRs report their usage in the response, so the counts the datapath
	// holds for them are read first, before sessionsMu: the read credits every session,
	// under each association's. The session is looked up without the lock only to skip
	// the read when it has no URRs.
	if r, ok := msg.(*message.SessionDeletionRequest); ok && upf.enableUsageReporting {
		if s, held := pConn.store.GetSession(r.SEID()); held && len(s.urrs) > 0 {
			pConn.drainUsage()
		}
	}

	pConn.sessionsMu.Lock()
	defer pConn.sessionsMu.Unlock()

	sdreq, ok := msg.(*message.SessionDeletionRequest)
	if !ok {
		return nil, errUnmarshal(errMsgUnexpectedType)
	}

	// A retransmission of a request this association answered: the session is gone.
	deletion := responseKey{
		msgType:   message.MsgTypeSessionDeletionRequest,
		localSEID: sdreq.SEID(),
		seq:       sdreq.SequenceNumber,
	}
	if rsp, answered := pConn.responses.get(deletion, time.Now()); answered {
		logger.PfcpLog.Debugln("answering a retransmitted Session Deletion Request for session",
			deletion.localSEID, "with its response")

		return rsp, nil
	}

	// Zero until the session is found. The lookup's own refusal is answered separately
	// below; every refusal after it is for a session the control plane has an SEID for,
	// and carries it.
	var remoteSEID uint64

	sendError := func(err error) (message.Message, error) {
		smres := message.NewSessionDeletionResponse(0, /* MO?? <-- what's this */
			0,                                    /* FO <-- what's this? */
			remoteSEID,                           /* seid */
			sdreq.SequenceNumber,                 /* seq # */
			0,                                    /* priority */
			ie.NewCause(ie.CauseRequestRejected), /* accept it blindly for the time being */
		)

		return smres, err
	}

	/* retrieve sessionRecord */
	localSEID := sdreq.SEID()

	session, ok := pConn.store.GetSession(localSEID)
	if !ok {
		// Teardown removes sessions after releasing sessionsMu, so while the association
		// is shutting down a miss may be a session it has just removed.
		if pConn.IsShutdown() {
			return message.NewSessionDeletionResponse(0, 0, 0, sdreq.SequenceNumber, 0,
				ie.NewCause(ie.CauseNoEstablishedPFCPAssociation)), ErrAssocReleasing
		}

		// 29.244 clause 7.2.2.4.2: a message for a session this node has no context for
		// is answered "Session context not found", under header SEID 0.
		err := ErrNotFoundWithParam("PFCP session", "localSEID", localSEID)

		return message.NewSessionDeletionResponse(0, 0, 0, sdreq.SequenceNumber, 0,
			ie.NewCause(ie.CauseSessionContextNotFound)), err
	}

	remoteSEID = session.remoteSEID

	// The association's teardown removes this session; removing it here as well would
	// count it out of the gauge twice.
	if pConn.IsShutdown() {
		return message.NewSessionDeletionResponse(0, 0, remoteSEID, sdreq.SequenceNumber, 0,
			ie.NewCause(ie.CauseNoEstablishedPFCPAssociation)), ErrAssocReleasing
	}

	// Every URR reports what it measured since its last report, zero or not (clause
	// 5.2.2.3.1). The reports come from a copy of the URRs: a refused deletion keeps the
	// session, and its usage is still there for the control plane's retry.
	var finalReports []usageReport

	if upf.enableUsageReporting {
		now := time.Now()

		for _, u := range slices.Clone(session.urrs) {
			finalReports = append(finalReports, u.finalReports(now)...)
		}
	}

	// This caller needs more than the cause. A batch that ran out of time is answered
	// accepted, which elsewhere is the answer that destroys nothing -- but here accepted
	// is what releases the address and forgets the session, and the session is the only
	// thing that still names the rules the batch may not have removed. Once it is gone,
	// no later message can name them: the control plane has been told it is gone too.
	//
	// So an unfinished deletion keeps the session and is refused. That costs the session
	// rather than the rules: a control plane that retries converges, because a delete of a
	// rule the datapath no longer holds is answered success, and one that does not leaves
	// the session here until the association is torn down -- counted, logged, and removed
	// at teardown with its rules still named. Where this UPF allocates the UE addresses it
	// also holds the address meanwhile, so that no other UE is given one a surviving rule
	// still matches; where the control plane allocates them there is no pool here to hold
	// it in, and the address goes back to the control plane's regardless.
	//
	// A modification that removes rules must not do the same. Its session is live and is
	// kept whatever the answer, and refusing would send it into a rollback whose restore
	// the late removal could then undo. That is why this is decided here and not in
	// SendMsgToUPF.
	//
	// Lawful Interception: the session's stripe, from before the datapath delete until this
	// handler returns, so a tasking pass cannot push one of these FARs back after the delete.
	// See ccEnabler.sessionLocks.
	unlockSession := upf.ccEnabler.lockSession(localSEID)
	defer unlockSession()

	cause, finished, _ := upf.sendRemoval(session.rulesToRemove())
	if cause == ie.CauseRequestRejected || !finished {
		return sendError(ErrWriteToDatapath)
	}

	upf.ippool.Release(session.localSEID)

	/* delete sessionRecord */
	pConn.RemoveSession(session)

	// Build response message
	smres := message.NewSessionDeletionResponse(0, /* MO?? <-- what's this */
		0,                                    /* FO <-- what's this? */
		session.remoteSEID,                   /* seid */
		sdreq.SequenceNumber,                 /* seq # */
		0,                                    /* priority */
		ie.NewCause(ie.CauseRequestAccepted), /* accept it blindly for the time being */
	)

	for _, r := range finalReports {
		smres.UsageReport = append(smres.UsageReport, r.inSessionDeletionResponse())
	}

	pConn.responses.put(deletion, smres, time.Now())

	return smres, nil
}

// handleDigestReport reports a downlink data notification to the control plane, and
// returns whether this association is the one holding the session. A notification
// carries only an F-SEID, so the caller cannot know which association owns it and has
// to offer it around.
func (pConn *PFCPConn) handleDigestReport(fseid uint64) bool {
	session, ok := pConn.store.GetSession(fseid)
	if !ok {
		return false
	}

	seq := pConn.getSeqNum()
	srreq := message.NewSessionReportRequest(0, /* MO?? <-- what's this */
		0,                            /* FO <-- what's this? */
		0,                            /* seid */
		seq,                          /* seq # */
		0,                            /* priority */
		ie.NewReportType(0, 0, 0, 1), /*upir, erir, usar, dldr int*/
	)
	srreq.Header.SEID = session.remoteSEID

	var pdrID uint32

	var farID uint32

	for _, pdr := range session.pdrs {
		if pdr.srcIface == core {
			pdrID = pdr.pdrID

			farID = pdr.farID

			break
		}
	}

	for _, far := range session.fars {
		if far.farID == farID {
			if far.applyAction&ActionNotify == 0 {
				// This association holds the session, so the notification is answered
				// here whatever the outcome: offering it on would only find peers that
				// do not know the F-SEID at all.
				logger.PfcpLog.Errorln("packet received for forwarding far. discard")

				return true
			}
		}
	}

	if pdrID == 0 {
		logger.PfcpLog.Errorln("no Pdr found for downlink")

		return true
	}

	srreq.DownlinkDataReport = ie.NewDownlinkDataReport(
		ie.NewPDRID(uint16(pdrID)))

	logger.PfcpLog.With("F-SEID", fseid, "PDR ID", pdrID).Infoln("sending Downlink Data Report")

	pConn.SendPFCPMsg(srreq)

	return true
}

// pfcpSRRspFlagDROBU is the DROBU bit of the PFCPSRRsp-Flags IE, TS 29.244 8.2.32. It asks
// the user plane to discard the packets it buffered for the session. go-pfcp offers a
// HasDROBU helper for PFCPSMReq-Flags but not for these, so the bit is tested here.
const pfcpSRRspFlagDROBU = 0x01

// reportDropBufferedRequest says when the control plane has asked for buffered packets to
// be discarded and this element cannot honour it. The BUFF apply action reaches this
// datapath as notify-only, so there is no store to discard -- honouring DROBU is part of
// downlink buffering, which is not implemented here. Without this the control plane's log
// reads as though buffering had been stopped while nothing acted on the request.
func reportDropBufferedRequest(srres *message.SessionReportResponse) {
	if srres.PFCPSRRspFlags == nil {
		return
	}

	flags, err := srres.PFCPSRRspFlags.PFCPSRRspFlags()
	if err != nil {
		logger.PfcpLog.Warnln("could not read PFCPSRRsp-Flags:", err)
		return
	}

	if flags&pfcpSRRspFlagDROBU != 0 {
		logger.PfcpLog.Warnln("DROBU requested for seq, but this datapath notifies rather than buffers, "+
			"so there is nothing to discard:", srres.SequenceNumber)
	}
}

func (pConn *PFCPConn) handleSessionReportResponse(msg message.Message) error {
	upf := pConn.upf

	pConn.sessionsMu.Lock()
	defer pConn.sessionsMu.Unlock()

	srres, ok := msg.(*message.SessionReportResponse)
	if !ok {
		return errUnmarshal(errMsgUnexpectedType)
	}

	if srres.Cause == nil {
		// Reject responses that omit the mandatory Cause to avoid nil deref on malformed PFCP messages.
		addr := pConn.RemoteAddr().String()
		logger.PfcpLog.Warnln("session Report Response without Cause from", addr)
		return errUnmarshal(ErrCauseMissing)
	}

	cause, err := srres.Cause.Cause()
	if err != nil {
		return errUnmarshal(err)
	}

	reportDropBufferedRequest(srres)

	if cause == ie.CauseRequestAccepted {
		return nil
	}

	logger.PfcpLog.Warnln("session req not accepted seq:", srres.SequenceNumber)

	seid := srres.SEID()

	if cause == ie.CauseSessionContextNotFound {
		// The association's teardown removes this session -- and may already have, since
		// it removes sessions after releasing sessionsMu, so check before the lookup.
		if pConn.IsShutdown() {
			return nil
		}

		sessItem, ok := pConn.store.GetSession(seid)
		if !ok {
			return errProcess(ErrNotFoundWithParam("PFCP session context", "SEID", seid))
		}

		logger.PfcpLog.Warnln("context not found, deleting session locally")

		// The datapath first, and the record only once it answered: the session is forgotten
		// below whatever the answer, and the record of which of its rules may be duplicating
		// goes with it, so a removal that may have left one is reported while that record can
		// still say so. Under the session's stripe from before the delete until this handler
		// returns, as in the deletion handler.
		unlockSession := upf.ccEnabler.lockSession(seid)
		defer unlockSession()

		rules := sessItem.rulesToRemove()

		// A refused removal is forgotten too, as at teardown, because what refuses a delete is
		// a rule that was never programmed: a delete of a rule the datapath does not hold is
		// answered ENOENT, which counts as success, so a refusal is of a rule that could not be
		// translated, as in the modification rollback above. It is reported all the same
		// where a rule may be duplicating, as at teardown, since nothing will name it again.
		cause, finished, confirmed := upf.sendRemoval(rules)
		if cause == ie.CauseRequestRejected {
			upf.ccEnabler.abandonedDuplication(seid, rules.fars, "a local session deletion")
		} else if !confirmed {
			upf.ccEnabler.removalUnconfirmed(seid, rules.fars, "a local session deletion")
		}

		// The address goes back to the pool here or never, because nothing can return it
		// once the session is forgotten -- but only once the removal of its rules has
		// finished, as at teardown: a rule a removal that did not finish left behind may
		// still match it, and another UE given it would have its traffic matched too.
		if finished {
			upf.ippool.Release(seid)
		} else {
			logger.PfcpLog.Warnln("the removal of a session deleted locally did not finish; "+
				"holding its UE address until the process restarts, F-SEID:", seid)
		}

		pConn.RemoveSession(sessItem)

		if cause == ie.CauseRequestRejected {
			return errProcess(
				ErrOperationFailedWithParam("delete session from datapath", "seid", seid))
		}

		return nil
	}

	return nil
}

// keepUnconfirmedRules records on the stored session the rules a refused modification's
// rollback could not confirm it removed, so that the session's removal names them. The
// store holds the session as it was before the modification, which is the version a
// refusal leaves in place. sessionsMu is held by the caller.
//
// The restore of that version is not known to be in place either, and the refused
// message may have written any quota gate the other way -- open for a grant, closed for a
// zero quota -- while the stored session records the gate as it was, confirmed. So every
// QER of the session is marked unconfirmed, and the next poll writes each gate again.
func (pConn *PFCPConn) keepUnconfirmedRules(localSEID uint64, rules PacketForwardingRules) {
	session, ok := pConn.store.GetSession(localSEID)
	if !ok {
		return
	}

	session.keepUnconfirmed(rules)

	if pConn.upf.enableUsageReporting {
		// A copy read from the store shares its slices; do not write through them.
		session.qers = slices.Clone(session.qers)
		session.markQuotaGatesUnconfirmed(session.qers)
	}

	if err := pConn.store.PutSession(session); err != nil {
		logger.PfcpLog.Errorf("failed to put PFCP session to store: %v", err)
	}
}

// errQueryNotSupported is a query for usage reports in the Session Modification Response,
// which this UPF does not send.
var errQueryNotSupported = errors.New("query URR not supported by this UPF")

// causeAllDynamicAddressesAreOccupied is Cause 79 (TS 29.244 clause 8.2.1), which go-pfcp
// does not define.
const causeAllDynamicAddressesAreOccupied uint8 = 79

// checkRemovals refuses a modification whose Remove PDR, Remove FAR or Remove QER names a
// rule the session does not hold, or whose rule ID cannot be read, with the error the
// removal loops would give it -- for the same IE, since it walks them in their order.
// A second Remove of one ID names a rule the first has taken out, unless the session holds
// two rules of that ID, as a Create naming a held ID leaves it.
func (s *PFCPSession) checkRemovals(smreq *message.SessionModificationRequest) error {
	if len(smreq.RemovePDR)+len(smreq.RemoveFAR)+len(smreq.RemoveQER) == 0 {
		return nil
	}

	type key struct {
		ruleType uint8
		id       uint32
	}

	taken := make(map[key]int)

	take := func(ruleType uint8, id uint32, held int) error {
		k := key{ruleType, id}
		if taken[k] >= held {
			return &ruleNotFound{ruleType: ruleType, ruleID: id}
		}

		taken[k]++

		return nil
	}

	for _, r := range smreq.RemovePDR {
		id, err := r.PDRID()
		if err != nil {
			return err
		}

		if err = take(ie.RuleIDTypePDR, uint32(id),
			countRules(s.pdrs, func(p pdr) bool { return p.pdrID == uint32(id) })); err != nil {
			return err
		}
	}

	for _, r := range smreq.RemoveFAR {
		id, err := r.FARID()
		if err != nil {
			return err
		}

		if err = take(ie.RuleIDTypeFAR, id,
			countRules(s.fars, func(f far) bool { return f.farID == id })); err != nil {
			return err
		}
	}

	for _, r := range smreq.RemoveQER {
		id, err := r.QERID()
		if err != nil {
			return err
		}

		if err = take(ie.RuleIDTypeQER, id,
			countRules(s.qers, func(q qer) bool { return q.qerID == id })); err != nil {
			return err
		}
	}

	return nil
}

// countRules counts the rules that match.
func countRules[R any](rules []R, match func(R) bool) int {
	n := 0

	for _, r := range rules {
		if match(r) {
			n++
		}
	}

	return n
}

// refusalCause is the cause a refused session message is answered with: "Rule
// creation/modification Failure" for a URR this UPF cannot store and apply as provisioned,
// a PDR its datapath cannot program, or an update or removal of a rule the session does
// not hold (clauses 6.3.2.3 and 6.3.3.3), "Service not supported" for a query for usage
// reports (clause 8.2.1), "All dynamic addresses are occupied" when the UE IP pool of the
// Network Instance is exhausted (clause 8.2.1),
// "Mandatory IE missing" or "Mandatory IE incorrect" for an IE that is missing or cannot
// be decoded (clause 7.6), "Request rejected" otherwise.
func refusalCause(err error) uint8 {
	var (
		urr            *urrNotActedOn
		unprogrammable *pdrNotProgrammable
		unknown        *ruleNotFound
	)

	invalid, isInvalid := errors.AsType[*invalidIE](err)

	switch {
	case errors.As(err, &urr), errors.As(err, &unprogrammable), errors.As(err, &unknown):
		return ie.CauseRuleCreationModificationFailure
	case isInvalid && invalid.missing:
		return ie.CauseMandatoryIEMissing
	case isInvalid:
		return ie.CauseMandatoryIEIncorrect
	case errors.Is(err, errQueryNotSupported):
		return ie.CauseServiceNotSupported
	case errors.Is(err, errPoolExhausted):
		return causeAllDynamicAddressesAreOccupied
	default:
		return ie.CauseRequestRejected
	}
}

// failedRuleID names the rule a refusal with "Rule creation/modification Failure" failed
// on, which the response then carries (Tables 7.5.3.1-1 and 7.5.5.1-1); nil for any other
// refusal.
func failedRuleID(err error) *ie.IE {
	if urr, ok := errors.AsType[*urrNotActedOn](err); ok {
		return ie.NewFailedRuleID(ie.RuleIDTypeURR, urr.urrID)
	}

	if unprogrammable, ok := errors.AsType[*pdrNotProgrammable](err); ok {
		return ie.NewFailedRuleID(ie.RuleIDTypePDR, uint32(unprogrammable.pdrID))
	}

	if unknown, ok := errors.AsType[*ruleNotFound](err); ok {
		return ie.NewFailedRuleID(unknown.ruleType, unknown.ruleID)
	}

	return nil
}

// offendingIE names the IE a refusal with "Mandatory IE missing" or "Mandatory IE
// incorrect" is for, which the response then carries (clause 7.6); nil for any other
// refusal.
func offendingIE(err error) *ie.IE {
	if invalid, ok := errors.AsType[*invalidIE](err); ok {
		return ie.NewOffendingIE(invalid.ieType)
	}

	return nil
}
