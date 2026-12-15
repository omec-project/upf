// SPDX-FileCopyrightText: 2026 Forsway Scandinavia AB
// SPDX-License-Identifier: Apache-2.0

package pfcpiface

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	pb "github.com/omec-project/upf-epc/pfcpiface/bess_pb"
	"github.com/wmnsk/go-pfcp/ie"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// The cause SendMsgToUPF returns is what every caller in messages_session.go compares
// against ie.CauseRequestRejected to decide whether the session exists. A batch that
// did not complete must therefore not be reported as accepted.

// newCauseTestBess builds the datapath the way SetUpfInfo does, so a QER finds the
// default QCI entry readQciQosMap guarantees.
func newCauseTestBess() *bess {
	b := &bess{client: moduleCommandStub{resp: &pb.CommandResponse{}}}
	b.readQciQosMap(&Conf{})

	return b
}

// unprogrammableRule is refused by CreatePortRangeCartesianProduct, so addPDR reports
// its failure without reaching the datapath client at all.
func unprogrammableRule() pdr {
	p := pdr{}
	p.appFilter.srcPortRange = newRangeMatchPortRange(100, 200)
	p.appFilter.dstPortRange = newRangeMatchPortRange(300, 400)

	return p
}

func TestSendMsgToUPFRejectsABatchThatDidNotComplete(t *testing.T) {
	b := newCauseTestBess()

	rules := PacketForwardingRules{pdrs: []pdr{unprogrammableRule()}}

	if cause := b.SendMsgToUPF(upfMsgTypeAdd, rules, PacketForwardingRules{}); cause != ie.CauseRequestRejected {
		t.Errorf("SendMsgToUPF() = %d for a rule that was never programmed, want CauseRequestRejected (%d)",
			cause, ie.CauseRequestRejected)
	}
}

// A session carries rules of all three kinds, and the ones that programmed fine must not
// mask the one that did not: a session holding any unprogrammed rule cannot forward what
// the control plane thinks it can.
func TestSendMsgToUPFRejectsASessionWithOneUnprogrammedRule(t *testing.T) {
	b := newCauseTestBess()

	rules := PacketForwardingRules{
		pdrs: []pdr{{}, unprogrammableRule(), {}},
		fars: []far{{}},
		qers: []qer{{}},
	}

	if cause := b.SendMsgToUPF(upfMsgTypeAdd, rules, PacketForwardingRules{}); cause != ie.CauseRequestRejected {
		t.Errorf("SendMsgToUPF() = %d for a session with one unprogrammed rule, want CauseRequestRejected (%d)",
			cause, ie.CauseRequestRejected)
	}
}

func TestSendMsgToUPFAcceptsABatchTheDatapathTook(t *testing.T) {
	b := newCauseTestBess()

	rules := PacketForwardingRules{
		pdrs: []pdr{{}},
		fars: []far{{}},
		qers: []qer{{}},
	}

	if cause := b.SendMsgToUPF(upfMsgTypeAdd, rules, PacketForwardingRules{}); cause != ie.CauseRequestAccepted {
		t.Errorf("SendMsgToUPF() = %d for a batch every rule of which was programmed, want CauseRequestAccepted (%d)",
			cause, ie.CauseRequestAccepted)
	}
}

// A message that carries no rules never reaches the join, and answering it as accepted is
// the behaviour every caller already relies on.
func TestSendMsgToUPFAcceptsAnEmptyBatch(t *testing.T) {
	b := &bess{}

	if cause := b.SendMsgToUPF(upfMsgTypeAdd, PacketForwardingRules{}, PacketForwardingRules{}); cause != ie.CauseRequestAccepted {
		t.Errorf("SendMsgToUPF() = %d for a message carrying no rules, want CauseRequestAccepted (%d)",
			cause, ie.CauseRequestAccepted)
	}
}

// shortTimeout shortens the datapath call Timeout for the rest of the test, so a test
// that waits for it to expire does not take a full second.
func shortTimeout(t *testing.T) {
	t.Helper()

	prev := Timeout
	Timeout = 50 * time.Millisecond

	t.Cleanup(func() { Timeout = prev })
}

// blockingModuleStub holds every datapath call until it is released, so a batch cannot
// complete within Timeout. The rule goroutines report once released, which the buffered
// done channel absorbs after the join has already given up.
type blockingModuleStub struct {
	pb.BESSControlClient

	release chan struct{}
}

