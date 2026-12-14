// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 The Linux Foundation

package pfcpiface

import (
	"context"
	"errors"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/omec-project/upf-epc/pfcpiface/metrics"
	"github.com/prometheus/client_golang/prometheus"
)

const (
	// testNodeAddr is the address the tests' fake resolver gives the node ID.
	testNodeAddr = "192.0.2.1"
	// testNodeID is the node ID the tests resolve.
	testNodeID = "upf.example"
	// missingIface names an interface no test host has.
	missingIface = "no-such-interface"
)

// setUpfInfoDP is a fakeDP that records whether the agent set it up and
// released it.
type setUpfInfoDP struct {
	fakeDP
	setUp  bool
	exited bool
	err    error // returned by SetUpfInfo
}

func (d *setUpfInfoDP) SetUpfInfo(u *upf, conf *Conf) error {
	d.setUp = true

	return d.err
}

func (d *setUpfInfoDP) Exit() { d.exited = true }

// loopbackName returns the name of this host's loopback interface: lo on
// Linux, lo0 on macOS.
func loopbackName(t *testing.T) string {
	t.Helper()

	ifaces, err := net.Interfaces()
	if err != nil {
		t.Fatalf("listing interfaces: %v", err)
	}

	for _, iface := range ifaces {
		if iface.Flags&net.FlagLoopback != 0 {
			return iface.Name
		}
	}

	t.Skip("no loopback interface")

	return ""
}

// The agent programs the datapath it is given, which Run sets up, not
// NewPFCPIface.
func TestNewPFCPIfaceUsesGivenDatapath(t *testing.T) {
	useTestRegistry(t)

	dp := &setUpfInfoDP{}
	port := freePort(t)
	p := runnableAgent(t, port, dp)

	if p.fp != dp {
		t.Errorf("agent datapath is %T, want the fake", p.fp)
	}

	if p.upf.Datapath != dp {
		t.Errorf("upf datapath is %T, want the fake", p.upf.Datapath)
	}

	if dp.setUp {
		t.Error("NewPFCPIface set the datapath up; Run should")
	}

	done := runAgent(p)

	waitForHTTP(t, port)
	p.Stop()

	if err := waitForRun(t, done); err != nil {
		t.Fatalf("Run returned %v after Stop, want nil", err)
	}

	if !dp.setUp {
		t.Error("Run didn't set the datapath up")
	}

	if !dp.exited {
		t.Error("the agent didn't release its datapath")
	}
}

// NewPFCPIface checks the configuration but doesn't reach outside the process:
// a node ID it would have to look up and an interface that doesn't exist are
// Run's to find.
func TestNewPFCPIfaceDoesNoIO(t *testing.T) {
	resolver := &fakeResolver{hosts: []string{testNodeAddr}}
	withNodeIDResolver(t, resolver, 1)

	conf := loopbackConf(t)
	conf.CPIface.NodeID = testNodeID
	conf.AccessIface.IfName = missingIface

	dp := &setUpfInfoDP{}

	p, err := NewPFCPIface(conf, dp)
	if err != nil {
		t.Fatalf("NewPFCPIface: %v", err)
	}

	if resolver.calls != 0 {
		t.Errorf("NewPFCPIface looked the node ID up %d times", resolver.calls)
	}

	if p.upf.accessIP != nil || p.upf.coreIP != nil {
		t.Errorf("NewPFCPIface read the interfaces' addresses: access %v, core %v",
			p.upf.accessIP, p.upf.coreIP)
	}

	if dp.setUp {
		t.Error("NewPFCPIface set the datapath up")
	}
}

// loopbackConf returns a Conf that NewUPF accepts, with both interfaces on
// the loopback.
func loopbackConf(t *testing.T) Conf {
	t.Helper()

	lo := loopbackName(t)
	conf := Conf{RespTimeout: "2s"}
	conf.AccessIface.IfName = lo
	conf.CoreIface.IfName = lo

	return conf
}

