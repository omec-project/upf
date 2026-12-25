// SPDX-License-Identifier: Apache-2.0
// Copyright 2020-present Intel Corporation

package pfcpiface

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"net"
	"sync"
	"time"

	"github.com/omec-project/upf-epc/logger"
	pb "github.com/omec-project/upf-epc/pfcpiface/bess_pb"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/wmnsk/go-pfcp/ie"
	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/connectivity"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/protobuf/types/known/anypb"
)

const (
	// DefaultBurstSize for cbs, pbs required for dpdk metering. 32 MTUs.
	DefaultBurstSize = 32 * 1514
	// SockAddr : Unix Socket path to read bess notification from.
	SockAddr = "/tmp/notifycp"
	// PfcpAddr : Unix Socket path to send end marker packet.
	PfcpAddr = "/tmp/pfcpport"
	// AppQerLookup: Application Qos table Name.
	AppQerLookup = "appQERLookup"
	// SessQerLookup: Session Qos table Name.
	SessQerLookup = "sessionQERLookup"
	// PreQosFlowMeasure: Pre QoS measurement module name.
	PreQosFlowMeasure = "preQosFlowMeasure"
	// PostDlQosFlowMeasure: Post QoS measurement downlink module name.
	PostDlQosFlowMeasure = "postDLQosFlowMeasure"
	// PostUlQosFlowMeasure: Post QoS measurement uplink module name.
	PostUlQosFlowMeasure = "postULQosFlowMeasure"
	// GtpuPathMonitoringMeasure: Gtpu Path Monitoring measurement module name.
	GtpuPathMonitoringMeasure = "gtpuPathMonitoring"
	// far-action specific values.
	farForwardD = 0x0
	farForwardU = 0x1
	farDrop     = 0x2
	farNotify   = 0x4
	// Lawful Interception forward-and-duplicate actions: forward the subscriber's
	// packet as usual AND tee a copy to the LI X3 egress. They are written to the
	// FAR's fwd_action value, on which the BESS pipeline's executeFAR Split routes
	// them to the LI Replicate tee (see conf). Downlink and uplink are distinct so
	// the subscriber copy keeps its direction.
	farForwardDAndDuplicate = 0x5
	farForwardUAndDuplicate = 0x6
	// farForwardUEncapAndDuplicate is the uplink variant for a FAR with outer header
	// creation, toward another UPF over N9. GtpuEncap runs before executeFAR, so its
	// copy is the GTP-U packet rather than the target's own, which the X3 shipper must
	// know to read the target's packet and label the payload. The pipeline routes it
	// to the same uplink tee as 6.
	//
	// **The pfcp-agent and the bess image ship together.** A pipeline older than this
	// value has no executeFAR gate 7, and BESS drops a packet sent to an unconnected
	// gate, so a new agent on an old pipeline would drop a target's N9 uplink.
	farForwardUEncapAndDuplicate = 0x7
	// Bit Rates.
	KB = 1000
	MB = 1000000
	GB = 1000000000
)

// bessMaxRecvMsgSize caps a response from BESS. gRPC's default, 4 MiB, holds
// about 50,000 flows of a FlowMeasure read, fewer than a flow measure table of
// the example config's 200,000 entries can return. FlowMeasure clears the table
// before it replies, so a response the client refused would lose that
// interval's usage counts. 64 MiB holds a full table of that size even at the
// largest encoding of every field, and gRPC allocates only what a message needs.
const bessMaxRecvMsgSize = 64 << 20

// bessDialOptions are the options of the client connection to BESS.
//
// Idle mode is off. gRPC otherwise puts a connection without RPCs for 30 minutes
// into IDLE and connects again only on the next RPC. IsConnected reports a
// connection that is not READY as a datapath that is down, and an Association
// Setup is rejected on that. After a quiet half hour the agent then refused every
// SMF that associated, even with bessd running, and nothing woke the connection,
// since no session could be set up without an association. Without idle mode the
// connection stays READY while bessd is up. Reconnecting after bessd restarts is
// keepBESSConnected's job.
func bessDialOptions() []grpc.DialOption {
	return []grpc.DialOption{
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(bessMaxRecvMsgSize)),
		grpc.WithIdleTimeout(0),
	}
}

// keepBESSConnected connects conn whenever it is IDLE, until conn is closed. Turning idle
// mode off is not enough: gRPC's pick_first policy also puts a READY connection whose
// transport fails, as when bessd restarts, into IDLE, and connects it again only on the
// next RPC. IsConnected would then report the datapath down after bessd is back, for the
// same reason as above. Connecting at once instead lets gRPC retry with backoff until
// bessd answers. It also makes the first connection without waiting for an RPC.
func keepBESSConnected(conn *grpc.ClientConn) {
	for {
		state := conn.GetState()

		switch state {
		case connectivity.Shutdown:
			return
		case connectivity.Idle:
			conn.Connect()
		}

		// With a context that never ends, this returns only on a state change, and
		// Close changes the state to SHUTDOWN.
		conn.WaitForStateChange(context.Background(), state)
	}
}

// notifyRedialInterval is how long to wait before reconnecting to the
// datapath's notification socket after a dial or read failure. It is a variable
// so that tests can shorten it.
var notifyRedialInterval = 2 * time.Second

const (
	// Internal gates for QER.
	qerGateMeter      uint64 = 0
	qerGateStatusDrop uint64 = 5
	qerGateUnmeter    uint64 = 6
	// qerGateQuotaDrop drops the traffic of a QER whose URR's quota is exhausted.
	// It is not the status-drop gate: the closed-loop pipeline passes on what the
	// application QER's status-drop gate drops, and a quota must stop the traffic
	// in every pipeline.
	qerGateQuotaDrop uint64 = 7
)

const (
	// Internal gates for Slice meter.
	sliceMeterGateMeter   uint64 = 0
	sliceMeterGateUnmeter uint64 = 6
)

const (
	// SOnarQube define constants.
	errGRPCCallFailed    = "unable to make GRPC calls"
	errMarshalRule       = "error marshalling the rule"
	errMarshalRequest    = "error marshalling request"
	errReadFailed        = "read failed:"
	errInvalidMethodName = "invalid method name:"
	errMarshalRuleVbl    = "error marshalling the rule %v: %v"
)

var intEnc = func(u uint64) *pb.FieldData {
	return &pb.FieldData{Encoding: &pb.FieldData_ValueInt{ValueInt: u}}
}

// The collectors find these by type assertion, so a bess that stopped
// implementing one would silently report no metrics instead of failing to build.
var (
	_ upfMetricsReader   = (*bess)(nil)
	_ sessionStatsReader = (*bess)(nil)
)

type bess struct {
	// addr is BESS's gRPC address, host:port. SetUpfInfo connects to it.
	addr string

	client        pb.BESSControlClient
	conn          *grpc.ClientConn
	notifyStop    chan struct{}
	notifyMu      sync.Mutex
	notifyConn    net.Conn
	endMarkerStop chan struct{}
	endMarkerDone chan struct{}
	endMarkerChan chan []byte
	endMarkerDial dialFunc // nil means a net.Dialer; set by tests
	qciQosMap     map[uint8]*QosConfigVal

	// The gNB address each FAR registered with gtpuPathMonitoring. The module counts
	// registrations per address, so a FAR must register once while it points at an
	// address and unregister that same address, however many times it is updated.
	pathMonitoringMu   sync.Mutex
	pathMonitoringGnbs map[pathMonitoringKey]uint32

	// pathMonitoring says the gtpuPathMonitoring module is configured: SetUpfInfo
	// clears it, and FARs register and unregister their gNBs with it.
	pathMonitoring bool

	// gtppsc says the GTP-U encapsulation adds the PDU Session Container extension
	// header, which the downlink flow-measure module counts.
	gtppsc bool

	// Held for a whole ReadUsage: its flip of the flow-measure leader and its reads of the
	// side that flip retired. Prometheus can run two scrapes at once, and a second flip in
	// between would turn the retired side back into the one traffic is writing.
	sessionStatsMu sync.Mutex
}

// pathMonitoringKey names a FAR: FAR IDs are unique within a session, F-SEIDs on the UPF.
type pathMonitoringKey struct {
	fseID uint64
	farID uint32
}

// movePathMonitoring records that the FAR now points at gnb (0 for none: a FAR with no
// tunnel) and returns the address to unregister and the one to register,
// 0 meaning nothing to send.
func (b *bess) movePathMonitoring(key pathMonitoringKey, gnb uint32) (unregister, register uint32) {
	b.pathMonitoringMu.Lock()
	defer b.pathMonitoringMu.Unlock()

	old := b.pathMonitoringGnbs[key]
	if old == gnb {
		return 0, 0
	}

	if gnb == 0 {
		delete(b.pathMonitoringGnbs, key)
	} else {
		if b.pathMonitoringGnbs == nil {
			b.pathMonitoringGnbs = make(map[pathMonitoringKey]uint32)
		}

		b.pathMonitoringGnbs[key] = gnb
	}

	return old, gnb
}

func (b *bess) sendPathMonitoring(ctx context.Context, method upfMsgType, gnb uint32) {
	if gnb == 0 {
		return
	}

	g := &pb.GtpuPathMonitoringCommandAddDeleteArg{GnbIp: gnb}

	arg, err := anypb.New(g)
	if err != nil {
		batchLog(ctx).Infoln("error marshalling data", g, err)
		return
	}

	b.processGtpuPathMonitoring(ctx, arg, method)
}

func (b *bess) IsConnected(accessIP *net.IP) bool {
	if (b.conn == nil) || (b.conn.GetState() != connectivity.Ready) {
		return false
	}

	return true
}

