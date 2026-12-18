// SPDX-License-Identifier: Apache-2.0
// Copyright 2022 Open Networking Foundation

package pfcpiface

import (
	"errors"
	"math"
	"net"
	"reflect"
	"testing"

	"github.com/wmnsk/go-pfcp/ie"
)

const (
	ipAddrPrimary   = "17.0.0.1"
	ipAddrSecondary = "192.168.1.1"
)

type pdrTestCase struct {
	input       *ie.IE
	expected    *pdr
	description string
}

func Test_parsePDR(t *testing.T) {
	UEAddress := net.ParseIP("10.0.1.1")
	N3Address := net.ParseIP("192.168.0.1")
	FSEID := uint64(100)
	pdrID := uint16(999)
	precedence := uint32(1)
	qerID := uint32(4)
	farID := uint32(2)
	teid := uint32(1234)

	for _, scenario := range []pdrTestCase{
		{
			input: ie.NewCreatePDR(
				ie.NewPDRID(pdrID),
				ie.NewPrecedence(precedence),
				ie.NewPDI(
					ie.NewSourceInterface(ie.SrcInterfaceAccess),
					ie.NewFTEID(0x01, teid, N3Address, nil, 0),
				),
				ie.NewOuterHeaderRemoval(0, 0),
				ie.NewFARID(farID),
				ie.NewQERID(qerID),
			),
			expected: &pdr{
				pdrID:            uint32(pdrID), // go-pfcp uses uint16 to create PDRIDs, while in pfcpiface we use uint32
				precedence:       precedence,
				tunnelIP4Dst:     ip2int(N3Address),
				tunnelIP4DstMask: 0xffffffff, // 32 bit mask
				srcIface:         access,
				srcIfaceMask:     0xff,
				fseID:            FSEID,
				tunnelTEID:       teid,
				tunnelTEIDMask:   0xffffffff,
				farID:            farID,
				qerIDList:        []uint32{qerID},
				hasQERIDs:        true,
				given:            pdrIEs{precedence: true, pdi: true, outerHeaderRemoval: true, farID: true},
				needDecap:        0x1, // OuterHeaderRemoval IE is present for uplink PDRs
			},
			description: "Valid Uplink Create PDR input",
		},
		{
			input: ie.NewUpdatePDR(
				ie.NewPDRID(pdrID),
				ie.NewPrecedence(0),
				ie.NewPDI(
					ie.NewSourceInterface(ie.SrcInterfaceCore),
					ie.NewUEIPAddress(0x2, UEAddress.String(), "", 0, 0),
				),
				ie.NewFARID(farID),
				ie.NewQERID(qerID),
			),
			expected: &pdr{
				pdrID:        uint32(pdrID),
				fseID:        FSEID,
				farID:        farID,
				srcIface:     core,
				srcIfaceMask: 0xff,
				ueAddress:    ip2int(UEAddress),
				qerIDList:    []uint32{qerID},
				hasQERIDs:    true,
				given:        pdrIEs{precedence: true, pdi: true, farID: true},
				appFilter: applicationFilter{
					dstIPMask: math.MaxUint32,
					dstIP:     ip2int(UEAddress),
				},
			},
			description: "Valid downlink Update PDR input",
		},
		{
			input: ie.NewCreatePDR(
				ie.NewPDRID(pdrID),
				ie.NewPrecedence(0),
				ie.NewPDI(
					ie.NewSourceInterface(ie.SrcInterfaceCore),
					ie.NewUEIPAddress(0x2, UEAddress.String(), "", 0, 0),
				),
				ie.NewFARID(farID),
				ie.NewQERID(qerID),
			),
			expected: &pdr{
				pdrID:        uint32(pdrID),
				fseID:        FSEID,
				farID:        farID,
				srcIface:     core,
				srcIfaceMask: 0xff,
				ueAddress:    ip2int(UEAddress),
				qerIDList:    []uint32{qerID},
				hasQERIDs:    true,
				given:        pdrIEs{precedence: true, pdi: true, outerHeaderRemoval: true, farID: true},
				appFilter: applicationFilter{
					dstIPMask: math.MaxUint32,
					dstIP:     ip2int(UEAddress),
				},
			},
			description: "Valid downlink Create PDR input",
		},
		{
			// The Network Instance is retained for Lawful Interception, which lists it
			// as a detection criterion (3GPP TS 33.128 table 6.2.3-7). It is held as
			// the wire octets, so an FQDN-encoded instance keeps its label lengths.
			input: ie.NewCreatePDR(
				ie.NewPDRID(pdrID),
				ie.NewPrecedence(precedence),
				ie.NewPDI(
					ie.NewSourceInterface(ie.SrcInterfaceAccess),
					ie.NewNetworkInstance(testNetInstance()),
					ie.NewFTEID(0x01, teid, N3Address, nil, 0),
				),
				ie.NewOuterHeaderRemoval(0, 0),
				ie.NewFARID(farID),
				ie.NewQERID(qerID),
			),
			expected: &pdr{
				pdrID:            uint32(pdrID),
				precedence:       precedence,
				tunnelIP4Dst:     ip2int(N3Address),
				tunnelIP4DstMask: 0xffffffff,
				srcIface:         access,
				srcIfaceMask:     0xff,
				fseID:            FSEID,
				tunnelTEID:       teid,
				tunnelTEIDMask:   0xffffffff,
				farID:            farID,
				qerIDList:        []uint32{qerID},
				hasQERIDs:        true,
				given:            pdrIEs{precedence: true, pdi: true, outerHeaderRemoval: true, farID: true},
				needDecap:        0x1,
				networkInstance:  testNetInstance(),
			},
			description: "Create PDR carrying a Network Instance",
		},
	} {
		t.Run(scenario.description, func(t *testing.T) {
			mockMapPFD := make(map[string]appPFD)
			mockMapPFD["1"] = appPFD{
				appID:     "1",
				flowDescs: nil,
			}
			mockPDR := &pdr{}
			mockIPPool, err := NewIPPool("10.0.0.0/24")
			if err != nil {
				t.Fatalf("failed to create IP pool: %v", err)
			}

			err = mockPDR.parsePDR(scenario.input, FSEID, mockMapPFD, singlePool(mockIPPool))
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			if !reflect.DeepEqual(mockPDR, scenario.expected) {
				t.Errorf("expected %+v, got %+v", scenario.expected, mockPDR)
			}
		})
	}
}

