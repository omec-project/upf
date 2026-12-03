// SPDX-License-Identifier: Apache-2.0
// Copyright 2020 Intel Corporation

package pfcpiface

import (
	"net/http"

	"github.com/omec-project/upf-epc/logger"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

func getPctiles() []float64 {
	return []float64{50, 75, 90, 95, 99, 99.9, 99.99, 99.999, 99.9999, 100}
}

func makeBuckets(values []uint64) map[float64]float64 {
	buckets := make(map[float64]float64)
	for idx, pctile := range getPctiles() {
		buckets[pctile] = float64(values[idx])
	}

	return buckets
}

// upfCollector provides all UPF metrics.
type upfCollector struct {
	packets *prometheus.Desc
	bytes   *prometheus.Desc
	dropped *prometheus.Desc

	latency *prometheus.Desc
	jitter  *prometheus.Desc

	gtpupackets     *prometheus.Desc
	gtpulatencymin  *prometheus.Desc
	gtpulatencymean *prometheus.Desc
	gtpulatencymax  *prometheus.Desc

	upf *upf
}

const (
	labelDir       = "dir"
	labelDirection = "direction"
	labelIPAddress = "ipAddress"
	labelFSEID     = "fseid"
	labelIface     = "iface"
	labelPDR       = "pdr"
	labelUeIP      = "ue_ip"
)

func newUpfCollector(upf *upf) *upfCollector {
	return &upfCollector{
		packets: prometheus.NewDesc(prometheus.BuildFQName("upf", "packets", "count"),
			"Shows the number of packets received by the UPF port",
			[]string{labelIface, labelDir}, nil,
		),
		bytes: prometheus.NewDesc(prometheus.BuildFQName("upf", "bytes", "count"),
			"Shows the number of bytes received by the UPF port",
			[]string{labelIface, labelDir}, nil,
		),
		dropped: prometheus.NewDesc(prometheus.BuildFQName("upf", "dropped", "count"),
			"Shows the number of packets dropped on receive by the UPF port",
			[]string{labelIface, labelDir}, nil,
		),
		latency: prometheus.NewDesc(prometheus.BuildFQName("upf", "latency", "ns"),
			"Shows the packet processing latency percentiles in UPF",
			[]string{labelIface}, nil,
		),
		jitter: prometheus.NewDesc(prometheus.BuildFQName("upf", "jitter", "ns"),
			"Shows the packet processing jitter percentiles in UPF",
			[]string{labelIface}, nil,
		),
		gtpupackets: prometheus.NewDesc(prometheus.BuildFQName("upf", "gtpupackets", "count"),
			"Shows the number of gtpu packets (replies) received by the UPF for a given gNB",
			[]string{labelIPAddress}, nil,
		),
		gtpulatencymin: prometheus.NewDesc(prometheus.BuildFQName("upf", "gtpulatencymin", "ns"),
			"Shows the minimum latency for a gtpu path monitoring packet in UPF",
			[]string{labelIPAddress}, nil,
		),
		gtpulatencymean: prometheus.NewDesc(prometheus.BuildFQName("upf", "gtpulatencymean", "ns"),
			"Shows the mean latency for a gtpu path monitoring packet in UPF",
			[]string{labelIPAddress}, nil,
		),
		gtpulatencymax: prometheus.NewDesc(prometheus.BuildFQName("upf", "gtpulatencymax", "ns"),
			"Shows the maximum latency for a gtpu path monitoring packet in UPF",
			[]string{labelIPAddress}, nil,
		),
		upf: upf,
	}
}

// Describe writes all descriptors to the prometheus desc channel.
func (uc *upfCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- uc.packets
	ch <- uc.bytes
	ch <- uc.dropped

	ch <- uc.latency
	ch <- uc.jitter

	ch <- uc.gtpupackets
	ch <- uc.gtpulatencymin
	ch <- uc.gtpulatencymean
	ch <- uc.gtpulatencymax
}

// Collect writes all metrics to prometheus metric channel.
func (uc *upfCollector) Collect(ch chan<- prometheus.Metric) {
	m, ok := uc.upf.datapath.(upfMetricsReader)
	if !ok {
		return
	}

	m.SummaryLatencyJitter(uc, ch)
	m.PortStats(uc, ch)
	m.SummaryGtpuLatency(uc, ch)
}

// PfcpNodeCollector makes a PFCPNode Prometheus observable.
type PfcpNodeCollector struct {
	node                  *PFCPNode
	sessionLatency        *prometheus.Desc
	sessionJitter         *prometheus.Desc
	sessionTxPackets      *prometheus.Desc
	sessionRxPackets      *prometheus.Desc
	sessionDroppedPackets *prometheus.Desc
	sessionTxBytes        *prometheus.Desc
}

func NewPFCPNodeCollector(node *PFCPNode) *PfcpNodeCollector {
	return &PfcpNodeCollector{
		node: node,
		sessionLatency: prometheus.NewDesc(prometheus.BuildFQName("upf", "session", "latency_ns"),
			"Shows the latency of a session in UPF",
			[]string{labelFSEID, labelPDR, labelUeIP, labelDirection}, nil,
		),
		sessionJitter: prometheus.NewDesc(prometheus.BuildFQName("upf", "session", "jitter_ns"),
			"Shows the jitter of a session in UPF",
			[]string{labelFSEID, labelPDR, labelUeIP, labelDirection}, nil,
		),
		sessionTxPackets: prometheus.NewDesc(prometheus.BuildFQName("upf", "session", "tx_packets"),
			"Shows the total number of packets sent for a given session in UPF",
			[]string{labelFSEID, labelPDR, labelUeIP, labelDirection}, nil,
		),
		sessionRxPackets: prometheus.NewDesc(prometheus.BuildFQName("upf", "session", "rx_packets"),
			"Shows the total number of packets received for a given session in UPF",
			[]string{labelFSEID, labelPDR, labelUeIP, labelDirection}, nil,
		),
		sessionDroppedPackets: prometheus.NewDesc(prometheus.BuildFQName("upf", "session", "dropped_packets"),
			"Shows the number of packets dropped for a given session in UPF",
			[]string{labelFSEID, labelPDR, labelUeIP, labelDirection}, nil,
		),
		sessionTxBytes: prometheus.NewDesc(prometheus.BuildFQName("upf", "session", "tx_bytes"),
			"Shows the total number of bytes for a given session in UPF. Downlink bytes include GTP-U encapsulation",
			[]string{labelFSEID, labelPDR, labelUeIP, labelDirection}, nil,
		),
	}
}

// Describe writes the collector's fixed descriptors, rather than collecting to
// find them: a collection reads the session stats, which flips the BESS
// FlowMeasure buffers, and one that finds no sessions would leave Prometheus
// unable to unregister the collector.
func (col PfcpNodeCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- col.sessionLatency
	ch <- col.sessionJitter
	ch <- col.sessionTxPackets
	ch <- col.sessionRxPackets
	ch <- col.sessionDroppedPackets
	ch <- col.sessionTxBytes
}

func (col PfcpNodeCollector) Collect(ch chan<- prometheus.Metric) {
	if col.node.upf.enableFlowMeasure {
		// With usage reporting on, the URR poller is the counters' only reader: a read
		// clears them, and a scrape that read them would take bytes from the usage it
		// bills. The series come from its last poll instead.
		if col.node.usage != nil {
			col.node.usage.collectSessionStats(&col, ch)
			return
		}

		reader, ok := col.node.upf.datapath.(sessionStatsReader)
		if !ok {
			return
		}

		err := reader.SessionStats(&col, ch)
		if err != nil {
			logger.PfcpLog.Errorf("failed to collect session stats: %v", err)
			return
		}
	}
}

// datapathWriteDuration measures how long a batch of rule writes takes to be
// answered -- every write in it reporting an outcome, a refused or uncertain one
// included -- from the start of the batch's RPC deadline, before its rules are
// dispatched, to the join. The join's own one-second wait starts after
// dispatch, so a batch that times out there reads above the deadline by its
// dispatch time.
//
// A batch that exceeds that deadline leaves this element unable to say whether its
// rules were applied, and this records how close ordinary batches come to it, so
// the exposure can be measured rather than argued about.
//
// Carries no session, rule or subscriber identity, only the PFCP procedure that
// issued the batch. That is deliberate: this is a general operator metric, and one
// that could be correlated to a particular subscriber would disclose more than a
// general metric may.
var datapathWriteDuration = prometheus.NewHistogramVec(prometheus.HistogramOpts{
	Name: "upf_datapath_write_duration_seconds",
	Help: "Time for a batch of datapath rule writes to be answered, by PFCP procedure",
	// Resolved around the 1s batch deadline rather than spread evenly: what is
	// wanted is how close the tail comes to it, so the buckets crowd the top end.
	Buckets: []float64{1e-4, 1e-3, 5e-3, 1e-2, 5e-2, 1e-1, 0.25, 0.5, 0.75, 0.9, 1.0, 2.0},
}, []string{"method"})

func setupProm(mux *http.ServeMux, upf *upf, node *PFCPNode) (*upfCollector, *PfcpNodeCollector, error) {
	// First, so that a failure below can take it back like the UPF collector.
	if err := prometheus.Register(datapathWriteDuration); err != nil {
		return nil, nil, err
	}

	uc := newUpfCollector(upf)
	if err := prometheus.Register(uc); err != nil {
		prometheus.Unregister(datapathWriteDuration)

		return nil, nil, err
	}

	nc := NewPFCPNodeCollector(node)
	if err := prometheus.Register(nc); err != nil {
		prometheus.Unregister(uc)
		prometheus.Unregister(datapathWriteDuration)

		return nil, nil, err
	}

	mux.Handle("/metrics", promhttp.Handler())

	return uc, nc, nil
}

func clearProm(uc *upfCollector, nc *PfcpNodeCollector) {
	if ok := prometheus.Unregister(uc); !ok {
		logger.PfcpLog.Warnln("failed to unregister upfCollector")
	}

	if ok := prometheus.Unregister(datapathWriteDuration); !ok {
		logger.PfcpLog.Warnln("failed to unregister datapathWriteDuration")
	}

	if ok := prometheus.Unregister(nc); !ok {
		logger.PfcpLog.Warnln("failed to unregister PfcpNodeCollector")
	}
}