func (b *bess) SendEndMarkers(endMarkerList *[][]byte) error {
	for _, eMarker := range *endMarkerList {
		b.endMarkerChan <- eMarker
	}

	return nil
}

// AddSliceInfo installs the slice meter, one entry per direction. It returns nil only when
// the datapath confirmed both, an errUnconfirmed when an entry was not answered and may or
// may not be installed, even if the other was refused, and another error when every entry
// sent was answered and one was refused. The entries are separate commands, so after an
// error the meter of one direction may still have changed.
func (b *bess) AddSliceInfo(sliceInfo *SliceInfo) error {
	var sliceMeterConfig SliceMeterConfig
	sliceMeterConfig.N6RateBps = sliceInfo.uplinkMbr
	sliceMeterConfig.N3RateBps = sliceInfo.downlinkMbr
	sliceMeterConfig.N6BurstBytes = sliceInfo.ulBurstBytes
	sliceMeterConfig.N3BurstBytes = sliceInfo.dlBurstBytes

	ctx, cancel := context.WithTimeout(context.Background(), Timeout)
	defer cancel()

	done := make(chan rpcOutcome, 1)

	b.addSliceMeter(ctx, done, sliceMeterConfig)

	completed, succeeded, confirmed := b.GRPCJoin(1, Timeout, done)

	// A batch that timed out is not confirmed, and neither is one that completed with a
	// failed RPC, which the join counts as succeeded. This goes first: a batch can hold both
	// a lost command and a refused one, and a refusal alone would hide the lost one.
	switch {
	case !completed || !confirmed:
		logger.BessLog.Errorln(errGRPCCallFailed)

		return fmt.Errorf("slice meter: %w", errUnconfirmed)
	case !succeeded:
		logger.BessLog.Errorln(errGRPCCallFailed)

		return ErrOperationFailedWithReason("slice meter", "the datapath refused the meter")
	default:
		return nil
	}
}

// SendMsgToUPF programs a session's rules as one batch and reports the PFCP cause the
// batch earned: rejected when the batch completed and any rule in it reported a failure,
// accepted otherwise. The callers use the cause to decide whether the session exists.
//
// A batch that did not complete within Timeout is answered as accepted, which is not a
// claim that its rules were programmed: nothing here knows what a timed-out batch left in
// the datapath, and answering it as rejected would have the caller forget a session whose
// rules may still be installed. That case is unchanged from before this cause existed.
func (b *bess) SendMsgToUPF(
	method upfMsgType, rules PacketForwardingRules, updated PacketForwardingRules,
) uint8 {
	cause, _ := b.sendMsgToUPFBatch(method, rules, updated, true)

	return cause
}

// SendMsgToUPFWithCompletion programs the batch exactly as SendMsgToUPF does, and also
// reports whether it finished: every command reported within Timeout, and every one was
// answered by the datapath rather than lost to a failed RPC. The cause is the same one
// SendMsgToUPF returns; finished is what that cause cannot say.
func (b *bess) SendMsgToUPFWithCompletion(
	method upfMsgType, rules PacketForwardingRules, updated PacketForwardingRules,
) (uint8, bool) {
	return b.sendMsgToUPFBatch(method, rules, updated, true)
}

// sendDuplicationPush is SendMsgToUPFWithCompletion for a modification the interception
// plane makes on its own, outside any PFCP procedure: a warrant activated or withdrawn on an
// established session. It is neither timed in upf_datapath_write_duration_seconds nor
// written to the general log. Both are read by operators, and a modify write with no PFCP
// Session Modification behind it would show anyone who reads either that a tasking changed.
func (b *bess) sendDuplicationPush(all, updated PacketForwardingRules) (uint8, bool) {
	return b.sendMsgToUPFBatch(upfMsgTypeMod, all, updated, false)
}

// sendMsgToUPFBatch programs the batch and gives the cause and whether it finished. A batch
// made for a PFCP procedure is timed in datapathWriteDuration and logged in the general log;
// see sendDuplicationPush for the one that is neither.
func (b *bess) sendMsgToUPFBatch(
	method upfMsgType, rules PacketForwardingRules, updated PacketForwardingRules, pfcpProcedure bool,
) (uint8, bool) {
	// create context
	cause := ie.CauseRequestAccepted

	pdrs := rules.pdrs
	fars := rules.fars
	qers := rules.qers

	if method == upfMsgTypeMod {
		pdrs = updated.pdrs
		fars = updated.fars
		qers = updated.qers
	}

	calls := len(pdrs) + len(fars) + len(qers)
	if calls == 0 {
		// Nothing was asked of the datapath, so there is nothing left unanswered.
		return cause, true
	}

	// Timed from where the batch's deadline starts, so the histogram measures what it is
	// read against.
	writeStart := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), Timeout)
	defer cancel()

	if !pfcpProcedure {
		ctx = withoutGeneralLog(ctx)
	}
	log := batchLog(ctx)

	done := make(chan rpcOutcome, calls)

	for _, pdr := range pdrs {
		log.Debugln(method, pdr)

		switch method {
		case upfMsgTypeAdd:
			fallthrough
		case upfMsgTypeMod:
			b.addPDR(ctx, done, pdr)
		case upfMsgTypeDel:
			b.delPDR(ctx, done, pdr)
		}
	}

	for _, far := range fars {
		log.Debugln(method, far)

		switch method {
		case upfMsgTypeAdd:
			fallthrough
		case upfMsgTypeMod:
			b.addFAR(ctx, done, far)
		case upfMsgTypeDel:
			b.delFAR(ctx, done, far)
		}
	}

	for _, qer := range qers {
		log.Debugln(method, qer)

		switch method {
		case upfMsgTypeAdd:
			fallthrough
		case upfMsgTypeMod:
			b.addQER(ctx, done, qer)
		case upfMsgTypeDel:
			b.delQER(ctx, done, qer)
		}
	}

	completed, succeeded, confirmed := grpcJoin(log, calls, Timeout, done)
	// Observed whatever the outcome: a batch that succeeded just inside the deadline is
	// the interesting measurement, not only one that missed it.
	if pfcpProcedure {
		datapathWriteDuration.WithLabelValues(method.String()).Observe(time.Since(writeStart).Seconds())
	}

	if !completed || !succeeded || !confirmed {
		log.Errorln(errGRPCCallFailed)
	}

	// Reject only a batch that completed and reported a failure. A batch that timed out
	// has an unknown subset of its rules programmed and still in flight, so answering it
	// as rejected would have the caller forget a session the datapath may still be
	// forwarding for -- which is worse than the accepted answer it gets today.
	if completed && !succeeded {
		cause = ie.CauseRequestRejected
	}

	// Finished is the stronger claim: every command was answered. A batch that joined in
	// time can still hold a command whose RPC failed -- the context expiring first is the
	// common case -- and what the datapath did with that one is as unknown as with a
	// command that never reported.
	return cause, completed && confirmed
}

func (b *bess) Exit() {
	logger.BessLog.Infoln("exit function Bess")

	if b.notifyStop != nil {
		close(b.notifyStop)
		// Closing the channel alone cannot end a read that is already blocked, so
		// close the socket too: without this the listener stays parked until the
		// datapath happens to disconnect.
		b.closeNotifyConn()
	}

	b.stopEndMarkerSender()

	// Nil when SetUpfInfo didn't get as far as creating the client.
	if b.conn != nil {
		b.conn.Close()
	}
}

func (b *bess) measureUpf(ifName string, f *pb.MeasureCommandGetSummaryArg) *pb.MeasureCommandGetSummaryResponse {
	modName := func() string {
		return ifName + "_measure"
	}

	arg, err := anypb.New(f)
	if err != nil {
		logger.BessLog.Errorln(errMarshalRule, f, err)
		return nil
	}

	ctx := context.Background()

	modRes, err := b.client.ModuleCommand(ctx, &pb.CommandRequest{
		Name: modName(),
		Cmd:  "get_summary",
		Arg:  arg,
	})
	if err != nil {
		logger.BessLog.Errorln("error calling get_summary on module", modName(), err)
		return nil
	}

	var res pb.MeasureCommandGetSummaryResponse

	err = modRes.GetData().UnmarshalTo(&res)
	if err != nil {
		logger.BessLog.Errorln("error unmarshalling the response", modName(), err)
		return nil
	}

	return &res
}

func (b *bess) getPortStats(ifname string) *pb.GetPortStatsResponse {
	ctx := context.Background()
	req := &pb.GetPortStatsRequest{
		Name: ifname + "Fast",
	}

	res, err := b.client.GetPortStats(ctx, req)
	if err != nil {
		logger.BessLog.Errorln("error calling GetPortStats", ifname, err)
		return nil
	}

	if res.GetError() != nil {
		logger.BessLog.Errorln("error calling GetPortStats", ifname, err, res.GetError().Errmsg)
		return nil
	}

	return res
}

func (b *bess) PortStats(uc *upfCollector, ch chan<- prometheus.Metric) {
	portstats := func(ifaceLabel, ifaceName string) {
		packets := func(packets uint64, direction string) {
			p := prometheus.MustNewConstMetric(
				uc.packets,
				prometheus.CounterValue,
				float64(packets),
				ifaceLabel, direction,
			)
			ch <- p
		}
		bytes := func(bytes uint64, direction string) {
			p := prometheus.MustNewConstMetric(
				uc.bytes,
				prometheus.CounterValue,
				float64(bytes),
				ifaceLabel, direction,
			)
			ch <- p
		}
		dropped := func(dropped uint64, direction string) {
			p := prometheus.MustNewConstMetric(
				uc.dropped,
				prometheus.CounterValue,
				float64(dropped),
				ifaceLabel, direction,
			)
			ch <- p
		}

		res := b.getPortStats(ifaceName)
		if res == nil {
			return
		}

		packets(res.Inc.Packets, "rx")
		packets(res.Out.Packets, "tx")

		bytes(res.Inc.Bytes, "rx")
		bytes(res.Out.Bytes, "tx")

		dropped(res.Inc.Dropped, "rx")
		dropped(res.Out.Dropped, "tx")
	}

	portstats("Access", uc.upf.accessIface)
	portstats("Core", uc.upf.coreIface)
}

