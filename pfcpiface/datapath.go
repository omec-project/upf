// SPDX-License-Identifier: Apache-2.0
// Copyright 2020-present Intel Corporation

package pfcpiface

import (
	"net"

	"github.com/prometheus/client_golang/prometheus"
)

type upfMsgType int

const (
	upfMsgTypeAdd upfMsgType = iota
	upfMsgTypeMod
	upfMsgTypeDel
	upfMsgTypeClear
)

const (
	upfMethodAdd    = "add"
	upfMethodModify = "modify"
	upfMethodDelete = "delete"
	upfMethodClear  = "clear"
)

func (u upfMsgType) String() string {
	switch u {
	case upfMsgTypeAdd:
		return upfMethodAdd
	case upfMsgTypeMod:
		return upfMethodModify
	case upfMsgTypeDel:
		return upfMethodDelete //nolint
	case upfMsgTypeClear:
		return upfMethodClear
	default:
		return UnknownString
	}
}

// Datapath is what the PFCP agent programs: BESS (NewBESS) in the UPF, or a fake in
// tests. Its methods use the agent's own types, so implementations live in this
// package.
type Datapath interface {
	/* Close any pending sessions */
	Exit()
	/* setup internal parameters and channel with datapath */
	SetUpfInfo(u *upf, conf *Conf) error
	/* set up slice info */
	AddSliceInfo(sliceInfo *SliceInfo) error
	/* write endMarker to datapath */
	SendEndMarkers(endMarkerList *[][]byte) error
	/* write pdr/far/qer to datapath */
	// "master" function to send create/update/delete messages to UPF.
	// "newRules" PacketForwardingRules are only used for update messages to UPF.
	// TODO: we should have better CRUD API, with a single function per message type.
	SendMsgToUPF(method upfMsgType, all PacketForwardingRules, newRules PacketForwardingRules) uint8
	// SendMsgToUPFWithCompletion is SendMsgToUPF with the other half of the answer:
	// whether the batch finished -- every rule answered by the datapath in time, none
	// lost to a timeout or a failed RPC. The cause alone answers such a batch as
	// accepted, which is right for a caller that forgets a session on a rejection and
	// wrong for one that forgets it, or releases its UE address, on an acceptance; a
	// caller of the second kind needs to know which it was.
	SendMsgToUPFWithCompletion(
		method upfMsgType, all PacketForwardingRules, newRules PacketForwardingRules,
	) (cause uint8, finished bool)
	/* check of communication channel to datapath is setup */
	IsConnected(accessIP *net.IP) bool
}

// upfMetricsReader is the part of a datapath that reports its ports' traffic,
// their latency and jitter, and GTP-U path monitoring, for upfCollector. A
// datapath without it reports none of these metrics.
type upfMetricsReader interface {
	SummaryLatencyJitter(uc *upfCollector, ch chan<- prometheus.Metric)
	PortStats(uc *upfCollector, ch chan<- prometheus.Metric)
	SummaryGtpuLatency(uc *upfCollector, ch chan<- prometheus.Metric)
}

// sessionStatsReader is the part of a datapath that reports per-session
// traffic, for PfcpNodeCollector. A read can reset what it reads: BESS flips
// its FlowMeasure buffers. A datapath without it reports no session metrics.
type sessionStatsReader interface {
	SessionStats(pc *PfcpNodeCollector, ch chan<- prometheus.Metric) error
}
