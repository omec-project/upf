// SPDX-FileCopyrightText: 2026 Forsway Scandinavia AB
// SPDX-License-Identifier: Apache-2.0

package pfcpiface

import (
	"encoding/binary"

	"github.com/omec-project/util/li/types"
	"github.com/omec-project/util/li/x2x3"
)

// Duplication is set per FAR, and a FAR may forward traffic that a task's detection
// criteria do not identify — the traffic of another PDR pointing at it, or of
// another transport port on the same PDR. Enabling duplication therefore collects a
// superset of what the criteria select, and this file drops the difference before
// delivery. Delivering it would be collection beyond the authorisation.
//
// It answers from the datapath's tag and the session's own rules wherever it can,
// and reads the packet for what the packet itself carries. The tag names the PDR the
// packet matched, so which of the session's rules a copy is of is never a question. A
// transport-port criterion is read from the packet whatever the rule pins: the rule is
// the one the session holds when the copy is decided, and the copy may have been teed
// under the one it replaced. The tag and the rules are already parsed and trusted; the
// packet is whatever the far end sent, so every read of it is bounds-checked and nothing
// is allocated from a length it carries.
//
// A copy that does not match is not lost content: it is content this element was
// never authorised to take. It is dropped silently, and specifically not reported
// as a delivery fault — see the reporting in lawfulintercept.go.

// copyFilter narrows the copies of one session's traffic to those a task's criteria
// identify. The criteria are conjunctive (TS 103 221-1 table 6.2.1.2-1), so a copy
// belongs to the task only where every criterion holds for it: it is of a PDR all of them
// select, and it passes every transport-port check.
type copyFilter struct {
	// all short-circuits the whole filter: every copy of the session's traffic
	// belongs to the task, so no copy needs deciding. Explicit rather than implied by
	// the other fields, because "nothing selected" must not silently mean "match
	// everything" — and a filter built without session state to resolve against has to
	// deliver, not discard.
	all bool
	// pdrs are the PDRs every criterion selects, by PDR ID, each with the transport-port
	// checks the packet has to settle for it: every transport-port criterion of the task,
	// whether it covers the PDR exactly or broadly. The datapath's tag names the PDR a copy
	// is of, so a copy of any other PDR — one sharing the FAR, or teed for another task or
	// by the SMF — is settled without reading it.
	pdrs map[uint32][]filterArm
	// uplink and downlink say whether the task selects any PDR of that direction, which is
	// whether a later fragment of it that this element cannot classify may be content the
	// task was owed.
	uplink   bool
	downlink bool
	// frags remembers what the initial fragment of each fragmented datagram was classified
	// as, so the datagram's later fragments — which carry no transport header — are
	// delivered or dropped with it rather than being dropped for not repeating it.
	//
	// A later fragment carries no ports, so the datapath may match it to another PDR than its
	// first fragment — a catch-all where the first matched one that pins a port — and its
	// tag names that PDR. So the decision is the datagram's, whatever PDR each fragment's tag
	// names, and every filter that decides copies at all keeps one.
	//
	// A pointer, because a copyFilter is held by value in a coveredTask and copied to every
	// caller: the memo has to be the same one for every worker deciding copies of the same
	// session under the same tasking. Nil only for a filter that delivers every copy.
	frags *fragmentMemo
}

// filterArm is one transport-port check.
type filterArm struct {
	proto uint8
	port  uint16
}

// filterFor resolves a task's criteria against one session. Copies of that
// session's traffic can then be decided from the result alone.
//
// It parses as it goes, which is right for a caller that has a task and nothing else.
// The shipping path does not: it holds criteria parsed when the tasking changed, and
// calls filterFrom directly — parsing here per copy was half the per-packet cost this
// filter exists to justify. A task with a criterion that does not parse selects
// nothing: dropping the criterion would select more than the task asks for.
func filterFor(task types.InterceptTask, sess PFCPSession) copyFilter {
	criteria, ok := parseAll(task)
	if !ok {
		return copyFilter{}
	}

	return filterFrom(criteria, sess, nil)
}

// filterFrom resolves already-parsed criteria against one session.
//
// onLoss reports a fragment discarded because this element had no classification for its
// datagram — the existing X3 content-loss condition. It is a parameter rather than reached
// through anything, because the only caller that has a reporting channel is the enabler, and
// a filter built without one (a test, or a shipper with no datapath) must still work.
func filterFrom(criteria []criterion, sess PFCPSession, onLoss func()) copyFilter {
	refs := selection(criteria, []PFCPSession{sess})
	if len(refs) == 0 {
		return copyFilter{}
	}

	// **Every transport-port criterion is checked against the packet, including where it covers
	// a PDR exactly.** Exactly is a statement about the PDR's rule as the session holds it now,
	// and a copy is decided after it was teed, from a queue: an Update PDR that re-pins the
	// port in between would otherwise have a copy of the old rule's traffic delivered under
	// the new rule's coverage. The packet carries its own ports, so they are read whatever the
	// rule says. What the packet does not carry, such as the tunnel an uplink copy arrived on
	// after decapsulation, is decided from the rule as it is now.
	var checks []filterArm
	for _, c := range criteria {
		if c.kind == types.TargetTCPPort || c.kind == types.TargetUDPPort {
			checks = append(checks, filterArm{proto: c.proto, port: c.port})
		}
	}
	checked := len(checks) > 0

	f := copyFilter{pdrs: make(map[uint32][]filterArm, len(refs))}
	for _, r := range refs {
		f.pdrs[r.pdrID] = checks
		if r.uplink {
			f.uplink = true
		} else {
			f.downlink = true
		}
	}

	// Every PDR of the session selected with nothing left to read is every copy of it.
	if !checked && len(refs) == len(sess.pdrs) {
		return copyFilter{all: true}
	}
	f.frags = newFragmentMemo(onLoss)

	return f
}

