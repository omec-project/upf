// SPDX-License-Identifier: Apache-2.0
// Copyright (C) 2020-Present Intel Corporation
// Copyright 2022 Open Networking Foundation

package pfcpiface

import (
	"errors"
	"fmt"
	"math"
	"net"
	"slices"

	"github.com/omec-project/upf-epc/logger"
	"github.com/wmnsk/go-pfcp/ie"
	"go.uber.org/zap"
)

// portRange encapsulates a L4 port range as seen in PDRs. A zero value portRange represents
// a wildcard match, but use of the dedicated new*PortRange() functions is encouraged.
type portRange struct {
	low  uint16
	high uint16
}

// newWildcardPortRange returns a portRange that matches on every possible port, i.e., implements
// no filtering.
func newWildcardPortRange() portRange {
	return portRange{
		low:  0,
		high: math.MaxUint16,
	}
}

// newExactMatchPortRange returns a portRange that matches on exactly the given port.
func newExactMatchPortRange(port uint16) portRange {
	return portRange{
		low:  port,
		high: port,
	}
}

// newRangeMatchPortRange returns a portRange that matches on the given range [low, high].
// low must be smaller than high. Creating exact and wildcard matches with this function is
// possible, but use of the dedicated functions is encouraged.
func newRangeMatchPortRange(low, high uint16) portRange {
	if low > high {
		return portRange{}
	}

	return portRange{
		low:  low,
		high: high,
	}
}

func (pr portRange) String() string {
	return fmt.Sprintf("{%v-%v}", pr.low, pr.high)
}

// Width returns the number of ports covered by this portRange.
func (pr portRange) Width() uint16 {
	// Need to handle the zero value.
	if pr.isWildcardMatch() {
		return math.MaxUint16
	} else {
		return pr.high - pr.low + 1
	}
}

// sameMatch reports whether both ranges reach the datapath as the same rule. "Any port"
// has two spellings -- the zero value, which a PDR carrying no SDF Filter keeps, and
// newWildcardPortRange(), which every filter path sets -- and asTrivialTernaryMatch
// compiles both to the same ternary rule.
func (pr portRange) sameMatch(other portRange) bool {
	return pr == other || pr.isWildcardMatch() && other.isWildcardMatch()
}

func (pr portRange) isWildcardMatch() bool {
	return pr.low == 0 && pr.high == math.MaxUint16 ||
		pr.low == 0 && pr.high == 0
}

func (pr portRange) isExactMatch() bool {
	return pr.low == pr.high && pr.high != 0
}

func (pr portRange) isRangeMatch() bool {
	return !pr.isExactMatch() && !pr.isWildcardMatch()
}

// Returns portRange as an exact match, without checking if it is one. isExactMatch() must be true
// before calling asExactMatchUnchecked.
func (pr portRange) asExactMatchUnchecked() portRangeTernaryRule {
	return portRangeTernaryRule{port: pr.low, mask: math.MaxUint16}
}

// Return portRange as a trivial, single value and mask, ternary match. Will fail if conversion is
// not possible.
func (pr portRange) asTrivialTernaryMatch() (portRangeTernaryRule, error) {
	if pr.isWildcardMatch() {
		return portRangeTernaryRule{0, 0}, nil
	} else if pr.isExactMatch() {
		return pr.asExactMatchUnchecked(), nil
	}

	return portRangeTernaryRule{}, ErrInvalidArgumentWithReason("asTrivialTernaryMatch", pr, "not trivially convertible")
}

type RangeConversionStrategy int

const (
	Exact RangeConversionStrategy = iota
	Ternary
)

// Returns portRange as a list of ternary matches that cover the same range.
func (pr portRange) asComplexTernaryMatches(strategy RangeConversionStrategy) ([]portRangeTernaryRule, error) {
	rules := make([]portRangeTernaryRule, 0)

	// Fast path for exact and wildcard matches which are trivial.
	if pr.isExactMatch() {
		rules = append(rules, pr.asExactMatchUnchecked())
		return rules, nil
	}

	if pr.isWildcardMatch() {
		rules = append(rules, portRangeTernaryRule{0, 0})
		return rules, nil
	}

	switch strategy {
	case Exact:
		if pr.Width() > 100 {
			return nil, ErrInvalidArgumentWithReason("asComplexTernaryMatches", pr,
				"port range too wide for exact match strategy")
		}

		for port := int(pr.low); port <= int(pr.high); port++ {
			rules = append(rules, portRangeTernaryRule{uint16(port), math.MaxUint16})
		}
	case Ternary:
		// Adapted from https://stackoverflow.com/a/66959276
		return pr.buildTernaryRules(), nil
	default:
		return nil, ErrInvalidArgument("asComplexTernaryMatches", strategy)
	}

	return rules, nil
}