func TestParsePDRShouldError(t *testing.T) {
	var FSEID uint64 = 100

	for _, scenario := range []pdrTestCase{
		{
			input: ie.NewCreatePDR(
				ie.NewPrecedence(0),
				ie.NewPDI(
					ie.NewSourceInterface(ie.SrcInterfaceAccess),
					ie.NewFTEID(0x00, 0, net.ParseIP(""), nil, 0),
					ie.NewSDFFilter("", "", "", "", 1),
				),
				ie.NewOuterHeaderRemoval(0, 0),
				ie.NewFARID(2),
			),
			expected: &pdr{
				qerIDList: []uint32{},
				fseID:     FSEID,
			},
			description: "Malformed Uplink PDR input without PDR ID",
		},
	} {
		t.Run(scenario.description, func(t *testing.T) {
			mockMapPFD := make(map[string]appPFD)
			mockMapPFD["1"] = appPFD{
				appID:     "1",
				flowDescs: nil,
			}
			mockPDR := &pdr{}
			mockIPPool, err := NewIPPool("10.0.0.0/24")
			if err != nil {
				t.Fatalf("failed to create IP pool: %v", err)
			}

			err = mockPDR.parsePDR(scenario.input, FSEID, mockMapPFD, singlePool(mockIPPool))
			if err == nil {
				t.Fatal("expected an error, but got nil")
			}

			if !reflect.DeepEqual(mockPDR, scenario.expected) {
				t.Errorf("expected %+v, got %+v", scenario.expected, mockPDR)
			}
		})
	}
}

// An Update PDR carries Precedence, PDI, Outer Header Removal and FAR ID only when they
// change (TS 29.244 clause 7.5.4.2), so one that carries only the PDR ID parses, and says
// it gave none of them.
func TestParsePDRAcceptsAnUpdatePDRCarryingOnlyItsID(t *testing.T) {
	var p pdr
	if err := p.parsePDR(ie.NewUpdatePDR(ie.NewPDRID(downlinkPDRID)), 100, map[string]appPFD{}, nil); err != nil {
		t.Fatalf("an Update PDR carrying only its PDR ID was refused: %v", err)
	}

	if p.pdrID != downlinkPDRID {
		t.Fatalf("parsed PDR ID %d, expected %d", p.pdrID, downlinkPDRID)
	}

	if p.given != (pdrIEs{}) {
		t.Fatalf("the update gives %+v, expected none of the IEs it left out", p.given)
	}
}

