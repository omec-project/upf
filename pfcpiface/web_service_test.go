// SPDX-FileCopyrightText: 2026 Intel Corporation
// SPDX-License-Identifier: Apache-2.0

package pfcpiface

import (
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// sliceRecordingDP records the slice meters the config handler installs.
type sliceRecordingDP struct {
	fakeDP
	slices []*SliceInfo
}

func (d *sliceRecordingDP) AddSliceInfo(sliceInfo *SliceInfo) error {
	d.slices = append(d.slices, sliceInfo)
	return nil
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