func (pr portRange) buildTernaryRules() []portRangeTernaryRule {
	const limit = math.MaxUint16
	maxPort := func(port, mask uint16) uint16 {
		xid := limit - mask
		nid := port & mask
		return nid + xid
	}

	portMask := func(port, end uint16) uint16 {
		bit := uint16(1)
		mask := uint16(limit)
		testMask := uint16(limit)
		netPort := port & limit
		maximumPort := maxPort(netPort, limit)

		for netPort > 0 && maximumPort < end {
			netPort = port & testMask
			if netPort < port {
				break
			}
			maximumPort = maxPort(netPort, testMask)
			if maximumPort <= end {
				mask = testMask
			}
			testMask -= bit
			bit <<= 1
		}
		return mask
	}

	rules := make([]portRangeTernaryRule, 0)
	port := uint32(pr.low) // Promote to higher bit width for greater-equals check.
	for port <= uint32(pr.high) {
		mask := portMask(uint16(port), pr.high)
		rules = append(rules, portRangeTernaryRule{uint16(port), mask})
		port = uint32(maxPort(uint16(port), mask)) + 1
	}
	return rules
}

type portRangeTernaryRule struct {
	port, mask uint16
}

func (pf portRangeTernaryRule) String() string {
	return fmt.Sprintf("{0b%b & 0b%b}", pf.port, pf.mask)
}

type portRangeTernaryCartesianProduct struct {
	srcPort, srcMask uint16
	dstPort, dstMask uint16
}

// CreatePortRangeCartesianProduct converts two port ranges into a list of ternary
// rules covering the same range.
// errPDRNotProgrammable is a PDR the datapath cannot program as provisioned.
var errPDRNotProgrammable = errors.New("PDR cannot be programmed into the datapath")

// errPDRWithoutQER is an Update PDR that stops applying every QER to its PDR. The
// datapath has no path for such a PDR: the PDR's first QER ID keys the application QER
// table, and a packet that misses it is dropped (conf/up4.bess, appQERLookup).
var errPDRWithoutQER = errors.New("the datapath forwards a PDR only through an application QER")

// pdrNotProgrammable is a PDR whose match or QoS the datapath cannot express. The message is
// refused with "Rule creation/modification Failure" and the PDR as the Failed Rule ID
// (clauses 6.3.2.3, 6.3.3.3 and 8.2.1), as a URR this UPF does not act on is.
type pdrNotProgrammable struct {
	pdrID uint16
	err   error
}

func (e *pdrNotProgrammable) Error() string {
	return fmt.Sprintf("PDR %d: %v: %v", e.pdrID, errPDRNotProgrammable, e.err)
}

func (e *pdrNotProgrammable) Unwrap() error { return errPDRNotProgrammable }

func CreatePortRangeCartesianProduct(src, dst portRange) ([]portRangeTernaryCartesianProduct, error) {
	// A single range rule can result in multiple ternary ones. To cover the same range of packets,
	// we need to create the Cartesian product of src and dst rules. For now, we only allow one true
	// range match to keep the complexity in check.
	if src.isRangeMatch() && dst.isRangeMatch() {
		return nil, ErrInvalidArgumentWithReason("CreatePortRangeCartesianProduct",
			src, "src and dst ports cannot both be a range match")
	}

	rules := make([]portRangeTernaryCartesianProduct, 0)

	if src.isRangeMatch() {
		srcTernaryRules, err := src.asComplexTernaryMatches(Exact)
		if err != nil {
			return nil, err
		}

		dstTernary, err := dst.asTrivialTernaryMatch()
		if err != nil {
			return nil, err
		}
		rules = buildRulesFromRange(srcTernaryRules, dstTernary, true)
	} else if dst.isRangeMatch() {
		dstTernaryRules, err := dst.asComplexTernaryMatches(Exact)
		if err != nil {
			return nil, err
		}

		srcTernary, err := src.asTrivialTernaryMatch()
		if err != nil {
			return nil, err
		}

		rules = buildRulesFromRange(dstTernaryRules, srcTernary, false)
	} else {
		// Neither is range. Only one rule needed.
		srcTernary, err := src.asTrivialTernaryMatch()
		if err != nil {
			return nil, err
		}

		dstTernary, err := dst.asTrivialTernaryMatch()
		if err != nil {
			return nil, err
		}

		p := portRangeTernaryCartesianProduct{
			dstPort: dstTernary.port, dstMask: dstTernary.mask,
			srcPort: srcTernary.port, srcMask: srcTernary.mask,
		}
		rules = append(rules, p)
	}

	return rules, nil
}

