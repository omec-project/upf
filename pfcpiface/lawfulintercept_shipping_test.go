// SPDX-FileCopyrightText: 2026 Forsway Scandinavia AB
// SPDX-License-Identifier: Apache-2.0

package pfcpiface

import (
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/omec-project/util/li/mtls"
	"github.com/omec-project/util/li/types"
	"github.com/omec-project/util/li/x1"
	"github.com/omec-project/util/li/x2x3"
)

// orderedLog is one log of events, shared by a sender and the test, so the order of an
// enqueue and of a tasking change's return can be compared.
type orderedLog struct {
	mu     sync.Mutex
	events []string
}

func (l *orderedLog) add(e string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.events = append(l.events, e)
}

func (l *orderedLog) snapshot() []string {
	l.mu.Lock()
	defer l.mu.Unlock()

	return slices.Clone(l.events)
}

// loggingSender records each enqueue and its close in an orderedLog.
type loggingSender struct{ log *orderedLog }

func (s loggingSender) Send(*x2x3.PDU) error {
	s.log.add("send")

	return nil
}

func (s loggingSender) Close() error {
	s.log.add("close")

	return nil
}

// TestAWithdrawalWaitsForACopyLookedUpBeforeIt pauses a copy after ship has looked up its task
// and framed it, before it takes the delivery client, and in that window withdraws the task the
// way the X1 hook does: the store first, then the re-parse, then taskingChanged, after which the
// withdrawal is answered. The client is already cached, so senderFor returns it without asking
// whether the address is still in use. taskingChanged must return only after the paused copy is
// enqueued: returning first answered the withdrawal while a copy of the withdrawn task was still
// to be enqueued. And the numbering release the change hands it runs inside that wait, after
// the paused copy is numbered and enqueued: run before it, the copy re-created the context.
//
// Where another task still names the destination, its client stays, and the copy was enqueued
// on it after the answer. Where none does, the cached client was reclaimed first and the copy
// dropped; with the wait it is enqueued on the cached client before that client is closed.
func TestAWithdrawalWaitsForACopyLookedUpBeforeIt(t *testing.T) {
	const addr = "127.0.0.1:1"

	for _, tc := range []struct {
		name    string
		sibling bool
		want    []string
	}{
		{name: "the last task naming the destination", want: []string{"send", "released", "close", "answered"}},
		{name: "another task still names the destination", sibling: true, want: []string{"send", "released", "answered"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newEnablerFixture(t)
			f.putSession(t, unmarkedSession(100, testUEIPv4))

			deliveries := []types.DeliveryEndpoint{{DID: testXIDTertiary, Type: types.DeliveryX3, Address: addr}}
			task := ccTask("W1", ueAddr(testUEIPv4))
			task.DIDs = []string{testXIDTertiary}
			task.Deliveries = deliveries
			if !f.tasks.Activate(task) {
				t.Fatal("Activate failed")
			}
			if tc.sibling {
				// A task for a session this element does not hold, so it covers no copy here
				// and only keeps the destination in use.
				other := ccTask("W2", ueAddr("10.250.0.77"))
				other.DIDs = []string{testXIDTertiary}
				other.Deliveries = deliveries
				if !f.tasks.Activate(other) {
					t.Fatal("Activate failed")
				}
			}
			f.e.retaskAndWait()

			log := &orderedLog{}
			s := shipperOver(f, &recordingReporter{})
			s.senders[addr] = loggingSender{log: log}

			paused, release := make(chan struct{}), make(chan struct{})
			var once sync.Once
			beforeShipSenders = func() {
				once.Do(func() {
					close(paused)
					<-release
				})
			}
			t.Cleanup(func() { beforeShipSenders = nil })

			shipped := make(chan struct{})
			go func() {
				defer close(shipped)
				s.ship(taggedCopy(100, farForwardUAndDuplicate, uplinkCopy(443)))
			}()
			select {
			case <-paused:
			case <-time.After(10 * time.Second):
				t.Fatal("the copy never reached the point after its task was looked up")
			}

			if !f.tasks.Deactivate("W1") {
				t.Fatal("Deactivate failed")
			}
			f.e.retaskAndWait()
			answered := make(chan struct{})
			go func() {
				defer close(answered)
				s.taskingChanged(func() { log.add("released") })
				log.add("answered")
			}()

			select {
			case <-answered:
				t.Error("the withdrawal was answered while a copy looked up before it was still to be enqueued")
			case <-time.After(200 * time.Millisecond):
			}
			close(release)
			<-shipped
			<-answered

			if got := log.snapshot(); !slices.Equal(got, tc.want) {
				t.Errorf("events = %q, want %q: the copy looked up before the withdrawal is enqueued, "+
					"and the numbering released after it, before the withdrawal is answered", got, tc.want)
			}
		})
	}
}