// A QER ID with a length of 0 in an Update PDR asks to stop applying QERs to the PDR
// (TS 29.244 clause 5.6.3). The datapath cannot forward a PDR without an application QER,
// so the update is refused with "Rule creation/modification Failure" naming the PDR, as a
// PDR whose match the datapath cannot express is, rather than acknowledged with the PDR's
// traffic dropped.
func TestParsePDRRefusesAnUpdateStoppingEveryQER(t *testing.T) {
	var p pdr

	err := p.parsePDR(ie.NewUpdatePDR(ie.NewPDRID(downlinkPDRID), ie.New(ie.QERID, nil)),
		100, map[string]appPFD{}, nil)
	if !errors.Is(err, errPDRNotProgrammable) {
		t.Fatalf("an Update PDR with a QER ID of length 0 was answered %v, expected a PDR the "+
			"datapath cannot program", err)
	}

	if cause := refusalCause(err); cause != ie.CauseRuleCreationModificationFailure {
		t.Fatalf("refused with cause %d, expected Rule creation/modification Failure", cause)
	}

	failed := failedRuleID(err)
	if failed == nil {
		t.Fatal("the refusal names no Failed Rule ID")
	}

	if typ, err := failed.RuleIDType(); err != nil || typ != ie.RuleIDTypePDR {
		t.Fatalf("the Failed Rule ID has type %d (%v), expected a PDR", typ, err)
	}

	if id, err := failed.FailedRuleID(); err != nil || id != downlinkPDRID {
		t.Fatalf("the Failed Rule ID is %d (%v), expected %d", id, err, downlinkPDRID)
	}
}

// A request whose Outer Header Removal or QER ID does not decode is refused with
// "Mandatory IE incorrect" naming that IE (TS 29.244 clause 7.6.8), in a Create PDR and
// an Update PDR alike. A QER ID of length 0 is malformed in a Create PDR: only an
// Update PDR gives that length a meaning (clause 5.6.3).
func TestParsePDRRefusesAnIEThatDoesNotDecode(t *testing.T) {
	pdi := ie.NewPDI(
		ie.NewSourceInterface(ie.SrcInterfaceCore),
		ie.NewUEIPAddress(0x2, "10.0.1.1", "", 0, 0),
	)
	create := func(extra ...*ie.IE) *ie.IE {
		return ie.NewCreatePDR(append([]*ie.IE{
			ie.NewPDRID(downlinkPDRID), ie.NewPrecedence(0), pdi, ie.NewFARID(downlinkFARID),
		}, extra...)...)
	}
	update := func(extra ...*ie.IE) *ie.IE {
		return ie.NewUpdatePDR(append([]*ie.IE{ie.NewPDRID(downlinkPDRID)}, extra...)...)
	}

	for _, tc := range []struct {
		name   string
		input  *ie.IE
		ieType uint16
	}{
		{"Create PDR, empty Outer Header Removal", create(ie.New(ie.OuterHeaderRemoval, nil)), ie.OuterHeaderRemoval},
		{"Update PDR, empty Outer Header Removal", update(ie.New(ie.OuterHeaderRemoval, nil)), ie.OuterHeaderRemoval},
		{"Create PDR, short QER ID", create(ie.New(ie.QERID, []byte{1})), ie.QERID},
		{"Update PDR, short QER ID", update(ie.New(ie.QERID, []byte{1})), ie.QERID},
		{"Create PDR, empty QER ID", create(ie.New(ie.QERID, nil)), ie.QERID},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var p pdr

			err := p.parsePDR(tc.input, 100, map[string]appPFD{}, nil)
			if err == nil {
				t.Fatal("the PDR was accepted")
			}

			if cause := refusalCause(err); cause != ie.CauseMandatoryIEIncorrect {
				t.Fatalf("refused with cause %d (%v), expected Mandatory IE incorrect", cause, err)
			}

			assertOffendingIE(t, offendingIE(err), tc.ieType)
		})
	}
}

