// SPDX-License-Identifier: Apache-2.0
// Copyright 2022 Open Networking Foundation

package fake_bess

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sync"
	"syscall"

	"github.com/omec-project/upf-epc/logger"
	"github.com/omec-project/upf-epc/pfcpiface/bess_pb"
	"github.com/omec-project/upf-epc/pkg/utils"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
)

const (
	pdrLookupModuleName          = "pdrLookup"
	farLookupModuleName          = "farLookup"
	sessionQerModuleName         = "sessionQERLookup"
	appQerModuleName             = "appQERLookup"
	gtpuPathMonitoringModuleName = "gtpuPathMonitoring"
	addCmd                       = "add"
	clearCmd                     = "clear"
	deleteCmd                    = "delete"
)

const (
	msgUpdatedEntry    = "updated existing entry %v"
	msgAddedEntry      = "added new entry %v"
	msgEntryNotFound   = "entry not found: %v"
	msgDeletedEntry    = "deleted existing entry %v"
	msgShouldNotHappen = "should not happen"
)

type FakePdr struct {
	srcIface     uint8
	srcIfaceMask uint8

	tunnelIP4Dst     uint32
	tunnelIP4DstMask uint32

	tunnelTEID     uint32
	tunnelTEIDMask uint32

	ueAddress uint32

	srcIP       uint32
	srcIPMask   uint32
	dstIP       uint32
	dstIPMask   uint32
	srcPort     uint16
	srcPortMask uint16
	dstPort     uint16
	dstPortMask uint16
	proto       uint8
	protoMask   uint8

	precedence  uint32
	fseID       uint64
	fseidIP     uint32
	ctrID       uint32
	farID       uint32
	qerID       uint32
	needDecap   uint8
	allocIPFlag bool

	// Public fields
	PdrID       uint32
	SrcPortLow  uint16
	SrcPortHigh uint16
	DstPortLow  uint16
	DstPortHigh uint16
}

func (p FakePdr) IsUplink() bool {
	return p.srcIface == 1
}

func (p FakePdr) IsDownlink() bool {
	return p.srcIface == 2
}

func (p FakePdr) String() string {
	return fmt.Sprintf("PDR(id=%v, F-SEID=%v, srcIface=%v, tunnelIPv4Dst=%v/%x, "+
		"tunnelTEID=%v/%x, ueAddress=%v, applicationFilter=%v, precedence=%v, F-SEID IP=%v, "+
		"counterID=%v, farID=%v, qerIDs=%v, needDecap=%v, allocIPFlag=%v)",
		p.PdrID, p.fseID, p.srcIface, utils.Uint32ToIp4(p.tunnelIP4Dst), p.tunnelIP4DstMask,
		p.tunnelTEID, p.tunnelTEIDMask, utils.Uint32ToIp4(p.ueAddress), "todo", p.precedence,
		p.fseidIP, p.ctrID, p.farID, p.qerID, p.needDecap, p.allocIPFlag)
}

type FakeFar struct {
	FarID   uint32
	fseID   uint64
	fseidIP uint32

	dstIntf       uint8
	sendEndMarker bool
	action        uint8
	fwdAction     uint8
	tunnelType    uint8
	tunnelIP4Src  uint32
	tunnelIP4Dst  uint32
	tunnelTEID    uint32
	tunnelPort    uint16
}

func (f FakeFar) String() string {
	return fmt.Sprintf("FAR(id=%v, F-SEID=%v, F-SEID IPv4=%v, dstInterface=%v, tunnelType=%v, "+
		"tunnelIPv4Src=%v, tunnelIPv4Dst=%v, tunnelTEID=%v, tunnelSrcPort=%v, "+
		"sendEndMarker=%v, drops=%v, forwards=%v, buffers=%v)", f.FarID, f.fseID, utils.Uint32ToIp4(f.fseidIP), f.dstIntf,
		f.tunnelType, utils.Uint32ToIp4(f.tunnelIP4Src), utils.Uint32ToIp4(f.tunnelIP4Dst), f.tunnelTEID, f.tunnelPort, f.sendEndMarker,
		f.Drops(), f.Forwards(), f.Buffers())
}