func (b *bess) SummaryLatencyJitter(uc *upfCollector, ch chan<- prometheus.Metric) {
	measureIface := func(ifaceLabel, ifaceName string) {
		req := &pb.MeasureCommandGetSummaryArg{
			Clear:              true,
			LatencyPercentiles: getPctiles(),
			JitterPercentiles:  getPctiles(),
		}

		res := b.measureUpf(ifaceName, req)
		if res == nil {
			return
		}

		latencies := res.GetLatency().GetPercentileValuesNs()
		if latencies != nil {
			l := prometheus.MustNewConstSummary(
				uc.latency,
				res.Packets,
				float64(res.Latency.GetTotalNs()),
				makeBuckets(latencies),
				ifaceLabel,
			)

			ch <- l
		}

		jitters := res.GetJitter().GetPercentileValuesNs()
		if jitters != nil {
			j := prometheus.MustNewConstSummary(
				uc.jitter,
				res.Packets,
				float64(res.Jitter.GetTotalNs()),
				makeBuckets(jitters),
				ifaceLabel,
			)

			ch <- j
		}
	}
	measureIface("Access", uc.upf.accessIface)
	measureIface("Core", uc.upf.coreIface)
}

func (b *bess) SummaryGtpuLatency(uc *upfCollector, ch chan<- prometheus.Metric) {
	if !uc.upf.enableGtpuMonitor {
		return
	}
	gtpuPathStatsResp := b.readGtpuPathMonitoringStats(GtpuPathMonitoringMeasure, true)
	if gtpuPathStatsResp == nil {
		logger.BessLog.Errorln(GtpuPathMonitoringMeasure, "read failed")
		return
	}

	for _, post := range gtpuPathStatsResp.Statistics {
		gnbIpString := int2ip(post.GnbIp).String()

		ch <- prometheus.MustNewConstMetric(
			uc.gtpupackets,
			prometheus.CounterValue,
			float64(post.Count),
			gnbIpString,
		)
		ch <- prometheus.MustNewConstMetric(
			uc.gtpulatencymin,
			prometheus.GaugeValue,
			float64(post.LatencyMin),
			gnbIpString,
		)
		ch <- prometheus.MustNewConstMetric(
			uc.gtpulatencymean,
			prometheus.GaugeValue,
			float64(post.LatencyMean),
			gnbIpString,
		)
		ch <- prometheus.MustNewConstMetric(
			uc.gtpulatencymax,
			prometheus.GaugeValue,
			float64(post.LatencyMax),
			gnbIpString,
		)
	}
}

func (b *bess) flipFlowMeasurementBufferFlag(ctx context.Context, module string) (*pb.FlowMeasureFlipResponse, error) {
	req := &pb.FlowMeasureCommandFlipArg{}

	arg, err := anypb.New(req)
	if err != nil {
		logger.BessLog.Errorln(errMarshalRequest, req, err)
		return nil, err
	}

	resp, err := b.client.ModuleCommand(
		ctx, &pb.CommandRequest{
			Name: module,
			Cmd:  "flip",
			Arg:  arg,
		},
	)
	if err != nil {
		logger.BessLog.Errorln(module, errReadFailed, err)
		return nil, err
	}

	if resp.GetError() != nil {
		logger.BessLog.Errorln(module, "error reading flow stats:", resp.GetError().Errmsg)
		return nil, fmt.Errorf("%s: %s", module, resp.GetError().Errmsg)
	}

	flip := &pb.FlowMeasureFlipResponse{}

	if err = resp.Data.UnmarshalTo(flip); err != nil {
		logger.BessLog.Errorln(err)
		return nil, err
	}

	return flip, nil
}

func (b *bess) readFlowMeasurement(
	ctx context.Context, module string, flagToRead uint64, isClear bool, q []float64,
) (*pb.FlowMeasureReadResponse, error) {
	req := &pb.FlowMeasureCommandReadArg{
		Clear:              isClear,
		LatencyPercentiles: q,
		JitterPercentiles:  q,
		FlagToRead:         flagToRead,
	}

	arg, err := anypb.New(req)
	if err != nil {
		logger.BessLog.Errorln(errMarshalRequest, req, err)
		return nil, fmt.Errorf("%s: %w", module, err)
	}

	resp, err := b.client.ModuleCommand(
		ctx, &pb.CommandRequest{
			Name: module,
			Cmd:  "read",
			Arg:  arg,
		},
	)
	if err != nil {
		logger.BessLog.Errorln(module, errReadFailed, err)
		return nil, fmt.Errorf("%s: %w", module, err)
	}

	if resp.GetError() != nil {
		logger.BessLog.Errorln(module, "error reading flow stats:", resp.GetError().Errmsg)
		return nil, fmt.Errorf("%s: %s", module, resp.GetError().Errmsg)
	}

	stats := &pb.FlowMeasureReadResponse{}

	if err = resp.Data.UnmarshalTo(stats); err != nil {
		logger.BessLog.Errorln(err, resp)
		return nil, fmt.Errorf("%s: %w", module, err)
	}

	return stats, nil
}

func (b *bess) readGtpuPathMonitoringStats(
	module string, isClear bool,
) *pb.GtpuPathMonitoringCommandReadResponse {
	req := &pb.GtpuPathMonitoringCommandReadArg{
		Clear: isClear,
	}

	arg, err := anypb.New(req)
	if err != nil {
		logger.BessLog.Errorln(errMarshalRequest, req, err)
		return nil
	}

	ctx := context.Background()

	resp, err := b.client.ModuleCommand(
		ctx, &pb.CommandRequest{
			Name: module,
			Cmd:  "read",
			Arg:  arg,
		},
	)
	if err != nil {
		logger.BessLog.Errorln(module, errReadFailed, err)
		return nil
	}

	if resp.GetError() != nil {
		logger.BessLog.Errorln(module, "error reading gptu path monitoring stats:", resp.GetError().Errmsg)
		return nil
	}

	var res pb.GtpuPathMonitoringCommandReadResponse
	err = resp.Data.UnmarshalTo(&res)
	if err != nil {
		logger.BessLog.Errorln(err, resp)
		return nil
	}

	return &res
}

func (b *bess) SessionStats(pc *PfcpNodeCollector, ch chan<- prometheus.Metric) error {
	// Clearing table data with large tables is slow, let's wait for a little longer since this is
	// non-blocking for the dataplane anyway.
	ctx, cancel := context.WithTimeout(context.Background(), time.Second*5)
	defer cancel()

	counts, err := b.ReadUsage(ctx)

	emitSessionStats(pc, ch, counts)

	return err
}

// Header sizes the post-QoS flow-measure modules count (conf/up4.bess,
// bess/core/modules/gtpu_encap.cc).
const (
	ethernetHeaderLen = 14
	// gtpuEncapLen is the outer IPv4, UDP and GTP-U headers GtpuEncap adds, and
	// gtpuPSCLen the sequence-number extension and PDU Session Container it adds with
	// gtppsc.
	gtpuEncapLen = 20 + 8 + 8
	gtpuPSCLen   = 4 + 4
)

// frameOverhead is what the post-QoS modules count besides the user's packet. They count
// whole frames, Ethernet header included. The uplink module sits after GtpuDecap, so
// that is all it adds; the downlink one sits after GtpuEncap, and counts the tunnel's
// headers too.
func (b *bess) frameOverhead() frameOverhead {
	downlink := uint64(ethernetHeaderLen + gtpuEncapLen)
	if b.gtppsc {
		downlink += gtpuPSCLen
	}

	return frameOverhead{uplink: ethernetHeaderLen, downlink: downlink}
}

// ReadUsage flips the flow-measure leader, then reads and clears the side the flip retired
// from all three modules. A module that was read has been cleared, so its counts exist
// nowhere else: a failed read of one module does not discard the others, which are
// returned alongside the error.
func (b *bess) ReadUsage(ctx context.Context) (flowMeasureCounts, error) {
	b.sessionStatsMu.Lock()
	defer b.sessionStatsMu.Unlock()

	// Flips the buffer flag, automatically waits for in-flight packets to drain.
	flip, err := b.flipFlowMeasurementBufferFlag(ctx, PreQosFlowMeasure)
	if err != nil {
		logger.BessLog.Errorln(PreQosFlowMeasure, errReadFailed, err)
		return flowMeasureCounts{}, err
	}

	q := sessionStatsQuantiles

	// Read stats from the now inactive side, and clear them. Read every module even if one
	// fails: returning early would drop the counts of the modules already read and cleared,
	// and leave the ones after it unread, so their bytes would surface in a later read.
	// The reads run at once, not one after another: they share the caller's deadline, and
	// read sequentially the last module's read starts only after the first two have taken
	// their share of it, so at a 1s poll the uplink read misses the deadline every time.
	type moduleRead struct {
		resp *pb.FlowMeasureReadResponse
		err  error
	}

	reads := make([]moduleRead, 3)
	var wg sync.WaitGroup

	for i, module := range []string{PreQosFlowMeasure, PostDlQosFlowMeasure, PostUlQosFlowMeasure} {
		wg.Add(1)
		go func(i int, module string) {
			defer wg.Done()
			reads[i].resp, reads[i].err = b.readFlowMeasurement(ctx, module, flip.OldFlag, true, q)
		}(i, module)
	}
	wg.Wait()

	counts := flowMeasureCounts{
		preQos:  newFlowMeasureTable(reads[0].resp),
		postUL:  newFlowMeasureTable(reads[2].resp),
		postDL:  newFlowMeasureTable(reads[1].resp),
		framing: b.frameOverhead(),
	}

	return counts, errors.Join(reads[0].err, reads[1].err, reads[2].err)
}

