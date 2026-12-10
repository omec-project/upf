// Copyright (C) 2026 Intel Corporation
// SPDX-License-Identifier: Apache-2.0

package pfcpiface

import (
	"errors"
	"net"
	"strings"
	"testing"

	"github.com/wmnsk/go-pfcp/ie"
	"github.com/wmnsk/go-pfcp/message"
)

const (
	dnnInternet  = "internet"
	dnnIMS       = "ims"
	poolInternet = "10.250.0.0/16"
	poolIMS      = "10.251.0.0/16"

	// tinyPoolInternet is a /30 inside poolInternet, as tinyPoolCIDR is inside poolIMS.
	tinyPoolInternet = "10.250.0.0/30"
)

// singlePool wraps one pool as the pool of PDIs without a Network Instance; nil stays
// nil, which is a deployment without UPF-side allocation.
func singlePool(pool *IPPool) *IPPools {
	if pool == nil {
		return nil
	}

	return &IPPools{byDNN: map[string]*IPPool{"": pool}, all: []*IPPool{pool}}
}

func TestNewIPPools_Validation(t *testing.T) {
	tests := []struct {
		name    string
		pools   []UEIPPoolInfo
		wantErr bool
	}{
		{"no pools", nil, true},
		{"one pool", []UEIPPoolInfo{{dnnInternet, poolInternet}}, false},
		{"two pools", []UEIPPoolInfo{{dnnInternet, poolInternet}, {dnnIMS, poolIMS}}, false},
		{"bad cidr", []UEIPPoolInfo{{dnnIMS, "nope"}}, true},
		{"empty dnn", []UEIPPoolInfo{{"", poolIMS}}, true},
		{"duplicate dnn", []UEIPPoolInfo{{dnnIMS, poolIMS}, {"IMS", "10.252.0.0/16"}}, true},
		{"overlap", []UEIPPoolInfo{{"a", poolInternet}, {"b", "10.250.0.0/24"}}, true},
		{"ipv6", []UEIPPoolInfo{{dnnIMS, "2001:db8::/120"}}, true},
		{"ipv4-mapped ipv6", []UEIPPoolInfo{{dnnIMS, "::ffff:10.251.0.0/120"}}, true},
		{"slash 30", []UEIPPoolInfo{{dnnIMS, tinyPoolCIDR}}, false},
		{"slash 31", []UEIPPoolInfo{{dnnIMS, "10.251.0.0/31"}}, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := NewIPPools(tt.pools); (err != nil) != tt.wantErr {
				t.Fatalf("NewIPPools() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

func TestIPPools_ForSelectsByNetworkInstance(t *testing.T) {
	pools, err := NewIPPools([]UEIPPoolInfo{{dnnInternet, poolInternet}, {dnnIMS, poolIMS}})
	if err != nil {
		t.Fatal(err)
	}

	ims := pools.For(dnnIMS)
	if ims == nil || ims == pools.For(dnnInternet) || pools.For("IMS.") != ims {
		t.Error("the ims network instance did not select its own pool, case- and dot-insensitively")
	}

	if pools.For("") != nil || pools.For("other") != nil {
		t.Error("a network instance without a pool must get none")
	}

	var none *IPPools
	if none.For(dnnIMS) != nil || none.Release(1) {
		t.Error("a nil IPPools must have no pool and release nothing")
	}
}

func TestIPPools_ReleaseFindsThePoolOfTheSession(t *testing.T) {
	pools, err := NewIPPools([]UEIPPoolInfo{{dnnInternet, tinyPoolInternet}, {dnnIMS, tinyPoolCIDR}})
	if err != nil {
		t.Fatal(err)
	}

	ip, err := pools.For(dnnIMS).LookupOrAllocIP(7)
	if err != nil || !ip.Equal([]byte{10, 251, 0, 1}) {
		t.Fatalf("ims allocation = %v, %v; expected 10.251.0.1", ip, err)
	}

	if !pools.Release(7) {
		t.Fatal("Release found no address for a session that holds one")
	}

	if pools.Release(7) {
		t.Fatal("Release reported an address twice")
	}
}

func TestParsePDI_AllocatesFromThePoolOfTheNetworkInstance(t *testing.T) {
	pools, err := NewIPPools([]UEIPPoolInfo{{dnnInternet, "10.250.0.0/24"}, {dnnIMS, "10.251.0.0/24"}})
	if err != nil {
		t.Fatal(err)
	}

	pdi := func(ni string) []*ie.IE {
		ies := []*ie.IE{ie.NewUEIPAddress(0x10, "", "", 0, 0), ie.NewSourceInterface(ie.SrcInterfaceCore)}
		if ni != "" {
			ies = append(ies, ie.NewNetworkInstance(ni))
		}

		return ies
	}

	for ni, want := range map[string]uint32{
		dnnIMS:      ip2int([]byte{10, 251, 0, 1}),
		dnnInternet: ip2int([]byte{10, 250, 0, 1}),
	} {
		p := pdr{fseID: uint64(len(ni)) + 1}
		if err := p.parsePDI(pdi(ni), nil, pools); err != nil {
			t.Fatalf("network instance %q: %v", ni, err)
		}

		if p.ueAddress != want {
			t.Errorf("network instance %q got %s, want %s", ni, int2ip(p.ueAddress), int2ip(want))
		}
	}

	for _, ni := range []string{"", "other"} {
		p := pdr{fseID: 99}
		if err := p.parsePDI(pdi(ni), nil, pools); err == nil {
			t.Errorf("expected an error for network instance %q, which has no pool, got none", ni)
		}
	}
}

func TestIPPools_ReleaseFreesEveryPoolHoldingTheSession(t *testing.T) {
	pools, err := NewIPPools([]UEIPPoolInfo{{dnnInternet, tinyPoolInternet}, {dnnIMS, tinyPoolCIDR}})
	if err != nil {
		t.Fatal(err)
	}

	for _, dnn := range []string{dnnInternet, dnnIMS} {
		if _, err := pools.For(dnn).LookupOrAllocIP(9); err != nil {
			t.Fatal(err)
		}
	}

	if !pools.Release(9) {
		t.Fatal("Release found no address")
	}

	for _, dnn := range []string{dnnInternet, dnnIMS} {
		if pools.For(dnn).Release(9) {
			t.Errorf("the %s pool still held an address after Release", dnn)
		}
	}
}

func TestIPPools_ForNetworkInstanceForms(t *testing.T) {
	two, err := NewIPPools([]UEIPPoolInfo{{dnnInternet, poolInternet}, {dnnIMS, poolIMS}})
	if err != nil {
		t.Fatal(err)
	}

	if two.For(dnnIMS+".mnc001.mcc001.gprs") != two.For(dnnIMS) || two.For(dnnIMS) == nil {
		t.Error("a full APN must select the pool of its Network Identifier")
	}

	if two.For(dnnIMS+".nid0123456789A.mnc001.mcc001.gprs") != two.For(dnnIMS) {
		t.Error("a full SNPN DNN must select the pool of its Network Identifier")
	}

	one, err := NewIPPools([]UEIPPoolInfo{{dnnInternet, poolInternet}})
	if err != nil {
		t.Fatal(err)
	}

	if one.For("") != one.For(dnnInternet) || one.For("") == nil {
		t.Error("a missing Network Instance must select the only pool")
	}

	if one.For("other") != nil {
		t.Error("an unknown Network Instance must get no pool")
	}
}

func TestIPPools_LegacyPoolServesEveryNetworkInstance(t *testing.T) {
	// A Conf built in code, as NewUPF receives it, still carrying the legacy key.
	conf := Conf{CPIface: CPIfaceInfo{EnableUeIPAlloc: true, UEIPPool: poolInternet}}
	if err := migrateLegacyUEIPPool(&conf); err != nil {
		t.Fatal(err)
	}

	legacy, err := newIPPoolsFromConf(conf.CPIface)
	if err != nil {
		t.Fatal(err)
	}

	only := legacy.For(dnnInternet)
	if only == nil || legacy.For("") != only || legacy.For("default") != only || legacy.For(dnnIMS) != only {
		t.Error("the pool of a legacy ue_ip_pool must serve every Network Instance")
	}

	// Migrating twice, as LoadConfigFile and then NewUPF do, changes nothing more.
	before := conf.CPIface
	err = migrateLegacyUEIPPool(&conf)
	if err != nil || len(conf.CPIface.UEIPPools) != 1 ||
		conf.CPIface.UEIPPools[0] != before.UEIPPools[0] || !conf.CPIface.ueIPPoolLegacy {
		t.Fatalf("a second migration changed the configuration: %+v, %v", conf.CPIface, err)
	}

	strict, err := newIPPoolsFromConf(CPIfaceInfo{UEIPPools: []UEIPPoolInfo{{dnnInternet, poolInternet}}})
	if err != nil {
		t.Fatal(err)
	}

	if strict.For("default") != nil {
		t.Error("a single ue_ip_pools entry must not serve another Network Instance")
	}
}

func TestIPPools_AllocateKeepsASessionToOnePool(t *testing.T) {
	pools, err := NewIPPools([]UEIPPoolInfo{{dnnInternet, tinyPoolInternet}, {dnnIMS, tinyPoolCIDR}})
	if err != nil {
		t.Fatal(err)
	}

	first, err := pools.Allocate(dnnIMS, 5)
	if err != nil {
		t.Fatal(err)
	}

	again, err := pools.Allocate("IMS", 5)
	if err != nil || !again.Equal(first) {
		t.Fatalf("a second CHOOSE PDR of the same Network Instance got %v, %v; want %v", again, err, first)
	}

	if _, err := pools.Allocate(dnnInternet, 5); !errors.Is(err, errPoolMismatch) {
		t.Fatalf("a CHOOSE PDR of another Network Instance got %v, want errPoolMismatch", err)
	}

	if pools.For(dnnInternet).Holds(5) {
		t.Fatal("the refused allocation took an address")
	}

	if _, err := pools.Allocate("other", 6); !errors.Is(err, errNoPoolForNetworkInstance) {
		t.Fatalf("an unknown Network Instance got %v, want errNoPoolForNetworkInstance", err)
	}

	var none *IPPools
	if _, err := none.Allocate(dnnIMS, 6); err == nil {
		t.Fatal("allocation without pools must fail")
	}
}

func TestIPPools_ExhaustedPoolIsAnsweredWithCause79(t *testing.T) {
	// A /30 has two usable addresses.
	pools, err := NewIPPools([]UEIPPoolInfo{{dnnIMS, "10.251.0.0/30"}})
	if err != nil {
		t.Fatal(err)
	}

	for seid := uint64(1); seid <= 2; seid++ {
		if _, err = pools.Allocate(dnnIMS, seid); err != nil {
			t.Fatal(err)
		}
	}

	_, err = pools.Allocate(dnnIMS, 3)
	if !errors.Is(err, errPoolExhausted) {
		t.Fatalf("the third allocation got %v, want errPoolExhausted", err)
	}

	if got := refusalCause(err); got != causeAllDynamicAddressesAreOccupied {
		t.Fatalf("an exhausted pool was answered with cause %d, want %d", got, causeAllDynamicAddressesAreOccupied)
	}

	if got := refusalCause(errNoPoolForNetworkInstance); got != ie.CauseRequestRejected {
		t.Fatalf("an unknown Network Instance was answered with cause %d, want %d", got, ie.CauseRequestRejected)
	}
}

func TestIPPools_StringIsSorted(t *testing.T) {
	pools, err := NewIPPools([]UEIPPoolInfo{{dnnInternet, poolInternet}, {dnnIMS, poolIMS}})
	if err != nil {
		t.Fatal(err)
	}

	got := pools.String()
	if ims, internet := strings.Index(got, "[ims]"), strings.Index(got, "[internet]"); ims < 0 || internet < ims {
		t.Fatalf("pools are not listed by DNN in order: %q", got)
	}
}

// choosingPDR is a downlink PDR asking the UPF to choose the UE address from the pool of
// the Network Instance it names.
func choosingPDR(pdrID uint16, networkInstance string) *ie.IE {
	return ie.NewCreatePDR(
		ie.NewPDRID(pdrID),
		ie.NewPrecedence(establishedPrecedence),
		ie.NewPDI(
			ie.NewSourceInterface(ie.SrcInterfaceCore),
			ie.NewNetworkInstance(networkInstance),
			chooseUEAddress(),
		),
		ie.NewFARID(downlinkFARID),
	)
}

// perDNNConn is an association whose UPF allocates from a /30 per DNN, with a session
// whose address the control plane assigned, so that it holds none from the pools. Its
// datapath records the writes and can be told to refuse or not finish them.
func perDNNConn(t *testing.T) (*PFCPConn, *IPPools, *recordingDP, uint64) {
	t.Helper()

	pools, err := NewIPPools([]UEIPPoolInfo{{dnnInternet, tinyPoolInternet}, {dnnIMS, tinyPoolCIDR}})
	if err != nil {
		t.Fatal(err)
	}

	dp := &recordingDP{}
	pConn := establishingConn(t, nil)
	pConn.upf.ippool = pools
	pConn.upf.Datapath = dp

	localSEID := establishStaticSession(t, pConn, corePDR(downlinkPDRID, firstUEAddress), downlinkFAR())
	dp.calls = nil

	return pConn, pools, dp, localSEID
}

// A modification refused while it is being parsed must give back the address it
// reserved: the control plane was never told of it, and with a pool per DNN it would
// refuse a retry naming the other Network Instance with errPoolMismatch.
func TestARefusedModificationReleasesTheAddressItReserved(t *testing.T) {
	pConn, pools, _, localSEID := perDNNConn(t)

	refuseModification(t, pConn, localSEID, errPoolMismatch,
		choosingPDR(secondPDRID, dnnInternet), choosingPDR(secondPDRID+1, dnnIMS))

	if pools.Holds(localSEID) {
		t.Fatal("the refused modification left the session holding the address it reserved")
	}

	modifySession(t, pConn, localSEID, choosingPDR(secondPDRID+1, dnnIMS))

	if !pools.For(dnnIMS).Holds(localSEID) {
		t.Fatal("the corrected retry did not allocate from the pool of its Network Instance")
	}
}

// An address the session held before a refused modification is the one the control
// plane knows, so the refusal must leave it with the session.
func TestARefusedModificationKeepsTheAddressTheSessionHeld(t *testing.T) {
	pConn, pools, _, localSEID := perDNNConn(t)

	modifySession(t, pConn, localSEID, choosingPDR(secondPDRID, dnnInternet))

	held, err := pools.For(dnnInternet).LookupOrAllocIP(localSEID)
	if err != nil {
		t.Fatal(err)
	}

	refuseModification(t, pConn, localSEID, errPoolMismatch, choosingPDR(secondPDRID+1, dnnIMS))

	if again, err := pools.Allocate(dnnInternet, localSEID); err != nil || !again.Equal(held) {
		t.Fatalf("the refused modification took the session's address: got %v, %v; want %v", again, err, held)
	}
}

// A modification refused after its write, and rolled back with the datapath confirming
// both writes, leaves no rule that matches the address it reserved, so it gives it back
// as a refusal during parsing does.
func TestARolledBackModificationReleasesTheAddressItReserved(t *testing.T) {
	pConn, pools, dp, localSEID := perDNNConn(t)

	dp.refuseNextDelete = true

	refuseModification(t, pConn, localSEID, ErrWriteToDatapath,
		choosingPDR(secondPDRID, dnnInternet), removeTheDownlinkPDR())

	if len(dp.calls) != 4 {
		t.Fatalf("the modification made %d datapath calls, expected its write, the refused "+
			"deletion batch and the two of the rollback", len(dp.calls))
	}

	if pools.Holds(localSEID) {
		t.Fatal("the rolled-back modification left the session holding the address it reserved")
	}

	modifySession(t, pConn, localSEID, choosingPDR(secondPDRID+1, dnnIMS))
}

// A rollback the datapath did not confirm may have left the PDR that matches the address,
// so the session keeps the address rather than have it handed to another UE.
func TestAnUnconfirmedRollbackKeepsTheAddressItReserved(t *testing.T) {
	pConn, pools, dp, localSEID := perDNNConn(t)
	dp.unfinished = true

	dp.refuseNextDelete = true

	refuseModification(t, pConn, localSEID, ErrWriteToDatapath,
		choosingPDR(secondPDRID, dnnInternet), removeTheDownlinkPDR())

	if !pools.For(dnnInternet).Holds(localSEID) {
		t.Fatal("the session gave back an address a rule the rollback may not have removed still matches")
	}
}

// unconfirmedRollbackConn is a session whose modification created an allocating PDR and
// was then refused, with a rollback the datapath did not confirm -- so the PDR may survive,
// and the session's own rules do not name it. The datapath finishes everything after.
func unconfirmedRollbackConn(t *testing.T) (*PFCPConn, *IPPools, *recordingDP, uint64) {
	t.Helper()

	pConn, pools, dp, localSEID := perDNNConn(t)
	dp.unfinished = true

	dp.refuseNextDelete = true

	refuseModification(t, pConn, localSEID, ErrWriteToDatapath,
		choosingPDR(secondPDRID, dnnInternet), removeTheDownlinkPDR())

	dp.unfinished = false
	dp.calls = nil

	return pConn, pools, dp, localSEID
}

// assertRemovesPDR fails unless a removal the datapath was asked for names the PDR.
func assertRemovesPDR(t *testing.T, dp *recordingDP, pdrID uint32, by string) {
	t.Helper()

	for _, c := range dp.calls {
		if c.method != upfMsgTypeDel {
			continue
		}

		if _, ok := c.rules.findPDR(pdrID); ok {
			return
		}
	}

	t.Fatalf("%s did not remove PDR %d, which an unconfirmed rollback may have left in the "+
		"datapath matching the address it released: %+v", by, pdrID, dp.calls)
}

// The session's deletion has to remove the PDR the rollback may have left, and only then
// release the address it matches -- or the next UE given it has its traffic matched too.
func TestTheDeletionAfterAnUnconfirmedRollbackRemovesWhatItMayHaveLeft(t *testing.T) {
	pConn, pools, dp, localSEID := unconfirmedRollbackConn(t)

	deleteSession(t, pConn, localSEID)

	assertRemovesPDR(t, dp, secondPDRID, "the deletion")

	if pools.Holds(localSEID) {
		t.Fatal("the deletion kept the address after removing every rule that matched it")
	}
}

// The association's teardown is the other way a session goes, and it owes the same.
func TestTheTeardownAfterAnUnconfirmedRollbackRemovesWhatItMayHaveLeft(t *testing.T) {
	pConn, pools, dp, localSEID := unconfirmedRollbackConn(t)

	pConn.executeShutdown()

	assertRemovesPDR(t, dp, secondPDRID, "the teardown")

	if pools.Holds(localSEID) {
		t.Fatal("the teardown kept the address after removing every rule that matched it")
	}
}

// A session deleted locally, on a "context not found" answer to a Session Report, is
// forgotten before its rules are removed, so the address goes back only if that removal
// finished: otherwise a surviving rule may match it, and nothing is left to remove it.
func TestALocalDeleteThatDidNotFinishHoldsTheAddress(t *testing.T) {
	pConn, pools, dp, localSEID := perDNNConn(t)
	modifySession(t, pConn, localSEID, choosingPDR(secondPDRID, dnnInternet))

	dp.unfinished = true

	err := pConn.handleSessionReportResponse(message.NewSessionReportResponse(0, 0, localSEID, 1, 0,
		ie.NewCause(ie.CauseSessionContextNotFound)))
	if err != nil {
		t.Fatalf("handling a context-not-found report response: %v", err)
	}

	if !pools.For(dnnInternet).Holds(localSEID) {
		t.Fatal("a local delete whose removal did not finish released the address")
	}
}

// A modification whose own write did not finish may still have the add of its PDR in
// flight, and that add can land after both rollback batches have finished. So even a
// confirmed rollback leaves the session the address that PDR matches.
func TestARollbackAfterAnUnfinishedWriteKeepsTheAddressItReserved(t *testing.T) {
	pConn, pools, dp, localSEID := perDNNConn(t)
	dp.unfinishedNextWrite = true

	dp.refuseNextDelete = true

	refuseModification(t, pConn, localSEID, ErrWriteToDatapath,
		choosingPDR(secondPDRID, dnnInternet), removeTheDownlinkPDR())

	if len(dp.calls) != 4 {
		t.Fatalf("the modification made %d datapath calls, expected its write, the refused "+
			"deletion batch and the two of the rollback", len(dp.calls))
	}

	if !pools.For(dnnInternet).Holds(localSEID) {
		t.Fatal("the session gave back an address a PDR add still in flight may come to match")
	}
}

// bothRangesAppID names an application whose flow description has a port range on both
// sides, which the datapath cannot expand into its ternary port rules.
const bothRangesAppID = "both-ranges"

// bothRangesPFDs are the PFDs of an association that knows bothRangesAppID.
func bothRangesPFDs() map[string]appPFD {
	return map[string]appPFD{
		bothRangesAppID: {
			appID:     bothRangesAppID,
			flowDescs: []string{"permit in udp from 10.0.0.0/8 100-200 to assigned 300-400"},
		},
	}
}

// A PDR the datapath cannot program -- an Application ID whose flow description has a port
// range on both sides -- is refused while it is parsed, before anything reaches the
// datapath. Refused by the datapath instead, the rollback's delete of it fails too, so the
// rollback is never confirmed, and the session's every later deletion names it and fails.
func TestAPDRTheDatapathCannotProgramIsRefusedBeforeItIsWritten(t *testing.T) {
	pConn, pools, dp, localSEID := perDNNConn(t)
	pConn.appPFDs = bothRangesPFDs()

	rsp, err := pConn.handleSessionModificationRequest(message.NewSessionModificationRequest(
		0, 0, localSEID, nextTestSeq(), 0,
		ie.NewCreatePDR(
			ie.NewPDRID(secondPDRID),
			ie.NewPrecedence(establishedPrecedence),
			ie.NewPDI(
				ie.NewSourceInterface(ie.SrcInterfaceCore),
				ie.NewNetworkInstance(dnnInternet),
				chooseUEAddress(),
				ie.NewApplicationID(bothRangesAppID),
			),
			ie.NewFARID(downlinkFARID),
		)))
	if !errors.Is(err, errPDRNotProgrammable) {
		t.Fatalf("the modification was answered with %v, expected a refusal of the PDR", err)
	}

	smres, ok := rsp.(*message.SessionModificationResponse)
	if !ok {
		t.Fatalf("expected a Session Modification Response, got %T", rsp)
	}

	cause, err := smres.Cause.Cause()
	if err != nil || cause != ie.CauseRuleCreationModificationFailure {
		t.Fatalf("the refusal carries cause %d (%v), expected Rule creation/modification Failure", cause, err)
	}

	if smres.FailedRuleID == nil {
		t.Fatal("the refusal names no Failed Rule ID")
	}

	typ, err := smres.FailedRuleID.RuleIDType()
	if err != nil {
		t.Fatal(err)
	}

	id, err := smres.FailedRuleID.FailedRuleID()
	if err != nil {
		t.Fatal(err)
	}

	if typ != ie.RuleIDTypePDR || id != secondPDRID {
		t.Fatalf("the Failed Rule ID is rule %d of type %d, expected PDR %d", id, typ, secondPDRID)
	}

	if len(dp.calls) != 0 {
		t.Fatalf("the refused PDR reached the datapath: %+v", dp.calls)
	}

	if pools.Holds(localSEID) {
		t.Fatal("the refused modification left the session holding the address it reserved")
	}

	deleteSession(t, pConn, localSEID)
}

// An establishment is refused for a PDR the datapath cannot program as a modification
// is -- "Rule creation/modification Failure", naming the PDR -- and the address an
// earlier PDR of the request allocated goes back to the pool.
func TestAnEstablishmentWithAPDRTheDatapathCannotProgramIsRefusedForIt(t *testing.T) {
	pool, err := NewIPPool(tinyPoolCIDR)
	if err != nil {
		t.Fatal(err)
	}

	pConn := establishingConn(t, pool)
	pConn.appPFDs = bothRangesPFDs()

	rsp, err := pConn.handleSessionEstablishmentRequest(message.NewSessionEstablishmentRequest(0, 0, 0, 1, 0,
		ie.NewNodeID("", "", testRemoteNodeID),
		ie.NewFSEID(testRemoteSEID, net.ParseIP("127.0.0.1"), nil),
		ie.NewCreatePDR(
			ie.NewPDRID(downlinkPDRID),
			ie.NewPrecedence(establishedPrecedence),
			ie.NewPDI(ie.NewSourceInterface(ie.SrcInterfaceCore), chooseUEAddress()),
			ie.NewFARID(downlinkFARID),
		),
		ie.NewCreatePDR(
			ie.NewPDRID(secondPDRID),
			ie.NewPrecedence(establishedPrecedence),
			ie.NewPDI(ie.NewSourceInterface(ie.SrcInterfaceCore), chooseUEAddress(),
				ie.NewApplicationID(bothRangesAppID)),
			ie.NewFARID(downlinkFARID),
		),
		downlinkFAR()))
	if err == nil {
		t.Fatal("the establishment was accepted, so this test proves nothing")
	}

	seres, ok := rsp.(*message.SessionEstablishmentResponse)
	if !ok {
		t.Fatalf("expected a Session Establishment Response, got %T", rsp)
	}

	cause, err := seres.Cause.Cause()
	if err != nil || cause != ie.CauseRuleCreationModificationFailure {
		t.Fatalf("the refusal carries cause %d (%v), expected Rule creation/modification Failure", cause, err)
	}

	if seres.FailedRuleID == nil {
		t.Fatal("the refusal names no Failed Rule ID")
	}

	typ, err := seres.FailedRuleID.RuleIDType()
	if err != nil {
		t.Fatal(err)
	}

	id, err := seres.FailedRuleID.FailedRuleID()
	if err != nil {
		t.Fatal(err)
	}

	if typ != ie.RuleIDTypePDR || id != secondPDRID {
		t.Fatalf("the Failed Rule ID is rule %d of type %d, expected PDR %d", id, typ, secondPDRID)
	}

	assertPoolIsWhole(t, pool, "an establishment refused for a PDR the datapath cannot program")
}