// unfiltered is the filter for a copy this element cannot resolve criteria for,
// which delivers everything. It is the behaviour from before criteria other than
// the session identity were supported, and the session identity covers a whole
// session in both directions in any case.
func unfiltered() copyFilter { return copyFilter{all: true} }

// trivial reports that every copy of the session's traffic belongs to the task, so
// no copy needs deciding. It is the common case — a task keyed by the session
// identity, or by an address, covers the whole session in both directions — and it
// is what keeps interception free of per-packet work where filtering has nothing to
// correct.
func (f copyFilter) trivial() bool { return f.all }

// matches reports whether a copy belongs to the task. pdrID is the PDR the datapath's
// tag says the packet matched. frame is the teed Ethernet frame.
//
// **A fragmented datagram is decided once, from the fragment that carries the transport
// header, and every later fragment follows that decision, whatever PDR its tag names.** A
// later fragment has no ports: the bytes at those offsets are payload, and the datapath
// matches it with ports of zero, so a PDR that pins a port does not take it and another,
// such as a catch-all on the same FAR, may. Deciding it by its own PDR, or by its own ports,
// would drop the rest of a datagram this element has just decided was authorised — an
// agency would receive the head of each datagram and nothing else, and downstream that is
// invisible, because the dropped copies never reach framing so the X3 sequence has no gap in
// it — or deliver the rest of one it has just refused.
func (f copyFilter) matches(action byte, pdrID uint32, frame []byte) bool {
	if f.trivial() {
		return true
	}

	checks, selected := f.pdrs[pdrID]
	uplink := isUplinkCopy(action)

	l3, ok := ueNetworkLayer(frame, isEncapsulatedCopy(action))
	var (
		key          fragKey
		offset       uint16
		more         bool
		fragmentRead bool
	)
	if ok {
		key, offset, more, fragmentRead = fragmentOf(l3, uplink)
	}
	if !fragmentRead {
		// Not a header this element can read. Only a selected PDR that leaves nothing to the
		// packet can take it: a copy that cannot be parsed is not one a port check can
		// confirm, and delivering on a guess is collection the warrant may not cover.
		return selected && len(checks) == 0
	}

	if offset != 0 {
		// A later fragment, whose ports are not in it.
		if matched, known := f.frags.decision(key); known {
			return matched
		}
		// No classification: the fragment arrived before the one carrying the transport
		// header, or the decision expired, or the memo was at its ceiling. A fragment of a PDR
		// this task selects with nothing to check is delivered, as it would be unfragmented.
		// Any other is discarded — and **reported** where the task selects anything in its
		// direction, because this element cannot tell whether it was authorised and a loss it
		// cannot see is the one thing this plane may not produce. A *known* non-match is not
		// reported: dropping those fragments is what the criteria asked for.
		//
		// Holding such a fragment until its first arrives is deliberately not done; see
		// lawfulintercept_fragment.go for why, and x2x3/CONFORMANCE.md, where the limit is
		// declared rather than left to be discovered.
		if selected && len(checks) == 0 {
			return true
		}
		if (uplink && f.uplink || !uplink && f.downlink) && f.frags != nil && f.frags.onLoss != nil {
			f.frags.onLoss()
		}

		return false
	}

	matched := selected && (len(checks) == 0 || portsMatch(l3, uplink, checks))
	if more {
		// The initial fragment of a fragmented datagram. It carries the transport header, so
		// it is decided normally — and the decision is remembered for the fragments that
		// follow, which carry none.
		f.frags.classify(key, matched)
	}

	return matched
}

// portsMatch reads the transport header of a datagram that carries one and compares it
// against every check.
func portsMatch(l3 []byte, uplink bool, checks []filterArm) bool {
	proto, transport, ok := transportOf(l3)
	if !ok {
		return false
	}

	src, dst, ok := portsOf(proto, transport)
	if !ok {
		return false
	}

	port := dst
	if uplink {
		port = src
	}

	for _, a := range checks {
		if proto != a.proto || port != a.port {
			return false
		}
	}

	return true
}