func (s blockingModuleStub) ModuleCommand(
	_ context.Context, _ *pb.CommandRequest, _ ...grpc.CallOption,
) (*pb.CommandResponse, error) {
	<-s.release

	return &pb.CommandResponse{}, nil
}

// A batch that did not complete must not be answered as rejected. Nothing here knows what
// a timed-out batch left in the datapath, and on the establishment path a rejection has
// the caller remove the session -- so it would forget one whose rules may still be
// installed and forwarding. Accepted is not a claim that the rules landed; it is the
// answer that does not destroy state we cannot see.
func TestSendMsgToUPFDoesNotRejectABatchThatDidNotComplete(t *testing.T) {
	shortTimeout(t)

	release := make(chan struct{})
	defer close(release)

	b := &bess{client: blockingModuleStub{release: release}}
	b.readQciQosMap(&Conf{})

	rules := PacketForwardingRules{pdrs: []pdr{{}}}

	if cause := b.SendMsgToUPF(upfMsgTypeAdd, rules, PacketForwardingRules{}); cause != ie.CauseRequestAccepted {
		t.Errorf("SendMsgToUPF() = %d for a batch that timed out, want CauseRequestAccepted (%d); "+
			"a timed-out batch has an unknown subset of its rules programmed, so rejecting it "+
			"makes the caller discard a session the datapath may still hold",
			cause, ie.CauseRequestAccepted)
	}
}

// answeringBess builds the datapath the way newCauseTestBess does, but with a client
// that answers every module command the same way.
func answeringBess(resp *pb.CommandResponse, err error) *bess {
	b := &bess{client: moduleCommandStub{resp: resp, err: err}}
	b.readQciQosMap(&Conf{})

	return b
}

// errnoNoSpace is ENOSPC: what the modules answer for a table that is full, which is the
// refusal this whole chain exists to carry.
const errnoNoSpace = 28

// msgTableFull is the message that accompanies it, shared so that goconst does not count
// the third use of the literal against the two that came before.
const msgTableFull = "table is full"

