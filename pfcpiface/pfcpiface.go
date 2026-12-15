// SPDX-License-Identifier: Apache-2.0
// Copyright 2022-present Open Networking Foundation

package pfcpiface

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/omec-project/upf-epc/logger"
)

var simulate = simModeDisable

func init() {
	flag.Var(&simulate, "simulate", "create|delete|create_continue simulated sessions")
}

type PFCPIface struct {
	conf Conf

	node *PFCPNode
	fp   Datapath
	upf  *upf

	httpSrv      *http.Server
	httpEndpoint string

	uc *upfCollector
	nc *PfcpNodeCollector

	mu      sync.Mutex
	stopped bool // Stop has been called; protected by mu

	// cancelRun cancels Run's context, so Stop can stop the agent while it
	// starts. startDone is closed once Run has started the agent or given up.
	// Both set by Run, under mu.
	cancelRun context.CancelCauseFunc
	startDone chan struct{}

	// stopDone is closed when Stop has finished. Set up by setUp.
	stopDone chan struct{}
}

// errStopped is the cause of the cancellation when Stop stops the agent while
// it starts.
var errStopped = errors.New("agent stopped")

// NewPFCPIface returns a PFCP agent that programs fp, such as the BESS
// datapath NewBESS returns. It checks conf but doesn't reach outside the
// process: Run sets the agent up, the datapath included.
func NewPFCPIface(conf Conf, fp Datapath) (*PFCPIface, error) {
	pfcpIface := &PFCPIface{
		conf: conf,
		fp:   fp,
	}

	httpPort := "8080"
	if conf.CPIface.HTTPPort != "" {
		httpPort = conf.CPIface.HTTPPort
	}

	pfcpIface.httpEndpoint = ":" + httpPort

	// The agent's own copy, as NewUPF migrates it: Run starts the UPF with it.
	upf, err := NewUPF(&pfcpIface.conf, pfcpIface.fp)
	if err != nil {
		return nil, err
	}

	pfcpIface.upf = upf

	return pfcpIface, nil
}

// setUp sets up the PFCP node and the HTTP server, unless the agent was
// stopped while it started, when it returns ctx's error.
func (p *PFCPIface) setUp(ctx context.Context) error {
	p.mu.Lock()
	defer p.mu.Unlock()

	// Stop cancels ctx under mu, so it either has already or will find the
	// agent set up and shut it down.
	if err := ctx.Err(); err != nil {
		return err
	}

	var err error

	p.node, err = NewPFCPNode(p.upf)
	if err != nil {
		return err
	}

	httpMux := http.NewServeMux()

	if p.conf.CPIface.EnableSliceConfigAPI {
		logger.PfcpLog.Warnln("slice config API enabled: anyone who can reach", p.httpEndpoint,
			"can change the slice meter")
		setupConfigHandler(httpMux, p.upf)
	}

	p.uc, p.nc, err = setupProm(httpMux, p.upf, p.node)
	if err != nil {
		// Serve hasn't started, so stop the node, which unregisters its
		// metrics, without waiting for Serve to finish.
		p.node.Stop()
		p.node.Close()

		return fmt.Errorf("setting up Prometheus metrics: %w", err)
	}

	// Note: due to error with golangci-lint ("Error: G112: Potential Slowloris Attack
	// because ReadHeaderTimeout is not configured in the http.Server (gosec)"),
	// the ReadHeaderTimeout is set to the same value as in nginx (client_header_timeout)
	p.httpSrv = &http.Server{Addr: p.httpEndpoint, Handler: httpMux, ReadHeaderTimeout: 60 * time.Second}
	p.stopDone = make(chan struct{})

	return nil
}

