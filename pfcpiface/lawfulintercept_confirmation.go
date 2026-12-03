// SPDX-FileCopyrightText: 2026 Forsway Scandinavia AB
// SPDX-License-Identifier: Apache-2.0

package pfcpiface

import (
	"context"

	"github.com/omec-project/upf-epc/logger"
	"github.com/wmnsk/go-pfcp/ie"
	"go.uber.org/zap"
)

// A batch of datapath writes has two outcomes that must not be collapsed into one: the
// PFCP cause the SMF is told, and whether this element can say the writes were applied.
//
// They differ on exactly one case, and it is the common one. A worker whose RPC did not
// complete -- bessd down, or a context deadline reached before GRPCJoin's own timer --
// learns nothing about what the datapath did with the rule. SendMsgToUPF deliberately
// answers that as accepted, because rejecting it would have the caller forget a session
// whose rules may still be installed. For an interception that leniency is unsafe in the
// other direction: a duplication FAR recorded as programmed drops out of every later
// re-derivation, so no pass retries it, and an accepted warrant produces nothing while
// this element reports itself healthy.
//
// ETSI TS 103 221-1 clause 5.3 requires the element to hold that as a fault rather than a
// warning -- "any issue which loses traffic is categorized as a fault" -- and clause
// 6.5.2.2 names the category: "currently unable to collect traffic but not terminating".
// Clause 5.2.2 gives the element room to resolve it, since an action that cannot complete
// within TIME1 (five seconds by default) is answered "OK - Acknowledged" with a status
// report to follow; the PFCP batch deadline is one second, so the next re-derivation has
// time to confirm or to keep the fault standing.
//
// SendMsgToUPFWithCompletion already says which case it was: a batch finishes only when every
// command in it was answered within Timeout. So a write is confirmed when it finished and was
// accepted, and the interception plane reads nothing beyond the datapath contract.
func writeConfirmed(cause uint8, finished bool) bool {
	return finished && cause == ie.CauseRequestAccepted
}

// A batch the interception plane makes on its own is kept out of the general log the way it is
// kept out of upf_datapath_write_duration_seconds (see sendDuplicationPush). Each rule it writes
// would be logged with the session's F-SEID and tunnel, and a failed write with the module it
// failed in, with no PFCP Session Modification before them, so the log alone would show an
// operator which session a tasking had just reached. What the push could not confirm still goes
// to the ADMF, through writeConfirmed above.
type quietBatchKey struct{}

// silentLog is what batchLog gives a batch marked by withoutGeneralLog: a log that writes nothing.
var silentLog = zap.NewNop().Sugar()

// withoutGeneralLog marks a batch's context so that batchLog gives it silentLog.
func withoutGeneralLog(ctx context.Context) context.Context {
	return context.WithValue(ctx, quietBatchKey{}, true)
}

// batchLog is the log a datapath write under ctx writes to: the general BESS log, or silentLog for
// a batch marked by withoutGeneralLog.
func batchLog(ctx context.Context) *zap.SugaredLogger {
	if quiet, _ := ctx.Value(quietBatchKey{}).(bool); quiet {
		return silentLog
	}

	return logger.BessLog
}

// pushingDatapath is the datapath half of the interception plane's own modifications, those
// made outside any PFCP procedure, which a datapath that keeps general write metrics leaves out
// of them. See bess.sendDuplicationPush. Optional, and deliberately not part of the datapath
// interface: a datapath without it is asked through SendMsgToUPFWithCompletion.
type pushingDatapath interface {
	sendDuplicationPush(all, updated PacketForwardingRules) (cause uint8, finished bool)
}

// Found by type assertion, so a bess that stopped implementing it would have interception
// writes timed in a general metric and logged, instead of failing to build.
var _ pushingDatapath = (*bess)(nil)

// sendDuplicationWrite is SendMsgToUPFWithCompletion for a batch an interception depends on: the
// same PFCP cause and completion, and whether the batch is confirmed -- finished and accepted.
func (u *upf) sendDuplicationWrite(
	method upfMsgType, all, updated PacketForwardingRules,
) (cause uint8, finished, confirmed bool) {
	cause, finished = u.SendMsgToUPFWithCompletion(method, all, updated)

	return cause, finished, writeConfirmed(cause, finished)
}

// sendDuplicationPush is sendDuplicationWrite for a modification the interception plane makes
// on its own: the cause and whether it was confirmed, from a datapath that does not count it
// among its PFCP writes.
func (u *upf) sendDuplicationPush(all, updated PacketForwardingRules) (uint8, bool) {
	if p, ok := u.datapath.(pushingDatapath); ok {
		cause, finished := p.sendDuplicationPush(all, updated)

		return cause, writeConfirmed(cause, finished)
	}

	cause, _, confirmed := u.sendDuplicationWrite(upfMsgTypeMod, all, updated)

	return cause, confirmed
}

// sendRemoval deletes a session's rules and answers the cause, whether the batch finished, and
// whether it was confirmed. A removal needs all three: the cause says whether the datapath
// refused, completion whether the UE address can go back, and confirmation whether a
// duplication rule the session held is known to be gone.
func (u *upf) sendRemoval(all PacketForwardingRules) (uint8, bool, bool) {
	cause, finished := u.SendMsgToUPFWithCompletion(upfMsgTypeDel, all, PacketForwardingRules{})

	return cause, finished, writeConfirmed(cause, finished)
}

// sendRulesRemoval is sendRemoval for rules removed from a session that stays: a modification's
// Remove FAR stage. That caller does not act on completion, only on the cause and confirmation.
func (u *upf) sendRulesRemoval(rules PacketForwardingRules) (uint8, bool) {
	cause, _, confirmed := u.sendRemoval(rules)

	return cause, confirmed
}