// The action a FAR carries into the table is not the PFCP Apply Action: addFAR passes it
// through setActionValue first, which turns it into the gate farLookup switches on. These
// mirror the values there, and they are what UnmarshalFar reads back.
const (
	farForwardD uint8 = 0
	farForwardU uint8 = 1
	farDrop     uint8 = 2
	farNotify   uint8 = 4
)

// ActionValue returns the datapath action the PFCP agent installed for this FAR:
// the BESS-side value (farForwardD/farForwardU/farDrop/...), not the PFCP
// apply-action bitmap. Note this is the value GtpuEncap also consumes as the
// GTP-U PDU Session Container PDU Type, so it never carries a duplication
// variant — see ForwardActionValue.
func (f *FakeFar) ActionValue() uint8 {
	return f.action
}

// ForwardActionValue returns the value the pipeline's executeFAR splits on, which
// is where content duplication is signalled (farForwardDAndDuplicate,
// farForwardUAndDuplicate, and farForwardUEncapAndDuplicate for an uplink FAR
// that creates an outer header toward another UPF). Assert on this, not
// ActionValue, when checking that interception reached the datapath.
func (f *FakeFar) ForwardActionValue() uint8 {
	return f.fwdAction
}

func (f *FakeFar) Drops() bool {
	return f.action == farDrop
}

func (f *FakeFar) Forwards() bool {
	return f.action == farForwardD || f.action == farForwardU
}

func (f *FakeFar) Buffers() bool {
	return f.action == farNotify
}

type FakeQer struct {
	QerID    uint32
	qosLevel uint8
	qfi      uint8
	ulStatus uint8
	dlStatus uint8
	ulMbr    uint64 // in kilobits/sec
	dlMbr    uint64 // in kilobits/sec
	ulGbr    uint64 // in kilobits/sec
	dlGbr    uint64 // in kilobits/sec
	fseID    uint64
	fseidIP  uint32
}

func (q FakeQer) String() string {
	return fmt.Sprintf("QER(id=%v, F-SEID=%v, F-SEID IP=%v, QFI=%v, "+
		"uplinkMBR=%v, downlinkMBR=%v, uplinkGBR=%v, downlinkGBR=%v, type=%v, "+
		"uplinkStatus=%v, downlinkStatus=%v)",
		q.QerID, q.fseID, q.fseidIP, q.qfi, q.ulMbr, q.dlMbr, q.ulGbr, q.dlGbr,
		q.qosLevel, q.ulStatus, q.dlStatus)
}

type fakeBessService struct {
	bess_pb.UnimplementedBESSControlServer
	modules map[string]module
	mtx     sync.Mutex
	// farValues is the number of values farLookup declares, as the pipeline would.
	farValues int

	// refusePdrAdd holds the PDR IDs whose next add the pdrLookup module declines.
	refusePdrAdd map[uint32]bool
	// pdrAdds is every PDR add the pdrLookup module took, in order.
	pdrAdds []FakePdr

	// graph holds the modules made with CreateModule (graph.go), calls every
	// RPC sent to them, and faults the failures still to inject.
	graph  map[string]*graphModule
	calls  []Call
	faults []Fault
}

const (
	// errnoNoEntry is ENOENT, what the real modules answer for a rule they do not hold.
	errnoNoEntry = 2
	// errnoNoSpace is ENOSPC, what the real modules answer for a table that is full.
	errnoNoSpace = 28
)

func newFakeBESSService() *fakeBessService {
	return &fakeBessService{
		modules:      make(map[string]module),
		farValues:    farLookupValues,
		refusePdrAdd: make(map[uint32]bool),
		graph:        make(map[string]*graphModule),
	}
}

// moduleRefusal is a module declining a request over a healthy RPC. BESS answers that with
// gRPC OK and a CommandResponse carrying the errno and the module's message, and the agent
// reads it as the datapath refusing the rule. A gRPC error means something else to the
// agent -- a request that did not complete, answered as accepted -- so a refusal returned
// as one would have the fake accept what BESS refuses.
type moduleRefusal struct {
	code int32
	msg  string
}

func (r *moduleRefusal) Error() string { return r.msg }