// A Create PDR has to carry Precedence and PDI (TS 29.244 clause 7.5.2.2), and a FAR ID
// in this UPF, which has no predefined rules or MARs: what an Update PDR may leave out a
// Create PDR may not.
func TestParsePDRRefusesACreatePDRMissingACoreIE(t *testing.T) {
	pdi := ie.NewPDI(
		ie.NewSourceInterface(ie.SrcInterfaceCore),
		ie.NewUEIPAddress(0x2, "10.0.1.1", "", 0, 0),
	)

	for name, ies := range map[string][]*ie.IE{
		"Precedence": {ie.NewPDRID(downlinkPDRID), pdi, ie.NewFARID(downlinkFARID)},
		"PDI":        {ie.NewPDRID(downlinkPDRID), ie.NewPrecedence(0), ie.NewFARID(downlinkFARID)},
		"FAR ID":     {ie.NewPDRID(downlinkPDRID), ie.NewPrecedence(0), pdi},
	} {
		t.Run(name, func(t *testing.T) {
			var p pdr
			if err := p.parsePDR(ie.NewCreatePDR(ies...), 100, map[string]appPFD{}, nil); err == nil {
				t.Fatalf("a Create PDR without %s was accepted", name)
			}
		})
	}
}

func TestCreatePortRangeCartesianProduct(t *testing.T) {
	type args struct {
		src portRange
		dst portRange
	}

	tests := []struct {
		name    string
		args    args
		want    []portRangeTernaryCartesianProduct
		wantErr bool
	}{
		{
			name: "exact ranges",
			args: args{src: newExactMatchPortRange(5000), dst: newExactMatchPortRange(80)},
			want: []portRangeTernaryCartesianProduct{{
				srcPort: 5000,
				srcMask: math.MaxUint16,
				dstPort: 80,
				dstMask: math.MaxUint16,
			}},
			wantErr: false,
		},
		{
			name: "wildcard dst range",
			args: args{src: newExactMatchPortRange(10), dst: newWildcardPortRange()},
			want: []portRangeTernaryCartesianProduct{{
				srcPort: 10,
				srcMask: math.MaxUint16,
				dstPort: 0,
				dstMask: 0,
			}},
			wantErr: false,
		},
		{
			name: "true range src range",
			args: args{src: newRangeMatchPortRange(1, 3), dst: newExactMatchPortRange(80)},
			want: []portRangeTernaryCartesianProduct{
				{
					srcPort: 0x1,
					srcMask: 0xffff,
					dstPort: 80,
					dstMask: math.MaxUint16,
				},
				{
					srcPort: 0x2,
					srcMask: 0xffff,
					dstPort: 80,
					dstMask: math.MaxUint16,
				},
				{
					srcPort: 0x3,
					srcMask: 0xffff,
					dstPort: 80,
					dstMask: math.MaxUint16,
				},
			},
			wantErr: false,
		},
		{
			name:    "invalid double range",
			args:    args{src: newRangeMatchPortRange(10, 20), dst: newRangeMatchPortRange(80, 85)},
			want:    nil,
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(
			tt.name, func(t *testing.T) {
				got, err := CreatePortRangeCartesianProduct(tt.args.src, tt.args.dst)
				if (err != nil) != tt.wantErr {
					t.Errorf("CreatePortRangeCartesianProduct() error = %v, wantErr %v", err, tt.wantErr)
					return
				}
				if !reflect.DeepEqual(got, tt.want) {
					t.Errorf("CreatePortRangeCartesianProduct() got = %v, want %v", got, tt.want)
				}
			},
		)
	}
}

func Test_defaultPortRange(t *testing.T) {
	t.Run("default constructed is wildcard", func(t *testing.T) {
		if !(portRange{}.isWildcardMatch()) {
			t.Error("default portRange is wildcard")
		}
	})
}

func Test_newWildcardPortRange(t *testing.T) {
	tests := []struct {
		name string
		want portRange
	}{
		// TODO: Add test cases.
	}
	for _, tt := range tests {
		t.Run(
			tt.name, func(t *testing.T) {
				if got := newWildcardPortRange(); !reflect.DeepEqual(got, tt.want) {
					t.Errorf("newWildcardPortRange() = %v, want %v", got, tt.want)
				}
			},
		)
	}
}

func Test_portRange_String(t *testing.T) {
	tests := []struct {
		name string
		pr   portRange
		want string
	}{
		// TODO: Add test cases.
	}

	for _, tt := range tests {
		t.Run(
			tt.name, func(t *testing.T) {
				if got := tt.pr.String(); got != tt.want {
					t.Errorf("String() = %v, want %v", got, tt.want)
				}
			},
		)
	}
}

func Test_portRange_isExactMatch(t *testing.T) {
	tests := []struct {
		name string
		pr   portRange
		want bool
	}{
		// TODO: Add test cases.
	}

	for _, tt := range tests {
		t.Run(
			tt.name, func(t *testing.T) {
				if got := tt.pr.isExactMatch(); got != tt.want {
					t.Errorf("isExactMatch() = %v, want %v", got, tt.want)
				}
			},
		)
	}
}

func Test_portRange_isRangeMatch(t *testing.T) {
	tests := []struct {
		name string
		pr   portRange
		want bool
	}{
		// TODO: Add test cases.
	}

	for _, tt := range tests {
		t.Run(
			tt.name, func(t *testing.T) {
				if got := tt.pr.isRangeMatch(); got != tt.want {
					t.Errorf("isRangeMatch() = %v, want %v", got, tt.want)
				}
			},
		)
	}
}

func Test_portRange_isWildcardMatch(t *testing.T) {
	tests := []struct {
		name string
		pr   portRange
		want bool
	}{
		// TODO: Add test cases.
		{name: "foo", pr: portRange{
			low:  0,
			high: 0,
		}, want: true},
	}

	for _, tt := range tests {
		t.Run(
			tt.name, func(t *testing.T) {
				if got := tt.pr.isWildcardMatch(); got != tt.want {
					t.Errorf("isWildcardMatch() = %v, want %v", got, tt.want)
				}
			},
		)
	}
}

// Perform a ternary match of value against rules.
func matchesTernary(value uint16, rules []portRangeTernaryRule) bool {
	for _, r := range rules {
		if (value & r.mask) == r.port {
			return true
		}
	}

	return false
}

func Test_portRange_asComplexTernaryMatches(t *testing.T) {
	tests := []struct {
		name     string
		pr       portRange
		strategy RangeConversionStrategy
		wantErr  bool
		want     []portRangeTernaryRule
	}{
		{
			name: "Exact match port range",
			pr: portRange{
				low:  8888,
				high: 8888,
			},
			want: []portRangeTernaryRule{
				{port: 8888, mask: 0xffff},
			},
			wantErr: false,
		},
		{
			name: "wildcard port range",
			pr: portRange{
				low:  0,
				high: math.MaxUint16,
			},
			want: []portRangeTernaryRule{
				{port: 0, mask: 0},
			},
			wantErr: false,
		},
		{
			name: "Simplest port range",
			pr: portRange{
				low:  0b0, // 0
				high: 0b1, // 1
			},
			//want: []portRangeTernaryRule{
			//	{port: 0b0, mask: 0xfffe},
			//},
			wantErr: false,
		},
		{
			name: "Simplest port range2",
			pr: portRange{
				low:  0b01, // 1
				high: 0b10, // 2
			},
			//want: []portRangeTernaryRule{
			//	{port: 0b01, mask: 0xffff},
			//	{port: 0b10, mask: 0xffff},
			//},
			wantErr: false,
		},
		{
			name: "Trivial ternary port range",
			pr: portRange{
				low:  0x0100, // 256
				high: 0x01ff, // 511
			},
			strategy: Ternary,
			//want: []portRangeTernaryRule{
			//	{port: 0x0100, mask: 0xff00},
			//},
			wantErr: false,
		},
		{
			name: "one to three range",
			pr: portRange{
				low:  0b01, // 1
				high: 0b11, // 3
			},
			//want: []portRangeTernaryRule{
			//	{port: 0b01, mask: 0xffff},
			//	{port: 0b10, mask: 0xfffe},
			//},
			wantErr: false,
		},
		{
			name: "True port range",
			pr: portRange{
				low:  0b00010, //  2
				high: 0b11101, // 29
			},
			wantErr: false,
		},
		{
			name: "Worst case port range",
			pr: portRange{
				low:  1,
				high: 65534,
			},
			strategy: Ternary,
			wantErr:  false,
		},
		{
			name: "low port filter",
			pr: portRange{
				low:  0,
				high: 1023,
			},
			strategy: Ternary,
			wantErr:  false,
		},
		{
			name: "some small app filter",
			pr: portRange{
				low:  8080,
				high: 8084,
			},
			wantErr: false,
		},
	}
	for _, tt := range tests {
		t.Run(
			tt.name, func(t *testing.T) {
				got, err := tt.pr.asComplexTernaryMatches(tt.strategy)
				if (err != nil) != tt.wantErr {
					t.Errorf("asComplexTernaryMatches() error = %v, wantErr %v", err, tt.wantErr)
					return
				}
				if tt.want != nil && !reflect.DeepEqual(got, tt.want) {
					t.Errorf("asComplexTernaryMatches() got = %v, want %v", got, tt.want)
				}
				// Do exhaustive test over entire value range.
				for port := 0; port <= math.MaxUint16; port++ {
					expectMatch := port >= int(tt.pr.low) && port <= int(tt.pr.high)
					if matchesTernary(uint16(port), got) != expectMatch {
						mod := " "
						if !expectMatch {
							mod = " not "
						}
						t.Errorf("Expected port %v to%vmatch against rules %v from range %+v", port, mod, got, tt.pr)
					}
				}
			},
		)
	}
}

func Test_portRange_asTrivialTernaryMatch(t *testing.T) {
	tests := []struct {
		name     string
		pr       portRange
		wantPort uint16
		wantMask uint16
		wantErr  bool
	}{
		{name: "Wildcard range", pr: portRange{
			low:  0,
			high: 0,
		}, wantPort: 0, wantMask: 0, wantErr: false},
		{name: "Exact match range", pr: portRange{
			low:  100,
			high: 100,
		}, wantPort: 100, wantMask: 0xffff, wantErr: false},
		{name: "True range match fail", pr: portRange{
			low:  100,
			high: 200,
		}, wantPort: 0, wantMask: 0, wantErr: true},
		// TODO: Add test cases.
	}
	for _, tt := range tests {
		t.Run(
			tt.name, func(t *testing.T) {
				got, err := tt.pr.asTrivialTernaryMatch()
				if (err != nil) != tt.wantErr {
					t.Errorf("asTrivialTernaryMatch() error = %v, wantErr %v", err, tt.wantErr)
					return
				}

				if got.port != tt.wantPort {
					t.Errorf("asTrivialTernaryMatch() got = %v, want %v", got.port, tt.wantPort)
				}
				if got.mask != tt.wantMask {
					t.Errorf("asTrivialTernaryMatch() got = %v, want %v", got.mask, tt.wantMask)
				}
			},
		)
	}
}

func Test_portRange_Width(t *testing.T) {
	tests := []struct {
		name string
		pr   portRange
		want uint16
	}{
		{name: "wildcard", pr: newWildcardPortRange(), want: math.MaxUint16},
		{name: "zero value", pr: portRange{}, want: math.MaxUint16},
		{name: "exact match", pr: newExactMatchPortRange(100), want: 1},
		{name: "range match", pr: newRangeMatchPortRange(10, 12), want: 3},
		{name: "range single match", pr: newRangeMatchPortRange(1000, 1000), want: 1},
	}
	for _, tt := range tests {
		t.Run(
			tt.name, func(t *testing.T) {
				if got := tt.pr.Width(); got != tt.want {
					t.Errorf("Width() = %v, want %v", got, tt.want)
				}
			},
		)
	}
}

func Test_pdr_parseSDFFilter(t *testing.T) {
	ueAddress := ipAddrPrimary

	newFilter := func(flowDesc string) *ie.IE {
		return ie.NewSDFFilter(flowDesc, "", "", "", 1)
	}

	tests := []struct {
		name          string
		direction     uint8
		sdfIE         *ie.IE
		wantAppFilter applicationFilter
		wantErr       bool
	}{
		{
			name:      "downlink SDF filter - app L4 port not spec-compliant",
			sdfIE:     newFilter("permit out udp from 192.168.1.1/32 to assigned 80-400"),
			direction: core,
			wantAppFilter: applicationFilter{
				srcIP:        ip2int(net.ParseIP(ipAddrSecondary)),
				dstIP:        ip2int(net.ParseIP(ueAddress)),
				srcPortRange: newRangeMatchPortRange(80, 400),
				dstPortRange: newWildcardPortRange(),
				proto:        17,
				srcIPMask:    math.MaxUint32,
				dstIPMask:    math.MaxUint32,
				protoMask:    math.MaxUint8,
			},
			wantErr: false,
		},
		{
			name:      "uplink SDF filter - app L4 port not spec-compliant",
			sdfIE:     newFilter("permit out udp from 192.168.1.1/32 to assigned 80-400"),
			direction: access,
			wantAppFilter: applicationFilter{
				srcIP:        ip2int(net.ParseIP(ueAddress)),
				dstIP:        ip2int(net.ParseIP(ipAddrSecondary)),
				srcPortRange: newWildcardPortRange(),
				dstPortRange: newRangeMatchPortRange(80, 400),
				proto:        17,
				srcIPMask:    math.MaxUint32,
				dstIPMask:    math.MaxUint32,
				protoMask:    math.MaxUint8,
			},
			wantErr: false,
		},
		{
			name:      "downlink SDF filter - app L4 port spec-compliant",
			sdfIE:     newFilter("permit out udp from 192.168.1.1/32 80-400 to assigned"),
			direction: core,
			wantAppFilter: applicationFilter{
				srcIP:        ip2int(net.ParseIP(ipAddrSecondary)),
				dstIP:        ip2int(net.ParseIP(ueAddress)),
				srcPortRange: newRangeMatchPortRange(80, 400),
				dstPortRange: newWildcardPortRange(),
				proto:        17,
				srcIPMask:    math.MaxUint32,
				dstIPMask:    math.MaxUint32,
				protoMask:    math.MaxUint8,
			},
			wantErr: false,
		},
		{
			name:      "uplink SDF filter - app L4 port spec-compliant",
			sdfIE:     newFilter("permit out udp from 192.168.1.1/32 80-400 to assigned"),
			direction: access,
			wantAppFilter: applicationFilter{
				srcIP:        ip2int(net.ParseIP(ueAddress)),
				dstIP:        ip2int(net.ParseIP(ipAddrSecondary)),
				srcPortRange: newWildcardPortRange(),
				dstPortRange: newRangeMatchPortRange(80, 400),
				proto:        17,
				srcIPMask:    math.MaxUint32,
				dstIPMask:    math.MaxUint32,
				protoMask:    math.MaxUint8,
			},
			wantErr: false,
		},
		{
			name:    "wrong IE type passed",
			sdfIE:   ie.NewQERID(0),
			wantErr: true,
		},
		{
			name:    "empty flow description",
			sdfIE:   newFilter(""),
			wantErr: true,
		},
		{
			name:    "truncated flow description",
			sdfIE:   ie.New(ie.SDFFilter, []byte{0x01, 0x00, 0x00, 0x24, 'a'}),
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := &pdr{
				ueAddress: ip2int(net.ParseIP(ipAddrPrimary)),
				srcIface:  tt.direction,
			}
			if err := p.parseSDFFilter(tt.sdfIE); (err != nil) != tt.wantErr {
				t.Errorf("parseSDFFilter() error = %v, wantErr %v", err, tt.wantErr)
			}

			if !tt.wantErr {
				if !reflect.DeepEqual(tt.wantAppFilter, p.appFilter) {
					t.Fatalf("expected %+v, got %+v", tt.wantAppFilter, p.appFilter)
				}
			}
		})
	}
}