// The agent used to exit, or keep a nil upf and crash later, on each of these.
func TestNewPFCPIfaceReturnsSetupErrors(t *testing.T) {
	tests := []struct {
		name string
		edit func(*Conf)
		dp   *setUpfInfoDP
		want string
	}{
		{
			name: "bad resp_timeout",
			edit: func(c *Conf) { c.RespTimeout = "soon" },
			want: "resp_timeout",
		},
		{
			name: "bad urr_poll_interval",
			edit: func(c *Conf) {
				c.EnableUsageReporting = true
				c.URRPollInterval = "often"
			},
			want: "urr_poll_interval",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			conf := loopbackConf(t)
			if tt.edit != nil {
				tt.edit(&conf)
			}

			dp := tt.dp
			if dp == nil {
				dp = &setUpfInfoDP{}
			}

			_, err := NewPFCPIface(conf, dp)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("NewPFCPIface error = %v, want one mentioning %q", err, tt.want)
			}
		})
	}
}

// fakeResolver fails its first failures lookups, then returns hosts. If
// looked is set, the first lookup closes it.
type fakeResolver struct {
	failures int
	hosts    []string
	calls    int
	looked   chan struct{}
}

func (r *fakeResolver) LookupHost(ctx context.Context, host string) ([]string, error) {
	r.calls++
	if r.calls == 1 && r.looked != nil {
		close(r.looked)
	}

	if r.calls <= r.failures {
		return nil, errors.New("temporary DNS failure")
	}

	return r.hosts, nil
}

func withNodeIDResolver(t *testing.T, r hostResolver, tries int) {
	t.Helper()

	oldResolver, oldTries, oldPeriod := nodeIDResolver, nodeIDLookupTries, nodeIDLookupPeriod
	nodeIDResolver, nodeIDLookupTries, nodeIDLookupPeriod = r, tries, time.Millisecond

	t.Cleanup(func() {
		nodeIDResolver, nodeIDLookupTries, nodeIDLookupPeriod = oldResolver, oldTries, oldPeriod
	})
}

func TestResolveNodeIDRetriesThenSucceeds(t *testing.T) {
	r := &fakeResolver{failures: 2, hosts: []string{testNodeAddr}}
	withNodeIDResolver(t, r, 5)

	got, err := resolveNodeID(context.Background(), testNodeID)
	if err != nil {
		t.Fatalf("resolveNodeID: %v", err)
	}

	if got != testNodeAddr || r.calls != 3 {
		t.Errorf("got %q after %d lookups, want 192.0.2.1 after 3", got, r.calls)
	}
}

func TestResolveNodeIDGivesUp(t *testing.T) {
	r := &fakeResolver{failures: 100}
	withNodeIDResolver(t, r, 4)

	_, err := resolveNodeID(context.Background(), testNodeID)
	if err == nil || !strings.Contains(err.Error(), "temporary DNS failure") {
		t.Fatalf("resolveNodeID error = %v, want the last lookup error", err)
	}

	if r.calls != 4 {
		t.Errorf("%d lookups, want 4", r.calls)
	}
}

func TestResolveNodeIDNoAddresses(t *testing.T) {
	withNodeIDResolver(t, &fakeResolver{}, 2)

	_, err := resolveNodeID(context.Background(), testNodeID)
	if err == nil || !strings.Contains(err.Error(), "no addresses") {
		t.Fatalf("resolveNodeID error = %v, want no addresses", err)
	}
}

func TestResolveNodeIDStopsWhenCancelled(t *testing.T) {
	withNodeIDResolver(t, &fakeResolver{failures: 100}, 100)

	nodeIDLookupPeriod = time.Hour

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := resolveNodeID(ctx, testNodeID)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("resolveNodeID error = %v, want context.Canceled", err)
	}
}

// useTestRegistry gives the agent's globally registered collectors a registry
// of their own for the rest of the test, not the default one the other tests
// use.
func useTestRegistry(t *testing.T) {
	t.Helper()

	oldRegisterer := prometheus.DefaultRegisterer
	prometheus.DefaultRegisterer = prometheus.NewRegistry()

	t.Cleanup(func() { prometheus.DefaultRegisterer = oldRegisterer })
}

