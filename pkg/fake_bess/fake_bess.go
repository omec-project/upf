// SPDX-License-Identifier: Apache-2.0
// Copyright 2022 Open Networking Foundation

package fake_bess

import (
	"context"
	"net"

	"github.com/omec-project/upf-epc/pfcpiface/bess_pb"
	"google.golang.org/grpc"
)

const msgUnexpectedMessageType = "unexpected message type"

type FakeBESS struct {
	grpcServer *grpc.Server
	service    *fakeBessService
}

// NewFakeBESS creates a new fake BESS gRPC server. Its modules can be programmed in the same way
// as the real BESS and keep track of their state.
//
// The gRPC server is made here, not in Serve, so Stop is safe at any time: a
// Serve after Stop returns grpc.ErrServerStopped.
func NewFakeBESS() *FakeBESS {
	b := &FakeBESS{
		service:    newFakeBESSService(),
		grpcServer: grpc.NewServer(),
	}
	bess_pb.RegisterBESSControlServer(b.grpcServer, b.service)

	return b
}

// DeclareFarLookupValues makes farLookup declare n values per rule, as a pipeline of another
// release would, so a FAR of any other width is refused the way BESS refuses it. Call it
// before the agent writes its first FAR: like BESS, it does not touch rules already stored.
func (b *FakeBESS) DeclareFarLookupValues(n int) {
	b.service.mtx.Lock()
	defer b.service.mtx.Unlock()

	b.service.farValues = n
	if m, ok := b.service.modules[farLookupModuleName].(*exactMatchModule); ok {
		m.mutex.Lock()
		m.values = n
		m.mutex.Unlock()
	}
}

// Run starts and runs the BESS gRPC server on the given address. Blocking until Stop is called.
func (b *FakeBESS) Run(address string) error {
	var lc net.ListenConfig
	listener, err := lc.Listen(context.Background(), "tcp", address)
	if err != nil {
		return err
	}

	return b.Serve(listener)
}

// Serve runs the BESS gRPC server on listener. Blocking until Stop is called.
func (b *FakeBESS) Serve(listener net.Listener) error {
	return b.grpcServer.Serve(listener)
}

// Stop the BESS gRPC server.
func (b *FakeBESS) Stop() {
	b.grpcServer.Stop()
}

// RefuseNextPdrAdd has the datapath decline the next add of the PDR with the given ID,
// as a module whose table is full does: the RPC succeeds and its response carries the
// error. Later adds of the PDR are taken as usual.
func (b *FakeBESS) RefuseNextPdrAdd(pdrID uint32) {
	b.service.refuseNextPdrAdd(pdrID)
}

// PdrAddHistory returns every PDR add the datapath took, in order, including those of
// rules removed since -- which is what tells a test a rule was programmed at all.
func (b *FakeBESS) PdrAddHistory() []FakePdr {
	return b.service.pdrAddHistory()
}

func (b *FakeBESS) GetPdrTableEntries() (entries map[uint32][]FakePdr) {
	entries = make(map[uint32][]FakePdr)
	msgs := b.service.GetModuleState(pdrLookupModuleName)
	for _, m := range msgs {
		e, ok := m.(*bess_pb.WildcardMatchCommandAddArg)
		if !ok {
			panic(msgUnexpectedMessageType)
		}
		pdr := UnmarshalPdr(e)
		entries[pdr.PdrID] = append(entries[pdr.PdrID], pdr)
	}

	return
}

func (b *FakeBESS) GetFarTableEntries() (entries map[uint32]FakeFar) {
	entries = make(map[uint32]FakeFar)
	msgs := b.service.GetModuleState(farLookupModuleName)
	for _, m := range msgs {
		e, ok := m.(*bess_pb.ExactMatchCommandAddArg)
		if !ok {
			panic(msgUnexpectedMessageType)
		}
		far := UnmarshalFar(e)
		entries[far.FarID] = far
	}
	return
}

// Session QERs are missing a QerID and are therefore returned as a slice, not map.
func (b *FakeBESS) GetSessionQerTableEntries() (entries []FakeQer) {
	msgs := b.service.GetModuleState(sessionQerModuleName)
	for _, m := range msgs {
		e, ok := m.(*bess_pb.QosCommandAddArg)
		if !ok {
			panic(msgUnexpectedMessageType)
		}
		entries = append(entries, UnmarshalSessionQer(e))
	}
	return
}

func (b *FakeBESS) GetAppQerTableEntries() (entries []FakeQer) {
	msgs := b.service.GetModuleState(appQerModuleName)
	for _, m := range msgs {
		e, ok := m.(*bess_pb.QosCommandAddArg)
		if !ok {
			panic(msgUnexpectedMessageType)
		}
		entries = append(entries, UnmarshalAppQer(e))
	}
	return
}
