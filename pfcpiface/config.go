// Copyright (C) 2026 Intel Corporation
// Copyright 2022-present Open Networking Foundation
// SPDX-License-Identifier: Apache-2.0

package pfcpiface

import (
	"encoding/json"
	"net"
	"os"
	"strings"
	"time"

	"github.com/omec-project/upf-epc/logger"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

const (
	// Default values
	maxReqRetriesDefault = 5
	respTimeoutDefault   = 2 * time.Second
	hbIntervalDefault    = 5 * time.Second
	readTimeoutDefault   = 15 * time.Second

	urrPollIntervalDefault = 5 * time.Second
	// urrPollIntervalMin leaves a read of the counters, which must end before the next
	// poll, the time it needs.
	urrPollIntervalMin = time.Second
)

// Conf : Json conf struct.
type Conf struct {
	Mode                     string           `json:"mode"`
	AccessIface              IfaceType        `json:"access"`
	CoreIface                IfaceType        `json:"core"`
	CPIface                  CPIfaceInfo      `json:"cpiface"`
	EnableGtpuPathMonitoring bool             `json:"enable_gtpu_path_monitoring"`
	EnableFlowMeasure        bool             `json:"measure_flow"`
	EnableUsageReporting     bool             `json:"enable_usage_reporting"`
	GtpPsc                   bool             `json:"gtppsc"`
	URRPollInterval          string           `json:"urr_poll_interval"`
	SimInfo                  SimModeInfo      `json:"sim"`
	ConnTimeout              uint32           `json:"conn_timeout"` // TODO(max): unused, remove
	ReadTimeout              uint32           `json:"read_timeout"` // TODO(max): convert to duration string
	EnableNotifyBess         bool             `json:"enable_notify_bess"`
	EnableEndMarker          bool             `json:"enable_end_marker"`
	NotifySockAddr           string           `json:"notify_sockaddr"`
	EndMarkerSockAddr        string           `json:"endmarker_sockaddr"`
	LogLevel                 zapcore.Level    `json:"log_level"`
	QciQosConfig             []QciQosConfig   `json:"qci_qos_config"`
	SliceMeterConfig         SliceMeterConfig `json:"slice_rate_limit_config"`
	MaxReqRetries            uint8            `json:"max_req_retries"`
	RespTimeout              string           `json:"resp_timeout"`
	EnableHBTimer            bool             `json:"enable_hbTimer"`
	HeartBeatInterval        string           `json:"heart_beat_interval"`
	N4Addr                   string           `json:"n4_addr"`
}

// QciQosConfig : Qos configured attributes.
type QciQosConfig struct {
	QCI                uint8  `json:"qci"`
	CBS                uint32 `json:"cbs"`
	PBS                uint32 `json:"pbs"`
	EBS                uint32 `json:"ebs"`
	BurstDurationMs    uint32 `json:"burst_duration_ms"`
	SchedulingPriority uint32 `json:"priority"`
}

type SliceMeterConfig struct {
	N6RateBps    uint64 `json:"n6_bps"`
	N6BurstBytes uint64 `json:"n6_burst_bytes"`
	N3RateBps    uint64 `json:"n3_bps"`
	N3BurstBytes uint64 `json:"n3_burst_bytes"`
}

// SimModeInfo : Sim mode attributes.
type SimModeInfo struct {
	MaxSessions uint32 `json:"max_sessions"`
	StartUEIP   net.IP `json:"start_ue_ip"`
	StartENBIP  net.IP `json:"start_enb_ip"`
	StartAUPFIP net.IP `json:"start_aupf_ip"`
	N6AppIP     net.IP `json:"n6_app_ip"`
	N9AppIP     net.IP `json:"n9_app_ip"`
	StartN3TEID string `json:"start_n3_teid"`
	StartN9TEID string `json:"start_n9_teid"`
	UplinkMBR   uint64 `json:"uplink_mbr"`
	DownlinkMBR uint64 `json:"downlink_mbr"`
	UplinkGBR   uint64 `json:"uplink_gbr"`
	DownlinkGBR uint64 `json:"downlink_gbr"`
}

// CPIfaceInfo : CPIface interface settings.
type CPIfaceInfo struct {
	Peers           []string `json:"peers"`
	UseFQDN         bool     `json:"use_fqdn"`
	NodeID          string   `json:"hostname"`
	HTTPPort        string   `json:"http_port"`
	Dnn             string   `json:"dnn"`
	EnableUeIPAlloc bool     `json:"enable_ue_ip_alloc"`
	// EnableSliceConfigAPI serves the HTTP API that changes the slice meter at runtime. It
	// is off by default: the API has no authentication and shares its port with /metrics.
	EnableSliceConfigAPI bool `json:"enable_slice_config_api"`
	// UEIPPools holds the pools UE addresses are allocated from, one per DNN, selected
	// by the Network Instance of the PDI.
	UEIPPools []UEIPPoolInfo `json:"ue_ip_pools"`
	// UEIPPool is the former single-pool key; it is deprecated and migrated into UEIPPools
	// on load.
	UEIPPool string `json:"ue_ip_pool"`
	// ueIPPoolLegacy records that UEIPPools came from the legacy ue_ip_pool, whose single
	// pool served every Network Instance and keeps doing so.
	ueIPPoolLegacy bool
}

// UEIPPoolInfo : UE IP pool dedicated to one DNN.
type UEIPPoolInfo struct {
	Dnn  string `json:"dnn"`
	Pool string `json:"pool"`
}

// IfaceType : Gateway interface struct.
type IfaceType struct {
	IfName string `json:"ifname"`
}

// validateConf checks that the given config reaches a baseline of correctness.
func validateConf(conf Conf) error {
	// Mode is only relevant in a BESS deployment.
	validModes := map[string]struct{}{
		"af_xdp":    {},
		"af_packet": {},
		"dpdk":      {},
		"sim":       {},
	}
	if _, ok := validModes[conf.Mode]; !ok {
		return ErrInvalidArgumentWithReason("conf.Mode", conf.Mode, "invalid mode")
	}

	if err := validateUEIPPoolAndPeers(conf); err != nil {
		return err
	}
	if err := validateTimeouts(conf); err != nil {
		return err
	}

	return validateUsageReporting(conf)
}

// validateUsageReporting checks the settings of URR usage reporting, which measures
// usage with the flow-measure modules and so needs them enabled.
func validateUsageReporting(conf Conf) error {
	if !conf.EnableUsageReporting {
		return nil
	}

	if !conf.EnableFlowMeasure {
		return ErrInvalidArgumentWithReason("conf.EnableUsageReporting", conf.EnableUsageReporting,
			"usage reporting needs measure_flow")
	}

	if conf.URRPollInterval == "" {
		return nil
	}

	d, err := time.ParseDuration(conf.URRPollInterval)
	if err != nil {
		return ErrInvalidArgumentWithReason("conf.URRPollInterval", conf.URRPollInterval, "invalid duration")
	}

	if d < urrPollIntervalMin {
		return ErrInvalidArgumentWithReason("conf.URRPollInterval", conf.URRPollInterval,
			"shorter than "+urrPollIntervalMin.String())
	}

	return nil
}

// legacyUEIPPoolDnn is the DNN given to a legacy ue_ip_pool when cpiface.dnn is not set.
const legacyUEIPPoolDnn = "internet"

// migrateLegacyUEIPPool turns the deprecated single ue_ip_pool into a ue_ip_pools entry for
// cpiface.dnn (or "internet" when unset), so existing configurations keep working. The
// pool still serves every Network Instance, as it did before pools were per DNN. It is
// idempotent: a migrated configuration has no ue_ip_pool left.
func migrateLegacyUEIPPool(conf *Conf) error {
	if conf.CPIface.UEIPPool == "" {
		return nil
	}

	if len(conf.CPIface.UEIPPools) > 0 {
		return ErrInvalidArgumentWithReason("conf.UEIPPool", conf.CPIface.UEIPPool,
			"ue_ip_pool is deprecated and cannot be combined with ue_ip_pools")
	}

	dnn := conf.CPIface.Dnn
	if dnn == "" {
		dnn = legacyUEIPPoolDnn
	}

	logger.InitLog.Warnf("ue_ip_pool is deprecated, use ue_ip_pools: [{\"dnn\": ..., \"pool\": ...}]; "+
		"using it as the pool of dnn %q and of every other Network Instance", dnn)

	conf.CPIface.UEIPPools = []UEIPPoolInfo{{Dnn: dnn, Pool: conf.CPIface.UEIPPool}}
	conf.CPIface.UEIPPool = ""
	conf.CPIface.ueIPPoolLegacy = true

	return nil
}

func validateUEIPPoolAndPeers(conf Conf) error {
	if conf.CPIface.EnableUeIPAlloc {
		// Checked without building the pools, which hold one entry per address and are
		// built once, by NewUPF.
		if err := validateIPPools(conf.CPIface.UEIPPools); err != nil {
			return err
		}
	}

	for _, peer := range conf.CPIface.Peers {
		ip := net.ParseIP(peer)
		if ip == nil {
			return ErrInvalidArgumentWithReason("conf.CPIface.Peers", peer, "invalid IP")
		}
	}
	return nil
}

func validateTimeouts(conf Conf) error {
	if _, err := time.ParseDuration(conf.RespTimeout); err != nil {
		return ErrInvalidArgumentWithReason("conf.RespTimeout", conf.RespTimeout, "invalid duration")
	}

	if conf.ReadTimeout == 0 {
		return ErrInvalidArgumentWithReason("conf.ReadTimeout", conf.ReadTimeout, "invalid duration")
	}

	if conf.MaxReqRetries == 0 {
		return ErrInvalidArgumentWithReason("conf.MaxReqRetries", conf.MaxReqRetries, "invalid number of retries")
	}

	if conf.EnableHBTimer {
		if _, err := time.ParseDuration(conf.HeartBeatInterval); err != nil {
			return err
		}
	}
	return nil
}

// removeComments strips // line comments and /* */ block comments from a JSONC
// document, leaving comment markers that appear inside string literals alone.
//
// That last part is the whole point: a regex sweep for `//.*$` also matches a "//"
// inside a string value -- the scheme of a URL, or a path with a doubled separator --
// and drops the rest of the line. The bess-upf chart renders this file on one line
// (toJson), so the rest of the file goes with it, and the parse fails as "unexpected
// end of JSON input" with nothing to say which value was to blame.
//
// An unterminated block comment is left in place for the parser to report, rather
// than swallowing the rest of the document.
func removeComments(jsonc string) string {
	var b strings.Builder

	b.Grow(len(jsonc))

	inString, escaped := false, false

	for i := 0; i < len(jsonc); i++ {
		c := jsonc[i]

		if inString {
			b.WriteByte(c)

			switch {
			case escaped:
				escaped = false
			case c == '\\':
				escaped = true
			case c == '"':
				inString = false
			}

			continue
		}

		switch {
		case c == '"':
			inString = true

			b.WriteByte(c)
		case c == '/' && i+1 < len(jsonc) && jsonc[i+1] == '/':
			// Line comment: drop it up to the newline, which stays, as it did with the regex.
			for i < len(jsonc) && jsonc[i] != '\n' {
				i++
			}

			if i < len(jsonc) {
				b.WriteByte('\n')
			}
		case c == '/' && i+1 < len(jsonc) && jsonc[i+1] == '*':
			end := strings.Index(jsonc[i+2:], "*/")
			if end < 0 {
				b.WriteString(jsonc[i:])

				return b.String()
			}

			i += 2 + end + 1 // the loop's own i++ steps past the closing '/'
		default:
			b.WriteByte(c)
		}
	}

	return b.String()
}

// LoadConfigFile : parse jsonc file and populate corresponding struct
func LoadConfigFile(filepath string) (Conf, error) {
	// Open up file.
	jsoncFile, err := os.ReadFile(filepath)
	if err != nil {
		return Conf{}, err
	}

	jsonData := removeComments(string(jsoncFile))

	var conf Conf
	conf.LogLevel = zap.InfoLevel

	err = json.Unmarshal([]byte(jsonData), &conf)
	if err != nil {
		return Conf{}, err
	}

	// Set defaults, when missing.
	if conf.RespTimeout == "" {
		conf.RespTimeout = respTimeoutDefault.String()
	}

	if conf.ReadTimeout == 0 {
		conf.ReadTimeout = uint32(readTimeoutDefault.Seconds())
	}

	if conf.MaxReqRetries == 0 {
		conf.MaxReqRetries = maxReqRetriesDefault
	}

	if conf.EnableHBTimer {
		if conf.HeartBeatInterval == "" {
			conf.HeartBeatInterval = hbIntervalDefault.String()
		}
	}

	if err = migrateLegacyUEIPPool(&conf); err != nil {
		return Conf{}, err
	}

	// Perform basic validation.
	err = validateConf(conf)
	if err != nil {
		return Conf{}, err
	}

	return conf, nil
}