// Run starts the agent -- it resolves the node ID, reads the interfaces'
// addresses and sets the datapath up -- and serves PFCP until the agent is
// stopped, by cancelling ctx or by Stop. It returns an error if the agent
// couldn't start, if a simulation failed, or if its HTTP server failed, which
// stops the agent. Cancelling ctx or calling Stop, while starting or during a
// simulation too, is a stop and not a failure. Run returns nil at once if Stop
// was called before it.
func (p *PFCPIface) Run(ctx context.Context) error {
	// Stop cancels startCtx to stop the start. Serving watches ctx itself.
	startCtx, cancel := context.WithCancelCause(ctx)

	p.mu.Lock()

	if p.stopped {
		p.mu.Unlock()
		cancel(nil)

		return nil
	}

	p.cancelRun = cancel
	startDone := make(chan struct{})
	p.startDone = startDone

	p.mu.Unlock()

	serve, startErr := p.startUp(startCtx)

	cancel(nil)
	close(startDone)

	if !serve {
		return startErr
	}

	// The HTTP server's result. Every way Serve returns, through Stop, also ends
	// the server: Stop shuts it down, or it failed and called Stop itself. So
	// this always gets a value, sent after any Stop the failure called has
	// finished.
	httpErr := make(chan error, 1)

	go func() {
		if err := p.httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.PfcpLog.Errorln("http server failed", err)
			p.Stop()

			httpErr <- fmt.Errorf("http server: %w", err)

			return
		}

		logger.PfcpLog.Infoln("http server closed")

		httpErr <- nil
	}()

	// Run can return without ctx being cancelled, so this goroutine also ends
	// when the agent stops, rather than outliving Run.
	go func() {
		select {
		case <-ctx.Done():
			logger.PfcpLog.Infoln("stopping the agent:", context.Cause(ctx))
			p.Stop()
		case <-p.stopDone:
		}
	}()

	// blocking
	p.node.Serve()

	err := <-httpErr

	// Serve returns once Stop has cancelled the node, and the server once Stop
	// has shut it down, both before Stop has finished cleaning up. Wait for
	// it, so a caller can start another agent as soon as Run returns.
	<-p.stopDone

	return err
}

// startUp starts the agent and runs any simulation, then sets the agent up to
// serve. It reports whether to serve; if not, it has released the datapath
// and returns Run's result. A stop while starting returns nil.
func (p *PFCPIface) startUp(ctx context.Context) (bool, error) {
	// stopping tells a failure caused by a stop from a real one.
	stopping := func(err error, what string) bool {
		if ctx.Err() != nil && errors.Is(err, ctx.Err()) {
			logger.PfcpLog.Infoln(what, "stopped:", context.Cause(ctx))

			return true
		}

		return false
	}

	// Until Serve runs, which releases the datapath when it stops, each return
	// releases whatever start set up.
	if err := p.upf.start(ctx, &p.conf); err != nil {
		p.upf.release()

		if stopping(err, "start") {
			return false, nil
		}

		return false, fmt.Errorf("starting the agent: %w", err)
	}

	if simulate.enable() {
		if err := p.upf.sim(ctx, simulate, &p.conf.SimInfo); err != nil {
			p.upf.release()

			// A signal stopped the simulation: the agent was asked to stop, so
			// it stops as it would once serving, without failing.
			if stopping(err, "simulation") {
				return false, nil
			}

			return false, fmt.Errorf("simulating sessions: %w", err)
		}

		if !simulate.keepGoing() {
			p.upf.release()

			return false, nil
		}
	}

	if err := p.setUp(ctx); err != nil {
		p.upf.release()

		if stopping(err, "start") {
			return false, nil
		}

		return false, err
	}

	return true, nil
}

// Stop stops the agent and waits for it to stop. While Run is starting the
// agent, Stop cancels the start and waits for Run to give up; before Run, it
// makes Run return at once.
func (p *PFCPIface) Stop() {
	p.mu.Lock()

	if p.stopDone == nil {
		// Not set up: Run hasn't been called, or is starting the agent.
		p.stopped = true

		if p.cancelRun != nil {
			p.cancelRun(errStopped)
		}

		startDone := p.startDone
		p.mu.Unlock()

		if startDone != nil {
			<-startDone
		}

		return
	}

	defer p.mu.Unlock()

	// Stop runs once. A second call, from a signal and from a failed HTTP
	// server, or by a caller after starting a replacement, would unregister
	// the replacement's metrics: Prometheus matches them by name, not by
	// instance.
	if p.stopped {
		return
	}

	p.stopped = true
	defer close(p.stopDone)

	ctxHttpShutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer func() {
		cancel()
	}()

	if err := p.httpSrv.Shutdown(ctxHttpShutdown); err != nil {
		logger.PfcpLog.Errorln("failed to shutdown http:", err)
	}

	p.node.Stop()

	// Wait for PFCP node shutdown
	p.node.Done()

	// Unregister the collectors, so another agent in this process can start.
	clearProm(p.uc, p.nc)
}
