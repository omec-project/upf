// SPDX-FileCopyrightText: 2026 The Linux Foundation
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/omec-project/upf-epc/logger"
	"github.com/omec-project/upf-epc/pkg/routectl"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// recentErrors is how many errors /status keeps.
const recentErrors = 20

// status keeps the last reconcile for /status and counts reconciles for
// /metrics. record is called from the loop's goroutine and the handlers
// from the HTTP server's, so it holds a lock.
type status struct {
	mu     sync.Mutex
	last   *statusJSON
	errors []timedError

	registry   *prometheus.Registry
	reconciles *prometheus.CounterVec
	changed    prometheus.Counter
	failed     prometheus.Counter
	probeErrs  prometheus.Counter
	durations  *prometheus.HistogramVec
	unresolved prometheus.Gauge
	multipath  prometheus.Gauge
}

type timedError struct {
	Time  time.Time `json:"time"`
	Error string    `json:"error"`
}

// statusJSON is what /status serves: the last reconcile, routes as text.
type statusJSON struct {
	Time       time.Time         `json:"time"`
	Error      string            `json:"error,omitempty"`
	Desired    []string          `json:"desired"`
	Applied    []string          `json:"applied"`
	Broken     []string          `json:"broken,omitempty"`
	Unresolved []string          `json:"unresolved,omitempty"`
	Multipath  []string          `json:"multipath,omitempty"`
	Set        []string          `json:"set,omitempty"`
	Remove     []string          `json:"remove,omitempty"`
	Failed     []string          `json:"failed,omitempty"`
	Errors     []string          `json:"errors,omitempty"`
	Durations  map[string]string `json:"durations"`
	Recent     []timedError      `json:"recent_errors,omitempty"`
}

func newStatus() *status {
	s := &status{
		registry: prometheus.NewRegistry(),
		reconciles: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "routectl_reconciles_total",
			Help: "Reconciles, by result: ok, retry (some routes or modules failed) or error (a read or the batch failed).",
		}, []string{"result"}),
		changed: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "routectl_reconciles_changed_total",
			Help: "Reconciles that found a difference between the kernel and the datapath.",
		}),
		failed: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "routectl_route_failures_total",
			Help: "Routes the datapath refused, or whose change has an unknown outcome.",
		}),
		probeErrs: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "routectl_probe_errors_total",
			Help: "Probes that could not be sent.",
		}),
		durations: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "routectl_step_duration_seconds",
			Help:    "How long each step of a reconcile took: dump, read, apply or probe.",
			Buckets: prometheus.ExponentialBuckets(0.0005, 2, 14),
		}, []string{"step"}),
		unresolved: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "routectl_unresolved_routes",
			Help: "Routes on the drop gate until their next hop resolves.",
		}),
		multipath: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "routectl_multipath_routes",
			Help: "Routes the kernel spreads over several next hops, of which one is programmed.",
		}),
	}

	s.registry.MustRegister(s.reconciles, s.changed, s.failed, s.probeErrs, s.durations, s.unresolved, s.multipath)

	return s
}

// record takes in one reconcile's report and error.
func (s *status) record(report *routectl.Report, err error, at time.Time) {
	result := "ok"

	switch {
	case err != nil:
		result = "error"
	case report.NeedsRetry():
		result = "retry"
	}

	s.reconciles.WithLabelValues(result).Inc()

	if report.Changed() {
		s.changed.Inc()
	}

	s.failed.Add(float64(len(report.Result.Failed)))
	s.probeErrs.Add(float64(len(report.ProbeErrors)))

	for step, d := range map[string]time.Duration{
		"dump": report.Durations.Dump, "read": report.Durations.Read,
		"apply": report.Durations.Apply, "probe": report.Durations.Probe,
	} {
		if d > 0 {
			s.durations.WithLabelValues(step).Observe(d.Seconds())
		}
	}

	if err == nil {
		s.unresolved.Set(float64(len(report.Desired.Unresolved)))
		s.multipath.Set(float64(len(report.Desired.Multipath)))
	}

	js := toJSON(report, err, at)

	s.mu.Lock()
	defer s.mu.Unlock()

	var errs []string
	if err != nil {
		errs = append(errs, err.Error())
	}

	errs = append(errs, js.Failed...)
	errs = append(errs, js.Errors...)

	for _, e := range errs {
		s.errors = append(s.errors, timedError{Time: at, Error: e})
	}

	if n := len(s.errors); n > recentErrors {
		s.errors = s.errors[n-recentErrors:]
	}

	s.last = js
}

func toJSON(report *routectl.Report, err error, at time.Time) *statusJSON {
	js := &statusJSON{
		Time:       at,
		Desired:    texts(report.Desired.Routes),
		Applied:    texts(report.Applied),
		Broken:     texts(report.Broken),
		Unresolved: texts(report.Desired.Unresolved),
		Multipath:  texts(report.Desired.Multipath),
		Set:        texts(report.Set),
		Remove:     texts(report.Remove),
		Failed:     errorTexts(report.Result.Failed),
		Durations: map[string]string{
			"dump": report.Durations.Dump.String(), "read": report.Durations.Read.String(),
			"apply": report.Durations.Apply.String(), "probe": report.Durations.Probe.String(),
		},
	}

	if err != nil {
		js.Error = err.Error()
	}

	for _, e := range report.Result.Errors {
		js.Errors = append(js.Errors, e.Error())
	}

	for _, e := range report.ProbeErrors {
		js.Errors = append(js.Errors, e.Error())
	}

	return js
}

// errorTexts uses Error, not String: a RouteError's String is its
// RouteKey's, without the error.
func errorTexts(errs []routectl.RouteError) []string {
	out := make([]string, 0, len(errs))
	for _, e := range errs {
		out = append(out, e.Error())
	}

	return out
}

func texts[T interface{ String() string }](items []T) []string {
	out := make([]string, 0, len(items))
	for _, it := range items {
		out = append(out, it.String())
	}

	return out
}

// handler serves /status and /metrics.
func (s *status) handler() http.Handler {
	mux := http.NewServeMux()
	mux.Handle("/metrics", promhttp.HandlerFor(s.registry, promhttp.HandlerOpts{}))
	mux.HandleFunc("/status", func(w http.ResponseWriter, _ *http.Request) {
		s.mu.Lock()
		last := s.last
		recent := slices.Clone(s.errors)
		s.mu.Unlock()

		if last == nil {
			http.Error(w, "no reconcile yet", http.StatusServiceUnavailable)
			return
		}

		out := *last
		out.Recent = recent

		w.Header().Set("Content-Type", "application/json")

		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		if err := enc.Encode(out); err != nil {
			logger.RouteLog.Debugln("writing /status:", err)
		}
	})

	return mux
}