func buildRulesFromRange(
	rangeRules []portRangeTernaryRule,
	fixedRule portRangeTernaryRule,
	isSrcRange bool,
) []portRangeTernaryCartesianProduct {
	rules := make([]portRangeTernaryCartesianProduct, 0, len(rangeRules))
	for _, r := range rangeRules {
		if isSrcRange {
			rules = append(rules, portRangeTernaryCartesianProduct{
				srcPort: r.port, srcMask: r.mask,
				dstPort: fixedRule.port, dstMask: fixedRule.mask,
			})
		} else {
			rules = append(rules, portRangeTernaryCartesianProduct{
				srcPort: fixedRule.port, srcMask: fixedRule.mask,
				dstPort: r.port, dstMask: r.mask,
			})
		}
	}

	return rules
}

type applicationFilter struct {
	srcIP        uint32
	dstIP        uint32
	srcPortRange portRange
	dstPortRange portRange
	proto        uint8

	srcIPMask uint32
	dstIPMask uint32
	protoMask uint8
}

// pdrIEs says which of the Precedence, PDI, Outer Header Removal and FAR ID IEs a PDR was
// parsed with. PFCPSession.UpdatePDR keeps the PDR's own value of each that an Update PDR
// left out; a rule parsed from a Create PDR has them all.
type pdrIEs struct {
	precedence         bool
	pdi                bool
	outerHeaderRemoval bool
	farID              bool
}

type pdr struct {
	UPAllocateFteid bool
	srcIface        uint8
	tunnelIP4Dst    uint32
	tunnelTEID      uint32
	ueAddress       uint32

	srcIfaceMask     uint8
	tunnelIP4DstMask uint32
	tunnelTEIDMask   uint32

	appFilter applicationFilter

	// networkInstance is the PDI's Network Instance as its raw octets, empty when
	// the PDI carried none. Unused by the datapath; see parsePDI.
	networkInstance string

	precedence  uint32
	pdrID       uint32
	fseID       uint64
	fseidIP     uint32
	ctrID       uint32
	farID       uint32
	needDecap   uint8
	allocIPFlag bool

	// qerIDList is the QERs applied to this PDR's traffic. hasQERIDs says whether the
	// message the PDR was parsed from carried any: an Update PDR carries the list only
	// when it changes (TS 29.244 clause 7.5.4.2).
	qerIDList []uint32
	hasQERIDs bool

	// given records which of the IEs an Update PDR may leave out the message the PDR was
	// parsed from carried (TS 29.244 clause 7.5.4.2).
	given pdrIEs

	// urrIDList is the URRs that measure this PDR's traffic. hasURRIDs says whether the
	// message the PDR was parsed from carried any: an Update PDR carries the list only
	// when it changes (TS 29.244 Table 7.5.4.2-1).
	urrIDList []uint32
	hasURRIDs bool

	// chooseID groups the PDRs of one message that are to share the F-TEID allocated for
	// them, when hasChooseID says the control plane sent one (TS 29.244 clause 5.5.3).
	chooseID    uint8
	hasChooseID bool

	// parseLog is where parsing this rule logs, nil for the general PFCP log. A rule parsed
	// for no PFCP request, an interception criterion, sets it to a log that writes nothing.
	parseLog *zap.SugaredLogger
}

// log is the log parsing p writes to.
func (p *pdr) log() *zap.SugaredLogger {
	if p.parseLog != nil {
		return p.parseLog
	}

	return logger.PfcpLog
}

func needAllocIP(ueIPaddr *ie.UEIPAddressFields) bool {
	if has2ndBit(ueIPaddr.Flags) && !has5thBit(ueIPaddr.Flags) {
		return false
	}

	return true
}

