// SPDX-FileCopyrightText: 2026 The Linux Foundation
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/omec-project/upf-epc/pkg/routectl"
)

func get(t *testing.T, h http.Handler, path string) (int, string) {
	t.Helper()

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil))

	body, err := io.ReadAll(rec.Body)
	if err != nil {
		t.Fatal(err)
	}

	return rec.Code, string(body)
}

func TestStatusBeforeAnyReconcile(t *testing.T) {
	if code, _ := get(t, newStatus().handler(), "/status"); code != http.StatusServiceUnavailable {
		t.Errorf("/status before a reconcile: %d", code)
	}
}

func TestStatusAndMetrics(t *testing.T) {
	st := newStatus()
	key := routectl.RouteKey{Iface: "core", Prefix: netip.MustParsePrefix("0.0.0.0/0")}
	mac := net.HardwareAddr{2, 0, 0, 0, 0, 0x0a}

	report := &routectl.Report{
		Desired: routectl.Desired{
			Routes:     []routectl.Route{{RouteKey: key, MAC: mac}},
			Unresolved: []routectl.RouteKey{key},
		},
		Set:       []routectl.Route{{RouteKey: key, MAC: mac}},
		Result:    routectl.Result{Failed: []routectl.RouteError{{RouteKey: key, Err: errors.New("refused")}}},
		Durations: routectl.Durations{Dump: time.Millisecond, Read: 2 * time.Millisecond},
	}

	st.record(report, nil, time.Now())
	st.record(&routectl.Report{}, errors.New("bessd is restarting"), time.Now())

	code, body := get(t, st.handler(), "/status")
	if code != http.StatusOK {
		t.Fatalf("/status: %d %s", code, body)
	}

	var js statusJSON
	if err := json.Unmarshal([]byte(body), &js); err != nil {
		t.Fatal(err)
	}

	// The last reconcile, and the errors of both.
	if js.Error != "bessd is restarting" {
		t.Errorf("error %q", js.Error)
	}

	if !slices.ContainsFunc(js.Recent, func(e timedError) bool { return e.Error == "core 0.0.0.0/0: refused" }) {
		t.Errorf("recent errors %v; want the refused route with its error", js.Recent)
	}

	_, metrics := get(t, st.handler(), "/metrics")

	for _, want := range []string{
		`routectl_reconciles_total{result="retry"} 1`,
		`routectl_reconciles_total{result="error"} 1`,
		`routectl_reconciles_changed_total 1`,
		`routectl_route_failures_total 1`,
		`routectl_unresolved_routes 1`,
		`routectl_step_duration_seconds_count{step="read"} 1`,
	} {
		if !strings.Contains(metrics, want) {
			t.Errorf("/metrics lacks %s", want)
		}
	}
}

func TestStatusKeepsRecentErrors(t *testing.T) {
	st := newStatus()

	for range recentErrors + 5 {
		st.record(&routectl.Report{}, errors.New("down"), time.Now())
	}

	_, body := get(t, st.handler(), "/status")

	var js statusJSON
	if err := json.Unmarshal([]byte(body), &js); err != nil {
		t.Fatal(err)
	}

	if len(js.Recent) != recentErrors {
		t.Errorf("%d recent errors; want %d", len(js.Recent), recentErrors)
	}
}

func TestLoadConfig(t *testing.T) {
	ifaces, err := loadConfig("../../conf/upf.jsonc")
	if err != nil {
		t.Fatal(err)
	}

	if !slices.Equal(ifaces, []string{"ens803f2", "ens803f3"}) {
		t.Errorf("interfaces %v", ifaces)
	}

	path := filepath.Join(t.TempDir(), "upf.jsonc")
	if err := os.WriteFile(path, []byte(`{"mode": "af_packet"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := loadConfig(path); !errors.Is(err, errNoIfaces) {
		t.Errorf("a config with no interfaces: %v", err)
	}
}
