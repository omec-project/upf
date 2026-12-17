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
	"google.golang.org/grpc/backoff"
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
	serveRecordingBESS(t, lis, rec)

	return rec, lis.Addr().String()
}

// serveRecordingBESS serves rec on lis until the test ends or the returned function
// stops it, whichever comes first.
func serveRecordingBESS(t *testing.T, lis net.Listener, rec *commandRecordingBESS) (stop func()) {
	t.Helper()

	srv := grpc.NewServer()
	pb.RegisterBESSControlServer(srv, rec)

	served := make(chan error, 1)

	go func() { served <- srv.Serve(lis) }()

	stop = sync.OnceFunc(func() {
		srv.Stop()

		if err := <-served; err != nil {
			t.Errorf("recording BESS: %v", err)
		}
	})
	t.Cleanup(stop)

	return stop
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

// After bessd restarts, the connection to it must get back to READY by itself. gRPC's
// pick_first turns a READY connection whose transport fails into IDLE, and leaves it there
// until something asks it to connect. IsConnected only reads the state, so the agent would
// refuse every Association Setup until some other RPC happened to wake the connection.
func TestTheBESSConnectionReconnectsAfterBESSRestarts(t *testing.T) {
	var lc net.ListenConfig

	lis, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}

	addr := lis.Addr().String()
	stop := serveRecordingBESS(t, lis, &commandRecordingBESS{})

	// Short reconnect backoff, so that the test needs no wait of gRPC's default second.
	opts := append(bessDialOptions(), grpc.WithConnectParams(grpc.ConnectParams{
		Backoff:           backoff.Config{BaseDelay: 10 * time.Millisecond, Multiplier: 1.6, MaxDelay: 100 * time.Millisecond},
		MinConnectTimeout: time.Second,
	}))

	conn, err := grpc.NewClient(addr, opts...)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	go keepBESSConnected(conn)

	b := &bess{addr: addr, conn: conn, client: pb.NewBESSControlClient(conn)}

	waitForBESSState(t, b, true, "before bessd stopped")

	stop()
	waitForBESSState(t, b, false, "after bessd stopped")

	lis, err = lc.Listen(t.Context(), "tcp", addr)
	if err != nil {
		t.Fatalf("listen again on %s: %v", addr, err)
	}

	serveRecordingBESS(t, lis, &commandRecordingBESS{})
	waitForBESSState(t, b, true, "after bessd restarted")
}

// waitForBESSState waits up to 5 seconds for IsConnected to return connected.
func waitForBESSState(t *testing.T, b *bess, connected bool, when string) {
	t.Helper()

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	for {
		// Read the state before IsConnected: a change in between then either satisfies
		// IsConnected or makes WaitForStateChange return at once. Read after, a change to
		// READY in between would have the loop wait for the connection to leave READY.
		state := b.conn.GetState()
		if b.IsConnected(nil) == connected {
			return
		}

		if !b.conn.WaitForStateChange(ctx, state) {
			t.Fatalf("%s: datapath connected is %v, want %v; state stuck at %v",
				when, !connected, connected, state)
		}
	}
}
