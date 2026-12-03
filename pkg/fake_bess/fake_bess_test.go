// SPDX-FileCopyrightText: 2026 Forsway Scandinavia AB
// SPDX-License-Identifier: Apache-2.0

package fake_bess

import (
	"context"
	"syscall"
	"testing"

	"github.com/omec-project/upf-epc/pfcpiface/bess_pb"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
)

func intField(v uint64) *bess_pb.FieldData {
	return &bess_pb.FieldData{Encoding: &bess_pb.FieldData_ValueInt{ValueInt: v}}
}

// The value a FAR carries into the datapath is not the PFCP Apply Action. The agent
// translates the action into the gate the farLookup module switches on, and that is what
// lands in the table and what comes back out of it.

// farAddArg is the shape addFAR writes: two key fields, then the action followed by the
// tunnel values.
func farAddArg(action uint64) *bess_pb.ExactMatchCommandAddArg {
	return &bess_pb.ExactMatchCommandAddArg{
		Fields: []*bess_pb.FieldData{intField(1), intField(0xC0FFEE)},
		Values: []*bess_pb.FieldData{
			intField(action),
			intField(0), intField(0), intField(0), intField(0), intField(0),
			intField(0), // fwd_action, which the lawful-interception pipeline adds
		},
	}
}

func TestAFarReportsTheActionTheDatapathWasGiven(t *testing.T) {
	for _, tc := range []struct {
		name                     string
		action                   uint64
		drops, forwards, buffers bool
	}{
		{name: "forwards downlink", action: 0, forwards: true},
		{name: "forwards uplink", action: 1, forwards: true},
		{name: "drops", action: 2, drops: true},
		{name: "notifies", action: 4, buffers: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			far := UnmarshalFar(farAddArg(tc.action))

			if got := far.Drops(); got != tc.drops {
				t.Errorf("Drops() = %v for action %d, expected %v", got, tc.action, tc.drops)
			}

			if got := far.Forwards(); got != tc.forwards {
				t.Errorf("Forwards() = %v for action %d, expected %v", got, tc.action, tc.forwards)
			}

			if got := far.Buffers(); got != tc.buffers {
				t.Errorf("Buffers() = %v for action %d, expected %v", got, tc.action, tc.buffers)
			}
		})
	}
}

// A test reads the tables on its own goroutine while the agent programs them from a gRPC
// handler on another, and the PFCP round trip between the two is a socket -- which is not
// an ordering the race detector can see. So the read has to take its copy under the same
// lock the handler writes under, and the copy has to be a real one: an add that matches
// an entry already there resets and rewrites that message in place.

// pdrAddArg is the shape addPDR writes: eight match values with their masks, and the
// five rule values behind them, of which the first is the PDR ID.
func pdrAddArg(pdrID uint64) *anypb.Any {
	values := make([]*bess_pb.FieldData, 0, 8)
	masks := make([]*bess_pb.FieldData, 0, 8)

	for i := 0; i < 8; i++ {
		values = append(values, intField(pdrID))
		masks = append(masks, intField(0xFFFFFFFF))
	}

	arg, err := anypb.New(&bess_pb.WildcardMatchCommandAddArg{
		Gate:     1,
		Priority: 1,
		Values:   values,
		Masks:    masks,
		Valuesv: []*bess_pb.FieldData{
			intField(pdrID), intField(0xC0FFEE), intField(0), intField(0), intField(0),
		},
	})
	if err != nil {
		panic(err)
	}

	return arg
}

func TestTheTablesCanBeReadWhileTheyAreBeingProgrammed(t *testing.T) {
	const rounds = 200

	b := NewFakeBESS()

	programmed := make(chan struct{})

	go func() {
		defer close(programmed)

		for i := 0; i < rounds; i++ {
			// Half the adds repeat an earlier key, which is the path that rewrites a
			// stored message rather than appending a new one.
			_, err := b.service.ModuleCommand(context.Background(), &bess_pb.CommandRequest{
				Name: pdrLookupModuleName,
				Cmd:  addCmd,
				Arg:  pdrAddArg(uint64(i % (rounds / 2))),
			})
			if err != nil {
				t.Errorf("programming the PDR table failed: %v", err)
				return
			}
		}
	}()

	// Wait for the writer even when an assertion returns early, so a failure is
	// reported as itself rather than as a Fail after the test has completed.
	defer func() { <-programmed }()

	// Keep reading until the writer is done. A fixed number of reads finishes long
	// before the adds do, so it never overlaps the second half of them -- which is the
	// half that rewrites entries in place rather than appending new ones.
	for done := false; !done; {
		select {
		case <-programmed:
			done = true
		default:
		}

		for id, entries := range b.GetPdrTableEntries() {
			// Read a field of every entry, which is what a caller does with them. The
			// assertion is what makes this a real read; the detector is what the test
			// is for.
			for _, e := range entries {
				if e.PdrID != id {
					t.Errorf("entry under key %d reports PDR ID %d", id, e.PdrID)
					return
				}
			}
		}
	}
}