func Test_pdr_parsePDI(t *testing.T) {
	ueAddress := ipAddrPrimary

	type args struct {
		pdiIEs  []*ie.IE
		appPFDs map[string]appPFD
		ippool  *IPPools
	}

	tests := []struct {
		name     string
		inputPDR pdr
		args     args
		wantPDR  pdr
		wantErr  bool
	}{
		{
			name: "uplink PDR - no SDF Filter IE",
			args: args{
				pdiIEs: []*ie.IE{
					ie.NewUEIPAddress(0x2, ueAddress, "", 0, 0),
					ie.NewSourceInterface(ie.SrcInterfaceAccess),
				},
			},
			wantPDR: pdr{
				srcIface:     access,
				srcIfaceMask: math.MaxUint8,
				ueAddress:    ip2int(net.ParseIP(ueAddress)),
				appFilter: applicationFilter{
					srcIP:     ip2int(net.ParseIP(ueAddress)),
					srcIPMask: math.MaxUint32,
				},
			},
			wantErr: false,
		},
		{
			name: "downlink PDR - no SDF Filter IE",
			args: args{
				pdiIEs: []*ie.IE{
					ie.NewUEIPAddress(0x2, ueAddress, "", 0, 0),
					ie.NewSourceInterface(ie.SrcInterfaceCore),
				},
			},
			wantPDR: pdr{
				srcIface:     core,
				srcIfaceMask: math.MaxUint8,
				ueAddress:    ip2int(net.ParseIP(ueAddress)),
				appFilter: applicationFilter{
					dstIP:     ip2int(net.ParseIP(ueAddress)),
					dstIPMask: math.MaxUint32,
				},
			},
			wantErr: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := pdr{}
			if err := p.parsePDI(tt.args.pdiIEs, tt.args.appPFDs, tt.args.ippool); (err != nil) != tt.wantErr {
				t.Errorf("parsePDI() error = %v, wantErr %v", err, tt.wantErr)
			}

			if !tt.wantErr {
				if !reflect.DeepEqual(tt.wantPDR, p) {
					t.Fatalf("expected %+v, got %+v", tt.wantPDR, p)
				}
			}
		})
	}
}