// ueNetworkLayer returns the target's own IP header inside a teed copy.
//
// Copies carry different things, which is the whole reason this is a function: an uplink copy
// toward N6 is teed after decapsulation, so it *is* the target's packet; a downlink copy, and an
// uplink copy toward another UPF over N9, are teed after GTP-U encapsulation, so the target's
// packet is inside the tunnel. That is a property of the FAR, not of the direction, so it is
// asked separately (isEncapsulatedCopy).
//
// Split out from the port comparison because the fragment decision needs the same bytes: reading the
// header twice, once for the ports and once for the fragmentation state, would have walked the
// tunnel twice on the one path in this element whose cost is per packet.
func ueNetworkLayer(frame []byte, encapsulated bool) ([]byte, bool) {
	l3, format := networkLayerOf(frame)
	if format == x2x3.PayloadFormatEthernet {
		// networkLayerOf reports Ethernet when it found no network layer at all. The
		// bytes it returns are then the frame as given, whose first nibble could still
		// look like an IP version.
		return nil, false
	}

	if encapsulated {
		var ok bool
		if l3, ok = gtpuPayloadOf(l3); !ok {
			return nil, false
		}
	}

	return l3, true
}

// transportOf skips an IP header and returns the protocol it carries with the bytes
// following it. IPv6 is refused rather than guessed at: reaching its transport
// header means walking a chain of extension headers, and a UE IPv6 criterion is
// refused at tasking time anyway, so nothing here needs it.
func transportOf(l3 []byte) (uint8, []byte, bool) {
	const (
		minIPv4Header = 20
		protoOffset   = 9
	)

	if len(l3) < minIPv4Header || l3[0]>>4 != 4 {
		return 0, nil, false
	}

	hdrLen := int(l3[0]&0x0f) * 4
	if hdrLen < minIPv4Header || hdrLen > len(l3) {
		return 0, nil, false
	}

	// A fragment other than the first does not carry the transport header, and its
	// offset field is the far end's to choose. Bytes at the expected offsets would
	// be payload read as ports.
	const (
		flagsOffset  = 6
		fragmentMask = 0x1fff
	)
	if binary.BigEndian.Uint16(l3[flagsOffset:flagsOffset+2])&fragmentMask != 0 {
		return 0, nil, false
	}

	return l3[protoOffset], l3[hdrLen:], true
}

// portsOf returns the source and destination ports of a TCP or UDP header.
func portsOf(proto uint8, transport []byte) (uint16, uint16, bool) {
	const minPortHeader = 4

	if proto != protoTCP && proto != protoUDP {
		return 0, 0, false
	}
	if len(transport) < minPortHeader {
		return 0, 0, false
	}

	return binary.BigEndian.Uint16(transport[0:2]), binary.BigEndian.Uint16(transport[2:4]), true
}

// gtpuPayloadOf returns the packet carried inside a GTP-U datagram, given the outer
// network layer. Every length it reads is the far end's to choose, so each is
// checked against what is actually present and the extension-header walk is bounded
// — a length field driving an unbounded loop or a sized allocation is how the
// vendored ASN.1 decoder came to have a denial-of-service defect.
func gtpuPayloadOf(l3 []byte) ([]byte, bool) {
	const (
		gtpuMinHeader = 8
		// The optional sequence number, N-PDU number and next-extension-header type,
		// present together whenever any of E, S or PN is set.
		gtpuOptionalLen = 4
		flagExtension   = 0x04
		flagSequence    = 0x02
		flagNPDU        = 0x01
		// GTP-U carrying a user packet. Signalling messages (echo, error indication)
		// carry no user traffic to attribute.
		msgTypeGPDU = 0xff
		// An extension-header chain longer than this is not a packet worth walking.
		maxExtensions = 8
	)

	proto, udp, ok := transportOf(l3)
	if !ok || proto != protoUDP {
		return nil, false
	}

	const udpHeaderLen = 8
	if len(udp) < udpHeaderLen {
		return nil, false
	}
	if binary.BigEndian.Uint16(udp[2:4]) != tunnelGTPUPort {
		return nil, false
	}

	g := udp[udpHeaderLen:]
	if len(g) < gtpuMinHeader || g[1] != msgTypeGPDU {
		return nil, false
	}

	offset := gtpuMinHeader
	flags := g[0]
	if flags&(flagExtension|flagSequence|flagNPDU) != 0 {
		offset += gtpuOptionalLen
		if offset > len(g) {
			return nil, false
		}
		// The next-extension-header type is the last of the optional bytes.
		next := g[offset-1]
		for n := 0; next != 0; n++ {
			if n == maxExtensions {
				return nil, false
			}
			// Each extension header is [length][content][next], with length counting
			// 4-octet units including its own byte and the next-header byte.
			if offset >= len(g) {
				return nil, false
			}
			extLen := int(g[offset]) * 4
			// A zero length would leave the walk on the same octet reading the same
			// next-header byte for ever. The iteration cap above would stop it anyway —
			// the two guards are deliberately redundant, since either alone is enough to
			// keep this terminating and the failure they prevent is a hang in the
			// interception path.
			if extLen == 0 || offset+extLen > len(g) {
				return nil, false
			}
			next = g[offset+extLen-1]
			offset += extLen
		}
	}

	if offset >= len(g) {
		return nil, false
	}

	return g[offset:], true
}
