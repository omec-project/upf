// SPDX-FileCopyrightText: 2026 Forsway Scandinavia AB
// SPDX-License-Identifier: Apache-2.0

package pfcpiface

import (
	"net"
	"testing"
	"time"

	"github.com/wmnsk/go-pfcp/ie"
	"github.com/wmnsk/go-pfcp/message"
)

// TS 29.244 clause 6.2.6.2.2: PSREI says that an association already existed for the node ID and
// that the sessions the request asked to retain were. This UPF never deletes them on a
// re-association, so it is set exactly when there was an earlier association to keep them from and
// the request asked: setting it otherwise tells the CP function it may act on sessions this UPF
// never had.
// testSMFNodeID is the node ID the association tests' control plane associates with.
const testSMFNodeID = "smf"

// requestSide names the subtests that associate by an Association Setup Request from the
// control plane, rather than by its response to the UPF's.
const requestSide = "request"

func TestPSREIIsSetOnlyForARetentionRequestThatReplacesAnAssociation(t *testing.T) {
	for _, tc := range []struct {
		name      string
		existing  bool // an association for the same node ID already exists on the connection
		otherNode bool // the existing association is another node ID's
		retention bool // the request carries PFCP Session Retention Information
		want      bool
	}{
		{"re-association asking for retention", true, false, true, true},
		{"re-association not asking", true, false, false, false},
		{"first association asking for retention", false, false, true, false},
		{"another node ID's association, asking for retention", true, true, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Connected, because the handler names the peer by its remote address.
			smf, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
			if err != nil {
				t.Fatalf("failed to create udp socket: %v", err)
			}
			t.Cleanup(func() { smf.Close() })
			c, err := net.DialUDP("udp", nil, smf.LocalAddr().(*net.UDPAddr))
			if err != nil {
				t.Fatalf("failed to connect udp socket: %v", err)
			}
			t.Cleanup(func() { c.Close() })
			p := &PFCPConn{Conn: c, upf: &upf{Datapath: &fakeDP{}}}
			p.nodeID.localIE = ie.NewNodeID("", "", "upf")
			if tc.existing {
				p.ts.remote = time.Now().Add(-time.Hour)
				p.nodeID.remote = testSMFNodeID
				if tc.otherNode {
					p.nodeID.remote = "another-smf"
				}
			}

			ies := []*ie.IE{ie.NewNodeID("", "", testSMFNodeID), ie.NewRecoveryTimeStamp(time.Now())}
			if tc.retention {
				ies = append(ies, ie.NewPFCPSessionRetentionInformation(nil))
			}
			reply, err := p.handleAssociationSetupRequest(message.NewAssociationSetupRequest(1, ies...))
			if err != nil {
				t.Fatalf("handling the association setup request: %v", err)
			}
			asres, ok := reply.(*message.AssociationSetupResponse)
			if !ok {
				t.Fatalf("reply is %T, want an Association Setup Response", reply)
			}
			cause, err := asres.Cause.Cause()
			if err != nil || cause != ie.CauseRequestAccepted {
				t.Fatalf("the association was not accepted: cause %d, %v", cause, err)
			}
			if got := asres.PFCPASRspFlags != nil && asres.PFCPASRspFlags.HasPSREI(); got != tc.want {
				t.Errorf("PSREI set %v, want %v", got, tc.want)
			}
		})
	}
}