// A module that refuses a rule answers over a *healthy* RPC: the gRPC error is nil and the
// refusal rides in the response. Until the workers reported what process* observed, that
// answer was logged and dropped -- the batch completed, every worker claimed it had
// programmed its rule, and the session was answered accepted while the datapath held none
// of it. A full table is the case that matters: it is reported by the modules and it
// persists, so every session after it is answered the same wrong way.
func TestSendMsgToUPFRejectsARuleTheModuleRefused(t *testing.T) {
	refused := &pb.CommandResponse{Error: &pb.Error{Code: errnoNoSpace, Errmsg: msgTableFull}}

	for _, tc := range []struct {
		name  string
		rules PacketForwardingRules
	}{
		{"PDR", PacketForwardingRules{pdrs: []pdr{{}}}},
		{"FAR", PacketForwardingRules{fars: []far{{}}}},
		{"QER", PacketForwardingRules{qers: []qer{{}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := answeringBess(refused, nil)

			if cause := b.SendMsgToUPF(upfMsgTypeAdd, tc.rules, PacketForwardingRules{}); cause != ie.CauseRequestRejected {
				t.Errorf("SendMsgToUPF() = %d for a %s the module refused, want CauseRequestRejected (%d)",
					cause, tc.name, ie.CauseRequestRejected)
			}
		})
	}
}

// A delete is the exception, and it has to be: "the rule is not there" is the state a
// delete is asking for. A batch that timed out is answered accepted with an unknown
// subset of its rules in place, and the session's later deletion names all of them, so a
// delete legitimately reaches for rules that were never programmed; treating that as a
// refusal would reject deletions that did exactly what they were asked. ExactMatch
// answers ENOENT for a rule it does not hold, WildcardMatch for a mask it has no rule
// under.
func TestSendMsgToUPFAcceptsADeleteOfARuleTheDatapathDoesNotHold(t *testing.T) {
	b := answeringBess(&pb.CommandResponse{
		Error: &pb.Error{Code: errnoNoEntry, Errmsg: "rule doesn't exist"},
	}, nil)

	rules := PacketForwardingRules{pdrs: []pdr{{}}, fars: []far{{}}, qers: []qer{{}}}

	if cause := b.SendMsgToUPF(upfMsgTypeDel, rules, PacketForwardingRules{}); cause != ie.CauseRequestAccepted {
		t.Errorf("SendMsgToUPF() = %d deleting rules the datapath does not hold, want CauseRequestAccepted (%d); "+
			"a delete that finds nothing has reached the state it asked for",
			cause, ie.CauseRequestAccepted)
	}
}

// The exception above is confined to deletes for a reason: bessctl answers ENOENT for a
// module that is not in the graph at all, so if an add were excepted too a mistyped or
// missing pdrLookup would read as a datapath that had accepted every rule. An add reports
// it, which is what makes a missing module impossible to hide.
func TestSendMsgToUPFRejectsAnAddAnsweredWithNoEntry(t *testing.T) {
	b := answeringBess(&pb.CommandResponse{
		Error: &pb.Error{Code: errnoNoEntry, Errmsg: "No module 'pdrLookup' found"},
	}, nil)

	rules := PacketForwardingRules{pdrs: []pdr{{}}}

	if cause := b.SendMsgToUPF(upfMsgTypeAdd, rules, PacketForwardingRules{}); cause != ie.CauseRequestRejected {
		t.Errorf("SendMsgToUPF() = %d for an add answered ENOENT, want CauseRequestRejected (%d); "+
			"the delete exception must not reach the add path",
			cause, ie.CauseRequestRejected)
	}
}

// An RPC that did not complete says nothing about what the datapath did with the rule,
// and must not be reported as a refusal. SendMsgToUPF answers a batch that did not
// complete as accepted so that an uncertain result does not have the caller tear down a
// session the datapath may still hold -- and a rule reported as refused would reach the
// opposite answer.
//
// This is the common shape, not a corner: the context these calls carry is created before
// GRPCJoin's timer starts, so a slow datapath expires the context first and every worker
// sees DeadlineExceeded while the join itself never times out.
func TestSendMsgToUPFDoesNotRejectARuleWhoseRPCDidNotComplete(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"deadline exceeded", status.Error(codes.DeadlineExceeded, "context deadline exceeded")},
		{"connection refused", status.Error(codes.Unavailable, "connection refused")},
		{"entry not found", status.Error(codes.NotFound, "entry not found")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := answeringBess(nil, tc.err)

			rules := PacketForwardingRules{pdrs: []pdr{{}}, fars: []far{{}}, qers: []qer{{}}}

			if cause := b.SendMsgToUPF(upfMsgTypeAdd, rules, PacketForwardingRules{}); cause != ie.CauseRequestAccepted {
				t.Errorf("SendMsgToUPF() = %d for a batch whose RPCs did not complete, want CauseRequestAccepted (%d); "+
					"nothing here knows what the datapath did, and rejecting makes the caller discard a session it may hold",
					cause, ie.CauseRequestAccepted)
			}
		})
	}
}

// The exception is only for the rule being absent. A module that refuses to remove a rule
// it does hold leaves the datapath forwarding traffic the control plane believes it has
// stopped, and that has to reach the cause.
func TestSendMsgToUPFRejectsADeleteTheModuleRefused(t *testing.T) {
	b := answeringBess(&pb.CommandResponse{Error: &pb.Error{Code: errnoNoSpace, Errmsg: "cannot delete"}}, nil)

	rules := PacketForwardingRules{pdrs: []pdr{{}}}

	if cause := b.SendMsgToUPF(upfMsgTypeDel, rules, PacketForwardingRules{}); cause != ie.CauseRequestRejected {
		t.Errorf("SendMsgToUPF() = %d for a delete the module refused, want CauseRequestRejected (%d)",
			cause, ie.CauseRequestRejected)
	}
}

// AddSliceInfo is the only caller of a datapath worker that is not SendMsgToUPF, and it
// returned nil whatever the join said -- so the slice-meter reporting this change adds
// would have been discarded one layer up, which is the shape that made the first attempt
// at this chain ineffective. It reports a refusal on the same condition SendMsgToUPF uses,
// and an unanswered meter as errUnconfirmed, never as a refusal.
func TestAddSliceInfoReportsAMeterTheDatapathRefused(t *testing.T) {
	b := answeringBess(&pb.CommandResponse{
		Error: &pb.Error{Code: errnoNoSpace, Errmsg: msgTableFull},
	}, nil)

	if err := b.AddSliceInfo(&SliceInfo{uplinkMbr: 100000, downlinkMbr: 100000}); err == nil || errors.Is(err, errUnconfirmed) {
		t.Errorf("AddSliceInfo() = %v for a meter the datapath refused, want a refusal", err)
	}
}

