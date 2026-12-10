// SPDX-FileCopyrightText: 2026 Forsway Scandinavia AB
// SPDX-FileCopyrightText: 2026 The Linux Foundation
// SPDX-License-Identifier: Apache-2.0

package pfcpiface

import (
	"time"

	"github.com/wmnsk/go-pfcp/message"
)

// responseRetention is how long the connection to a peer keeps its response to a
// Session Deletion or Modification Request. A control plane retransmits a request until its own retry
// budget runs out (TS 29.244 clause 6.4 leaves T1 and N1 to the implementation): the
// omec-project SMF sends a request up to 3 times in all, 3 s apart, and stops waiting 9 s
// after the first send; it keeps its own responses for 15 s.
const responseRetention = 15 * time.Second

// responseKey names a request: its message type, the session it is for and its sequence
// number, which a retransmission repeats.
type responseKey struct {
	msgType   uint8
	localSEID uint64
	seq       uint32
}

type cachedResponse struct {
	rsp message.Message
	at  time.Time
}

// responseCache keeps a connection's recent responses to the session requests whose
// retransmission can't be handled afresh. "Not counting retransmissions, a Request message
// shall be answered with a single Response message" (TS 29.244 clause 6.4): a control
// plane that lost the response retransmits the request, and by then the request has
// changed what it refers to. A deletion's session is gone, and "Session context not
// found" would tell the control plane the deletion it asked for failed; a modification
// that removed or created a rule would be refused for the rule it already removed or
// created. Each is answered with the response instead. Only accepted requests are kept:
// a refused one leaves the session as it was, so its retransmission is handled afresh.
// Under sessionsMu.
type responseCache struct {
	byKey map[responseKey]cachedResponse
	order []responseKey // oldest first
}

func (c *responseCache) get(k responseKey, now time.Time) (message.Message, bool) {
	d, ok := c.byKey[k]
	if !ok || now.Sub(d.at) >= responseRetention {
		return nil, false
	}

	return d.rsp, true
}

func (c *responseCache) put(k responseKey, rsp message.Message, now time.Time) {
	c.expire(now)

	if c.byKey == nil {
		c.byKey = make(map[responseKey]cachedResponse)
	}

	if _, held := c.byKey[k]; !held {
		c.order = append(c.order, k)
	}

	c.byKey[k] = cachedResponse{rsp, now}
}

// expire drops the responses kept for the retention period.
func (c *responseCache) expire(now time.Time) {
	n := 0
	for _, k := range c.order {
		if now.Sub(c.byKey[k].at) < responseRetention {
			break
		}

		delete(c.byKey, k)
		n++
	}

	c.order = c.order[n:]
}