func resolveUEIP(
	con *PFCPConn,
	pre *pb.FlowMeasureReadResponse_Statistic,
	ueIpString string,
) (string, bool) {
	if con != nil {
		session, ok := con.store.GetSession(pre.Fseid)
		if !ok {
			logger.BessLog.Errorln("invalid or unknown FSEID", pre.Fseid)
			return ueIpString, false
		}

		// Try to find the N6 uplink PDR with the UE IP.
		for _, p := range session.pdrs {
			if p.IsUplink() && p.ueAddress > 0 {
				ueIpString = int2ip(p.ueAddress).String()
				logger.BessLog.Debugln(p.fseID, " -> ", ueIpString)
				break
			}
		}
	}
	return ueIpString, true
}

// notifyListen owns the connection to the datapath's control-plane notification
// socket for the life of the process. Every downlink-data notification for a
// buffering session arrives here, so losing this loop means no Session Report
// reaches the SMF, no paging is triggered, and an idle UE becomes unreachable.
//
// It used to return on the first read error -- no log line, no reconnect -- so a
// single transient failure disabled mobile-terminated reachability until the pod
// was restarted, and nothing said so: the datapath kept writing notifications
// into a socket with no reader, reporting successful transmits.
func (b *bess) notifyListen(reportNotifyChan chan<- uint64, notifySockAddr string) {
	// The rate limiter outlives reconnects on purpose: reconnecting is not a
	// reason to re-notify for a session reported moments ago.
	notifier := NewDownlinkDataNotifier(reportNotifyChan, 20*time.Second)

	logger.BessLog.Infoln("downlink data notification listener started, socket:", notifySockAddr)

	for {
		select {
		case <-b.notifyStop:
			logger.BessLog.Infoln("downlink data notification listener stopped")
			return
		default:
		}

		var d net.Dialer

		conn, err := d.DialContext(context.Background(), "unixpacket", notifySockAddr)
		if err != nil {
			logger.BessLog.Errorf("dial %v failed, retrying in %v: %v", notifySockAddr, notifyRedialInterval, err)
			b.waitBeforeRedial()

			continue
		}

		// Exit may have run while this dial was in flight, and it can only close a
		// connection it can see. Registering and checking for shutdown have to happen
		// together, or the two orders differ: with the check first, Exit can look at an
		// empty slot and close nothing, and this goroutine then registers a connection
		// nobody will ever close and parks on a read nobody will interrupt.
		if !b.adoptNotifyConn(conn) {
			conn.Close()
			logger.BessLog.Infoln("downlink data notification listener stopped")

			return
		}

		logger.BessLog.Infoln("connected to downlink data notification socket:", notifySockAddr)
		b.readNotifications(conn, notifier)
		b.closeNotifyConn()

		b.waitBeforeRedial()
	}
}

// readNotifications consumes notifications until the connection fails, and
// reports why it stopped -- silence here is indistinguishable from an idle
// network, which is what made this failure invisible.
func (b *bess) readNotifications(conn net.Conn, notifier *downlinkDataNotifier) {
	for {
		buf := make([]byte, 512)

		n, err := conn.Read(buf)
		if err != nil {
			if b.stopping() {
				return
			}

			logger.BessLog.Errorln("downlink data notification socket read failed, reconnecting:", err)

			return
		}

		if n < 8 {
			logger.BessLog.Warnln("short downlink data notification, want at least 8 bytes, got:", n)
			continue
		}

		fseid := binary.LittleEndian.Uint64(buf[0:8])

		notifier.Notify(fseid)
	}
}

// adoptNotifyConn registers conn as the live notification connection and reports whether
// it was adopted. It refuses once shutdown has begun.
//
// The stop check belongs inside notifyMu, which closeNotifyConn also takes, because Exit
// closes notifyStop before taking that lock. That ordering leaves exactly two possible
// interleavings and both are safe: adopt runs first and Exit finds the connection to
// close, or Exit runs first and adopt sees the closed channel and refuses. Checking the
// channel outside the lock admits a third, where neither closes the connection.
func (b *bess) adoptNotifyConn(conn net.Conn) bool {
	b.notifyMu.Lock()
	defer b.notifyMu.Unlock()

	if b.stopping() {
		return false
	}

	b.notifyConn = conn

	return true
}

// closeNotifyConn closes the live notification connection if there is one. It is
// safe to call from the listener and from Exit concurrently, and twice.
func (b *bess) closeNotifyConn() {
	b.notifyMu.Lock()
	defer b.notifyMu.Unlock()

	if b.notifyConn == nil {
		return
	}

	b.notifyConn.Close()
	b.notifyConn = nil
}

func (b *bess) stopping() bool {
	select {
	case <-b.notifyStop:
		return true
	default:
		return false
	}
}

func (b *bess) waitBeforeRedial() {
	select {
	case <-b.notifyStop:
	case <-time.After(notifyRedialInterval):
	}
}

func (b *bess) readQciQosMap(conf *Conf) {
	b.qciQosMap = make(map[uint8]*QosConfigVal)

	for _, qosVal := range conf.QciQosConfig {
		qosConfigVal := &QosConfigVal{
			cbs:              qosVal.CBS,
			ebs:              qosVal.EBS,
			pbs:              qosVal.PBS,
			burstDurationMs:  qosVal.BurstDurationMs,
			schedulePriority: qosVal.SchedulingPriority,
		}
		b.qciQosMap[qosVal.QCI] = qosConfigVal
	}

	if _, ok := b.qciQosMap[0]; !ok {
		b.qciQosMap[0] = &QosConfigVal{
			cbs:              DefaultBurstSize,
			ebs:              DefaultBurstSize,
			pbs:              DefaultBurstSize,
			burstDurationMs:  10,
			schedulePriority: 7,
		}
	}
}

// clearState removes all rules from pdrLookup, farLookup, appQerLookup and sessQerLookup.
// It doesn't clear sliceMeter, because slice config is dynamically provided via REST API
// and there is no guarantee that the config will be pushed again after pfcp-agent's restart.
func (b *bess) clearState() {
	ctx, cancel := context.WithTimeout(context.Background(), Timeout)
	defer cancel()

	logger.BessLog.Debugln("clearing all the state in BESS")

	clearWildcardCmd := &pb.WildcardMatchCommandClearArg{}

	anyWildcardClear, err := anypb.New(clearWildcardCmd)
	if err != nil {
		logger.BessLog.Errorf(errMarshalRuleVbl, clearWildcardCmd, err)
		return
	}

	if err = b.processPDR(ctx, anyWildcardClear, upfMsgTypeClear); err != nil {
		logger.BessLog.Errorln("failed to clear pdrLookup:", err)
	}

	clearExactCmd := &pb.ExactMatchCommandClearArg{}

	anyExactClear, err := anypb.New(clearExactCmd)
	if err != nil {
		logger.BessLog.Errorf(errMarshalRuleVbl, anyExactClear, err)
		return
	}

	if err = b.processFAR(ctx, anyExactClear, upfMsgTypeClear); err != nil {
		logger.BessLog.Errorln("failed to clear farLookup:", err)
	}

	clearGtpuPathMonitoringCmd := &pb.GtpuPathMonitoringCommandClearArg{}

	if b.pathMonitoring {
		var anyGtpuPathMonitoringClear *anypb.Any
		anyGtpuPathMonitoringClear, err = anypb.New(clearGtpuPathMonitoringCmd)
		if err != nil {
			logger.BessLog.Errorf(errMarshalRuleVbl, anyGtpuPathMonitoringClear, err)
			return
		}

		b.processGtpuPathMonitoring(ctx, anyGtpuPathMonitoringClear, upfMsgTypeClear)
	}

	b.pathMonitoringMu.Lock()
	b.pathMonitoringGnbs = nil
	b.pathMonitoringMu.Unlock()

	clearQoSCmd := &pb.QosCommandClearArg{}
	var anyQoSClear *anypb.Any
	anyQoSClear, err = anypb.New(clearQoSCmd)
	if err != nil {
		logger.BessLog.Errorf(errMarshalRuleVbl, anyQoSClear, err)
		return
	}

	if err = b.processQER(ctx, anyQoSClear, upfMsgTypeClear, AppQerLookup); err != nil {
		logger.BessLog.Errorf("failed to clear %v", AppQerLookup)
	}

	if err = b.processQER(ctx, anyQoSClear, upfMsgTypeClear, SessQerLookup); err != nil {
		logger.BessLog.Errorf("failed to clear %v", SessQerLookup)
	}
}

// NewBESS returns a datapath that programs the BESS instance whose gRPC server
// is at addr, host:port. It connects when the agent is set up on it.
func NewBESS(addr string) Datapath {
	return &bess{addr: addr}
}