func (af applicationFilter) String() string {
	return fmt.Sprintf("ApplicationFilter(srcIP=%v/%x, dstIP=%v/%x, proto=%v/%x, srcPort=%v, dstPort=%v)",
		int2ip(af.srcIP), af.srcIPMask, int2ip(af.dstIP), af.dstIPMask, af.proto,
		af.protoMask, af.srcPortRange, af.dstPortRange)
}

// occupiesSameEntryAs reports whether both rules would land on the same datapath entry.
//
// The fields compared here are the ones delPDR builds its delete key from (bess.go): the
// source interface, the tunnel it arrives on, and the application filter, each with its
// mask. Precedence is written as the entry's priority and the PDR ID as one of its
// values, and neither is part of the key -- so a rule can change either and still occupy
// the entry it already had. If the delete key ever gains a field, it has to gain one
// here too.
//
// The ports are compared through sameMatch rather than by value, because delPDR keys on
// what CreatePortRangeCartesianProduct makes of a range, not on the range itself.
func (p pdr) occupiesSameEntryAs(other pdr) bool {
	return p.srcIface == other.srcIface &&
		p.srcIfaceMask == other.srcIfaceMask &&
		p.tunnelIP4Dst == other.tunnelIP4Dst &&
		p.tunnelIP4DstMask == other.tunnelIP4DstMask &&
		p.tunnelTEID == other.tunnelTEID &&
		p.tunnelTEIDMask == other.tunnelTEIDMask &&
		p.appFilter.srcIP == other.appFilter.srcIP &&
		p.appFilter.srcIPMask == other.appFilter.srcIPMask &&
		p.appFilter.dstIP == other.appFilter.dstIP &&
		p.appFilter.dstIPMask == other.appFilter.dstIPMask &&
		p.appFilter.proto == other.appFilter.proto &&
		p.appFilter.protoMask == other.appFilter.protoMask &&
		p.appFilter.srcPortRange.sameMatch(other.appFilter.srcPortRange) &&
		p.appFilter.dstPortRange.sameMatch(other.appFilter.dstPortRange)
}

func (p pdr) String() string {
	return fmt.Sprintf("PDR(id=%v, F-SEID=%v, srcIface=%v, tunnelIPv4Dst=%v/%x, "+
		"tunnelTEID=%v/%x, ueAddress=%v, applicationFilter=%v, precedence=%v, F-SEID IP=%v, "+
		"counterID=%v, farID=%v, qerIDs=%v, urrIDs=%v, needDecap=%v, allocIPFlag=%v, networkInstance=%x)",
		p.pdrID, p.fseID, p.srcIface, int2ip(p.tunnelIP4Dst), p.tunnelIP4DstMask,
		p.tunnelTEID, p.tunnelTEIDMask, int2ip(p.ueAddress), p.appFilter, p.precedence,
		p.fseidIP, p.ctrID, p.farID, p.qerIDList, p.urrIDList, p.needDecap, p.allocIPFlag, p.networkInstance)
}

func (p pdr) IsAppFilterEmpty() bool {
	return p.appFilter.proto == 0 &&
		((p.IsUplink() && p.appFilter.dstIP == 0 && p.appFilter.dstPortRange.isWildcardMatch()) ||
			(p.IsDownlink() && p.appFilter.srcIP == 0 && p.appFilter.srcPortRange.isWildcardMatch()))
}

func (p pdr) IsUplink() bool {
	return p.srcIface == access
}

func (p pdr) IsDownlink() bool {
	return p.srcIface == core
}

// networkInstanceOf returns the Network Instance (the DNN) of a PDI, or "" when it has
// none or it cannot be decoded.
func networkInstanceOf(pdiIEs []*ie.IE, log *zap.SugaredLogger) string {
	for _, pdiIE := range pdiIEs {
		if pdiIE.Type != ie.NetworkInstance {
			continue
		}

		ni, err := pdiIE.NetworkInstanceHeuristic()
		if err != nil {
			log.Warnf("cannot decode the Network Instance of the PDI: %v", err)
			return ""
		}

		return ni
	}

	return ""
}