// refuseNextPdrAdd has the pdrLookup module decline the next add of the PDR.
func (b *fakeBessService) refuseNextPdrAdd(pdrID uint32) {
	b.mtx.Lock()
	defer b.mtx.Unlock()

	b.refusePdrAdd[pdrID] = true
}

// pdrAddHistory returns every PDR add the pdrLookup module took.
func (b *fakeBessService) pdrAddHistory() []FakePdr {
	b.mtx.Lock()
	defer b.mtx.Unlock()

	return append([]FakePdr(nil), b.pdrAdds...)
}

// pdrAdd is the PDR an add to the pdrLookup module carries, if the request is one.
func pdrAdd(request *bess_pb.CommandRequest) (FakePdr, bool) {
	if request.Name != pdrLookupModuleName || request.Cmd != addCmd {
		return FakePdr{}, false
	}

	wc := &bess_pb.WildcardMatchCommandAddArg{}
	if err := request.Arg.UnmarshalTo(wc); err != nil {
		return FakePdr{}, false
	}

	return UnmarshalPdr(wc), true
}

// GetModuleState returns a snapshot of what a module has been programmed with, taken
// under the lock the gRPC handlers write it under.
//
// The messages are cloned rather than handed out: handleAddEntry resets and overwrites a
// stored message in place when an add matches an entry already there, so returning the
// stored pointers would leave a reader parsing a message the next add is rewriting. A
// reader is a test goroutine and a writer is a gRPC handler, and the PFCP round trip
// between them is a socket, which is not a happens-before edge the race detector can see
// -- so anything short of a copy taken under the lock is a reportable race waiting for a
// test to arrange it.
func (b *fakeBessService) GetModuleState(name string) []proto.Message {
	b.mtx.Lock()
	defer b.mtx.Unlock()

	msgs := b.unsafeGetOrAddModule(name).GetState()

	snapshot := make([]proto.Message, 0, len(msgs))
	for _, m := range msgs {
		snapshot = append(snapshot, proto.Clone(m))
	}

	return snapshot
}

func (b *fakeBessService) unsafeGetOrAddModule(name string) module {
	if _, ok := b.modules[name]; !ok {
		switch name {
		case pdrLookupModuleName:
			b.modules[name] = &wildcardModule{
				name:    name,
				entries: nil,
			}
		case farLookupModuleName:
			b.modules[name] = &exactMatchModule{
				name:    name,
				entries: nil,
				values:  b.farValues,
			}
		case appQerModuleName, sessionQerModuleName:
			b.modules[name] = &qosModule{
				name:    name,
				entries: nil,
			}
		case gtpuPathMonitoringModuleName:
			b.modules[name] = &gtpuPathMonitoringModule{
				baseModule{name: name},
				nil,
			}
		default:
			logger.BessLog.Fatalf("unknown module name: %v", name)
		}
	}
	return b.modules[name]
}

func (b *fakeBessService) GetPortStats(ctx context.Context, request *bess_pb.GetPortStatsRequest) (*bess_pb.GetPortStatsResponse, error) {
	b.mtx.Lock()
	defer b.mtx.Unlock()
	// TODO: implement it
	return &bess_pb.GetPortStatsResponse{}, nil
}

func (b *fakeBessService) ModuleCommand(ctx context.Context, request *bess_pb.CommandRequest) (*bess_pb.CommandResponse, error) {
	b.mtx.Lock()
	defer b.mtx.Unlock()

	if m, ok := b.graph[request.Name]; ok {
		return b.graphCommand(m, request)
	}

	if !isSessionModule(request.Name) {
		return b.missingModuleCommand(request)
	}

	pdr, isPdrAdd := pdrAdd(request)

	// A refusal comes back the way the real modules give one: over a healthy RPC, in
	// the response, and with the table left as it was.
	if isPdrAdd && b.refusePdrAdd[pdr.PdrID] {
		delete(b.refusePdrAdd, pdr.PdrID)

		return &bess_pb.CommandResponse{Error: &bess_pb.Error{
			Code:   errnoNoSpace,
			Errmsg: fmt.Sprintf("refused the add of PDR %d", pdr.PdrID),
		}}, nil
	}

	m := b.unsafeGetOrAddModule(request.Name)
	if err := m.HandleRequest(request.Cmd, request.Arg); err != nil {
		if refusal, ok := errors.AsType[*moduleRefusal](err); ok {
			return &bess_pb.CommandResponse{Error: &bess_pb.Error{Code: refusal.code, Errmsg: refusal.msg}}, nil
		}

		return nil, err
	}

	if isPdrAdd {
		b.pdrAdds = append(b.pdrAdds, pdr)
	}

	return &bess_pb.CommandResponse{}, nil
}