// setUpfInfo is only called at pfcp-agent's startup
// it clears all the state in BESS
func (b *bess) SetUpfInfo(u *upf, conf *Conf) error {
	var err error

	logger.BessLog.Errorln("SetUpfInfo bess")

	b.readQciQosMap(conf)
	b.gtppsc = conf.GtpPsc
	// get bess grpc client
	logger.BessLog.Errorln("bessIP", b.addr)

	b.endMarkerChan = make(chan []byte, 1024)

	b.conn, err = grpc.NewClient(b.addr, bessDialOptions()...)
	if err != nil {
		return fmt.Errorf("creating the BESS gRPC client for %s: %w", b.addr, err)
	}

	b.client = pb.NewBESSControlClient(b.conn)

	// Ends when Exit closes the connection.
	go keepBESSConnected(b.conn)

	// Before clearState, which clears gtpuPathMonitoring only when this is set: a
	// pfcp-agent that restarted while bessd kept running would otherwise leave the
	// module monitoring the gNBs of sessions it has just cleared.
	b.pathMonitoring = conf.EnableGtpuPathMonitoring

	// Skip clearing state when in `simulate delete` mode, so previously
	// created rules remain in BESS and can be individually deleted.
	if !simulate.delete() {
		b.clearState()
	}

	if conf.EnableNotifyBess {
		notifySockAddr := conf.NotifySockAddr
		if notifySockAddr == "" {
			notifySockAddr = SockAddr
		}

		// The listener dials for itself and keeps redialing. Dialing here instead
		// meant a datapath that was not yet accepting connections cost this
		// process its notification path permanently, and took the end-marker
		// setup below down with it by returning early.
		b.notifyStop = make(chan struct{})

		go b.notifyListen(u.reportNotifyChan, notifySockAddr)
	}

	if conf.EnableEndMarker {
		pfcpCommAddr := conf.EndMarkerSockAddr
		if pfcpCommAddr == "" {
			pfcpCommAddr = PfcpAddr
		}

		// As with the notification listener above, the sender dials for itself
		// and keeps redialing, so nothing here waits for the socket.
		//
		// A sender from an earlier call is stopped first; otherwise it would
		// outlive the stop channel Exit closes.
		b.stopEndMarkerSender()
		b.startEndMarkerSender(pfcpCommAddr)
	}

	// Lawful Interception CC-POI: start the X3 shipper only when the opt-in Li
	// config is present; silent otherwise.
	if conf.Li != nil {
		// The shipper owns its own goroutines and socket for the life of the process,
		// so nothing here needs to hold on to it.
		if err := startLIShipper(conf.Li, b.client, u); err != nil {
			// Do not name the subsystem or echo err (which carries LI-identifying
			// text) on the general BESS log: that would reveal to an unauthorized
			// operator that this NE is LI-provisioned, which network-element-level
			// undetectability forbids. No X1 channel exists yet at datapath init, so
			// pending a restricted LI log sink this is surfaced only non-attributably.
			declineOptionalSubsystem()
		}
	}

	b.setupSliceMeter(conf)

	return nil
}

// declineOptionalSubsystem logs that an optional datapath subsystem did not start, and
// nothing that says which. The message names none, and the line is written without the
// caller field the logger otherwise records, so the log line itself carries no file and
// line.
func declineOptionalSubsystem() {
	logger.BessLog.WithOptions(zap.WithCaller(false)).Errorln("an optional datapath subsystem failed to initialise")
}

func (b *bess) startEndMarkerSender(addr string) {
	stop := make(chan struct{})
	done := make(chan struct{})
	link := newEndMarkerLink(addr, b.endMarkerDial, b.endMarkerChan, stop)

	b.endMarkerStop = stop
	b.endMarkerDone = done

	go func() {
		defer close(done)

		link.run()
	}()
}

// stopEndMarkerSender stops the End Marker sender, if one is running, and waits
// for it to return. It is safe to call more than once.
func (b *bess) stopEndMarkerSender() {
	if b.endMarkerStop == nil {
		return
	}

	close(b.endMarkerStop)
	<-b.endMarkerDone

	b.endMarkerStop = nil
	b.endMarkerDone = nil
}

func (b *bess) setupSliceMeter(conf *Conf) {
	if (conf.SliceMeterConfig.N6RateBps > 0) ||
		(conf.SliceMeterConfig.N3RateBps > 0) {
		ctx, cancel := context.WithTimeout(context.Background(), Timeout)
		defer cancel()

		done := make(chan rpcOutcome, 1)

		b.addSliceMeter(ctx, done, conf.SliceMeterConfig)

		completed, succeeded, _ := b.GRPCJoin(1, Timeout, done)
		if !completed || !succeeded {
			logger.BessLog.Errorln(errGRPCCallFailed)
		}
	}
}

// errnoNoEntry is ENOENT in a module's answer. ExactMatch reports it for a rule it does
// not hold and WildcardMatch for a mask it has no rule under -- and bessctl reports it
// for a module that is not in the graph at all, which is why the exception below is
// confined to deletes: every add still reports it as the refusal it is.
const errnoNoEntry = 2

// errDatapathRefused marks the one outcome that must stop a worker reporting its rule as
// programmed: the module considered the request over a healthy RPC and declined it.
//
// **A failed RPC is a different thing and is deliberately not marked.** It says nothing
// about what the datapath did, and SendMsgToUPF answers a batch that did not complete as
// accepted precisely so an uncertain result does not have the caller tear down a session
// the datapath may still be holding -- a rule reported as refused reaches the opposite
// answer. It is also the common shape rather than a corner: the context these calls carry
// is created before GRPCJoin's timer starts, so a slow datapath expires the context first
// and every worker sees DeadlineExceeded while the join itself never times out. The
// process* functions still return such errors, because their callers log them, and the
// workers flag them rpcUncertain -- even when a later command is refused -- so that
// SendMsgToUPFWithCompletion does not call the batch finished: a caller that releases a
// UE address on a finished removal must not take a removal nobody answered for one that
// happened.
var errDatapathRefused = errors.New("the datapath refused the rule")

// refused reports whether the datapath answered and declined.
func refused(err error) bool {
	return errors.Is(err, errDatapathRefused)
}

// rpcOutcome is what one worker of a batch reports to GRPCJoin about the rule it sent. It
// is a set of flags, because the two things it reports are independent: a worker that
// lost one command to a failed RPC and then had another refused is both, and reporting
// only the refusal would have the batch confirmed while the lost command may still land.
type rpcOutcome uint8

const (
	// rpcTaken: the datapath answered every command and took each one.
	rpcTaken rpcOutcome = 0
	// rpcRefused: the datapath declined a command, or the rule could not be translated
	// or marshalled and so was not all sent.
	rpcRefused rpcOutcome = 1 << 0
	// rpcUncertain: at least one command failed without an answer -- most often an RPC
	// that did not complete -- so whether the datapath holds it, or still will once the
	// RPC lands, is unknown.
	rpcUncertain rpcOutcome = 1 << 1
)

// rpcWorker accumulates what one worker learns from the commands it sends. A worker
// reports w.outcome() on every exit, and sets finished once it has sent every command;
// any earlier exit is a refusal, together with whatever uncertainty came before it.
type rpcWorker struct {
	uncertain bool
	finished  bool
}

// stop records the result of one command and reports whether the worker has to give up
// on its rule: only a refusal does. Any other error leaves the worker going, as it always
// has, but makes its outcome uncertain.
func (w *rpcWorker) stop(err error) bool {
	if refused(err) {
		return true
	}

	if err != nil {
		w.uncertain = true
	}

	return false
}

// outcome is the worker's result: refused unless it finished, and uncertain if any
// command it sent went unanswered, whichever way it ended.
func (w *rpcWorker) outcome() rpcOutcome {
	outcome := rpcTaken

	if !w.finished {
		outcome |= rpcRefused
	}

	if w.uncertain {
		outcome |= rpcUncertain
	}

	return outcome
}

// commandOutcome reports what the datapath did with a module command: nil if it took it,
// the transport error if the RPC did not complete, and otherwise a refusal carrying the
// module's own words.
//
// A delete has one exception. "The rule is not there" is the state a delete asks for, not
// a failure to reach it, and deletes legitimately name rules that were never programmed:
// a batch that timed out is answered accepted with an unknown subset of its rules in
// place, and the session's later deletion names all of them. Reporting that as a refusal
// would reject deletions that did exactly what they were asked to do.
func commandOutcome(log *zap.SugaredLogger, module string, method upfMsgType, methodName string,
	resp *pb.CommandResponse, err error,
) error {
	if err != nil {
		log.Errorf("%v %v did not complete: %v", module, methodName, err)

		return err
	}

	if resp.GetError() == nil {
		return nil
	}

	if method == upfMsgTypeDel && resp.GetError().GetCode() == errnoNoEntry {
		log.Debugf("%v %v: the datapath did not hold the rule", module, methodName)

		return nil
	}

	log.Errorf("%v %v was refused: %v", module, methodName, resp.GetError())

	return fmt.Errorf("%v %v: %v: %w", module, methodName, resp.GetError(), errDatapathRefused)
}

// processPDR programs one PDR into the datapath's match table and reports whether the
// datapath took it.
//
// The return value is the point. This used to log the failure and return nothing, so
// addPDR and delPDR told GRPCJoin the rule was programmed whatever the module answered,
// and the cause SendMsgToUPF derives from that join could not be anything but accepted.
func (b *bess) processPDR(ctx context.Context, arg *anypb.Any, method upfMsgType) error {
	if method != upfMsgTypeAdd && method != upfMsgTypeDel && method != upfMsgTypeClear {
		return ErrInvalidArgument("method name", method)
	}

	methods := [...]string{upfMethodAdd, upfMethodAdd, upfMethodDelete, upfMethodClear}

	resp, err := b.client.ModuleCommand(ctx, &pb.CommandRequest{
		Name: "pdrLookup",
		Cmd:  methods[method],
		Arg:  arg,
	})

	batchLog(ctx).Debugf("pdrlookup resp: %v", resp)

	return commandOutcome(batchLog(ctx), "pdrLookup", method, methods[method], resp, err)
}