// parseUEAddressIE reads the UE IP Address IE of a PDI. When it asks the UP function to
// choose the address, the address comes from the pool of the PDI's Network Instance
// (TS 29.244 clause 5.21.3.1).
func (p *pdr) parseUEAddressIE(ueAddrIE *ie.IE, ippools *IPPools, networkInstance string) error {
	var ueIP4 net.IP

	ueIPaddr, err := ueAddrIE.UEIPAddress()
	if err != nil {
		return err
	}

	if needAllocIP(ueIPaddr) {
		/* alloc IPV6 if CHV6 is enabled : TBD */
		p.log().Infof("UPF should alloc UE IP for SEID %v. CHV4 flag set", p.fseID)

		ueIP4, err = ippools.Allocate(networkInstance, p.fseID)
		if err != nil {
			p.log().Errorf("failed to allocate UE IP for SEID %v, network instance %q: %v",
				p.fseID, networkInstance, err)

			return err
		}

		p.log().Debugf("found or allocated UE IP %v for SEID %v, network instance %q",
			ueIP4, p.fseID, networkInstance)

		p.allocIPFlag = true
	} else {
		ueIP4 = ueIPaddr.IPv4Address
	}

	// Needed if SDF filter is bad or absent
	if len(ueIP4) != 4 {
		return ErrOperationFailedWithParam("parse UE Address IE",
			"IP address length", len(ueIP4))
	}

	p.ueAddress = ip2int(ueIP4)

	return nil
}

func (p *pdr) parseSourceInterfaceIE(srcIfaceIE *ie.IE) error {
	srcIface, err := srcIfaceIE.SourceInterface()
	if err != nil {
		return err
	}

	switch srcIface {
	case ie.SrcInterfaceCPFunction:
		return ErrUnsupported("Source Interface CP Function", srcIface)
	case ie.SrcInterfaceAccess:
		p.srcIface = access
		p.srcIfaceMask = 0xFF
	case ie.SrcInterfaceCore:
		p.srcIface = core
		p.srcIfaceMask = 0xFF
	}

	return nil
}

func (p *pdr) parseFTEID(teidIE *ie.IE) error {
	fteid, err := teidIE.FTEID()
	if err != nil {
		return err
	}

	teid := fteid.TEID
	if fteid.HasCh() {
		p.UPAllocateFteid = true
		if fteid.HasChID() {
			p.chooseID = fteid.ChooseID
			p.hasChooseID = true
		}
	} else if teid != 0 {
		p.tunnelTEID = teid
		p.tunnelTEIDMask = 0xFFFFFFFF
		p.tunnelIP4Dst = ip2int(fteid.IPv4Address)
		p.tunnelIP4DstMask = 0xFFFFFFFF
	}

	return nil
}

func (p *pdr) parseApplicationID(ie *ie.IE, appPFDs map[string]appPFD) error {
	appID, err := ie.ApplicationID()
	if err != nil {
		return err
	}

	apfd, ok := appPFDs[appID]
	if !ok {
		return ErrNotFoundWithParam("Application PFD for ApplicationID", "application ID", appID)
	}

	if appID != apfd.appID {
		return ErrInvalidArgumentWithReason("application ID", appID,
			fmt.Sprintf("the PFD stored under it carries application ID %q", apfd.appID))
	}

	for _, flowDesc := range apfd.flowDescs {
		logger := p.log().With("Application ID", apfd.appID, "Flow Description", flowDesc)
		logger.Debug("Parsing flow description of Application ID IE")

		ipf, err := parseFlowDesc(flowDesc, int2ip(p.ueAddress).String(), p.log())
		if err != nil {
			return errBadFilterDesc
		}

		if (p.srcIface == access && ipf.direction == filterDirectionOut) ||
			(p.srcIface == core && ipf.direction == filterDirectionIn) {
			logger.Debug("Found a matching flow description")

			if ipf.proto != reservedProto {
				p.appFilter.proto = ipf.proto
				p.appFilter.protoMask = math.MaxUint8
			}
			// TODO: Verify assumption that flow description in case of PFD is to be taken as-is
			p.appFilter.dstIP = ip2int(ipf.dst.IPNet.IP)
			p.appFilter.dstIPMask = ipMask2int(ipf.dst.IPNet.Mask)
			p.appFilter.srcIP = ip2int(ipf.src.IPNet.IP)
			p.appFilter.srcIPMask = ipMask2int(ipf.src.IPNet.Mask)
			p.appFilter.dstPortRange = ipf.dst.ports
			p.appFilter.srcPortRange = ipf.src.ports

			return nil
		}
	}

	return nil
}