func fieldsAreEqual(a, b []*bess_pb.FieldData) bool {
	if len(a) != len(b) {
		return false
	}

	for i := range a {
		if a[i].String() != b[i].String() {
			return false
		}
	}

	return true
}

func UnmarshalPdr(wc *bess_pb.WildcardMatchCommandAddArg) (p FakePdr) {
	p.needDecap = uint8(wc.Gate)
	p.precedence = uint32(math.MaxUint32 - wc.Priority)

	// Values
	p.srcIface = uint8(wc.Values[0].GetValueInt())
	p.tunnelIP4Dst = uint32(wc.Values[1].GetValueInt())
	p.tunnelTEID = uint32(wc.Values[2].GetValueInt())
	p.srcIP = uint32(wc.Values[3].GetValueInt())
	p.dstIP = uint32(wc.Values[4].GetValueInt())
	p.srcPort = uint16(wc.Values[5].GetValueInt())
	p.dstPort = uint16(wc.Values[6].GetValueInt())
	p.proto = uint8(wc.Values[7].GetValueInt())

	// Masks
	p.srcIfaceMask = uint8(wc.Masks[0].GetValueInt())
	p.tunnelIP4DstMask = uint32(wc.Masks[1].GetValueInt())
	p.tunnelTEIDMask = uint32(wc.Masks[2].GetValueInt())
	p.srcIPMask = uint32(wc.Masks[3].GetValueInt())
	p.dstIPMask = uint32(wc.Masks[4].GetValueInt())
	p.srcPortMask = uint16(wc.Masks[5].GetValueInt())
	p.dstPortMask = uint16(wc.Masks[6].GetValueInt())
	p.protoMask = uint8(wc.Masks[7].GetValueInt())

	// Valuesv
	p.PdrID = uint32(wc.Valuesv[0].GetValueInt())
	p.fseID = wc.Valuesv[1].GetValueInt()
	p.ctrID = uint32(wc.Valuesv[2].GetValueInt())
	p.qerID = uint32(wc.Valuesv[3].GetValueInt())
	p.farID = uint32(wc.Valuesv[4].GetValueInt())

	return p
}

func UnmarshalFar(em *bess_pb.ExactMatchCommandAddArg) (f FakeFar) {
	// Fields.
	f.FarID = uint32(em.Fields[0].GetValueInt())
	f.fseID = em.Fields[1].GetValueInt()

	// Values.
	f.action = uint8(em.Values[0].GetValueInt())
	f.tunnelType = uint8(em.Values[1].GetValueInt())
	f.tunnelIP4Src = uint32(em.Values[2].GetValueInt())
	f.tunnelIP4Dst = uint32(em.Values[3].GetValueInt())
	f.tunnelTEID = uint32(em.Values[4].GetValueInt())
	f.tunnelPort = uint16(em.Values[5].GetValueInt())
	f.fwdAction = uint8(em.Values[6].GetValueInt())

	return f
}

func UnmarshalSessionQer(qc *bess_pb.QosCommandAddArg) (q FakeQer) {
	// Fields.
	// srcIface = uint32(qc.Fields[0].GetValueInt())
	q.fseID = qc.Fields[1].GetValueInt()

	return q
}

func UnmarshalAppQer(qc *bess_pb.QosCommandAddArg) (q FakeQer) {
	// Fields.
	// srcIface = uint32(qc.Fields[0].GetValueInt())
	q.QerID = uint32(qc.Fields[1].GetValueInt())
	q.fseID = qc.Fields[2].GetValueInt()

	// Values
	q.qfi = uint8(qc.Values[0].GetValueInt())

	return q
}

// Fake BESS module
type module interface {
	Name() string
	HandleRequest(cmd string, arg *anypb.Any) error
	GetState() []proto.Message
}

type baseModule struct {
	name string
}

