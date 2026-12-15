// SPDX-FileCopyrightText: 2026 Intel Corporation
// SPDX-License-Identifier: Apache-2.0

package pfcpiface

import (
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// sliceRecordingDP records the slice meters the config handler installs.
type sliceRecordingDP struct {
	fakeDP
	slices []*SliceInfo
	err    error // returned by AddSliceInfo
}

func (d *sliceRecordingDP) AddSliceInfo(sliceInfo *SliceInfo) error {
	d.slices = append(d.slices, sliceInfo)
	return d.err
}

func serveSliceConfig(t *testing.T, method, body string) (*httptest.ResponseRecorder, *sliceRecordingDP) {
	t.Helper()

	dp := &sliceRecordingDP{}
	handler := &ConfigHandler{upf: &upf{Datapath: dp}}
	req := httptest.NewRequestWithContext(t.Context(), method, "/v1/config/network-slices", strings.NewReader(body))
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	return rec, dp
}

func responseMessage(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()

	// rec.Header() is the live map, which still takes headers set after WriteHeader; Result()
	// holds the headers as they were sent.
	if got := rec.Result().Header.Get("Content-Type"); got != "application/json" {
		t.Errorf("Content-Type = %q, want application/json", got)
	}

	var resp map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("response body %q is not one JSON object: %v", rec.Body.String(), err)
	}

	return resp["message"]
}

// A body that does not parse must not install a meter: an empty slice config has no rates, which
// calculateBitRates turns into an unlimited meter, so applying it would lift the slice's limit.
func TestConfigHandlerRefusesMalformedSliceWithoutApplyingIt(t *testing.T) {
	rec, dp := serveSliceConfig(t, http.MethodPost, `{"sliceName": `)

	if rec.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want %d", rec.Code, http.StatusBadRequest)
	}

	if got := responseMessage(t, rec); got != "Failed to add slice" {
		t.Errorf("message = %q, want %q", got, "Failed to add slice")
	}

	if len(dp.slices) != 0 {
		t.Errorf("a malformed request installed %d slice meter(s), want none", len(dp.slices))
	}
}

func TestConfigHandlerAppliesValidSlice(t *testing.T) {
	body := `{"sliceName": "slice1", "sliceQos": {"uplinkMbr": 10, "downlinkMbr": 20, "bitrateUnit": "Mbps"}}`
	rec, dp := serveSliceConfig(t, http.MethodPut, body)

	if rec.Code != http.StatusCreated {
		t.Errorf("status = %d, want %d", rec.Code, http.StatusCreated)
	}

	if got := responseMessage(t, rec); got != "Status Created" {
		t.Errorf("message = %q, want %q", got, "Status Created")
	}

	if len(dp.slices) != 1 {
		t.Fatalf("installed %d slice meter(s), want 1", len(dp.slices))
	}

	if got := dp.slices[0]; got.name != "slice1" || got.uplinkMbr != 10*MB || got.downlinkMbr != 20*MB {
		t.Errorf("installed slice %+v, want slice1 with 10 Mbps uplink and 20 Mbps downlink", *got)
	}
}

// The client must not be told a meter was created when the datapath refused it or never
// answered, and the UPF must keep its record of the last slice that was confirmed.
func TestConfigHandlerReportsSliceTheDatapathDidNotConfirm(t *testing.T) {
	for name, tc := range map[string]struct {
		err         error
		wantStatus  int
		wantMessage string
	}{
		"meter refused": {
			ErrOperationFailedWithReason("slice meter", "the datapath refused the meter"),
			http.StatusInternalServerError,
			"Failed to add slice: the datapath refused the slice meter",
		},
		"meter unconfirmed": {
			fmt.Errorf("slice meter: %w", errUnconfirmed),
			http.StatusGatewayTimeout,
			"Slice not confirmed: the datapath did not answer every command, so the slice meter may be installed, partly or not at all",
		},
	} {
		t.Run(name, func(t *testing.T) {
			dp := &sliceRecordingDP{}
			u := &upf{Datapath: dp}
			handler := &ConfigHandler{upf: u}

			put := func(body string) *httptest.ResponseRecorder {
				rec := httptest.NewRecorder()
				handler.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodPut,
					"/v1/config/network-slices", strings.NewReader(body)))

				return rec
			}

			if rec := put(`{"sliceName": "old", "sliceQos": {"uplinkMbr": 10, "downlinkMbr": 20}}`); rec.Code != http.StatusCreated {
				t.Fatalf("status of the first slice = %d, want %d", rec.Code, http.StatusCreated)
			}

			dp.err = tc.err
			rec := put(`{"sliceName": "new", "sliceQos": {"uplinkMbr": 30, "downlinkMbr": 40}}`)

			if rec.Code != tc.wantStatus {
				t.Errorf("status = %d, want %d", rec.Code, tc.wantStatus)
			}

			if got := responseMessage(t, rec); got != tc.wantMessage {
				t.Errorf("message = %q, want %q", got, tc.wantMessage)
			}

			if len(dp.slices) != 2 {
				t.Errorf("sent %d slice meter(s) to the datapath, want 2", len(dp.slices))
			}

			if u.sliceInfo == nil || u.sliceInfo.name != "old" {
				t.Errorf("recorded slice = %+v, want the confirmed slice \"old\"", u.sliceInfo)
			}
		})
	}
}

