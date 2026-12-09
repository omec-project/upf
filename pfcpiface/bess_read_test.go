// SPDX-FileCopyrightText: 2026 The Linux Foundation
// SPDX-License-Identifier: Apache-2.0

package pfcpiface

import (
	"context"
	"testing"

	pb "github.com/omec-project/upf-epc/pfcpiface/bess_pb"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
)

// largeFlowMeasureRead is a FlowMeasure read of the given number of flows, each with
// both histograms filled in, as BESS returns them.
func largeFlowMeasureRead(flows int) *pb.FlowMeasureReadResponse {
	hist := func() *pb.FlowMeasureReadResponse_Statistic_Histogram {
		return &pb.FlowMeasureReadResponse_Statistic_Histogram{
			Count:              12,
			ResolutionNs:       1000,
			MinNs:              3000,
			AvgNs:              5000,
			MaxNs:              90000,
			TotalNs:            60000,
			PercentileValuesNs: []uint64{4000, 7000, 9000},
		}
	}

	resp := &pb.FlowMeasureReadResponse{}
	for i := range flows {
		resp.Statistics = append(resp.Statistics, &pb.FlowMeasureReadResponse_Statistic{
			Fseid:        uint64(i + 1),
			Pdr:          uint64(i),
			Latency:      hist(),
			Jitter:       hist(),
			TotalPackets: 12,
			TotalBytes:   12 * 1400,
		})
	}

	return resp
}

// A FlowMeasure read clears the table before BESS replies, so a response the agent
// refused would lose that interval's usage counts. The agent takes one of 80,000
// flows, which is over gRPC's 4 MiB default.
func TestReadFlowMeasurementTakesLargeResponses(t *testing.T) {
	rec, addr := startRecordingBESS(t)

	const flows = 80_000

	read := largeFlowMeasureRead(flows)
	if size := proto.Size(read); size <= 4<<20 {
		t.Fatalf("the read is %d bytes, not over gRPC's 4 MiB default", size)
	}

	data, err := anypb.New(read)
	if err != nil {
		t.Fatalf("anypb.New: %v", err)
	}

	rec.readResponse = data

	b := &bess{addr: addr}
	if setupErr := b.SetUpfInfo(&upf{}, &Conf{}); setupErr != nil {
		t.Fatalf("SetUpfInfo: %v", setupErr)
	}
	t.Cleanup(b.Exit)

	stats, err := b.readFlowMeasurement(context.Background(), PreQosFlowMeasure, 1, false, sessionStatsQuantiles)
	if err != nil {
		t.Fatalf("readFlowMeasurement: %v", err)
	}

	if got := len(stats.GetStatistics()); got != flows {
		t.Errorf("read %d flows, want %d", got, flows)
	}
}
