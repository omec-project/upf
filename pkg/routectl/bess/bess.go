// SPDX-FileCopyrightText: 2026 The Linux Foundation
// SPDX-License-Identifier: Apache-2.0

// Package bess is the route controller's datapath on BESS: it implements
// routectl.Datapath over BESS's gRPC API.
//
// Each interface has an IPLookup module, <iface>Routes, whose gates lead to
// one Update module per next hop, <iface>RoutesDstMAC<MAC>, which sets the
// destination MAC and leads to <iface>Merge. The drop gate, MaxGates-1,
// leads to <iface>bad_route. Read reports a route only if its whole path is
// right, and Apply builds missing paths before it points routes at them.
// The rules are in section 4 of plans/route-control-go.md.
package bess

import (
	"context"
	"errors"
	"fmt"
	"time"

	pb "github.com/omec-project/upf-epc/pfcpiface/bess_pb"
	"github.com/omec-project/upf-epc/pkg/routectl"
	"google.golang.org/grpc"
	"google.golang.org/grpc/connectivity"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
)

const (
	// maxGates is BESS's MAX_GATES.
	maxGates = 8192
	// dropGate is the gate conf/ports.py connects to <iface>bad_route.
	dropGate = maxGates - 1
	// lastNextHopGate is the highest gate a next hop may have.
	lastNextHopGate = dropGate - 1

	// The IPLookup commands the adapter uses.
	cmdDump  = "dump"
	cmdApply = "apply"

	errnoNoEntry      = 2  // ENOENT
	errnoExists       = 17 // EEXIST
	errnoNotSupported = 95 // ENOTSUP
)

// DefaultTimeout bounds each BESS call.
const DefaultTimeout = 5 * time.Second

// ErrOldBESS is returned by CheckVersion when bessd lacks the IPLookup
// commands the adapter needs.
var ErrOldBESS = errors.New("bessd has no IPLookup dump or apply command: the bess image is older than the pfcp image")

// Adapter implements routectl.Datapath on BESS. It is not safe for
// concurrent use: a reconciler calls Read and then Apply, one at a time.
type Adapter struct {
	client  pb.BESSControlClient
	timeout time.Duration

	// read is what the last Read found, which the next Apply works from.
	read map[string]*ifaceState
}

var _ routectl.Datapath = (*Adapter)(nil)

// New returns an adapter that programs BESS through client.
func New(client pb.BESSControlClient) *Adapter {
	return &Adapter{client: client, timeout: DefaultTimeout}
}

// Dial opens a gRPC client to bessd at addr. A channel that loses its
// connection goes to IDLE and connects again only when asked, so Dial keeps
// asking until ctx is done or the client is closed; that is what brings the
// channel back after bessd restarts, with no call needed to wake it.
func Dial(ctx context.Context, addr string) (*grpc.ClientConn, error) {
	conn, err := grpc.NewClient(addr,
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithIdleTimeout(0))
	if err != nil {
		return nil, fmt.Errorf("creating the BESS gRPC client for %s: %w", addr, err)
	}

	conn.Connect()

	go func() {
		for {
			s := conn.GetState()

			switch s {
			case connectivity.Shutdown:
				return
			case connectivity.Idle:
				conn.Connect()
			}

			if !conn.WaitForStateChange(ctx, s) {
				return
			}
		}
	}()

	return conn, nil
}

// CheckVersion checks that bessd has the IPLookup commands the adapter
// needs, by calling dump, and apply with an empty batch, on iface's route
// module. It returns ErrOldBESS if bessd doesn't know them.
func (a *Adapter) CheckVersion(ctx context.Context, iface string) error {
	dump := &pb.IPLookupCommandDumpResponse{}
	if err := a.command(ctx, routesModule(iface), cmdDump, &pb.EmptyArg{}, dump); err != nil {
		return versionError(err)
	}

	apply := &pb.IPLookupCommandApplyResponse{}
	if err := a.command(ctx, routesModule(iface), cmdApply, &pb.IPLookupCommandApplyArg{}, apply); err != nil {
		return versionError(err)
	}

	return nil
}

func versionError(err error) error {
	if errnoOf(err) == errnoNotSupported {
		return fmt.Errorf("%w (%w)", ErrOldBESS, err)
	}

	return err
}

// Error is an error BESS returned in a response.
type Error struct {
	Op   string
	Code int32
	Msg  string
}

func (e *Error) Error() string {
	return fmt.Sprintf("%s: %s (errno %d)", e.Op, e.Msg, e.Code)
}

// errnoOf returns the errno of a BESS error, or 0.
func errnoOf(err error) int32 {
	if e, ok := errors.AsType[*Error](err); ok {
		return e.Code
	}

	return 0
}

// check turns a BESS response error into an error, or nil.
func check(op string, e *pb.Error) error {
	if e.GetCode() == 0 {
		return nil
	}

	return &Error{Op: op, Code: e.GetCode(), Msg: e.GetErrmsg()}
}

// command runs cmd on module with arg, and unmarshals the response into out
// if out is not nil.
func (a *Adapter) command(ctx context.Context, module, cmd string, arg, out proto.Message) error {
	op := module + " " + cmd

	data, err := anypb.New(arg)
	if err != nil {
		return fmt.Errorf("%s: %w", op, err)
	}

	ctx, cancel := context.WithTimeout(ctx, a.timeout)
	defer cancel()

	resp, err := a.client.ModuleCommand(ctx, &pb.CommandRequest{Name: module, Cmd: cmd, Arg: data})
	if err != nil {
		return fmt.Errorf("%s: %w", op, err)
	}

	if err := check(op, resp.Error); err != nil {
		return err
	}

	if out != nil {
		if err := resp.Data.UnmarshalTo(out); err != nil {
			return fmt.Errorf("%s: %w", op, err)
		}
	}

	return nil
}

// call runs one graph RPC with the adapter's timeout.
func call[Req, Resp any](ctx context.Context, a *Adapter, rpc func(context.Context, Req, ...grpc.CallOption) (Resp, error), req Req) (Resp, error) {
	ctx, cancel := context.WithTimeout(ctx, a.timeout)
	defer cancel()

	return rpc(ctx, req)
}