// overlapDP reports whether two slice meters were ever being installed at once.
type overlapDP struct {
	fakeDP
	installing atomic.Int32
	overlapped atomic.Bool
}

func (d *overlapDP) AddSliceInfo(*SliceInfo) error {
	if d.installing.Add(1) > 1 {
		d.overlapped.Store(true)
	}

	time.Sleep(5 * time.Millisecond)
	d.installing.Add(-1)

	return nil
}

// The uplink and downlink meters are separate commands, so requests served at once could leave
// the uplink meter of one and the downlink meter of the other.
func TestAddSliceInfoInstallsOneSliceAtATime(t *testing.T) {
	dp := &overlapDP{}
	u := &upf{Datapath: dp}

	var wg sync.WaitGroup

	for range 4 {
		wg.Go(func() {
			if err := u.addSliceInfo(&SliceInfo{}); err != nil {
				t.Errorf("addSliceInfo: %v", err)
			}
		})
	}

	wg.Wait()

	if dp.overlapped.Load() {
		t.Error("two slice meters were installed at once")
	}
}

// A request that leaves a rate out must not install a meter: calculateBitRates would turn the
// missing rate into an unlimited one. An explicit 0, which means no limit, is still accepted.
func TestConfigHandlerRefusesSliceWithoutRates(t *testing.T) {
	for name, body := range map[string]string{
		"no sliceQos":  `{"sliceName": "slice1"}`,
		"no uplink":    `{"sliceName": "slice1", "sliceQos": {"downlinkMbr": 20}}`,
		"no downlink":  `{"sliceName": "slice1", "sliceQos": {"uplinkMbr": 10}}`,
		"null uplink":  `{"sliceName": "slice1", "sliceQos": {"uplinkMbr": null, "downlinkMbr": 20}}`,
		"empty object": `{}`,
	} {
		t.Run(name, func(t *testing.T) {
			rec, dp := serveSliceConfig(t, http.MethodPost, body)

			if rec.Code != http.StatusBadRequest {
				t.Errorf("status = %d, want %d", rec.Code, http.StatusBadRequest)
			}

			if len(dp.slices) != 0 {
				t.Errorf("installed %d slice meter(s), want none", len(dp.slices))
			}
		})
	}
}

func TestConfigHandlerAcceptsExplicitZeroRates(t *testing.T) {
	rec, dp := serveSliceConfig(t, http.MethodPost,
		`{"sliceName": "slice1", "sliceQos": {"uplinkMbr": 0, "downlinkMbr": 0}}`)

	if rec.Code != http.StatusCreated {
		t.Errorf("status = %d, want %d", rec.Code, http.StatusCreated)
	}

	if len(dp.slices) != 1 {
		t.Errorf("installed %d slice meter(s), want 1", len(dp.slices))
	}
}

func TestConfigHandlerRefusesOversizedBody(t *testing.T) {
	body := `{"sliceName": "` + strings.Repeat("a", maxSliceConfigBytes) + `"}`
	rec, dp := serveSliceConfig(t, http.MethodPost, body)

	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("status = %d, want %d", rec.Code, http.StatusRequestEntityTooLarge)
	}

	if got := responseMessage(t, rec); got != "Failed to add slice" {
		t.Errorf("message = %q, want %q", got, "Failed to add slice")
	}

	if len(dp.slices) != 0 {
		t.Errorf("installed %d slice meter(s), want none", len(dp.slices))
	}
}