func (b *bess) addPDR(ctx context.Context, done chan<- rpcOutcome, p pdr) {
	go func() {
		var w rpcWorker
		defer func() { done <- w.outcome() }()

		var (
			arg *anypb.Any
			err error
		)

		qerID := firstQERID(p)

		// Translate port ranges into ternary rule(s) and insert them one-by-one.
		portRules, err := CreatePortRangeCartesianProduct(p.appFilter.srcPortRange, p.appFilter.dstPortRange)
		if err != nil {
			batchLog(ctx).Errorln(err)
			return
		}

		batchLog(ctx).Debugf("PDR rules %+v", portRules)

		for _, r := range portRules {
			f := &pb.WildcardMatchCommandAddArg{
				Gate:     uint64(p.needDecap),
				Priority: int64(math.MaxUint32 - p.precedence),
				Values: []*pb.FieldData{
					intEnc(uint64(p.srcIface)),        /* src_iface */
					intEnc(uint64(p.tunnelIP4Dst)),    /* tunnel_ipv4_dst */
					intEnc(uint64(p.tunnelTEID)),      /* enb_teid */
					intEnc(uint64(p.appFilter.srcIP)), /* ueaddr ip*/
					intEnc(uint64(p.appFilter.dstIP)), /* inet ip */
					intEnc(uint64(r.srcPort)),         /* ue port */
					intEnc(uint64(r.dstPort)),         /* inet port */
					intEnc(uint64(p.appFilter.proto)), /* proto id */
				},
				Masks: []*pb.FieldData{
					intEnc(uint64(p.srcIfaceMask)),        /* src_iface-mask */
					intEnc(uint64(p.tunnelIP4DstMask)),    /* tunnel_ipv4_dst-mask */
					intEnc(uint64(p.tunnelTEIDMask)),      /* enb_teid-mask */
					intEnc(uint64(p.appFilter.srcIPMask)), /* ueaddr ip-mask */
					intEnc(uint64(p.appFilter.dstIPMask)), /* inet ip-mask */
					intEnc(uint64(r.srcMask)),             /* ue port-mask */
					intEnc(uint64(r.dstMask)),             /* inet port-mask */
					intEnc(uint64(p.appFilter.protoMask)), /* proto id-mask */
				},
				Valuesv: []*pb.FieldData{
					intEnc(uint64(p.pdrID)), /* pdr-id */
					intEnc(p.fseID),         /* fseid */
					intEnc(uint64(p.ctrID)), /* ctr_id */
					intEnc(uint64(qerID)),   /* qer_id */
					intEnc(uint64(p.farID)), /* far_id */
				},
			}

			arg, err = anypb.New(f)
			if err != nil {
				batchLog(ctx).Infoln(errMarshalRule, f, err)
				return
			}

			if w.stop(b.processPDR(ctx, arg, upfMsgTypeAdd)) {
				return
			}
		}
		w.finished = true
	}()
}

func (b *bess) delPDR(ctx context.Context, done chan<- rpcOutcome, p pdr) {
	go func() {
		var w rpcWorker
		defer func() { done <- w.outcome() }()

		var (
			arg *anypb.Any
			err error
		)

		// Translate port ranges into ternary rule(s) and insert them one-by-one.
		portRules, err := CreatePortRangeCartesianProduct(p.appFilter.srcPortRange, p.appFilter.dstPortRange)
		if err != nil {
			batchLog(ctx).Errorln(err)
			return
		}

		for _, r := range portRules {
			f := &pb.WildcardMatchCommandDeleteArg{
				Values: []*pb.FieldData{
					intEnc(uint64(p.srcIface)),        /* src_iface */
					intEnc(uint64(p.tunnelIP4Dst)),    /* tunnel_ipv4_dst */
					intEnc(uint64(p.tunnelTEID)),      /* enb_teid */
					intEnc(uint64(p.appFilter.srcIP)), /* ueaddr ip*/
					intEnc(uint64(p.appFilter.dstIP)), /* inet ip */
					intEnc(uint64(r.srcPort)),         /* ue port */
					intEnc(uint64(r.dstPort)),         /* inet port */
					intEnc(uint64(p.appFilter.proto)), /* proto id */
				},
				Masks: []*pb.FieldData{
					intEnc(uint64(p.srcIfaceMask)),        /* src_iface-mask */
					intEnc(uint64(p.tunnelIP4DstMask)),    /* tunnel_ipv4_dst-mask */
					intEnc(uint64(p.tunnelTEIDMask)),      /* enb_teid-mask */
					intEnc(uint64(p.appFilter.srcIPMask)), /* ueaddr ip-mask */
					intEnc(uint64(p.appFilter.dstIPMask)), /* inet ip-mask */
					intEnc(uint64(r.srcMask)),             /* ue port-mask */
					intEnc(uint64(r.dstMask)),             /* inet port-mask */
					intEnc(uint64(p.appFilter.protoMask)), /* proto id-mask */
				},
			}

			arg, err = anypb.New(f)
			if err != nil {
				batchLog(ctx).Errorln(errMarshalRule, f, err)
				return
			}

			if w.stop(b.processPDR(ctx, arg, upfMsgTypeDel)) {
				return
			}
		}
		w.finished = true
	}()
}

func (b *bess) addQER(ctx context.Context, done chan<- rpcOutcome, qer qer) {
	go func() {
		var w rpcWorker
		defer func() { done <- w.outcome() }()

		// Uplink
		if w.stop(b.handleUplinkQER(ctx, qer)) {
			return
		}
		// Downlink
		if w.stop(b.handleDownlinkQER(ctx, qer)) {
			return
		}

		w.finished = true
	}()
}

func (b *bess) handleUplinkQER(ctx context.Context, qer qer) error {
	var (
		cir, pir, cbs, ebs, pbs, gate uint64
		srcIface                      uint8
	)

	// Uplink QER
	srcIface = access

	// Lookup QCI from QFI, else try default QCI.
	qosVal, ok := b.qciQosMap[qer.qfi]
	if !ok {
		batchLog(ctx).Debugf("number of config for qfi/qci: %v using default burst size", qer.qfi)

		qosVal = b.qciQosMap[0]
	}

	cbs = maxUint64(calcBurstSizeFromRate(qer.ulGbr, uint64(qosVal.burstDurationMs)), uint64(qosVal.cbs))
	ebs = maxUint64(calcBurstSizeFromRate(qer.ulMbr, uint64(qosVal.burstDurationMs)), uint64(qosVal.ebs))
	pbs = maxUint64(calcBurstSizeFromRate(qer.ulMbr, uint64(qosVal.burstDurationMs)), uint64(qosVal.ebs))

	if qer.quotaClosed {
		gate = qerGateQuotaDrop
	} else if qer.ulStatus != ie.GateStatusOpen {
		gate = qerGateStatusDrop
	} else if qer.ulMbr != 0 || qer.ulGbr != 0 {
		/* MBR/GBR is received in Kilobits/sec.
		   CIR/PIR is sent in bytes */
		cir = maxUint64(((qer.ulGbr * 1000) / 8), 1)
		pir = maxUint64(((qer.ulMbr * 1000) / 8), cir)
		gate = qerGateMeter
	} else {
		gate = qerGateUnmeter
	}

	switch qer.qosLevel {
	case ApplicationQos:
		return b.addApplicationQER(ctx, gate, srcIface, cir, pir, cbs, pbs, ebs, qer)
	case SessionQos:
		return b.addSessionQER(ctx, gate, srcIface, cir, pir, cbs, pbs, ebs, qer)
	}

	return nil
}

func (b *bess) handleDownlinkQER(ctx context.Context, qer qer) error {
	var (
		cir, pir, cbs, ebs, pbs, gate uint64
		srcIface                      uint8
	)
	srcIface = core

	// Lookup QCI from QFI, else try default QCI.
	qosVal, ok := b.qciQosMap[qer.qfi]
	if !ok {
		batchLog(ctx).Debugf("number of config for qfi/qci: %v using default burst size", qer.qfi)

		qosVal = b.qciQosMap[0]
	}

	cbs = maxUint64(calcBurstSizeFromRate(qer.dlGbr, uint64(qosVal.burstDurationMs)), uint64(qosVal.cbs))
	ebs = maxUint64(calcBurstSizeFromRate(qer.dlMbr, uint64(qosVal.burstDurationMs)), uint64(qosVal.ebs))
	pbs = maxUint64(calcBurstSizeFromRate(qer.dlMbr, uint64(qosVal.burstDurationMs)), uint64(qosVal.ebs))

	if qer.quotaClosed {
		gate = qerGateQuotaDrop
	} else if qer.dlStatus != ie.GateStatusOpen {
		gate = qerGateStatusDrop
	} else if qer.dlMbr != 0 || qer.dlGbr != 0 {
		/* MBR/GBR is received in Kilobits/sec.
		   CIR/PIR is sent in bytes */
		cir = maxUint64(((qer.dlGbr * 1000) / 8), 1)
		pir = maxUint64(((qer.dlMbr * 1000) / 8), cir)
		gate = qerGateMeter
	} else {
		gate = qerGateUnmeter
	}

	switch qer.qosLevel {
	case ApplicationQos:
		return b.addApplicationQER(ctx, gate, srcIface, cir, pir, cbs, pbs, ebs, qer)
	case SessionQos:
		return b.addSessionQER(ctx, gate, srcIface, cir, pir, cbs, pbs, ebs, qer)
	}

	return nil
}