// safeSDFFilter wraps i.SDFFilter() to convert the go-pfcp ≤ v0.0.24
// slice-bounds panic into an ordinary error. SDFFilterFields.UnmarshalBinary
// fails to validate FDLength against the remaining payload bytes.
func safeSDFFilter(i *ie.IE) (fields *ie.SDFFilterFields, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("SDF Filter IE malformed (panic while parsing): %v", r)
		}
	}()
	return i.SDFFilter()
}

func (p *pdr) parseSDFFilter(ie *ie.IE) error {
	sdfFields, err := safeSDFFilter(ie)
	if err != nil {
		return err
	}

	flowDesc := sdfFields.FlowDescription
	if flowDesc == "" {
		return ErrOperationFailedWithReason("parse SDF Filter", "empty filter description")
	}

	p.log().With("Flow Description", flowDesc).Debugln("parsing Flow Description from SDF Filter")

	ipf, err := parseFlowDesc(flowDesc, int2ip(p.ueAddress).String(), p.log())
	if err != nil {
		return errBadFilterDesc
	}

	if ipf.proto != reservedProto {
		p.appFilter.proto = ipf.proto
		p.appFilter.protoMask = math.MaxUint8
	}

	switch p.srcIface {
	case core:
		p.appFilter.dstIP = ip2int(ipf.dst.IPNet.IP)
		p.appFilter.dstIPMask = ipMask2int(ipf.dst.IPNet.Mask)
		p.appFilter.srcIP = ip2int(ipf.src.IPNet.IP)
		p.appFilter.srcIPMask = ipMask2int(ipf.src.IPNet.Mask)
		p.appFilter.dstPortRange = ipf.dst.ports
		p.appFilter.srcPortRange = ipf.src.ports

		// TODO: temporary workaround for SDF Filter,
		//  remove once we meet spec compliance
		if !p.appFilter.dstPortRange.isWildcardMatch() {
			p.appFilter.srcPortRange = p.appFilter.dstPortRange
			p.appFilter.dstPortRange = newWildcardPortRange()
		}
	case access:
		p.appFilter.srcIP = ip2int(ipf.dst.IPNet.IP)
		p.appFilter.srcIPMask = ipMask2int(ipf.dst.IPNet.Mask)
		p.appFilter.dstIP = ip2int(ipf.src.IPNet.IP)
		p.appFilter.dstIPMask = ipMask2int(ipf.src.IPNet.Mask)
		// Ports are flipped for access PDRs
		p.appFilter.dstPortRange = ipf.src.ports
		p.appFilter.srcPortRange = ipf.dst.ports

		// TODO: temporary workaround for SDF Filter,
		//  remove once we meet spec compliance
		if !p.appFilter.srcPortRange.isWildcardMatch() {
			p.appFilter.dstPortRange = p.appFilter.srcPortRange
			p.appFilter.srcPortRange = newWildcardPortRange()
		}
	}

	return nil
}

func (p *pdr) parsePDI(pdiIEs []*ie.IE, appPFDs map[string]appPFD, ippool *IPPools) error {
	if err := p.processBasicPDI(pdiIEs, ippool); err != nil {
		return err
	}
	// initialize application filter with UE address;
	// it can be overwritten by parseSDFFilter() later.
	if p.IsDownlink() && p.ueAddress != 0 {
		p.appFilter.dstIP = p.ueAddress
		p.appFilter.dstIPMask = math.MaxUint32 // /32
	} else if p.IsUplink() && p.ueAddress != 0 {
		p.appFilter.srcIP = p.ueAddress
		p.appFilter.srcIPMask = math.MaxUint32 // /32
	}

	// make another iteration because Application ID and SDF Filter depend on UE IP Address IE
	for _, ie2 := range pdiIEs {
		switch ie2.Type {
		case ie.ApplicationID:
			if err := p.parseApplicationID(ie2, appPFDs); err != nil {
				p.log().Errorf("failed to parse Application ID IE: %v", err)
				return err
			}
		case ie.SDFFilter:
			if err := p.parseSDFFilter(ie2); err != nil {
				p.log().Errorf("failed to parse SDF Filter IE: %v", err)
				return err
			}
		}
	}

	return nil
}