// RFC 9110 section 15.5.6: a 405 response must list the allowed methods in Allow.
func TestConfigHandlerRefusesOtherMethodsWithAllow(t *testing.T) {
	rec, dp := serveSliceConfig(t, http.MethodGet, "")

	if rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("status = %d, want %d", rec.Code, http.StatusMethodNotAllowed)
	}

	if got := rec.Result().Header.Get("Allow"); got != "PUT, POST" {
		t.Errorf("Allow = %q, want %q", got, "PUT, POST")
	}

	if len(dp.slices) != 0 {
		t.Errorf("installed %d slice meter(s), want none", len(dp.slices))
	}
}

func TestCalculateBitRates(t *testing.T) {
	const unlimited = uint64(math.MaxInt64)

	for _, tc := range []struct {
		name string
		mbr  uint64
		unit string
		want uint64
	}{
		{"bps passes through", 1234, unitBps, 1234},
		{"Kbps", 5, unitKbps, 5 * KB},
		{"Mbps", 10, unitMbps, 10 * MB},
		{"Gbps", 2, unitGbps, 2 * GB},
		{"unknown unit is Mbps", 10, "furlongs", 10 * MB},
		{"zero is unlimited", 0, unitMbps, unlimited},
		{"largest Gbps that fits", math.MaxInt64 / GB, unitGbps, math.MaxInt64 / GB * GB},
		{"one past the largest Gbps is unlimited", math.MaxInt64/GB + 1, unitGbps, unlimited},
		// 18446744074 Gbps wraps an int64 product to 290448384 bit/s (about 290 Mbps),
		// which the old code installed as a real limit.
		{"Gbps that used to wrap to a small rate", 18446744074, unitGbps, unlimited},
		{"rate above MaxInt64 is unlimited", math.MaxUint64, unitKbps, unlimited},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := calculateBitRates(tc.mbr, tc.unit); got != tc.want {
				t.Errorf("calculateBitRates(%d, %q) = %d, want %d", tc.mbr, tc.unit, got, tc.want)
			}
		})
	}
}

// The API has no authentication and shares its port with /metrics, so the agent serves it only
// when the configuration asks for it.
func TestSliceConfigAPIIsServedOnlyWhenEnabled(t *testing.T) {
	for name, tc := range map[string]struct {
		cpiface    string
		wantStatus int
		wantSlices int
	}{
		"default":  {`{}`, http.StatusNotFound, 0},
		"disabled": {`{"enable_slice_config_api": false}`, http.StatusNotFound, 0},
		"enabled":  {`{"enable_slice_config_api": true}`, http.StatusCreated, 1},
	} {
		t.Run(name, func(t *testing.T) {
			useTestRegistry(t)

			confPath := filepath.Join(t.TempDir(), "upf.jsonc")
			mustWriteStringToDisk(`{"mode": "dpdk", "cpiface": `+tc.cpiface+`}`, confPath)

			conf, err := LoadConfigFile(confPath)
			if err != nil {
				t.Fatalf("LoadConfigFile: %v", err)
			}

			port := freePort(t)
			dp := &sliceRecordingDP{}
			p := runnableAgent(t, port, dp)
			p.conf.CPIface.EnableSliceConfigAPI = conf.CPIface.EnableSliceConfigAPI

			done := runAgent(p)
			waitForHTTP(t, port)

			request := func(method, path, body string) int {
				req, err := http.NewRequestWithContext(t.Context(), method,
					"http://127.0.0.1:"+port+path, strings.NewReader(body))
				if err != nil {
					t.Fatalf("building the request: %v", err)
				}

				resp, err := http.DefaultClient.Do(req)
				if err != nil {
					t.Fatalf("%s %s: %v", method, path, err)
				}
				defer resp.Body.Close()

				return resp.StatusCode
			}

			if got := request(http.MethodPost, "/v1/config/network-slices",
				`{"sliceName": "slice1", "sliceQos": {"uplinkMbr": 10, "downlinkMbr": 20}}`); got != tc.wantStatus {
				t.Errorf("slice config status = %d, want %d", got, tc.wantStatus)
			}

			if got := request(http.MethodGet, "/metrics", ""); got != http.StatusOK {
				t.Errorf("metrics status = %d, want %d", got, http.StatusOK)
			}

			p.Stop()

			if err := waitForRun(t, done); err != nil {
				t.Fatalf("Run returned %v, want nil", err)
			}

			if len(dp.slices) != tc.wantSlices {
				t.Errorf("installed %d slice meter(s), want %d", len(dp.slices), tc.wantSlices)
			}
		})
	}
}