// freePort returns a TCP port nothing is listening on.
func freePort(t *testing.T) string {
	t.Helper()

	var lc net.ListenConfig

	free, err := lc.Listen(context.Background(), "tcp", ":0")
	if err != nil {
		t.Fatalf("finding a port: %v", err)
	}
	defer free.Close()

	_, port, err := net.SplitHostPort(free.Addr().String())
	if err != nil {
		t.Fatalf("parsing %s: %v", free.Addr(), err)
	}

	return port
}

// runnableAgent returns an agent on dp that Run can start: PFCP on the
// loopback and HTTP on port.
func runnableAgent(t *testing.T, port string, dp Datapath) *PFCPIface {
	t.Helper()

	conf := loopbackConf(t)
	conf.N4Addr = "127.0.0.1"
	conf.CPIface.HTTPPort = port

	p, err := NewPFCPIface(conf, dp)
	if err != nil {
		t.Fatalf("NewPFCPIface: %v", err)
	}

	return p
}

// runAgent starts Run, with a context nothing cancels, and returns the channel
// its result arrives on.
func runAgent(p *PFCPIface) <-chan error {
	return runAgentWithContext(context.Background(), p)
}

// runAgentWithContext starts Run with ctx and returns the channel its result
// arrives on.
func runAgentWithContext(ctx context.Context, p *PFCPIface) <-chan error {
	done := make(chan error, 1)

	go func() { done <- p.Run(ctx) }()

	return done
}

// waitForRun returns Run's result, failing the test if it takes too long.
func waitForRun(t *testing.T, done <-chan error) error {
	t.Helper()

	select {
	case err := <-done:
		return err
	case <-time.After(15 * time.Second):
		t.Fatal("Run did not return")

		return nil
	}
}

// waitForLookup waits until looked is closed, failing the test if it takes too
// long, so a test stops the agent during a lookup rather than before Run.
func waitForLookup(t *testing.T, looked <-chan struct{}) {
	t.Helper()

	select {
	case <-looked:
	case <-time.After(15 * time.Second):
		t.Fatal("Run did not start the lookup")
	}
}

// waitForHTTP waits until the agent's HTTP server answers on port.
func waitForHTTP(t *testing.T, port string) {
	t.Helper()

	var d net.Dialer

	deadline := time.Now().Add(10 * time.Second)

	for {
		conn, err := d.DialContext(context.Background(), "tcp", "127.0.0.1:"+port)
		if err == nil {
			conn.Close()

			return
		}

		if time.Now().After(deadline) {
			t.Fatalf("the agent's HTTP server didn't start: %v", err)
		}

		time.Sleep(10 * time.Millisecond)
	}
}

// exitDP is a fakeDP that records whether the agent released it.
type exitDP struct {
	fakeDP
	exited bool
}

func (d *exitDP) Exit() { d.exited = true }

// An HTTP server that can't start used to exit the agent from its goroutine.
// Now it stops the agent, and Run returns the error. The agent must also have
// released what it registered and set up, so another can start in its place.
func TestRunReturnsHTTPServerError(t *testing.T) {
	useTestRegistry(t)

	// Hold a port on every address, so the agent's HTTP server can't bind it.
	var lc net.ListenConfig

	busy, err := lc.Listen(context.Background(), "tcp", ":0")
	if err != nil {
		t.Fatalf("holding a port: %v", err)
	}
	defer busy.Close()

	_, port, err := net.SplitHostPort(busy.Addr().String())
	if err != nil {
		t.Fatalf("parsing %s: %v", busy.Addr(), err)
	}

	dp := &exitDP{}

	err = waitForRun(t, runAgent(runnableAgent(t, port, dp)))
	if err == nil || !strings.Contains(err.Error(), "http server") {
		t.Fatalf("Run returned %v, want the HTTP server's error", err)
	}

	if !dp.exited {
		t.Error("the agent didn't release its datapath")
	}

	// A replacement, in the same registry, starts and stops cleanly.
	port = freePort(t)
	p := runnableAgent(t, port, &fakeDP{})
	done := runAgent(p)

	waitForHTTP(t, port)
	p.Stop()

	if err := waitForRun(t, done); err != nil {
		t.Fatalf("the replacement agent's Run returned %v, want nil", err)
	}
}