func (b *baseModule) Name() string {
	return b.name
}

func (b *baseModule) HandleRequest(cmd string, arg *anypb.Any) (err error) {
	if !isValidCommand(cmd) {
		return status.Errorf(codes.InvalidArgument, "invalid command: %v", cmd)
	}

	return err
}

type wildcardModule struct {
	mutex sync.Mutex
	baseModule
	entries []*bess_pb.WildcardMatchCommandAddArg
}

// GetState returns copies of the entries: a caller reads them after the lock is
// released, while HandleRequest updates matching entries in place.
func (w *wildcardModule) GetState() (msgs []proto.Message) {
	w.mutex.Lock()
	defer w.mutex.Unlock()
	for _, e := range w.entries {
		msgs = append(msgs, proto.Clone(e))
	}
	return msgs
}

func (w *wildcardModule) HandleRequest(cmd string, arg *anypb.Any) (err error) {
	w.mutex.Lock()
	defer w.mutex.Unlock()
	if err = w.baseModule.HandleRequest(cmd, arg); err != nil {
		return err
	}

	log := logger.BessLog.With("module", w.Name(), "cmd", cmd)

	switch cmd {
	case addCmd:
		return w.handleAddEntry(arg)
	case deleteCmd:
		wc := &bess_pb.WildcardMatchCommandDeleteArg{}
		err = arg.UnmarshalTo(wc)
		if err != nil {
			return err
		}
		idx := -1
		for i, e := range w.entries {
			if fieldsAreEqual(e.GetValues(), wc.GetValues()) &&
				fieldsAreEqual(e.GetMasks(), wc.GetMasks()) {
				idx = i
			}
		}
		if idx == -1 {
			// WildcardMatch's answer for a rule it does not hold depends on where the rule
			// would be (CommandDelete, wildcard_match.cc). A rule an index set takes -- in
			// up4.bess, a PDR that pins the UE address -- is answered ENOENT. Any other is
			// looked for in the mask tables, which answer ENOENT only when no table has the
			// rule's mask: with the mask present and the key absent, DelEntry's false
			// converts to 0 and the delete succeeds. This fake keeps no tables or index
			// sets, so it answers ENOENT for every rule it does not hold. The agent takes
			// both answers to a delete as success (bess.go, errnoNoEntry), so nothing it
			// does depends on which one it gets.
			return &moduleRefusal{code: errnoNoEntry, msg: "failed to delete a rule"}
		} else {
			log.Debugf(msgDeletedEntry, w.entries[idx])
			w.entries = append(w.entries[:idx], w.entries[idx+1:]...)
		}
	case clearCmd:
		wc := &bess_pb.WildcardMatchCommandClearArg{}
		err = arg.UnmarshalTo(wc)
		if err != nil {
			return err
		}
		// clear all rules
		w.entries = nil
	default:
		panic(msgShouldNotHappen)
	}

	return nil
}

func (w *wildcardModule) handleAddEntry(arg *anypb.Any) error {
	log := logger.BessLog.With("module", w.Name(), "cmd", addCmd)

	wc := &bess_pb.WildcardMatchCommandAddArg{}
	if err := arg.UnmarshalTo(wc); err != nil {
		return err
	}

	var existing *bess_pb.WildcardMatchCommandAddArg
	for _, e := range w.entries {
		if fieldsAreEqual(e.GetValues(), wc.GetValues()) &&
			fieldsAreEqual(e.GetMasks(), wc.GetMasks()) {
			existing = e
			break
		}
	}

	if existing != nil {
		log.Debugf(msgUpdatedEntry, existing)
		existing.Reset()
		proto.Merge(existing, wc)
	} else {
		log.Debugf(msgAddedEntry, wc)
		w.entries = append(w.entries, wc)
	}

	return nil
}

type exactMatchModule struct {
	mutex sync.Mutex
	baseModule
	entries []*bess_pb.ExactMatchCommandAddArg
	// values is the number of values a rule must carry; zero checks nothing.
	values int
}

// GetState returns copies of the entries: a caller reads them after the lock is
// released, while HandleRequest updates matching entries in place.
func (e *exactMatchModule) GetState() (msgs []proto.Message) {
	e.mutex.Lock()
	defer e.mutex.Unlock()
	for _, em := range e.entries {
		msgs = append(msgs, proto.Clone(em))
	}
	return msgs
}