func (b *bess) addApplicationQER(ctx context.Context, gate uint64, srcIface uint8,
	cir uint64, pir uint64, cbs uint64, pbs uint64,
	ebs uint64, qer qer,
) error {
	var (
		arg *anypb.Any
		err error
	)

	q := &pb.QosCommandAddArg{
		Gate: gate,
		Cir:  cir, /* committed info rate */
		Pir:  pir, /* peak info rate */
		Cbs:  cbs, /* committed burst size */
		Pbs:  pbs, /* Peak burst size */
		Ebs:  ebs, /* Excess burst size */
		Fields: []*pb.FieldData{
			intEnc(uint64(srcIface)),  /* Src Intf */
			intEnc(uint64(qer.qerID)), /* qer_id */
			intEnc(qer.fseID),         /* fseid */
		},
		Values: []*pb.FieldData{
			intEnc(uint64(qer.qfi)), /* QFI */
		},
	}

	arg, err = anypb.New(q)
	if err != nil {
		batchLog(ctx).Errorln(errMarshalRule, q, err)
		return err
	}

	return b.processQER(ctx, arg, upfMsgTypeAdd, AppQerLookup)
}

func (b *bess) delQER(ctx context.Context, done chan<- rpcOutcome, qer qer) {
	go func() {
		var w rpcWorker
		defer func() { done <- w.outcome() }()

		var srcIface uint8

		// Uplink QER
		srcIface = access

		switch qer.qosLevel {
		case ApplicationQos:
			if w.stop(b.delApplicationQER(ctx, srcIface, qer)) {
				return
			}
		case SessionQos:
			if w.stop(b.delSessionQER(ctx, srcIface, qer)) {
				return
			}
		}

		// Downlink QER
		srcIface = core

		switch qer.qosLevel {
		case ApplicationQos:
			if w.stop(b.delApplicationQER(ctx, srcIface, qer)) {
				return
			}
		case SessionQos:
			if w.stop(b.delSessionQER(ctx, srcIface, qer)) {
				return
			}
		}

		w.finished = true
	}()
}

func (b *bess) delApplicationQER(
	ctx context.Context, srcIface uint8, qer qer,
) error {
	var (
		arg *anypb.Any
		err error
	)

	q := &pb.QosCommandDeleteArg{
		Fields: []*pb.FieldData{
			intEnc(uint64(srcIface)),  /* Src Intf */
			intEnc(uint64(qer.qerID)), /* qer_id */
			intEnc(qer.fseID),         /* fseid */
		},
	}

	arg, err = anypb.New(q)
	if err != nil {
		batchLog(ctx).Infoln(errMarshalRule, q, err)
		return err
	}

	return b.processQER(ctx, arg, upfMsgTypeDel, AppQerLookup)
}

// processFAR programs one FAR into the datapath's forwarding table and reports whether
// the datapath took it. See processPDR for why the return value matters.
func (b *bess) processFAR(ctx context.Context, arg *anypb.Any, method upfMsgType) error {
	if method != upfMsgTypeAdd && method != upfMsgTypeDel && method != upfMsgTypeClear {
		return ErrInvalidArgument("method name", method)
	}

	methods := [...]string{upfMethodAdd, upfMethodAdd, upfMethodDelete, upfMethodClear}

	resp, err := b.client.ModuleCommand(ctx, &pb.CommandRequest{
		Name: "farLookup",
		Cmd:  methods[method],
		Arg:  arg,
	})

	batchLog(ctx).Debugf("farlookup resp: %v", resp)

	return commandOutcome(batchLog(ctx), "farLookup", method, methods[method], resp, err)
}

func (b *bess) processGtpuPathMonitoring(ctx context.Context, arg *anypb.Any, method upfMsgType) {
	if method != upfMsgTypeAdd && method != upfMsgTypeDel && method != upfMsgTypeClear {
		batchLog(ctx).Errorln(errInvalidMethodName, method)
		return
	}

	methods := [...]string{upfMethodAdd, upfMethodAdd, upfMethodDelete, upfMethodClear}

	resp, err := b.client.ModuleCommand(ctx, &pb.CommandRequest{
		Name: "gtpuPathMonitoring",
		Cmd:  methods[method],
		Arg:  arg,
	})

	batchLog(ctx).Debugf("gtpuPathMonitoring resp: %v", resp)

	if err != nil || resp.GetError() != nil {
		batchLog(ctx).Errorf("gtpuPathMonitoring method failed with resp: %v, err: %v", resp, err)
	}
}

// setActionValue returns the value written to the datapath's "action" attribute.
//
// This is NOT only a routing value: BESS's GtpuEncap reuses the same attribute as
// the GTP-U PDU Session Container PDU Type (core/modules/gtpu_encap.cc registers
// AddMetadataAttr("action", ...) and assigns it to psch->pdu_type). The stock
// values are safe there purely because farForwardD == 0 and farForwardU == 1 are
// also the only two valid PDU types, downlink and uplink. Anything else reaches
// the RAN as a PDU type that does not exist.
//
// So this function must keep returning stock values only. The duplication signal
// lives in setFwdActionValue instead.
func (b *bess) setActionValue(f far) uint8 {
	if (f.applyAction & ActionForward) != 0 {
		switch f.dstIntf {
		case ie.DstInterfaceAccess:
			return farForwardD
		case ie.DstInterfaceCore, ie.DstInterfaceSGiLANN6LAN:
			return farForwardU
		}
	} else if (f.applyAction & ActionDrop) != 0 {
		return farDrop
	} else if (f.applyAction & ActionBuffer) != 0 {
		return farNotify
	} else if (f.applyAction & ActionNotify) != 0 {
		return farNotify
	}

	// default action
	return farDrop
}

// setFwdActionValue returns the value the pipeline's executeFAR splits on. It is
// the action value plus the three Lawful Interception variants (downlink, uplink,
// and uplink toward another UPF), which route a forwarding packet through the
// content-duplication tee as well as onward to the subscriber. Kept separate from
// setActionValue because that attribute is also the GTP-U PDU Session Container PDU
// Type and cannot carry these values.
func (b *bess) setFwdActionValue(f far) uint8 {
	if (f.applyAction&ActionForward) != 0 && f.Duplicates() {
		switch f.dstIntf {
		case ie.DstInterfaceAccess:
			return farForwardDAndDuplicate
		case ie.DstInterfaceCore, ie.DstInterfaceSGiLANN6LAN:
			if f.tunnelType != 0 {
				return farForwardUEncapAndDuplicate
			}

			return farForwardUAndDuplicate
		}
	}

	return b.setActionValue(f)
}

func (b *bess) addFAR(ctx context.Context, done chan<- rpcOutcome, far far) {
	go func() {
		var w rpcWorker
		defer func() { done <- w.outcome() }()

		var (
			arg *anypb.Any
			err error
		)

		action := b.setActionValue(far)
		fwdAction := b.setFwdActionValue(far)
		f := &pb.ExactMatchCommandAddArg{
			Gate: uint64(far.tunnelType),
			Fields: []*pb.FieldData{
				intEnc(uint64(far.farID)), /* far_id */
				intEnc(far.fseID),         /* fseid */
			},
			Values: []*pb.FieldData{
				intEnc(uint64(action)),           /* action */
				intEnc(uint64(far.tunnelType)),   /* tunnel_out_type */
				intEnc(uint64(far.tunnelIP4Src)), /* access-ip */
				intEnc(uint64(far.tunnelIP4Dst)), /* enb ip */
				intEnc(uint64(far.tunnelTEID)),   /* enb teid */
				intEnc(uint64(far.tunnelPort)),   /* udp gtpu port */
				intEnc(uint64(fwdAction)),        /* fwd_action */
			},
		}

		arg, err = anypb.New(f)
		if err != nil {
			batchLog(ctx).Infoln(errMarshalRule, f, err)
			return
		}

		if w.stop(b.processFAR(ctx, arg, upfMsgTypeAdd)) {
			return
		}

		if b.pathMonitoring {
			// A modification reaches here too, with the FAR's new version, so the
			// registration moves with the FAR rather than being added again.
			// Path monitoring is not a forwarding rule: a session is programmed
			// whether or not monitoring was set up for its gNB, so its result does
			// not decide the batch.
			unregister, register := b.movePathMonitoring(
				pathMonitoringKey{far.fseID, far.farID}, far.tunnelIP4Dst)
			b.sendPathMonitoring(ctx, upfMsgTypeDel, unregister)
			b.sendPathMonitoring(ctx, upfMsgTypeAdd, register)
		}

		w.finished = true
	}()
}

func (b *bess) delFAR(ctx context.Context, done chan<- rpcOutcome, far far) {
	go func() {
		var w rpcWorker
		defer func() { done <- w.outcome() }()

		var (
			arg *anypb.Any
			err error
		)

		f := &pb.ExactMatchCommandDeleteArg{
			Fields: []*pb.FieldData{
				intEnc(uint64(far.farID)), /* far_id */
				intEnc(far.fseID),         /* fseid */
			},
		}

		arg, err = anypb.New(f)
		if err != nil {
			batchLog(ctx).Infoln(errMarshalRule, f, err)
			return
		}

		if w.stop(b.processFAR(ctx, arg, upfMsgTypeDel)) {
			return
		}

		// Reached only once the datapath has removed the FAR: a refused delete keeps the
		// record, so a retried delete unregisters the gNB exactly once.
		if b.pathMonitoring {
			unregister, _ := b.movePathMonitoring(pathMonitoringKey{far.fseID, far.farID}, 0)
			if unregister == 0 && simulate.delete() {
				// A `simulate delete` process keeps what a `simulate create` process
				// programmed, but not its record, so it unregisters the FAR's own
				// address. One run deletes each session once.
				unregister = far.tunnelIP4Dst
			}

			b.sendPathMonitoring(ctx, upfMsgTypeDel, unregister)
		}

		w.finished = true
	}()
}

