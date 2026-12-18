// SPDX-FileCopyrightText: 2026 The Linux Foundation
// SPDX-License-Identifier: Apache-2.0

// Command routectl keeps BESS's routes in step with the kernel's: the route
// controller of plans/route-control-go.md. It reads the interface names from
// the agent's upf.jsonc, programs bessd, and serves its last reconcile on
// /status and its metrics on /metrics.
package main

import (
	"context"
	"errors"
	"flag"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/omec-project/upf-epc/logger"
	pb "github.com/omec-project/upf-epc/pfcpiface/bess_pb"
	"github.com/omec-project/upf-epc/pkg/routectl"
	"github.com/omec-project/upf-epc/pkg/routectl/bess"
	"github.com/omec-project/upf-epc/pkg/routectl/kernel"
	"google.golang.org/grpc"
	"google.golang.org/grpc/connectivity"
)

var (
	configPath = flag.String("config", "upf.jsonc", "path to upf config")
	bessAddr   = flag.String("bess", "localhost:10514", "BESS IP/port combo")
	httpAddr   = flag.String("http", ":8081", "address to serve /status and /metrics on")
)

// versionRetry is how often routectl checks for bessd at start.
const versionRetry = time.Second

func main() {
	flag.Parse()

	if err := run(); err != nil {
		logger.RouteLog.Fatalln(err)
	}
}

func run() error {
	ifaces, err := loadConfig(*configPath)
	if err != nil {
		return err
	}
	logger.RouteLog.Infoln("watching", ifaces, "for bessd at", *bessAddr)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	conn, err := bess.Dial(ctx, *bessAddr)
	if err != nil {
		return err
	}

	defer conn.Close() //nolint:errcheck // exiting

	adapter := bess.New(pb.NewBESSControlClient(conn))

	if err = waitForBESS(ctx, adapter, ifaces[0]); err != nil {
		return err
	}

	k := kernel.New()
	defer k.Close() //nolint:errcheck // exiting

	// Subscribe before the first reconcile, so it misses no change.
	kernelChanged, err := k.Watch(ctx)
	if err != nil {
		return err
	}

	changed := make(chan struct{}, 1)
	go forward(ctx, kernelChanged, changed)
	go watchReconnects(ctx, conn, changed)

	st := newStatus()
	srv := &http.Server{Addr: *httpAddr, Handler: st.handler(), ReadHeaderTimeout: 10 * time.Second}

	go func() {
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.RouteLog.Errorln("serving status:", err)
		}
	}()

	loop := &routectl.Loop{
		Reconciler: &routectl.Reconciler{Kernel: k, Datapath: adapter, Ifaces: ifaces},
		Done: func(report *routectl.Report, err error) {
			st.record(report, err, time.Now())
			logReconcile(report, err)
		},
	}

	loop.Run(ctx, changed)

	shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	return srv.Shutdown(shutdown)
}

// waitForBESS waits until bessd answers on iface's route module. bessd may
// still be starting, or rebuilding the pipeline; a bessd without the
// IPLookup commands routectl needs is an error.
func waitForBESS(ctx context.Context, adapter *bess.Adapter, iface string) error {
	for {
		err := adapter.CheckVersion(ctx, iface)
		switch {
		case err == nil:
			return nil
		case errors.Is(err, bess.ErrOldBESS):
			return err
		}

		logger.RouteLog.Infoln("waiting for bessd:", err)

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(versionRetry):
		}
	}
}

// forward passes signals from in to out, folding them.
func forward(ctx context.Context, in <-chan struct{}, out chan<- struct{}) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-in:
			notify(out)
		}
	}
}

func notify(ch chan<- struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

// watchReconnects signals a reconcile whenever the channel to bessd comes
// back to READY: bessd may have restarted with an empty pipeline.
func watchReconnects(ctx context.Context, conn *grpc.ClientConn, changed chan<- struct{}) {
	state := conn.GetState()

	for conn.WaitForStateChange(ctx, state) {
		next := conn.GetState()
		if next == connectivity.Ready && state != connectivity.Ready {
			logger.RouteLog.Infoln("reconnected to bessd")
			notify(changed)
		}

		state = next
	}
}

func logReconcile(report *routectl.Report, err error) {
	switch {
	case err != nil:
		logger.RouteLog.Warnln("reconcile failed:", err)
	case report.Changed():
		logger.RouteLog.Infof("reconciled: set %v, removed %v", report.Set, report.Remove)
	default:
		logger.RouteLog.Debugln("reconciled: no change")
	}

	for _, f := range report.Result.Failed {
		logger.RouteLog.Warnln("route failed:", f.Error())
	}

	for _, e := range report.Result.Errors {
		logger.RouteLog.Warnln(e)
	}

	for _, e := range report.ProbeErrors {
		logger.RouteLog.Debugln(e)
	}
}