// TestTheTaskingHookRunsAfterTheReparseAndHoldsTheRelease drives the X1 hook through real
// triggering requests. The shipper's wait for copies in flight is a barrier only if the hook
// calls it after the enabler has re-parsed the tasking, which moves the epoch tasksCovering
// caches against, so that a copy looked up after the wait sees the change. And the numbering a
// withdrawal strands must be released inside that wait, not before it: released first, a copy
// looked up before the withdrawal and numbered after the release re-created the context.
func TestTheTaskingHookRunsAfterTheReparseAndHoldsTheRelease(t *testing.T) {
	dir := t.TempDir()
	caPath, caCert, caKey := liCA(t, dir)
	upfCert, upfKey := liLeaf(t, dir, caCert, caKey, "NE", testNEID)
	tfCert, tfKey := liLeaf(t, dir, caCert, caKey, "ADMF", testTFID)
	upfMat, err := mtls.Load(upfCert, upfKey, caPath)
	if err != nil {
		t.Fatalf("load upf material: %v", err)
	}
	tfMat, err := mtls.Load(tfCert, tfKey, caPath)
	if err != nil {
		t.Fatalf("load tf material: %v", err)
	}

	type call struct {
		epochMoved                    bool
		release                       bool
		contextsBefore, contextsAfter int
	}
	var (
		mu    sync.Mutex
		calls []call
		asked atomic.Uint64
	)
	f := newEnablerFixture(t)
	ids := x2x3.NewIdentity(testNEID, upfInterceptionPoint)
	hook := func(release func()) {
		c := call{epochMoved: f.e.epoch.Load() > asked.Load(), release: release != nil, contextsBefore: ids.Contexts()}
		if release != nil {
			release()
		}
		c.contextsAfter = ids.Contexts()
		mu.Lock()
		calls = append(calls, c)
		mu.Unlock()
	}
	last := func() call {
		mu.Lock()
		defer mu.Unlock()
		if len(calls) == 0 {
			t.Fatal("the tasking hook was not called")
		}

		return calls[len(calls)-1]
	}

	cfg := &LiConfig{NEID: testNEID, TFID: testTFID, X1Listen: freeLocalAddr(t)}
	if err := startTriggerListener(cfg, f.tasks, upfMat.ServerTLS(), &recordingReporter{}, f.e, ids, hook, nil); err != nil {
		t.Fatalf("startTriggerListener: %v", err)
	}
	req := x1.NewRequester("https://"+cfg.X1Listen, testTFID, testNEID, tfMat.ClientTLS())
	const did = testXIDTertiary
	if err := req.CreateDestination(x1.Destination{
		DID: did, DeliveryType: testDeliveryX3Only, Address: testDeliveryIP, Port: 42069,
	}); err != nil {
		t.Fatalf("CreateDestination: %v", err)
	}

	const corr = uint64(0x2632898145f4d191)
	trigger := x1.Trigger{XID: testXIDPrimary, ProductID: testXIDPrimary, CorrelationID: corr, SEID: 4242, DIDs: []string{did}}
	asked.Store(f.e.epoch.Load())
	if err := req.ActivateTask(trigger); err != nil {
		t.Fatalf("ActivateTask: %v", err)
	}
	if c := last(); !c.epochMoved {
		t.Error("the hook ran on an activation before the enabler re-parsed the tasking")
	}
	// A copy numbered under the task, as the shipper numbers one.
	nextSequenceNumber(t, ids, testXIDPrimary, corr)

	asked.Store(f.e.epoch.Load())
	if err := req.DeactivateTask(testXIDPrimary); err != nil {
		t.Fatalf("DeactivateTask: %v", err)
	}
	c := last()
	if !c.epochMoved {
		t.Error("the hook ran on a withdrawal before the enabler re-parsed the tasking")
	}
	if !c.release || c.contextsBefore != 1 || c.contextsAfter != 0 {
		t.Errorf("hook given a release = %v, numbering contexts before it %d and after %d, want "+
			"true, 1 and 0: the withdrawal's numbering is released inside the shipper's wait",
			c.release, c.contextsBefore, c.contextsAfter)
	}
}
