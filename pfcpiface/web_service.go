// SPDX-License-Identifier: Apache-2.0
// Copyright 2020 Intel Corporation

package pfcpiface

import (
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"

	"github.com/omec-project/upf-epc/logger"
)

// NetworkSlice ... Config received for slice rates and DNN.
type NetworkSlice struct {
	SliceName string      `json:"sliceName"`
	SliceQos  SliceQos    `json:"sliceQos"`
	UeResInfo []UeResInfo `json:"ueResourceInfo"`
}

// SliceQos ... Slice level QOS rates. The rates are pointers so that a request that leaves one
// out can be told apart from one that sets it to 0, which means no limit.
type SliceQos struct {
	UplinkMbr    *uint64 `json:"uplinkMbr"`
	DownlinkMbr  *uint64 `json:"downlinkMbr"`
	BitrateUnit  string  `json:"bitrateUnit"`
	UlBurstBytes uint64  `json:"uplinkBurstSize"`
	DlBurstBytes uint64  `json:"downlinkBurstSize"`
}

// UeResInfo ... UE Pool and DNN info.
type UeResInfo struct {
	Dnn  string `json:"dnn"`
	Name string `json:"uePoolId"`
}

// maxSliceConfigBytes caps a slice config request body. A real one is a few hundred bytes; the
// cap keeps a client from making the handler buffer an unbounded body in memory.
const maxSliceConfigBytes = 1 << 20

type ConfigHandler struct {
	upf *upf
}

func setupConfigHandler(mux *http.ServeMux, upf *upf) {
	cfgHandler := ConfigHandler{upf: upf}
	mux.Handle("/v1/config/network-slices", &cfgHandler)
}

func (c *ConfigHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	logger.PfcpLog.Infoln("handle http request for /v1/config/network-slices")

	switch r.Method {
	case "PUT":
		fallthrough
	case "POST":
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxSliceConfigBytes))
		if err != nil {
			if tooLarge, ok := errors.AsType[*http.MaxBytesError](err); ok {
				logger.PfcpLog.Errorln("http request body exceeds", tooLarge.Limit, "bytes")
				sendHTTPResp(http.StatusRequestEntityTooLarge, w)

				return
			}

			logger.PfcpLog.Errorln("http req read body failed:", err)
			sendHTTPResp(http.StatusBadRequest, w)

			return
		}

		var nwSlice NetworkSlice

		err = json.Unmarshal(body, &nwSlice)
		if err != nil {
			logger.PfcpLog.Errorln("Json unmarshal failed for http request")
			sendHTTPResp(http.StatusBadRequest, w)

			return
		}

		// A missing rate would become an unlimited meter in calculateBitRates, so a request
		// that forgets one would silently lift that direction's limit.
		if nwSlice.SliceQos.UplinkMbr == nil || nwSlice.SliceQos.DownlinkMbr == nil {
			logger.PfcpLog.Errorln("slice config for", nwSlice.SliceName,
				"must set sliceQos.uplinkMbr and sliceQos.downlinkMbr")
			sendHTTPResp(http.StatusBadRequest, w)

			return
		}

		err = handleSliceConfig(&nwSlice, c.upf)

		switch {
		case err == nil:
			sendHTTPResp(http.StatusCreated, w)
		case errors.Is(err, errUnconfirmed):
			logger.PfcpLog.Errorln("adding slice info to datapath not confirmed:", err)
			sendHTTPResp(http.StatusGatewayTimeout, w)
		default:
			logger.PfcpLog.Errorln("adding slice info to datapath failed:", err)
			sendHTTPResp(http.StatusInternalServerError, w)
		}
	default:
		logger.PfcpLog.Infoln("refused", r.Method, "request: only PUT and POST are supported")
		w.Header().Set("Allow", "PUT, POST")
		sendHTTPResp(http.StatusMethodNotAllowed, w)
	}
}

func sendHTTPResp(status int, w http.ResponseWriter) {
	// Headers set after WriteHeader are not sent.
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)

	resp := make(map[string]string)

	switch status {
	case http.StatusCreated:
		resp["message"] = "Status Created"
	case http.StatusInternalServerError:
		resp["message"] = "Failed to add slice: the datapath refused the slice meter"
	case http.StatusGatewayTimeout:
		resp["message"] = "Slice not confirmed: the datapath did not answer every command, so the slice meter may be installed, partly or not at all"
	default:
		resp["message"] = "Failed to add slice"
	}

	jsonResp, err := json.Marshal(resp)
	if err != nil {
		logger.PfcpLog.Errorln("error happened in JSON marshal:", err)
	}

	_, err = w.Write(jsonResp)
	if err != nil {
		logger.PfcpLog.Errorln("http response write failed:", err)
	}
}

// Bit rate units a slice config's bitrateUnit can name.
const (
	unitBps  = "bps"
	unitKbps = "Kbps"
	unitMbps = "Mbps"
	unitGbps = "Gbps"
)

// calculateBitRates converts a rate in the given unit to bit/s. The default unit is Mbps.
// Outside "bps", a rate of 0 means no limit and becomes math.MaxInt64, and so does a rate
// whose bit/s value exceeds it. The check runs before the multiplication: an int64 product
// that overflowed could wrap to a small positive rate and throttle the slice instead.
func calculateBitRates(mbr uint64, rate string) uint64 {
	var unit uint64

	switch rate {
	case unitBps:
		return mbr
	case unitKbps:
		unit = KB
	case unitGbps:
		unit = GB
	case unitMbps:
		fallthrough
	default:
		unit = MB
	}

	if mbr == 0 || mbr > math.MaxInt64/unit {
		return math.MaxInt64
	}

	return mbr * unit
}

// handleSliceConfig installs the meter of nwSlice, and returns addSliceInfo's error if the
// datapath did not confirm it.
func handleSliceConfig(nwSlice *NetworkSlice, upf *upf) error {
	logger.PfcpLog.Infoln("handle slice config:", nwSlice.SliceName)

	ulMbr := calculateBitRates(*nwSlice.SliceQos.UplinkMbr,
		nwSlice.SliceQos.BitrateUnit)
	dlMbr := calculateBitRates(*nwSlice.SliceQos.DownlinkMbr,
		nwSlice.SliceQos.BitrateUnit)

	logger.PfcpLog.Infof("slice %s: uplink %d bps, downlink %d bps", nwSlice.SliceName, ulMbr, dlMbr)

	sliceInfo := SliceInfo{
		name:         nwSlice.SliceName,
		uplinkMbr:    ulMbr,
		downlinkMbr:  dlMbr,
		ulBurstBytes: nwSlice.SliceQos.UlBurstBytes,
		dlBurstBytes: nwSlice.SliceQos.DlBurstBytes,
	}

	if len(nwSlice.UeResInfo) > 0 {
		sliceInfo.ueResList = make([]UeResource, 0)

		for _, ueRes := range nwSlice.UeResInfo {
			var ueResInfo UeResource
			ueResInfo.dnn = ueRes.Dnn
			ueResInfo.name = ueRes.Name
			sliceInfo.ueResList = append(sliceInfo.ueResList, ueResInfo)
		}
	}

	return upf.addSliceInfo(&sliceInfo)
}