// Run waits for the HTTP server's result, so check that Stop still ends it.
func TestRunReturnsNilAfterStop(t *testing.T) {
	useTestRegistry(t)

	port := freePort(t)
	p := runnableAgent(t, port, &fakeDP{})
	done := runAgent(p)

	// Stop needs the agent set up; wait until its HTTP server answers.
	waitForHTTP(t, port)
	p.Stop()

	if err := waitForRun(t, done); err != nil {
		t.Fatalf("Run returned %v after Stop, want nil", err)
	}
}

// Cancelling Run's context stops the agent, as SIGINT and SIGTERM do through the
// context main passes, and Run returns nil once the agent has stopped.
func TestRunStopsWhenItsContextIsCancelled(t *testing.T) {
	useTestRegistry(t)

	port := freePort(t)
	p := runnableAgent(t, port, &fakeDP{})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := runAgentWithContext(ctx, p)

	waitForHTTP(t, port)
	cancel()

	if err := waitForRun(t, done); err != nil {
		t.Fatalf("Run returned %v after its context was cancelled, want nil", err)
	}

	if prometheus.Unregister(newUpfCollector(p.upf)) {
		t.Error("Run returned with the agent's UPF collector still registered")
	}
}

// When setup fails after NewUPF, Serve never runs to release the datapath, so
// Run has to.
func TestRunReleasesDatapathWhenSetupFails(t *testing.T) {
	useTestRegistry(t)

	conf := loopbackConf(t)
	conf.N4Addr = "not an address"

	dp := &exitDP{}

	p, err := NewPFCPIface(conf, dp)
	if err != nil {
		t.Fatalf("NewPFCPIface: %v", err)
	}

	if err := p.Run(context.Background()); err == nil {
		t.Fatal("Run succeeded with a PFCP address it can't listen on")
	}

	if !dp.exited {
		t.Error("the agent didn't release its datapath")
	}
}

// cancelOnSetupDP cancels the agent's context once the datapath is set up, so
// the simulation that follows is cancelled.
type cancelOnSetupDP struct {
	exitDP
	cancel context.CancelFunc
}

func (d *cancelOnSetupDP) SetUpfInfo(u *upf, conf *Conf) error {
	d.cancel()

	return nil
}

// A simulation stopped by a signal, which cancels main's context, returns before
// setup: Run releases the datapath itself, and returns nil, since the agent was
// asked to stop.
func TestRunReleasesDatapathWhenSimulationIsCancelled(t *testing.T) {
	useTestRegistry(t)

	saved := simulate
	simulate = simModeCreateAndContinue

	t.Cleanup(func() { simulate = saved })

	conf := loopbackConf(t)
	conf.SimInfo.MaxSessions = 1

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	dp := &cancelOnSetupDP{cancel: cancel}

	p, err := NewPFCPIface(conf, dp)
	if err != nil {
		t.Fatalf("NewPFCPIface: %v", err)
	}

	// Cancelling is how main stops the agent, so Run returns nil, as it does
	// when cancelled while serving.
	if err := p.Run(ctx); err != nil {
		t.Fatalf("Run = %v after its context was cancelled during a simulation, want nil", err)
	}

	if !dp.exited {
		t.Error("the agent didn't release its datapath")
	}
}

// What the agent finds outside the process when it starts, Run reports. It
// releases the datapath only if it began setting it up.
func TestRunReturnsStartErrors(t *testing.T) {
	tests := []struct {
		name  string
		edit  func(*Conf)
		dp    *setUpfInfoDP
		want  string
		setUp bool // Run began setting the datapath up, so must release it
	}{
		{
			name: "access interface without an address",
			edit: func(c *Conf) { c.AccessIface.IfName = missingIface },
			want: "access interface",
		},
		{
			name: "core interface without an address",
			edit: func(c *Conf) { c.CoreIface.IfName = missingIface },
			want: "core interface",
		},
		{
			name:  "datapath setup fails",
			dp:    &setUpfInfoDP{err: errors.New("no BESS")},
			want:  "no BESS",
			setUp: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			conf := loopbackConf(t)
			if tt.edit != nil {
				tt.edit(&conf)
			}

			dp := tt.dp
			if dp == nil {
				dp = &setUpfInfoDP{}
			}

			p, err := NewPFCPIface(conf, dp)
			if err != nil {
				t.Fatalf("NewPFCPIface: %v", err)
			}

			err = p.Run(context.Background())
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("Run error = %v, want one mentioning %q", err, tt.want)
			}

			if dp.setUp != tt.setUp || dp.exited != tt.setUp {
				t.Errorf("datapath set up %v and released %v, want both %v",
					dp.setUp, dp.exited, tt.setUp)
			}
		})
	}
}