func (e *exactMatchModule) HandleRequest(cmd string, arg *anypb.Any) (err error) {
	e.mutex.Lock()
	defer e.mutex.Unlock()
	if err = e.baseModule.HandleRequest(cmd, arg); err != nil {
		return err
	}

	log := logger.BessLog.With("module", e.Name(), "cmd", cmd)

	switch cmd {
	case addCmd:
		return e.handleAddEntry(arg)
	case deleteCmd:
		em := &bess_pb.ExactMatchCommandDeleteArg{}
		err = arg.UnmarshalTo(em)
		if err != nil {
			return err
		}
		idx := -1
		for i, et := range e.entries {
			if fieldsAreEqual(et.GetFields(), em.GetFields()) {
				idx = i
			}
		}
		if idx == -1 {
			// ExactMatch answers a rule it does not hold with ENOENT in the response.
			return &moduleRefusal{code: errnoNoEntry, msg: "rule doesn't exist"}
		} else {
			log.Debugf(msgDeletedEntry, e.entries[idx])
			e.entries = append(e.entries[:idx], e.entries[idx+1:]...)
		}
	case clearCmd:
		em := &bess_pb.ExactMatchCommandClearArg{}
		err = arg.UnmarshalTo(em)
		if err != nil {
			return err
		}
		// clear all rules
		e.entries = nil
	default:
		panic(msgShouldNotHappen)
	}

	return nil
}

// farLookupValues is the number of values farLookup declares in conf/up4.bess and
// conf/closed_loop.bess: action, tunnel type, the tunnel's source and destination addresses,
// its TEID and port, and fwd_action.
const farLookupValues = 7

func (e *exactMatchModule) handleAddEntry(arg *anypb.Any) error {
	log := logger.BessLog.With("module", e.Name(), "cmd", addCmd)

	em := &bess_pb.ExactMatchCommandAddArg{}
	if err := arg.UnmarshalTo(em); err != nil {
		return err
	}

	// BESS's ExactMatch refuses a rule whose value count is not the table's (EINVAL, in the
	// CommandResponse of a successful RPC), so an agent and a pipeline that disagree on the
	// FAR layout fail every insertion. The fake does the same, the same way, rather than
	// storing a rule UnmarshalFar cannot read.
	if e.values != 0 && len(em.GetValues()) != e.values {
		return &moduleRefusal{
			code: int32(syscall.EINVAL),
			msg:  fmt.Sprintf("rule has incorrect number of values. Need %d, has %d", e.values, len(em.GetValues())),
		}
	}

	var existing *bess_pb.ExactMatchCommandAddArg
	for _, et := range e.entries {
		if fieldsAreEqual(et.GetFields(), em.GetFields()) {
			existing = et
			break
		}
	}

	if existing != nil {
		log.Debugf(msgUpdatedEntry, existing)
		existing.Reset()
		proto.Merge(existing, em)
	} else {
		log.Debugf(msgAddedEntry, em)
		e.entries = append(e.entries, em)
	}

	return nil
}

type qosModule struct {
	mutex sync.Mutex
	baseModule
	entries []*bess_pb.QosCommandAddArg
}

func (q *qosModule) GetState() (msgs []proto.Message) {
	q.mutex.Lock()
	defer q.mutex.Unlock()
	for _, em := range q.entries {
		msgs = append(msgs, proto.Clone(em))
	}
	return msgs
}

func (q *qosModule) HandleRequest(cmd string, arg *anypb.Any) (err error) {
	q.mutex.Lock()
	defer q.mutex.Unlock()
	if err = q.baseModule.HandleRequest(cmd, arg); err != nil {
		return err
	}

	log := logger.BessLog.With("module", q.Name(), "cmd", cmd)

	switch cmd {
	case addCmd:
		return q.handleAddEntry(arg)
	case deleteCmd:
		qc := &bess_pb.QosCommandDeleteArg{}
		err = arg.UnmarshalTo(qc)
		if err != nil {
			return err
		}
		idx := -1
		for i, e := range q.entries {
			if fieldsAreEqual(e.GetFields(), qc.GetFields()) {
				idx = i
			}
		}
		if idx == -1 {
			// Qos::CommandDelete discards its table's answer and succeeds.
			log.Debugf(msgEntryNotFound, qc)

			return nil
		} else {
			log.Debugf(msgDeletedEntry, q.entries[idx])
			q.entries = append(q.entries[:idx], q.entries[idx+1:]...)
		}
	case clearCmd:
		qc := &bess_pb.QosCommandClearArg{}
		err = arg.UnmarshalTo(qc)
		if err != nil {
			return err
		}
		// clear all rules
		q.entries = nil
	default:
		panic(msgShouldNotHappen)
	}

	return nil
}

