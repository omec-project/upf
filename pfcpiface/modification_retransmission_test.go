// SPDX-FileCopyrightText: 2026 The Linux Foundation
// SPDX-License-Identifier: Apache-2.0

package pfcpiface

import (
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wmnsk/go-pfcp/ie"
	"github.com/wmnsk/go-pfcp/message"
)

var testSeq atomic.Uint32

// nextTestSeq is a new request's sequence number. A control plane gives each request its
// own, and a modification that reused an accepted one's would be answered as its
// retransmission.
func nextTestSeq() uint32 {
	return testSeq.Add(1) + 1000
}

// A control plane that lost a Session Modification Response retransmits the request
// (TS 29.244 clause 6.4). Handled again, a removal would be refused for the URR it already
// removed, telling the control plane a modification that took effect failed. It is
// answered with the first response instead, final usage report and all, without reading
// the datapath's counts again.
func TestARetransmittedModificationIsAnsweredWithTheFirstResponse(t *testing.T) {
	rs := newFinalUsageSetup(t)

	rs.reader.set(downlinkCounts(rs.localSEID, 2*mb))

	removal := func(seq uint32) (message.Message, error) {
		return rs.pConn.handleSessionModificationRequest(message.NewSessionModificationRequest(
			0, 0, rs.localSEID, seq, 0, ie.NewRemoveURR(ie.NewURRID(testURRID))))
	}

	first, err := removal(2)
	if err != nil {
		t.Fatalf("the removal was refused: %v", err)
	}

	if reports := first.(*message.SessionModificationResponse).UsageReport; len(reports) != 1 {
		t.Fatalf("the removal reported %d usage reports, expected the removed URR's", len(reports))
	}

	reader := &countingReader{}
	rs.monitor.reader = reader
	rs.monitor.lastRead = time.Time{} // a drain would read

	again, err := removal(2)
	if err != nil {
		t.Fatalf("the retransmitted modification was refused: %v", err)
	}

	if again != first {
		t.Fatal("the retransmitted modification was answered with a new response, not the first")
	}

	if reader.reads != 0 {
		t.Fatalf("the retransmission read the datapath's counts %d times", reader.reads)
	}

	// A new request is not a retransmission: the URR is gone, so it is refused.
	if _, err := removal(3); !errors.Is(err, errNotFound) {
		t.Fatalf("a new removal of a removed URR was answered with %v, expected a refusal "+
			"for the missing URR", err)
	}

	// Nor is a deletion with the modification's sequence number.
	if rsp := rs.deleteSession(t, 2); rsp.MessageType() != message.MsgTypeSessionDeletionResponse {
		t.Fatalf("a deletion was answered with message type %d", rsp.MessageType())
	}

	if _, held := rs.pConn.store.GetSession(rs.localSEID); held {
		t.Fatal("a deletion with the modification's sequence number was answered from the cache, " +
			"and the session was not deleted")
	}
}

// A refused modification leaves the session as it was (clause 6.3.3.3), so its
// retransmission is handled afresh rather than answered with the refusal: a datapath that
// refused one write may take the next.
func TestARefusedModificationIsNotReplayed(t *testing.T) {
	pConn, dp, localSEID := rollbackConn(t)
	dp.refuseNextWrite = true

	drop := func() (message.Message, error) {
		return pConn.handleSessionModificationRequest(
			message.NewSessionModificationRequest(0, 0, localSEID, 2, 0, dropTheDownlinkFAR()))
	}

	if _, err := drop(); !errors.Is(err, ErrWriteToDatapath) {
		t.Fatalf("the modification was answered with %v, expected the datapath's refusal", err)
	}

	rsp, err := drop()
	if err != nil {
		t.Fatalf("the retransmitted modification was refused again: %v", err)
	}

	smres, ok := rsp.(*message.SessionModificationResponse)
	if !ok {
		t.Fatalf("expected a Session Modification Response, got %T", rsp)
	}

	assertAccepted(t, smres.Cause, "retransmitted modification")
}