// A rule's datapath entry is chosen by the fields delPDR builds its delete key from, and
// by nothing else. These walk that key field by field, so a field added to the key
// without being added to the comparison is a failing test rather than a rule the rollback
// quietly decides has not moved.

func keyedPDR() pdr {
	return pdr{
		srcIface:         core,
		srcIfaceMask:     0xff,
		tunnelIP4Dst:     0x0a000001,
		tunnelIP4DstMask: 0xffffffff,
		tunnelTEID:       0x10,
		tunnelTEIDMask:   0xffffffff,
		appFilter: applicationFilter{
			srcIP:        0x0a000002,
			srcIPMask:    0xffffffff,
			dstIP:        0x0a000003,
			dstIPMask:    0xffffffff,
			proto:        17,
			protoMask:    0xff,
			srcPortRange: newRangeMatchPortRange(100, 200),
			dstPortRange: newExactMatchPortRange(80),
		},
	}
}

func TestAPdrMovesWhenAKeyFieldChanges(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*pdr)
	}{
		{"source interface", func(p *pdr) { p.srcIface = access }},
		{"source interface mask", func(p *pdr) { p.srcIfaceMask = 0 }},
		{"tunnel destination", func(p *pdr) { p.tunnelIP4Dst++ }},
		{"tunnel destination mask", func(p *pdr) { p.tunnelIP4DstMask = 0 }},
		{"tunnel TEID", func(p *pdr) { p.tunnelTEID++ }},
		{"tunnel TEID mask", func(p *pdr) { p.tunnelTEIDMask = 0 }},
		{"source address", func(p *pdr) { p.appFilter.srcIP++ }},
		{"source address mask", func(p *pdr) { p.appFilter.srcIPMask = 0 }},
		{"destination address", func(p *pdr) { p.appFilter.dstIP++ }},
		{"destination address mask", func(p *pdr) { p.appFilter.dstIPMask = 0 }},
		{"protocol", func(p *pdr) { p.appFilter.proto++ }},
		{"protocol mask", func(p *pdr) { p.appFilter.protoMask = 0 }},
		{"source port range", func(p *pdr) { p.appFilter.srcPortRange = newRangeMatchPortRange(100, 201) }},
		{"destination port", func(p *pdr) { p.appFilter.dstPortRange = newExactMatchPortRange(81) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			was, moved := keyedPDR(), keyedPDR()
			tc.change(&moved)

			if was.occupiesSameEntryAs(moved) {
				t.Errorf("a rule whose %s changed is reported as occupying the same entry",
					tc.name)
			}
		})
	}
}