// A peer numbers its requests from its own start. After another node associates on the
// connection, or the same one after a restart, a request can repeat the sequence number of
// one answered before, and answered from the cache it would be reported accepted without
// being applied. So those associations drop the kept responses; one from the same peer
// without a restart keeps them, for the requests it may still retransmit.
func TestAnAssociationFromAnotherOrRestartedPeerForgetsKeptResponses(t *testing.T) {
	started := time.Now().Add(-time.Hour)
	key := responseKey{msgType: message.MsgTypeSessionModificationRequest, localSEID: 1, seq: 2}

	for _, tc := range []struct {
		name   string
		node   string
		ts     time.Time
		forget bool
	}{
		{"same peer, same recovery time stamp", testSMFNodeID, started, false},
		{"same peer, restarted", testSMFNodeID, started.Add(time.Minute), true},
		{"another node", "another-smf", started, true},
	} {
		for _, side := range []string{requestSide, "response"} {
			t.Run(tc.name+", "+side, func(t *testing.T) {
				smf, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
				if err != nil {
					t.Fatalf("failed to create udp socket: %v", err)
				}
				t.Cleanup(func() { smf.Close() })
				c, err := net.DialUDP("udp", nil, smf.LocalAddr().(*net.UDPAddr))
				if err != nil {
					t.Fatalf("failed to connect udp socket: %v", err)
				}
				t.Cleanup(func() { c.Close() })
				p := &PFCPConn{Conn: c, upf: &upf{Datapath: &fakeDP{}}}
				p.nodeID.localIE = ie.NewNodeID("", "", "upf")
				p.nodeID.remote = testSMFNodeID
				p.ts.remote = started
				answer := message.NewSessionModificationResponse(0, 0, 0, 2, 0)
				p.responses.put(key, answer, time.Now())

				ies := []*ie.IE{ie.NewNodeID("", "", tc.node), ie.NewRecoveryTimeStamp(tc.ts)}
				if side == requestSide {
					_, err = p.handleAssociationSetupRequest(message.NewAssociationSetupRequest(1, ies...))
				} else {
					ies = append(ies, ie.NewCause(ie.CauseRequestAccepted))
					err = p.handleAssociationSetupResponse(message.NewAssociationSetupResponse(1, ies...))
				}
				if err != nil {
					t.Fatalf("the association was not set up: %v", err)
				}

				_, kept := p.responses.get(key, time.Now())
				if kept == tc.forget {
					t.Errorf("the kept response is still held: %v, want %v", kept, !tc.forget)
				}
			})
		}
	}
}

// A connection that another node took over measures that node's restarts against the
// node's own recovery time stamp, even when it is older than the last node's: A at 12:00,
// then B at 11:00, then B restarted at 11:30 forgets the responses kept for B before.
func TestARestartIsMeasuredAgainstTheNewNodesRecoveryTimeStamp(t *testing.T) {
	noon := time.Now().Add(-time.Hour)
	key := responseKey{msgType: message.MsgTypeSessionModificationRequest, localSEID: 1, seq: 2}

	for _, side := range []string{requestSide, "response"} {
		t.Run(side, func(t *testing.T) {
			smf, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
			if err != nil {
				t.Fatalf("failed to create udp socket: %v", err)
			}
			t.Cleanup(func() { smf.Close() })
			c, err := net.DialUDP("udp", nil, smf.LocalAddr().(*net.UDPAddr))
			if err != nil {
				t.Fatalf("failed to connect udp socket: %v", err)
			}
			t.Cleanup(func() { c.Close() })
			p := &PFCPConn{Conn: c, upf: &upf{Datapath: &fakeDP{}}}
			p.nodeID.localIE = ie.NewNodeID("", "", "upf")

			associate := func(node string, ts time.Time) {
				t.Helper()
				ies := []*ie.IE{ie.NewNodeID("", "", node), ie.NewRecoveryTimeStamp(ts)}
				var err error
				if side == requestSide {
					_, err = p.handleAssociationSetupRequest(message.NewAssociationSetupRequest(1, ies...))
				} else {
					ies = append(ies, ie.NewCause(ie.CauseRequestAccepted))
					err = p.handleAssociationSetupResponse(message.NewAssociationSetupResponse(1, ies...))
				}
				if err != nil {
					t.Fatalf("the association with %s was not set up: %v", node, err)
				}
			}

			associate(testSMFNodeID, noon)
			associate("another-smf", noon.Add(-time.Hour))
			p.responses.put(key, message.NewSessionModificationResponse(0, 0, 0, 2, 0), time.Now())
			associate("another-smf", noon.Add(-30*time.Minute))

			if _, kept := p.responses.get(key, time.Now()); kept {
				t.Error("the restarted node's response from before its restart is still held")
			}
		})
	}
}
