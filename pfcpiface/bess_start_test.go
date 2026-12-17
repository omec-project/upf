// SPDX-FileCopyrightText: 2026 Forsway Scandinavia AB
// SPDX-License-Identifier: Apache-2.0

package pfcpiface

import (
	"context"
	"net"
	"slices"
	"sync"
	"testing"
	"time"

	pb "github.com/omec-project/upf-epc/pfcpiface/bess_pb"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/types/known/anypb"
)

// commandRecordingBESS is a BESS gRPC server that accepts every module command and
// records which module was sent which command. It answers a read with readResponse,
// if set.
type commandRecordingBESS struct {
	pb.UnimplementedBESSControlServer

	mu           sync.Mutex
	commands     []string
	readResponse *anypb.Any
}

func (s *commandRecordingBESS) ModuleCommand(
	_ context.Context, req *pb.CommandRequest,
) (*pb.CommandResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.commands = append(s.commands, req.GetName()+" "+req.GetCmd())

	if req.GetArg().MessageIs(&pb.FlowMeasureCommandReadArg{}) {
		return &pb.CommandResponse{Data: s.readResponse}, nil
	}

	return &pb.CommandResponse{}, nil
}

func (s *commandRecordingBESS) sent() []string {
	s.mu.Lock()
	defer s.mu.Unlock()

	return slices.Clone(s.commands)
}

// startRecordingBESS serves a commandRecordingBESS on a local port for the rest
// of the test, and returns it with its address.
func startRecordingBESS(t *testing.T) (*commandRecordingBESS, string) {
	t.Helper()

	var lc net.ListenConfig

	lis, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}

	rec := &commandRecordingBESS{}
	srv := grpc.NewServer()
	pb.RegisterBESSControlServer(srv, rec)

	served := make(chan error, 1)

	go func() { served <- srv.Serve(lis) }()

	t.Cleanup(func() {
		srv.Stop()

		if err := <-served; err != nil {
			t.Errorf("recording BESS: %v", err)
		}
	})

	return rec, lis.Addr().String()
}

// A pfcp-agent clears the datapath when it starts. bessd runs in its own container, so it
// can outlive a restart of the agent; its gtpuPathMonitoring module has to be cleared
// with the rest, or it goes on monitoring the gNBs of sessions the agent no longer has.
func TestSetUpfInfoClearsPathMonitoringOnStart(t *testing.T) {
	rec, addr := startRecordingBESS(t)

	b := &bess{addr: addr}
	if err := b.SetUpfInfo(&upf{}, &Conf{EnableGtpuPathMonitoring: true}); err != nil {
		t.Fatalf("SetUpfInfo: %v", err)
	}
	t.Cleanup(b.Exit)

	if sent := rec.sent(); !slices.Contains(sent, "gtpuPathMonitoring clear") {
		t.Errorf("SetUpfInfo did not clear gtpuPathMonitoring; module commands sent: %v", sent)
	}

	if !b.pathMonitoring {
		t.Error("SetUpfInfo did not enable path monitoring")
	}
}

// Without path monitoring configured, the module may not exist, so nothing is sent to it.
func TestSetUpfInfoLeavesPathMonitoringAloneWhenDisabled(t *testing.T) {
	rec, addr := startRecordingBESS(t)

	b := &bess{addr: addr}
	if err := b.SetUpfInfo(&upf{}, &Conf{}); err != nil {
		t.Fatalf("SetUpfInfo: %v", err)
	}
	t.Cleanup(b.Exit)

	sent := rec.sent()
	if !slices.Contains(sent, "pdrLookup clear") {
		t.Fatalf("SetUpfInfo did not reach the datapath; module commands sent: %v", sent)
	}

	if slices.Contains(sent, "gtpuPathMonitoring clear") {
		t.Errorf("SetUpfInfo cleared gtpuPathMonitoring with path monitoring disabled; sent: %v", sent)
	}
}

// A connection to BESS that has had no RPCs for a while must stay READY. Otherwise gRPC
// puts it into IDLE, IsConnected reports the datapath down although bessd runs, and every
// SMF that then associates is refused. The test puts a short idle timeout ahead of the
// agent's options, which win over it only if they turn idle mode off, so it needs no
// wait of gRPC's default 30 minutes.
func TestTheBESSConnectionStaysConnectedWithoutRPCs(t *testing.T) {
	_, addr := startRecordingBESS(t)

	const idleTimeout = 50 * time.Millisecond

	opts := append([]grpc.DialOption{grpc.WithIdleTimeout(idleTimeout)}, bessDialOptions()...)

	conn, err := grpc.NewClient(addr, opts...)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	b := &bess{addr: addr, conn: conn, client: pb.NewBESSControlClient(conn)}

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	if _, err := b.client.ModuleCommand(ctx, &pb.CommandRequest{Name: "pdrLookup", Cmd: "clear"}); err != nil {
		t.Fatalf("ModuleCommand: %v", err)
	}

	if !b.IsConnected(nil) {
		t.Fatalf("datapath reported down right after an RPC; state %v", conn.GetState())
	}

	time.Sleep(10 * idleTimeout)

	if !b.IsConnected(nil) {
		t.Errorf("datapath reported down after %v without RPCs; state %v", 10*idleTimeout, conn.GetState())
	}
}