// TestAFarWithTheWrongValueCountIsRefused: the datapath refuses a FAR whose value count is not
// farLookup's, and the fake does too, in the same shape: a successful RPC whose
// CommandResponse carries EINVAL. The agent reads that as a refusal and rejects the session;
// a gRPC error it would read as a request that did not complete, and answer accepted.
func TestAFarWithTheWrongValueCountIsRefused(t *testing.T) {
	b := NewFakeBESS()

	add := func(em *bess_pb.ExactMatchCommandAddArg) (*bess_pb.CommandResponse, error) {
		arg, err := anypb.New(em)
		if err != nil {
			t.Fatal(err)
		}

		return b.service.ModuleCommand(context.Background(), &bess_pb.CommandRequest{
			Name: farLookupModuleName, Cmd: addCmd, Arg: arg,
		})
	}

	if resp, err := add(farAddArg(0)); err != nil || resp.GetError() != nil {
		t.Fatalf("a seven-value FAR was refused: %v %v", err, resp.GetError())
	}

	six := farAddArg(0)
	six.Values = six.Values[:6]
	resp, err := add(six)
	if err != nil {
		t.Fatalf("the refusal came back as a failed RPC, which the agent reads as accepted: %v", err)
	}
	if got := resp.GetError().GetCode(); got != int32(syscall.EINVAL) {
		t.Errorf("a six-value FAR was answered with errno %d, want EINVAL (%d)", got, syscall.EINVAL)
	}
	if n := len(b.GetFarTableEntries()); n != 1 {
		t.Errorf("%d FARs stored, want the one accepted", n)
	}

	// A pipeline of another release declares another width, and then the agent's is the
	// one refused.
	b.DeclareFarLookupValues(6)
	if resp, err := add(farAddArg(1)); err != nil || resp.GetError().GetCode() != int32(syscall.EINVAL) {
		t.Errorf("a seven-value FAR against a six-value farLookup was answered %v %v, want EINVAL", resp.GetError(), err)
	}
}

// TestADeleteOfARuleNotHeldIsAnsweredAsBESSAnswersIt: deleting a rule the module does not
// hold is not a failed RPC in BESS. ExactMatch and WildcardMatch answer it with ENOENT in
// a successful response, which the agent's delete path takes as the state it asked for;
// Qos discards its table's answer and succeeds, and GtpuPathMonitoring logs the unknown
// address and succeeds. The fake answered all four with a gRPC NotFound, which the agent
// reads as a delete that did not complete.
func TestADeleteOfARuleNotHeldIsAnsweredAsBESSAnswersIt(t *testing.T) {
	b := NewFakeBESS()

	for _, tc := range []struct {
		module    string
		arg       proto.Message
		wantErrno int32
	}{
		{farLookupModuleName, &bess_pb.ExactMatchCommandDeleteArg{
			Fields: []*bess_pb.FieldData{intField(1), intField(0xC0FFEE)},
		}, int32(syscall.ENOENT)},
		{pdrLookupModuleName, &bess_pb.WildcardMatchCommandDeleteArg{
			Values: []*bess_pb.FieldData{intField(1)}, Masks: []*bess_pb.FieldData{intField(1)},
		}, int32(syscall.ENOENT)},
		{sessionQerModuleName, &bess_pb.QosCommandDeleteArg{
			Fields: []*bess_pb.FieldData{intField(1)},
		}, 0},
		{gtpuPathMonitoringModuleName, &bess_pb.GtpuPathMonitoringCommandAddDeleteArg{GnbIp: 0x0a000001}, 0},
	} {
		t.Run(tc.module, func(t *testing.T) {
			arg, err := anypb.New(tc.arg)
			if err != nil {
				t.Fatal(err)
			}

			resp, err := b.service.ModuleCommand(context.Background(), &bess_pb.CommandRequest{
				Name: tc.module, Cmd: deleteCmd, Arg: arg,
			})
			if err != nil {
				t.Fatalf("a delete of a rule not held came back as a failed RPC: %v", err)
			}
			if got := resp.GetError().GetCode(); got != tc.wantErrno {
				t.Errorf("answered with errno %d, want %d", got, tc.wantErrno)
			}
		})
	}
}