// A signal while the agent is still looking its node ID up, which can take
// several tries, stops it: Run returns nil without setting the datapath up.
func TestRunStopsWhenCancelledWhileResolvingTheNodeID(t *testing.T) {
	looked := make(chan struct{})
	withNodeIDResolver(t, &fakeResolver{failures: 100, looked: looked}, 100)

	nodeIDLookupPeriod = time.Hour

	conf := loopbackConf(t)
	conf.CPIface.NodeID = testNodeID

	dp := &setUpfInfoDP{}

	p, err := NewPFCPIface(conf, dp)
	if err != nil {
		t.Fatalf("NewPFCPIface: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := runAgentWithContext(ctx, p)

	waitForLookup(t, looked)
	cancel()

	if err := waitForRun(t, done); err != nil {
		t.Fatalf("Run = %v after its context was cancelled while starting, want nil", err)
	}

	if dp.setUp || dp.exited {
		t.Errorf("datapath set up %v and released %v, want neither", dp.setUp, dp.exited)
	}
}

// Stop used to do nothing until Run had set the agent up, so an agent stopped
// while resolving its node ID went on to start and serve.
func TestStopWhileResolvingTheNodeID(t *testing.T) {
	looked := make(chan struct{})
	withNodeIDResolver(t, &fakeResolver{failures: 100, looked: looked}, 100)

	nodeIDLookupPeriod = time.Hour

	conf := loopbackConf(t)
	conf.CPIface.NodeID = testNodeID

	dp := &setUpfInfoDP{}

	p, err := NewPFCPIface(conf, dp)
	if err != nil {
		t.Fatalf("NewPFCPIface: %v", err)
	}

	done := runAgent(p)

	waitForLookup(t, looked)
	p.Stop()

	if err := waitForRun(t, done); err != nil {
		t.Fatalf("Run = %v after Stop while starting, want nil", err)
	}

	if dp.setUp || dp.exited {
		t.Errorf("datapath set up %v and released %v, want neither", dp.setUp, dp.exited)
	}
}

// A Stop before Run is kept: Run then returns without starting the agent.
func TestStopBeforeRun(t *testing.T) {
	dp := &setUpfInfoDP{}

	p, err := NewPFCPIface(loopbackConf(t), dp)
	if err != nil {
		t.Fatalf("NewPFCPIface: %v", err)
	}

	p.Stop()

	if err := waitForRun(t, runAgent(p)); err != nil {
		t.Fatalf("Run = %v after Stop, want nil", err)
	}

	if dp.setUp {
		t.Error("Run set the datapath up after Stop")
	}
}

// blockingSetupDP's SetUpfInfo reports that it was called on entered and
// returns once release is closed.
type blockingSetupDP struct {
	fakeDP
	entered chan struct{}
	release chan struct{}
	exited  bool
}

func (d *blockingSetupDP) SetUpfInfo(u *upf, conf *Conf) error {
	close(d.entered)
	<-d.release

	return nil
}

func (d *blockingSetupDP) Exit() { d.exited = true }

// A Stop during the datapath setup waits for it, then releases the datapath
// rather than letting Run serve.
func TestStopWhileSettingUpTheDatapath(t *testing.T) {
	useTestRegistry(t)

	dp := &blockingSetupDP{entered: make(chan struct{}), release: make(chan struct{})}
	p := runnableAgent(t, freePort(t), dp)
	done := runAgent(p)

	<-dp.entered

	stopped := make(chan struct{})

	go func() {
		p.Stop()
		close(stopped)
	}()

	select {
	case <-stopped:
		t.Fatal("Stop returned while the datapath was still being set up")
	case <-time.After(50 * time.Millisecond):
	}

	close(dp.release)

	select {
	case <-stopped:
	case <-time.After(15 * time.Second):
		t.Fatal("Stop did not return once the setup finished")
	}

	if err := waitForRun(t, done); err != nil {
		t.Fatalf("Run = %v after Stop while starting, want nil", err)
	}

	if !dp.exited {
		t.Error("the agent didn't release its datapath")
	}

	if p.node != nil {
		t.Error("Run set up the PFCP node after Stop")
	}
}

// With no node ID to resolve, start used to set the datapath up, clearing its
// state, even with Run's context already cancelled.
func TestRunWithCancelledContextSkipsDatapathSetup(t *testing.T) {
	dp := &setUpfInfoDP{}

	p, err := NewPFCPIface(loopbackConf(t), dp)
	if err != nil {
		t.Fatalf("NewPFCPIface: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if err := waitForRun(t, runAgentWithContext(ctx, p)); err != nil {
		t.Fatalf("Run = %v with a cancelled context, want nil", err)
	}

	if dp.setUp || dp.exited {
		t.Errorf("datapath set up %v and released %v, want neither", dp.setUp, dp.exited)
	}
}

// fqdnFake is an fqdnLookuper. A nil ips makes LookupIPAddr close looked, if
// set, then wait for its context and return its error.
type fqdnFake struct {
	ips    []net.IPAddr
	ipErr  error
	names  []string
	cancel context.CancelFunc // if set, LookupAddr calls it first
	looked chan struct{}
}

func (f *fqdnFake) LookupIPAddr(ctx context.Context, host string) ([]net.IPAddr, error) {
	if f.ips == nil && f.ipErr == nil {
		if f.looked != nil {
			close(f.looked)
		}

		<-ctx.Done()

		return nil, ctx.Err()
	}

	return f.ips, f.ipErr
}

func (f *fqdnFake) LookupAddr(ctx context.Context, addr string) ([]string, error) {
	if f.cancel != nil {
		f.cancel()

		return nil, ctx.Err()
	}

	return f.names, nil
}

func withFQDNFake(t *testing.T, f fqdnLookuper) {
	t.Helper()

	oldHostname, oldResolver := osHostname, fqdnResolver
	osHostname = func() (string, error) { return "upf", nil }
	fqdnResolver = f

	t.Cleanup(func() { osHostname, fqdnResolver = oldHostname, oldResolver })
}

// fqdnHostname's lookups used context.Background, so a stop couldn't end them,
// and a cancelled lookup fell back to the short hostname.
func TestFQDNHostname(t *testing.T) {
	loopbackIP := []net.IPAddr{{IP: net.IPv4(127, 0, 0, 1)}}

	t.Run("cancelled forward lookup", func(t *testing.T) {
		withFQDNFake(t, &fqdnFake{})

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
		defer cancel()

		if _, err := fqdnHostname(ctx); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("fqdnHostname = %v, want the context's error", err)
		}
	})

	t.Run("cancelled reverse lookup", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		withFQDNFake(t, &fqdnFake{ips: loopbackIP, cancel: cancel})

		if _, err := fqdnHostname(ctx); !errors.Is(err, context.Canceled) {
			t.Errorf("fqdnHostname = %v, want the context's error", err)
		}
	})

	t.Run("failed lookup falls back", func(t *testing.T) {
		withFQDNFake(t, &fqdnFake{ipErr: errors.New("no such host")})

		if name, err := fqdnHostname(context.Background()); err != nil || name != "upf" {
			t.Errorf("fqdnHostname = %q, %v; want the short hostname", name, err)
		}
	})

	t.Run("reverse lookup", func(t *testing.T) {
		withFQDNFake(t, &fqdnFake{ips: loopbackIP, names: []string{"upf.example."}})

		if name, err := fqdnHostname(context.Background()); err != nil || name != testNodeID {
			t.Errorf("fqdnHostname = %q, %v; want upf.example", name, err)
		}
	})
}

// A stop during the FQDN lookup stops Run without setting the datapath up.
func TestRunStopsWhenCancelledWhileLookingUpTheFQDN(t *testing.T) {
	looked := make(chan struct{})
	withFQDNFake(t, &fqdnFake{looked: looked})

	conf := loopbackConf(t)
	conf.CPIface.UseFQDN = true

	dp := &setUpfInfoDP{}

	p, err := NewPFCPIface(conf, dp)
	if err != nil {
		t.Fatalf("NewPFCPIface: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := runAgentWithContext(ctx, p)

	waitForLookup(t, looked)
	cancel()

	if err := waitForRun(t, done); err != nil {
		t.Fatalf("Run = %v after its context was cancelled while starting, want nil", err)
	}

	if dp.setUp {
		t.Error("Run set the datapath up after its context was cancelled")
	}
}

// Releasing a BESS datapath that was never set up, as an agent that failed to
// start could, does nothing; it used to close a nil gRPC connection.
func TestBESSExitBeforeSetUp(t *testing.T) {
	NewBESS("127.0.0.1:1").Exit()
}

func TestFirstAddressIPWithoutAddresses(t *testing.T) {
	_, err := firstAddressIP("eth9", nil)
	if err == nil || !strings.Contains(err.Error(), "eth9 has no addresses") {
		t.Fatalf("firstAddressIP error = %v, want one saying eth9 has no addresses", err)
	}
}

// startAgent starts an agent on a free port and waits until it serves.
func startAgent(t *testing.T) (*PFCPIface, <-chan error) {
	t.Helper()

	port := freePort(t)
	p := runnableAgent(t, port, &fakeDP{})
	done := runAgent(p)

	waitForHTTP(t, port)

	return p, done
}

// Run used to return as soon as Stop had cancelled the node, while Stop was
// still unregistering the agent's collectors.
func TestRunWaitsForStopToFinish(t *testing.T) {
	useTestRegistry(t)

	p, done := startAgent(t)

	go p.Stop()

	if err := waitForRun(t, done); err != nil {
		t.Fatalf("Run returned %v after Stop, want nil", err)
	}

	if prometheus.Unregister(newUpfCollector(p.upf)) {
		t.Error("Run returned with the agent's UPF collector still registered")
	}
}

// Another Stop on a stopped agent used to unregister the metrics of the agent
// that replaced it, since Prometheus matches them by name.
func TestStopAgainLeavesReplacementMetrics(t *testing.T) {
	useTestRegistry(t)

	a, aDone := startAgent(t)
	a.Stop()

	if err := waitForRun(t, aDone); err != nil {
		t.Fatalf("A's Run returned %v, want nil", err)
	}

	b, bDone := startAgent(t)

	a.Stop()

	// B's PFCP metrics are still registered if a second service can't be.
	if s, err := metrics.NewPrometheusService(); err == nil {
		t.Error("stopping A again unregistered B's PFCP metrics")

		if err := s.Stop(); err != nil {
			t.Errorf("stopping the second service: %v", err)
		}
	}

	b.Stop()

	if err := waitForRun(t, bDone); err != nil {
		t.Fatalf("B's Run returned %v, want nil", err)
	}
}

// statsDP counts the session stats reads, each of which flips the BESS
// FlowMeasure buffers.
type statsDP struct {
	fakeDP
	reads atomic.Int32
}

func (d *statsDP) SessionStats(pc *PfcpNodeCollector, ch chan<- prometheus.Metric) error {
	d.reads.Add(1)
	return nil
}

// The agent reads the session stats only when scraped: each read flips the
// BESS FlowMeasure buffers, under whoever else is reading them.
func TestStartAndStopDoNotReadSessionStats(t *testing.T) {
	useTestRegistry(t)

	port := freePort(t)
	dp := &statsDP{}

	p := runnableAgent(t, port, dp)
	p.upf.enableFlowMeasure = true

	done := runAgent(p)
	waitForHTTP(t, port)

	if n := dp.reads.Load(); n != 0 {
		t.Errorf("starting the agent read the session stats %d times, want 0", n)
	}

	p.Stop()

	if err := waitForRun(t, done); err != nil {
		t.Fatalf("Run returned %v, want nil", err)
	}

	if n := dp.reads.Load(); n != 0 {
		t.Errorf("starting and stopping the agent read the session stats %d times, want 0", n)
	}
}
