// SPDX-FileCopyrightText: 2026 Forsway Scandinavia AB
// SPDX-License-Identifier: Apache-2.0

package pfcpiface

import (
	"strings"
	"testing"

	"github.com/omec-project/upf-epc/logger"
	"github.com/omec-project/util/li/store"
	"github.com/omec-project/util/li/types"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

// TestTheInterceptionPlaneReadsSessionsWithoutLoggingThem: a tasking pass, the attribution of a
// content copy and the answer about a task's status each read the session store with no PFCP
// request behind them. InMemoryStore logs what its reads return, at DEBUG, so read that way they
// would write the intercepted subscriber's session into the general PFCP log at the moments the
// interception plane looked at it. None of the three may produce the store's log line. A read
// for PFCP does, which is what makes the zero mean something.
func TestTheInterceptionPlaneReadsSessionsWithoutLoggingThem(t *testing.T) {
	const seid = 600
	sessions := NewInMemoryStore()
	if err := sessions.PutSession(liStoredSession(seid, "10.250.0.16")); err != nil {
		t.Fatal(err)
	}

	dp := newRecordingDP()
	tasks := store.New()
	e := newCCEnabler(tasks, confirmedPush(func(all, updated PacketForwardingRules) uint8 {
		return dp.SendMsgToUPF(upfMsgTypeMod, all, updated)
	}), nil)
	t.Cleanup(e.stop)
	e.addSource(sessions)

	// The F-TEID the fixture gives the uplink PDR: seid + 0x1000.
	task := ccTask("W1", types.TargetIdentifier{Type: types.TargetFTEID, Value: "4696"})
	if !tasks.Activate(task) {
		t.Fatal("Activate failed")
	}

	core, logs := observer.New(zapcore.DebugLevel)
	saved := logger.PfcpLog
	logger.PfcpLog = zap.New(core).Sugar()
	t.Cleanup(func() { logger.PfcpLog = saved })

	storeReads := func() []string {
		var out []string
		for _, entry := range logs.TakeAll() {
			if strings.Contains(entry.Message, "local store") {
				out = append(out, entry.Message)
			}
		}

		return out
	}

	if _, ok := sessions.GetSession(seid); !ok {
		t.Fatal("the fixture's session is not stored")
	}
	if len(storeReads()) == 0 {
		t.Fatal("a read for PFCP logged nothing, so the capture cannot see the store's log; this " +
			"test asserts nothing")
	}

	for _, tc := range []struct {
		name string
		read func()
	}{
		{"a tasking pass", e.retaskAndWait},
		{"the attribution of a copy", func() {
			if _, ok := e.sessionFor(seid); !ok {
				t.Error("the session was not found, so its read was not exercised")
			}
		}},
		{"a task's status", func() { e.resolveTaskFaults(task.XID) }},
	} {
		tc.read()
		if got := storeReads(); len(got) != 0 {
			t.Errorf("%s logged the store's read of the session to the general log: %v", tc.name, got)
		}
	}
}
