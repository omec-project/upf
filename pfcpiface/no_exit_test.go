// SPDX-FileCopyrightText: 2026 The Linux Foundation
// SPDX-License-Identifier: Apache-2.0

package pfcpiface

import (
	"context"
	"errors"
	"net"
	"testing"

	"github.com/wmnsk/go-pfcp/ie"
)

// A PDR whose application ID's stored PFD carries a different ID is
// rejected with an error; it used to exit the process.
func TestParseApplicationIDRejectsAMismatchedPFD(t *testing.T) {
	appPFDs := map[string]appPFD{
		"app-1": {appID: "app-2", flowDescs: []string{"permit out ip from 10.0.0.0/8 to assigned"}},
	}

	var p pdr

	err := p.parseApplicationID(ie.NewApplicationID("app-1"), appPFDs)
	if !errors.Is(err, errInvalidArgument) {
		t.Fatalf("parseApplicationID = %v, want an invalid-argument error", err)
	}
}

// countingDP counts the rule batches sent to it.
type countingDP struct {
	fakeDP
	sent int
}

func (d *countingDP) SendMsgToUPF(upfMsgType, PacketForwardingRules, PacketForwardingRules) uint8 {
	d.sent++

	return 1
}

// sim returns an error, having sent nothing, for a mode that neither creates
// nor deletes sessions; it used to exit the process after building the first
// session's rules.
func TestSimRejectsAModeThatNeitherCreatesNorDeletes(t *testing.T) {
	dp := &countingDP{}
	u := &upf{Datapath: dp, accessIP: net.ParseIP("192.168.0.1"), coreIP: net.ParseIP("10.0.10.1")}
	info := &SimModeInfo{
		MaxSessions: 1,
		StartUEIP:   net.ParseIP("16.0.0.1"),
		StartENBIP:  net.ParseIP("11.1.1.129"),
		StartAUPFIP: net.ParseIP("13.1.1.199"),
		N9AppIP:     net.ParseIP("9.9.9.9"),
		StartN3TEID: "0x30000000",
		StartN9TEID: "0x90000000",
	}

	err := u.sim(context.Background(), simModeDisable, info)
	if !errors.Is(err, errUnsupported) {
		t.Fatalf("sim(disable) = %v, want an unsupported error", err)
	}

	if dp.sent != 0 {
		t.Fatalf("sim(disable) sent %d rule batches, want 0", dp.sent)
	}

	if err := u.sim(context.Background(), simModeCreate, info); err != nil {
		t.Fatalf("sim(create) = %v", err)
	}

	if dp.sent != 1 {
		t.Fatalf("sim(create) sent %d rule batches, want 1", dp.sent)
	}
}

// main cancels Run's context on SIGINT or SIGTERM, before Run starts, so a
// simulation has to stop on it: the signal no longer kills the process.
func TestSimStopsWhenItsContextIsCancelled(t *testing.T) {
	dp := &countingDP{}
	u := &upf{Datapath: dp, accessIP: net.ParseIP("192.168.0.1"), coreIP: net.ParseIP("10.0.10.1")}
	info := &SimModeInfo{
		MaxSessions: 3,
		StartUEIP:   net.ParseIP("16.0.0.1"),
		StartENBIP:  net.ParseIP("11.1.1.129"),
		StartAUPFIP: net.ParseIP("13.1.1.199"),
		N9AppIP:     net.ParseIP("9.9.9.9"),
		StartN3TEID: "0x30000000",
		StartN9TEID: "0x90000000",
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if err := u.sim(ctx, simModeCreate, info); !errors.Is(err, context.Canceled) {
		t.Fatalf("sim with a cancelled context = %v, want context.Canceled", err)
	}

	if dp.sent != 0 {
		t.Fatalf("sim with a cancelled context sent %d rule batches, want 0", dp.sent)
	}
}