func TestAddSliceInfoConfirmsAMeterTheDatapathTook(t *testing.T) {
	b := answeringBess(&pb.CommandResponse{}, nil)

	if err := b.AddSliceInfo(&SliceInfo{uplinkMbr: 100000, downlinkMbr: 100000}); err != nil {
		t.Errorf("AddSliceInfo() = %v for a meter the datapath took, want nil", err)
	}
}

// A failed RPC completes the batch, and GRPCJoin counts it as succeeded, but the datapath
// never answered it.
func TestAddSliceInfoReportsAFailedRPCAsUnconfirmed(t *testing.T) {
	b := answeringBess(nil, context.DeadlineExceeded)

	if err := b.AddSliceInfo(&SliceInfo{uplinkMbr: 100000, downlinkMbr: 100000}); !errors.Is(err, errUnconfirmed) {
		t.Errorf("AddSliceInfo() = %v for a meter whose RPC failed, want errUnconfirmed", err)
	}
}

// The uplink meter goes unanswered and the downlink one is refused: a plain refusal would hide
// that the uplink meter may still be installed.
func TestAddSliceInfoReportsALostThenRefusedMeterAsUnconfirmed(t *testing.T) {
	b := &bess{client: &firstLostThenRefusedStub{}}
	b.readQciQosMap(&Conf{})

	if err := b.AddSliceInfo(&SliceInfo{uplinkMbr: 100000, downlinkMbr: 100000}); !errors.Is(err, errUnconfirmed) {
		t.Errorf("AddSliceInfo() = %v for a lost uplink and a refused downlink meter, want errUnconfirmed", err)
	}
}

func TestAddSliceInfoReportsABatchThatTimedOutAsUnconfirmed(t *testing.T) {
	shortTimeout(t)

	release := make(chan struct{})
	defer close(release)

	b := &bess{client: blockingModuleStub{release: release}}
	b.readQciQosMap(&Conf{})

	if err := b.AddSliceInfo(&SliceInfo{uplinkMbr: 100000, downlinkMbr: 100000}); !errors.Is(err, errUnconfirmed) {
		t.Errorf("AddSliceInfo() = %v for a batch that timed out, want errUnconfirmed; "+
			"an incomplete batch says nothing about what the datapath did", err)
	}
}

// SendMsgToUPFWithCompletion answers a batch that ran out of time with the same cause
// SendMsgToUPF does -- accepted -- and says that it did not finish, which is the part a
// caller that forgets a session on acceptance needs and the cause cannot carry.
func TestSendMsgToUPFWithCompletionReportsABatchThatDidNotFinish(t *testing.T) {
	shortTimeout(t)

	release := make(chan struct{})
	defer close(release)

	b := &bess{client: blockingModuleStub{release: release}}
	b.readQciQosMap(&Conf{})

	rules := PacketForwardingRules{pdrs: []pdr{{}}}

	cause, finished := b.SendMsgToUPFWithCompletion(upfMsgTypeDel, rules, PacketForwardingRules{})

	if cause != ie.CauseRequestAccepted {
		t.Errorf("the cause for a batch that timed out is %d, want CauseRequestAccepted (%d); "+
			"the cause SendMsgToUPF gives is unchanged, and every other caller relies on it",
			cause, ie.CauseRequestAccepted)
	}

	if finished {
		t.Error("a batch that timed out is reported as finished")
	}
}

func TestSendMsgToUPFWithCompletionReportsABatchThatFinished(t *testing.T) {
	b := answeringBess(&pb.CommandResponse{}, nil)

	rules := PacketForwardingRules{pdrs: []pdr{{}}}

	if _, finished := b.SendMsgToUPFWithCompletion(upfMsgTypeDel, rules, PacketForwardingRules{}); !finished {
		t.Error("a batch the datapath answered is reported as not finished")
	}
}

// A batch whose RPCs failed joins in time -- the workers all return -- but the datapath
// answered none of them, so it may hold any of the rules, or come to once a late RPC
// lands. Reported as finished, a caller that releases a UE address on a finished removal
// would hand another UE an address a surviving rule still matches. The cause is the
// accepted one TestSendMsgToUPFDoesNotRejectARuleWhoseRPCDidNotComplete requires.
func TestSendMsgToUPFWithCompletionDoesNotFinishABatchWhoseRPCsFailed(t *testing.T) {
	for _, method := range []upfMsgType{upfMsgTypeAdd, upfMsgTypeDel} {
		for _, rules := range []PacketForwardingRules{
			{pdrs: []pdr{{}}},
			{fars: []far{{}}},
			{qers: []qer{{}}},
		} {
			b := answeringBess(nil, status.Error(codes.DeadlineExceeded, "context deadline exceeded"))

			cause, finished := b.SendMsgToUPFWithCompletion(method, rules, PacketForwardingRules{})
			if cause != ie.CauseRequestAccepted || finished {
				t.Errorf("SendMsgToUPFWithCompletion(%d, %+v) = (%d, %t) for RPCs that failed, "+
					"want (%d, false)", method, rules, cause, finished, ie.CauseRequestAccepted)
			}
		}
	}
}