func (q *qosModule) handleAddEntry(arg *anypb.Any) error {
	log := logger.BessLog.With("module", q.Name(), "cmd", addCmd)

	wc := &bess_pb.QosCommandAddArg{}
	if err := arg.UnmarshalTo(wc); err != nil {
		return err
	}

	var existing *bess_pb.QosCommandAddArg
	for _, e := range q.entries {
		if fieldsAreEqual(e.GetFields(), wc.GetFields()) {
			existing = e
			break
		}
	}

	if existing != nil {
		log.Debugf(msgUpdatedEntry, existing)
		existing.Reset()
		proto.Merge(existing, wc)
	} else {
		log.Debugf(msgAddedEntry, wc)
		q.entries = append(q.entries, wc)
	}

	return nil
}

type gtpuPathMonitoringModule struct {
	baseModule
	entries []*bess_pb.GtpuPathMonitoringCommandAddDeleteArg
}

func (q *gtpuPathMonitoringModule) GetState() (msgs []proto.Message) {
	for _, em := range q.entries {
		msgs = append(msgs, em)
	}
	return msgs
}

func (q *gtpuPathMonitoringModule) HandleRequest(cmd string, arg *anypb.Any) (err error) {
	if err = q.baseModule.HandleRequest(cmd, arg); err != nil {
		return err
	}

	log := logger.BessLog.With("module", q.Name(), "cmd", cmd)

	switch cmd {
	case addCmd:
		return q.handleAddEntry(arg)
	case deleteCmd:
		qc := &bess_pb.GtpuPathMonitoringCommandAddDeleteArg{}
		err = arg.UnmarshalTo(qc)
		if err != nil {
			return err
		}
		idx := -1
		for i, e := range q.entries {
			if e.GetGnbIp() == qc.GetGnbIp() {
				idx = i
			}
		}
		if idx == -1 {
			// GtpuPathMonitoring::CommandDelete logs an address it does not know and
			// succeeds.
			log.Debugf(msgEntryNotFound, qc)

			return nil
		} else {
			log.Debugf(msgDeletedEntry, q.entries[idx])
			q.entries = append(q.entries[:idx], q.entries[idx+1:]...)
		}
	case clearCmd:
		qc := &bess_pb.GtpuPathMonitoringCommandClearArg{}
		err = arg.UnmarshalTo(qc)
		if err != nil {
			return err
		}
		// clear all rules
		q.entries = nil
	default:
		panic(msgShouldNotHappen)
	}

	return nil
}

func (q *gtpuPathMonitoringModule) handleAddEntry(arg *anypb.Any) error {
	log := logger.BessLog.With("module", q.Name(), "cmd", addCmd)

	wc := &bess_pb.GtpuPathMonitoringCommandAddDeleteArg{}
	if err := arg.UnmarshalTo(wc); err != nil {
		return err
	}

	var existing *bess_pb.GtpuPathMonitoringCommandAddDeleteArg
	for _, e := range q.entries {
		if e.GetGnbIp() == wc.GetGnbIp() {
			existing = e
			break
		}
	}

	if existing != nil {
		log.Debugf(msgUpdatedEntry, existing)
		existing.Reset()
		proto.Merge(existing, wc)
	} else {
		log.Debugf(msgAddedEntry, wc)
		q.entries = append(q.entries, wc)
	}

	return nil
}

func isValidCommand(cmd string) bool {
	switch cmd {
	case addCmd:
		fallthrough
	case clearCmd:
		fallthrough
	case deleteCmd:
		return true
	default:
		return false
	}
}