func (p *pdr) processBasicPDI(pdiIEs []*ie.IE, ippools *IPPools) error {
	// The pool is chosen by the Network Instance IE, wherever it sits in the PDI.
	networkInstance := networkInstanceOf(pdiIEs, p.log())

	for _, pdiIE := range pdiIEs {
		switch pdiIE.Type {
		case ie.UEIPAddress:
			if err := p.parseUEAddressIE(pdiIE, ippools, networkInstance); err != nil {
				p.log().Errorf("failed to parse UE Address IE: %v", err)
				return err
			}
		case ie.SourceInterface:
			if err := p.parseSourceInterfaceIE(pdiIE); err != nil {
				p.log().Errorf("failed to parse Source Interface IE: %v", err)
				return err
			}
		case ie.FTEID:
			if err := p.parseFTEID(pdiIE); err != nil {
				p.log().Errorf("failed to parse F-TEID IE: %v", err)
				return err
			}
		case ie.NetworkInstance:
			// Retained, not acted on: the datapath does not match on it, but it is a
			// Lawful Interception detection criterion (3GPP TS 33.128 table 6.2.3-7),
			// where it is an xs:hexBinary of these octets. Held as the payload bytes
			// so the comparison is against what was on the wire rather than a decoded
			// name — the encoding is length-prefixed FQDN labels as often as not.
			p.networkInstance = string(pdiIE.Payload)
		}
	}
	return nil
}

func (p *pdr) parsePDR(ie1 *ie.IE, seid uint64, appPFDs map[string]appPFD, ippool *IPPools) error {
	/* reset outerHeaderRemoval to begin with */
	outerHeaderRemoval := uint8(0)
	p.qerIDList = make([]uint32, 0)
	p.fseID = seid

	pdrID, precedence, farID, outerHeaderRemoval, err := p.parseCorePDRFields(ie1, appPFDs, ippool)
	if err != nil {
		return err
	}

	/* Multiple instances of QERID can be present in CreatePDR/UpdatePDR
	   go-pfcp currently support API to return list of QERIDs. So, we
	   are parsing the IE list in Application code.*/
	var ies []*ie.IE

	var errin error

	switch ie1.Type {
	case ie.CreatePDR:
		ies, errin = ie1.CreatePDR()
		if errin != nil {
			return errin
		}
	case ie.UpdatePDR:
		ies, errin = ie1.UpdatePDR()
		if errin != nil {
			return errin
		}
	}

	for _, x := range ies {
		if x.Type == ie.QERID {
			// A QER ID with a length of 0 in an Update PDR asks to stop applying QERs to
			// the PDR (TS 29.244 clause 5.6.3): the PDR's list is given, and empty, which
			// is refused below. An Update PDR that names no QER ID keeps the QERs the PDR
			// has.
			if len(x.Payload) == 0 && ie1.Type == ie.UpdatePDR {
				p.hasQERIDs = true
				continue
			}

			// Any other QER ID that does not decode refuses the request (clause 7.6.8):
			// skipped, it would leave the PDR without a QER the control plane applied.
			qerID, errRead := x.QERID()
			if errRead != nil {
				p.log().Errorf("PDR %d QER ID could not be read: %v", pdrID, errRead)
				return errIncorrectIE(ie.QERID, errRead)
			}

			p.qerIDList = append(p.qerIDList, qerID)
			p.hasQERIDs = true
		}

		if x.Type == ie.URRID {
			// A URR ID with a length of 0 in an Update PDR asks to stop applying URRs to
			// the PDR (clause 5.6.3): the PDR's list is given, and empty. An Update PDR that
			// names no URR ID keeps the URRs the PDR has, so only this IE clears them.
			if len(x.Payload) == 0 && ie1.Type == ie.UpdatePDR {
				p.hasURRIDs = true
				continue
			}

			urrID, errRead := x.URRID()
			if errRead != nil {
				return fmt.Errorf("PDR URR ID: %w", errRead)
			}

			// The URR IDs are the list of URRs associated with the PDR (Tables 7.5.2.2-1
			// and 7.5.4.2-1); a URR listed twice is associated once, or the PDR's usage
			// would be credited to it twice.
			if slices.Contains(p.urrIDList, urrID) {
				p.log().Errorf("PDR %d lists URR %d more than once; it is associated once", pdrID, urrID)
				continue
			}

			p.urrIDList = append(p.urrIDList, urrID)
			p.hasURRIDs = true
		}
	}
	/*qerID, err := ie1.QERID()
	if err != nil {
		p.log().Errorln("could not read QER ID!")
	}*/

	// Refused rather than acknowledged with its traffic dropped, as any rule the datapath
	// cannot program is. A Create PDR naming no QER meets the same miss but is still
	// accepted, as it was before: refusing it would change what a control plane that
	// sends PDRs without QERs is answered today.
	if ie1.Type == ie.UpdatePDR && p.hasQERIDs && len(p.qerIDList) == 0 {
		p.log().Errorf("PDR %d: an Update PDR stopping every QER is refused: %v", pdrID, errPDRWithoutQER)
		return &pdrNotProgrammable{pdrID: pdrID, err: errPDRWithoutQER}
	}

	p.precedence = precedence
	p.pdrID = uint32(pdrID)
	p.farID = farID
	/*p.qerID = qerID*/
	p.needDecap = outerHeaderRemoval

	return nil
}