// processSliceMeter programs one slice meter and reports whether the datapath took it.
// See processPDR for why the return value matters.
func (b *bess) processSliceMeter(ctx context.Context, arg *anypb.Any, method upfMsgType) error {
	if method != upfMsgTypeAdd && method != upfMsgTypeDel && method != upfMsgTypeClear {
		return ErrInvalidArgument("method name", method)
	}

	methods := [...]string{upfMethodAdd, upfMethodAdd, upfMethodDelete, upfMethodClear}

	resp, err := b.client.ModuleCommand(
		ctx, &pb.CommandRequest{
			Name: "sliceMeter",
			Cmd:  methods[method],
			Arg:  arg,
		},
	)

	batchLog(ctx).Debugf("sliceMeter resp: %v", resp)

	return commandOutcome(batchLog(ctx), "sliceMeter", method, methods[method], resp, err)
}

func (b *bess) addSliceMeter(ctx context.Context, done chan<- rpcOutcome, meterConfig SliceMeterConfig) {
	go func() {
		var w rpcWorker
		defer func() { done <- w.outcome() }()

		var (
			arg                           *anypb.Any
			err                           error
			cir, pir, cbs, ebs, pbs, gate uint64
		)

		// Uplink N6 slice meter config
		arg, err = b.handleUplinkSliceMeter(meterConfig, &cir, &pir, &cbs, &ebs, &pbs, &gate)
		if err != nil {
			return
		}

		if w.stop(b.processSliceMeter(ctx, arg, upfMsgTypeAdd)) {
			return
		}

		// Downlink N3 slice meter config
		arg, err = b.handleDownlinkSliceMeter(meterConfig, &cir, &pir, &cbs, &ebs, &pbs, &gate)
		if err != nil {
			return
		}

		if w.stop(b.processSliceMeter(ctx, arg, upfMsgTypeAdd)) {
			return
		}

		w.finished = true
	}()
}

func (b *bess) handleUplinkSliceMeter(
	meterConfig SliceMeterConfig,
	cir, pir, cbs, ebs, pbs, gate *uint64,
) (*anypb.Any, error) {
	if meterConfig.N6RateBps != 0 {
		*gate = sliceMeterGateMeter
		*cir = 1                         // Mark all traffic as yellow
		*pir = meterConfig.N6RateBps / 8 // bit/s to byte/s
	} else {
		*gate = sliceMeterGateUnmeter
	}

	if meterConfig.N6BurstBytes != 0 {
		*cbs = 1 // Mark all traffic as yellow
		*pbs = meterConfig.N6BurstBytes
		*ebs = 0 // Unused
	} else {
		*cbs = 1 // Mark all traffic as yellow
		*pbs = DefaultBurstSize
		*ebs = 0 // Unused
	}

	logger.BessLog.Debugf("uplink slice: cir: %d, pir: %d, cbs: %d, pbs: %d", *cir, *pir, *cbs, *pbs)

	q := &pb.QosCommandAddArg{
		Gate:              *gate,
		Cir:               *cir,                                         /* committed info rate */
		Pir:               *pir,                                         /* peak info rate */
		Cbs:               *cbs,                                         /* committed burst size */
		Pbs:               *pbs,                                         /* Peak burst size */
		Ebs:               *ebs,                                         /* Excess burst size */
		OptionalDeductLen: &pb.QosCommandAddArg_DeductLen{DeductLen: 0}, /* Include all headers */
		Fields: []*pb.FieldData{
			intEnc(uint64(farForwardU)), /* Action */
			intEnc(uint64(0)),           /* tunnel_out_type */
		},
	}

	arg, err := anypb.New(q)
	if err != nil {
		logger.BessLog.Errorln(errMarshalRule, q, err)
		return nil, err
	}
	return arg, nil
}

func (b *bess) handleDownlinkSliceMeter(
	meterConfig SliceMeterConfig,
	cir, pir, cbs, ebs, pbs, gate *uint64,
) (*anypb.Any, error) {
	if meterConfig.N3RateBps != 0 {
		*gate = sliceMeterGateMeter
		*cir = 1                         // Mark all traffic as yellow
		*pir = meterConfig.N3RateBps / 8 // bit/s to byte/s
	} else {
		*gate = sliceMeterGateUnmeter
	}

	if meterConfig.N3BurstBytes != 0 {
		*cbs = 1 // Mark all traffic as yellow
		*pbs = meterConfig.N3BurstBytes
		*ebs = 0 // Unused
	} else {
		*cbs = 1 // Mark all traffic as yellow
		*pbs = DefaultBurstSize
		*ebs = 0 // Unused
	}

	logger.BessLog.Debugf("downlink slice: cir: %d, pir: %d, cbs: %d, pbs: %d", *cir, *pir, *cbs, *pbs)
	// TODO: packet deduction should take GTPU extension header into account
	q := &pb.QosCommandAddArg{
		Gate:              *gate,
		Cir:               *cir,                                          /* committed info rate */
		Pir:               *pir,                                          /* peak info rate */
		Cbs:               *cbs,                                          /* committed burst size */
		Pbs:               *pbs,                                          /* Peak burst size */
		Ebs:               *ebs,                                          /* Excess burst size */
		OptionalDeductLen: &pb.QosCommandAddArg_DeductLen{DeductLen: 50}, /* Exclude Ethernet,IP,UDP,GTP header */
		Fields: []*pb.FieldData{
			intEnc(uint64(farForwardD)), /* Action */
			intEnc(uint64(1)),           /* tunnel_out_type */
		},
	}

	arg, err := anypb.New(q)
	if err != nil {
		logger.BessLog.Errorln(errMarshalRule, q, err)
		return nil, err
	}
	return arg, nil
}

func (b *bess) processQER(ctx context.Context, arg *anypb.Any, method upfMsgType, qosTableName string) error {
	if method != upfMsgTypeAdd && method != upfMsgTypeDel && method != upfMsgTypeClear {
		return ErrInvalidArgument("method name", method)
	}

	methods := [...]string{upfMethodAdd, upfMethodAdd, upfMethodDelete, upfMethodClear}

	resp, err := b.client.ModuleCommand(ctx, &pb.CommandRequest{
		Name: qosTableName,
		Cmd:  methods[method],
		Arg:  arg,
	})

	batchLog(ctx).Debugf("qerlookup resp: %v", resp)

	return commandOutcome(batchLog(ctx), qosTableName, method, methods[method], resp, err)
}

func (b *bess) addSessionQER(ctx context.Context, gate uint64, srcIface uint8,
	cir uint64, pir uint64, cbs uint64,
	pbs uint64, ebs uint64, qer qer,
) error {
	var (
		arg *anypb.Any
		err error
	)

	q := &pb.QosCommandAddArg{
		Gate: gate,
		Cir:  cir, /* committed info rate */
		Pir:  pir, /* peak info rate */
		Cbs:  cbs, /* committed burst size */
		Pbs:  pbs, /* Peak burst size */
		Ebs:  ebs, /* Excess burst size */
		Fields: []*pb.FieldData{
			intEnc(uint64(srcIface)), /* Src Intf */
			intEnc(qer.fseID),        /* fseid */
		},
	}

	arg, err = anypb.New(q)
	if err != nil {
		batchLog(ctx).Errorln(errMarshalRule, q, err)
		return err
	}

	return b.processQER(ctx, arg, upfMsgTypeAdd, SessQerLookup)
}

func (b *bess) delSessionQER(ctx context.Context, srcIface uint8, qer qer) error {
	var (
		arg *anypb.Any
		err error
	)

	q := &pb.QosCommandDeleteArg{
		Fields: []*pb.FieldData{
			intEnc(uint64(srcIface)), /* Src Intf */
			intEnc(qer.fseID),        /* fseid */
		},
	}

	arg, err = anypb.New(q)
	if err != nil {
		batchLog(ctx).Errorln(errMarshalRule, q, err)
		return err
	}

	return b.processQER(ctx, arg, upfMsgTypeDel, SessQerLookup)
}

// GRPCJoin waits for the given number of asynchronous operations, each of which reports
// exactly one outcome on done. It reports three separate things: whether the batch
// completed within the timeout, whether none of its operations was refused, and whether
// every one of them was answered -- none lost to an RPC that did not complete. A batch
// that did not complete is neither.
//
// They are separate because they tell a caller different things about the datapath. A
// batch that completed and failed leaves it in a state the caller knows: every operation
// has finished and reported. A batch that timed out leaves an unknown subset programmed
// and still in flight, so a caller cannot conclude anything about what the datapath now
// holds -- and nor, for its own rule, can one that completed with an operation whose RPC
// failed, which is what confirmed reports.
//
// It waits for every operation to report rather than returning as soon as one fails.
// The callers use the result to decide what the datapath now holds, and an operation
// still in flight when the caller has moved on can be overtaken by a later one that
// touches the same rule — leaving the datapath holding a rule the caller believes it
// has already replaced. A failing batch therefore costs up to the full timeout instead
// of returning at the first failure, which the timeout already bounds.
func (b *bess) GRPCJoin(
	calls int, timeout time.Duration, done chan rpcOutcome,
) (completed, succeeded, confirmed bool) {
	return grpcJoin(logger.BessLog, calls, timeout, done)
}

// grpcJoin is GRPCJoin logging to log, which a batch chooses with batchLog.
func grpcJoin(
	log *zap.SugaredLogger, calls int, timeout time.Duration, done chan rpcOutcome,
) (completed, succeeded, confirmed bool) {
	boom := time.After(timeout)
	succeeded, confirmed = true, true

	for calls > 0 {
		select {
		case outcome := <-done:
			if outcome&rpcRefused != 0 {
				log.Errorln("error making GRPC calls")

				succeeded = false
			}

			if outcome&rpcUncertain != 0 {
				confirmed = false
			}

			calls--
		case <-boom:
			log.Infoln("timed out adding entries")
			return false, false, false
		}
	}

	return true, succeeded, confirmed
}