// firstLostThenRefusedStub loses the first command to a failed RPC and refuses every one
// after it, which is the order that let a worker's refusal hide the command it lost.
type firstLostThenRefusedStub struct {
	pb.BESSControlClient

	mu    sync.Mutex
	calls int
}

func (s *firstLostThenRefusedStub) ModuleCommand(
	_ context.Context, _ *pb.CommandRequest, _ ...grpc.CallOption,
) (*pb.CommandResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.calls++
	if s.calls == 1 {
		return nil, status.Error(codes.DeadlineExceeded, "context deadline exceeded")
	}

	return &pb.CommandResponse{Error: &pb.Error{Code: errnoNoSpace, Errmsg: msgTableFull}}, nil
}

// A worker that sends more than one command -- a PDR whose port range expands into
// several rules, a QER's uplink and downlink -- can lose one to a failed RPC and then have
// a later one refused. The batch is refused, and it is not finished either: the lost
// command may still land, so a caller must not release the address it matches.
func TestSendMsgToUPFWithCompletionKeepsALostCommandBehindALaterRefusal(t *testing.T) {
	multiPortPDR := pdr{}
	multiPortPDR.appFilter.srcPortRange = newRangeMatchPortRange(100, 102)
	multiPortPDR.appFilter.dstPortRange = newWildcardPortRange()

	for _, tc := range []struct {
		name   string
		method upfMsgType
		rules  PacketForwardingRules
	}{
		{"add of a multi-port PDR", upfMsgTypeAdd, PacketForwardingRules{pdrs: []pdr{multiPortPDR}}},
		{"delete of a multi-port PDR", upfMsgTypeDel, PacketForwardingRules{pdrs: []pdr{multiPortPDR}}},
		{"add of a QER", upfMsgTypeAdd, PacketForwardingRules{qers: []qer{{}}}},
		{"delete of a QER", upfMsgTypeDel, PacketForwardingRules{qers: []qer{{}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stub := &firstLostThenRefusedStub{}
			b := &bess{client: stub}
			b.readQciQosMap(&Conf{})

			cause, finished := b.SendMsgToUPFWithCompletion(tc.method, tc.rules, PacketForwardingRules{})

			if stub.calls < 2 {
				t.Fatalf("the worker sent %d command(s), so it cannot lose one and then be refused", stub.calls)
			}

			if cause != ie.CauseRequestRejected || finished {
				t.Errorf("SendMsgToUPFWithCompletion() = (%d, %t) for a lost command and a refused one, "+
					"want (%d, false)", cause, finished, ie.CauseRequestRejected)
			}
		})
	}
}

// The usage monitor writes a quota gate as a modification of its QER, and takes the gate
// as in place only when the batch is accepted and finished. A gate the datapath refused,
// or whose RPC failed, may not be in place: taken as in place, the monitor would never
// write it again, and the traffic would run on past its quota.
func TestAModifiedQERIsAcceptedAndFinishedOnlyWhenTheDatapathTookIt(t *testing.T) {
	q := qer{qerID: 1, qosLevel: ApplicationQos, quotaClosed: true}

	for _, tc := range []struct {
		name string
		resp *pb.CommandResponse
		err  error
		took bool
	}{
		{"taken", &pb.CommandResponse{}, nil, true},
		{"refusal", &pb.CommandResponse{Error: &pb.Error{Code: errnoNoSpace, Errmsg: msgTableFull}}, nil, false},
		{"RPC failed", nil, status.Error(codes.Unavailable, "connection refused"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cause, finished := answeringBess(tc.resp, tc.err).SendMsgToUPFWithCompletion(
				upfMsgTypeMod, PacketForwardingRules{}, PacketForwardingRules{qers: []qer{q}})
			if took := cause == ie.CauseRequestAccepted && finished; took != tc.took {
				t.Errorf("SendMsgToUPFWithCompletion() = (%d, %t), want accepted and finished: %t",
					cause, finished, tc.took)
			}
		})
	}
}