// parseCorePDRFields reads a PDR's ID, Precedence, PDI, Outer Header Removal and FAR ID,
// and records in p.given which of the last four the rule carried.
//
// A Create PDR has to carry Precedence and PDI (TS 29.244 clause 7.5.2.2), and a FAR ID,
// which this UPF does without predefined rules or MARs. An Update PDR carries each of
// the four only when it changes (clause 7.5.4.2), so one it leaves out is not an error:
// PFCPSession.UpdatePDR keeps the PDR's own value of it. A Create PDR without Outer
// Header Removal removes no header, which is a value of its own, so a Create PDR gives
// all four.
func (p *pdr) parseCorePDRFields(
	ie1 *ie.IE,
	appPFDs map[string]appPFD,
	ippool *IPPools,
) (uint16, uint32, uint32, uint8, error) {
	var outerHeaderRemoval uint8
	pdrID, err := ie1.PDRID()
	if err != nil {
		p.log().Errorln("could not read PDR ID!")
		return 0, 0, 0, 0, err
	}

	update := ie1.Type == ie.UpdatePDR
	// leftOut reports whether err says an Update PDR does not carry the IE read.
	leftOut := func(err error) bool { return update && errors.Is(err, ie.ErrIENotFound) }

	precedence, err := ie1.Precedence()
	switch {
	case err == nil:
		p.given.precedence = true
	case leftOut(err):
	default:
		p.log().Errorln("could not read Precedence!")
		return 0, 0, 0, 0, err
	}

	pdi, err := ie1.PDI()
	switch {
	case err == nil:
		p.given.pdi = true
	case leftOut(err):
	default:
		p.log().Errorln("could not read PDI!")
		return 0, 0, 0, 0, err
	}

	// An Outer Header Removal that does not decode refuses the request (clause 7.6.8):
	// ignored, it would leave the PDR removing a header the control plane did not ask
	// it to, or not removing one it did.
	res, err := ie1.OuterHeaderRemovalDescription()
	switch {
	case err == nil:
		p.given.outerHeaderRemoval = true

		if res == 0 { // 0 == GTP-U/UDP/IPv4
			outerHeaderRemoval = 1
		}
	case leftOut(err):
	case errors.Is(err, ie.ErrIENotFound):
		p.given.outerHeaderRemoval = true
	default:
		p.log().Errorf("PDR %d Outer Header Removal could not be read: %v", pdrID, err)
		return 0, 0, 0, 0, errIncorrectIE(ie.OuterHeaderRemoval, err)
	}

	if p.given.pdi {
		err = p.parsePDI(pdi, appPFDs, ippool)
		if err != nil && !errors.Is(err, errBadFilterDesc) {
			return 0, 0, 0, 0, err
		}

		// The datapath matches ports as ternary rules, and expands a port range into
		// several of them only on one side. Refused here, a PDR it cannot expand never
		// reaches the datapath: refused there, its add fails and so does every delete that
		// names it -- which keeps the message's rollback from being confirmed, and with it
		// the UE address.
		if _, err = CreatePortRangeCartesianProduct(p.appFilter.srcPortRange, p.appFilter.dstPortRange); err != nil {
			return 0, 0, 0, 0, &pdrNotProgrammable{pdrID: pdrID, err: err}
		}
	}

	farID, err := ie1.FARID()
	switch {
	case err == nil:
		p.given.farID = true
	case leftOut(err):
	default:
		p.log().Errorln("could not read FAR ID!")
		return 0, 0, 0, 0, err
	}

	return pdrID, precedence, farID, outerHeaderRemoval, nil
}
