// SPDX-FileCopyrightText: 2026 Forsway Scandinavia AB
// SPDX-License-Identifier: Apache-2.0

package pfcpiface

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	pb "github.com/omec-project/upf-epc/pfcpiface/bess_pb"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
)

// concurrentReadsStub blocks each read until all three module reads are in flight at
// once, then answers. A ReadUsage that reads the modules one after another can never
// get all three in flight: the first read waits for the others, the deadline expires,
// and the read fails. The stub's flip answers at once, as the real flip does.
type concurrentReadsStub struct {
	pb.BESSControlClient
	mu      sync.Mutex
	entered map[string]bool
	release chan struct{}
	once    sync.Once
}

func (s *concurrentReadsStub) ModuleCommand(
	ctx context.Context, req *pb.CommandRequest, _ ...grpc.CallOption,
) (*pb.CommandResponse, error) {
	if req.Cmd == "flip" {
		data, err := anypb.New(&pb.FlowMeasureFlipResponse{OldFlag: 1})
		if err != nil {
			return nil, err
		}

		return &pb.CommandResponse{Data: data}, nil
	}

	if req.Cmd != "read" {
		return nil, fmt.Errorf("unexpected module command %q on %q", req.Cmd, req.Name)
	}

	s.mu.Lock()
	if s.entered == nil {
		s.entered = map[string]bool{}
	}
	s.entered[req.Name] = true
	if len(s.entered) == 3 {
		s.once.Do(func() { close(s.release) })
	}
	s.mu.Unlock()

	select {
	case <-s.release:
	case <-ctx.Done():
		return nil, ctx.Err()
	}

	var msg proto.Message
	switch req.Name {
	case PreQosFlowMeasure:
		msg = &pb.FlowMeasureReadResponse{Statistics: []*pb.FlowMeasureReadResponse_Statistic{
			statsTestStatistic(statsTestULPDR, 12, 12600),
		}}
	case PostUlQosFlowMeasure:
		msg = &pb.FlowMeasureReadResponse{Statistics: []*pb.FlowMeasureReadResponse_Statistic{
			statsTestStatistic(statsTestULPDR, 11, 11000),
		}}
	case PostDlQosFlowMeasure:
		msg = &pb.FlowMeasureReadResponse{Statistics: []*pb.FlowMeasureReadResponse_Statistic{
			statsTestStatistic(statsTestDLPDR, 8, 8400),
		}}
	default:
		return nil, fmt.Errorf("unexpected module command %q on %q", req.Cmd, req.Name)
	}

	data, err := anypb.New(msg)
	if err != nil {
		return nil, err
	}

	return &pb.CommandResponse{Data: data}, nil
}

// The three flow-measure reads share one deadline, so they must run at once: read
// sequentially, the last module's read starts only after the first two have taken
// their share of the deadline, and at a 1s poll the uplink read misses the 800 ms
// deadline every time. With the reads concurrent, all three finish inside it.
func TestReadUsageReadsAllModulesConcurrently(t *testing.T) {
	stub := &concurrentReadsStub{release: make(chan struct{})}
	b := &bess{client: stub}

	ctx, cancel := context.WithTimeout(context.Background(), 800*time.Millisecond)
	defer cancel()

	counts, err := b.ReadUsage(ctx)
	if err != nil {
		t.Fatalf("ReadUsage: %v", err)
	}

	if counts.preQos == nil || counts.postUL == nil || counts.postDL == nil {
		t.Fatalf("ReadUsage returned nil tables: preQos=%v postUL=%v postDL=%v",
			counts.preQos != nil, counts.postUL != nil, counts.postDL != nil)
	}

	if got := counts.postUL[flowMeasureKey{statsTestFSEID, statsTestULPDR}]; got == nil || got.TotalBytes != 11000 {
		t.Fatalf("postUL uplink row = %+v, expected 11000 bytes", got)
	}
}