func TestAPdrStaysWhereItIsWhenSomethingOutsideTheKeyChanges(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*pdr)
	}{
		{"precedence", func(p *pdr) { p.precedence = 42 }},
		{"PDR ID", func(p *pdr) { p.pdrID = 7 }},
		{"FAR ID", func(p *pdr) { p.farID = 7 }},
		{"QER list", func(p *pdr) { p.qerIDList = []uint32{1, 2} }},
		{"counter ID", func(p *pdr) { p.ctrID = 7 }},
		{"F-SEID", func(p *pdr) { p.fseID = 7 }},
		{"outer header removal", func(p *pdr) { p.needDecap = 1 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			was, still := keyedPDR(), keyedPDR()
			tc.change(&still)

			if !was.occupiesSameEntryAs(still) {
				t.Errorf("a rule whose %s changed is reported as having moved; the "+
					"datapath does not key on it", tc.name)
			}
		})
	}
}

// TestAPdrStaysWhereItIsWhenItsWildcardIsSpeltDifferently covers the one pair of values
// that are not equal but are the same entry: a PDR carrying no SDF Filter keeps the zero
// port range, one carrying a filter that matches any port sets 0-65535, and
// asTrivialTernaryMatch compiles both to the same ternary rule.
func TestAPdrStaysWhereItIsWhenItsWildcardIsSpeltDifferently(t *testing.T) {
	unfiltered, wildcard := keyedPDR(), keyedPDR()
	unfiltered.appFilter.srcPortRange = portRange{}
	wildcard.appFilter.srcPortRange = newWildcardPortRange()

	if !unfiltered.occupiesSameEntryAs(wildcard) {
		t.Errorf("%v and %v are reported as different entries; both compile to the same "+
			"ternary rule", unfiltered.appFilter.srcPortRange, wildcard.appFilter.srcPortRange)
	}
}
