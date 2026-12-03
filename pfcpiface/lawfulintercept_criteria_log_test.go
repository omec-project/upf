// SPDX-FileCopyrightText: 2026 Forsway Scandinavia AB
// SPDX-License-Identifier: Apache-2.0

package pfcpiface

import (
	"encoding/hex"
	"net"
	"testing"

	"github.com/omec-project/upf-epc/logger"
	"github.com/omec-project/util/li/types"
	"github.com/wmnsk/go-pfcp/ie"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

// TestParsingACriterionWritesNothingToTheGeneralLog: a PDR criterion arrives over X1 and is
// parsed with no PFCP request behind it, so whatever the parse logs is the interception plane
// writing to the general PFCP log: the criterion's flow description and UE address, or the fact
// that one was refused. Nothing is written, whether the criterion is accepted or refused, at any
// level. The same rule parsed for a PFCP request is logged, so the zero can only be because the
// criterion's parse was kept out.
func TestParsingACriterionWritesNothingToTheGeneralLog(t *testing.T) {
	core, logs := observer.New(zapcore.DebugLevel)
	saved := logger.PfcpLog
	logger.PfcpLog = zap.New(core).Sugar()
	t.Cleanup(func() { logger.PfcpLog = saved })

	createPDR := func(pdi ...*ie.IE) *ie.IE {
		return ie.NewCreatePDR(ie.NewPDRID(1), ie.NewPrecedence(200), ie.NewPDI(pdi...), ie.NewFARID(1))
	}
	for _, tc := range []struct {
		name     string
		rule     *ie.IE
		accepted bool
	}{
		{"accepted, with an SDF filter", createPDR(
			ie.NewSourceInterface(ie.SrcInterfaceAccess),
			ie.NewFTEID(0x01, 0x1001, net.ParseIP("10.76.0.2"), nil, 0),
			ie.NewUEIPAddress(0x02, testUEIPv4, "", 0, 0),
			ie.NewSDFFilter("permit out tcp from 198.51.100.7 443 to assigned", "", "", "", 1),
		), true},
		// The parser logs an SDF filter it cannot read as an error, and goes on without it.
		{"an SDF filter that does not parse", createPDR(
			ie.NewSourceInterface(ie.SrcInterfaceAccess),
			ie.NewUEIPAddress(0x02, testUEIPv4, "", 0, 0),
			ie.NewSDFFilter("permit out tcp from 198.51.100.7 99999 to assigned", "", "", "", 1),
		), true},
		{"refused, the UE address left to be allocated", createPDR(
			ie.NewSourceInterface(ie.SrcInterfaceAccess),
			ie.NewUEIPAddress(0x10, "", "", 0, 0),
		), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := tc.rule.Marshal()
			if err != nil {
				t.Fatal(err)
			}
			logs.TakeAll()

			_, err = parseCriterion(types.TargetIdentifier{Type: types.TargetPDR, Value: hex.EncodeToString(raw)})
			if accepted := err == nil; accepted != tc.accepted {
				t.Fatalf("accepted = %v (%v), want %v", accepted, err, tc.accepted)
			}
			if n := logs.Len(); n != 0 {
				t.Errorf("parsing the criterion wrote %d general-log entries, want 0: %v", n, logs.TakeAll())
			}

			// The same rule in a PFCP request.
			pool, err := NewIPPools([]UEIPPoolInfo{{Dnn: testNetInstance(), Pool: testCriterionPool}})
			if err != nil {
				t.Fatal(err)
			}
			pool.anyNetworkInstance = true
			var p pdr
			if err := p.parsePDR(tc.rule, 0x2632898145f4d191, map[string]appPFD{}, pool); err != nil {
				t.Logf("the PFCP parse refused the rule: %v", err)
			}
			if logs.Len() == 0 {
				t.Error("the same rule parsed for a PFCP request logged nothing, so the zero above shows nothing")
			}
		})
	}
}
