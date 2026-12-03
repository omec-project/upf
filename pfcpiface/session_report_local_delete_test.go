// SPDX-FileCopyrightText: 2026 Forsway Scandinavia AB
// SPDX-License-Identifier: Apache-2.0

package pfcpiface

import (
	"testing"

	"github.com/omec-project/upf-epc/pfcpiface/metrics"
	"github.com/wmnsk/go-pfcp/ie"
	"github.com/wmnsk/go-pfcp/message"
)

// TestTheLocalDeleteHoldsTheAddressOnlyWhileTheRemovalIsUnfinished pins the local delete a
// Session Report Response with "context not found" triggers, on a UPF with no li block. The
// session is forgotten whatever the datapath answered, and a refusal is still answered with an
// error, as on main; the UE address goes back to the pool once the removal has finished, refused
// or not, and is held while it has not, so it is not reissued while a PDR may still match it.
func TestTheLocalDeleteHoldsTheAddressOnlyWhileTheRemovalIsUnfinished(t *testing.T) {
	for _, tc := range []struct {
		name       string
		refuse     bool
		unfinished bool
		wantErr    bool
		wantHeld   bool
	}{
		{name: "the datapath refuses the delete", refuse: true, wantErr: true},
		{name: "the datapath takes the delete"},
		{name: "the delete does not finish", unfinished: true, wantHeld: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const seid = 402

			pool, err := NewIPPool("10.250.0.0/24")
			if err != nil {
				t.Fatal(err)
			}
			if _, err = pool.LookupOrAllocIP(seid); err != nil {
				t.Fatal(err)
			}

			dp := newRefusingDP()
			dp.refuse = tc.refuse
			dp.unfinishedDelete = tc.unfinished

			svc, err := sharedMetrics()
			if err != nil {
				t.Fatalf("metrics service: %v", err)
			}

			pConn := &PFCPConn{
				store:          NewInMemoryStore(),
				nodeID:         nodeID{remote: "1.1.1.1", local: "2.2.2.2", localIE: ie.NewNodeID("2.2.2.2", "", "")},
				upf:            &upf{datapath: dp, ippool: singlePool(pool)},
				InstrumentPFCP: svc,
			}
			sess := liStoredSession(seid, "10.250.0.14")
			sess.metrics = &metrics.Session{}
			if err = pConn.store.PutSession(sess); err != nil {
				t.Fatal(err)
			}

			err = pConn.handleSessionReportResponse(
				message.NewSessionReportResponse(0, 0, seid, 1, 0,
					ie.NewCause(ie.CauseSessionContextNotFound),
				))
			if (err != nil) != tc.wantErr {
				t.Fatalf("handleSessionReportResponse error = %v, want an error: %v", err, tc.wantErr)
			}

			_, stored := pConn.store.GetSession(seid)
			// Release reports whether the address was still held, so this asks the pool.
			held := pool.Release(seid)

			if stored {
				t.Errorf("session still stored after a %s delete", tc.name)
			}
			if held != tc.wantHeld {
				t.Errorf("UE address held = %v after a %s delete, want %v", held, tc.name, tc.wantHeld)
			}
		})
	}
}
