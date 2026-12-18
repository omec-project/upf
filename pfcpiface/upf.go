// SPDX-License-Identifier: Apache-2.0
// Copyright (C) 2020-Present Intel Corporation

package pfcpiface

import (
	"context"
	"fmt"
	"net"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/omec-project/upf-epc/logger"
)

// QosConfigVal : Qos configured value.
type QosConfigVal struct {
	cbs              uint32
	pbs              uint32
	ebs              uint32
	burstDurationMs  uint32
	schedulePriority uint32
}

type SliceInfo struct {
	name         string
	uplinkMbr    uint64
	downlinkMbr  uint64
	ulBurstBytes uint64
	dlBurstBytes uint64
	ueResList    []UeResource
}

type UeResource struct {
	name string
	dnn  string
}

type upf struct {
	enableUeIPAlloc   bool
	enableEndMarker   bool
	enableFlowMeasure bool
	enableGtpuMonitor bool
	accessIface       string
	coreIface         string
	n4addr            string
	accessIP          net.IP
	coreIP            net.IP
	nodeID            string
	ippool            *IPPools
	peers             []string
	dnn               string
	reportNotifyChan  chan uint64
	sliceMu           sync.Mutex // serializes addSliceInfo; protects sliceInfo
	sliceInfo         *SliceInfo
	readTimeout       time.Duration
	fteidGenerator    *FTEIDGenerator

	Datapath
	// ccEnabler is the Lawful Interception CC-POI's duplication control, non-nil
	// only when LI is configured. It is consulted where PFCP rules change, so that
	// duplication the tasking requires is (re-)applied and duplication it no longer
	// requires is withdrawn.
	ccEnabler *ccEnabler

	maxReqRetries uint8
	respTimeout   time.Duration
	enableHBTimer bool
	hbInterval    time.Duration

	// enableUsageReporting turns on URR usage measurement and reporting, polled every
	// urrPollInterval.
	enableUsageReporting bool
	urrPollInterval      time.Duration

	// datapathSetUp says start has begun setting the datapath up, so release has
	// something to release.
	datapathSetUp bool
}

// to be replaced with go-pfcp structs

// Don't change these values.
const (
	tunnelGTPUPort = 2152

	// src-iface consts.
	core   = 0x2
	access = 0x1

	// far-id specific directions.
	n3 = 0x0
	n6 = 0x1
	n9 = 0x2
)

func (u *upf) isConnected() bool {
	return u.IsConnected(&u.accessIP)
}

// addSliceInfo installs the slice meter and records the slice once the datapath has confirmed
// the meter. On an error the record keeps the last slice that was confirmed. Slices are
// installed one at a time, so that the meters and the record are all of the same one.
func (u *upf) addSliceInfo(sliceInfo *SliceInfo) error {
	if sliceInfo == nil {
		return ErrInvalidArgument("sliceInfo", sliceInfo)
	}

	u.sliceMu.Lock()
	defer u.sliceMu.Unlock()

	if err := u.AddSliceInfo(sliceInfo); err != nil {
		return err
	}

	u.sliceInfo = sliceInfo

	return nil
}

// The hostname and the resolver fqdnHostname uses. Variables so tests can
// replace them.
var (
	osHostname                = os.Hostname
	fqdnResolver fqdnLookuper = net.DefaultResolver
)

// fqdnLookuper is the part of net.Resolver that fqdnHostname uses.
type fqdnLookuper interface {
	LookupIPAddr(ctx context.Context, host string) ([]net.IPAddr, error)
	LookupAddr(ctx context.Context, addr string) ([]string, error)
}

// fqdnHostname returns the host's fully qualified name, falling back to its
// short name if DNS doesn't give one. Cancelling ctx stops the lookups, and
// fqdnHostname then returns ctx's error rather than the short name.
func fqdnHostname(ctx context.Context) (string, error) {
	hostname, err := osHostname()
	if err != nil {
		return "", err
	}

	// if hostname is already FQDN, return it
	if strings.Contains(hostname, ".") {
		return hostname, nil
	}

	// try to get FQDN via reverse DNS lookup
	addrs, err := fqdnResolver.LookupIPAddr(ctx, hostname)
	if err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}

		logger.PfcpLog.Warnf("failed to get fqdn for %s: %+v", hostname, err)

		return hostname, nil // fallback to short hostname
	}

	for _, addr := range addrs {
		names, err := fqdnResolver.LookupAddr(ctx, addr.String())
		if ctx.Err() != nil {
			return "", ctx.Err()
		}

		if err != nil || len(names) == 0 {
			continue
		}

		// return the first FQDN found
		fqdn := strings.TrimSuffix(names[0], ".")
		if strings.Contains(fqdn, ".") {
			return fqdn, nil
		}
	}

	return hostname, nil // fallback to short hostname
}

// hostResolver is the part of net.Resolver that resolveNodeID uses, so tests
// can replace it.
type hostResolver interface {
	LookupHost(ctx context.Context, host string) ([]string, error)
}

// The node ID lookup is retried because a single failed DNS lookup at start,
// common while a pod's network comes up, used to exit the agent and put it in
// a restart loop. Variables so tests can shorten them.
var (
	nodeIDResolver     hostResolver = net.DefaultResolver
	nodeIDLookupTries               = 10
	nodeIDLookupPeriod              = 3 * time.Second
)

// resolveNodeID resolves the node ID to an address, retrying a failed lookup
// up to nodeIDLookupTries times, nodeIDLookupPeriod apart.
func resolveNodeID(ctx context.Context, nodeID string) (string, error) {
	var err error

	for try := 1; ; try++ {
		var hosts []string

		hosts, err = nodeIDResolver.LookupHost(ctx, nodeID)
		if err == nil && len(hosts) > 0 {
			return hosts[0], nil
		}

		if err == nil {
			err = fmt.Errorf("no addresses for %s", nodeID)
		}

		if try >= nodeIDLookupTries {
			break
		}

		logger.PfcpLog.Warnf("resolving node ID %s (try %d of %d): %v; retrying in %v",
			nodeID, try, nodeIDLookupTries, err, nodeIDLookupPeriod)

		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(nodeIDLookupPeriod):
		}
	}

	return "", fmt.Errorf("resolving node ID %s: %w", nodeID, err)
}

// NewUPF builds the UPF that conf describes, programming fp. It checks the
// configuration but doesn't reach outside the process: start resolves the node
// ID, reads the interfaces' addresses and sets the datapath up.
func NewUPF(conf *Conf, fp Datapath) (*upf, error) {
	// LoadConfigFile has already migrated a configuration read from disk; one built in
	// code may still carry the legacy ue_ip_pool.
	if err := migrateLegacyUEIPPool(conf); err != nil {
		return nil, err
	}

	u := &upf{
		enableUeIPAlloc:   conf.CPIface.EnableUeIPAlloc,
		enableEndMarker:   conf.EnableEndMarker,
		enableFlowMeasure: conf.EnableFlowMeasure,
		enableGtpuMonitor: conf.EnableGtpuPathMonitoring,
		accessIface:       conf.AccessIface.IfName,
		coreIface:         conf.CoreIface.IfName,
		Datapath:          fp,
		dnn:               conf.CPIface.Dnn,
		peers:             conf.CPIface.Peers,
		reportNotifyChan:  make(chan uint64, 1024),
		maxReqRetries:     conf.MaxReqRetries,
		enableHBTimer:     conf.EnableHBTimer,
		readTimeout:       time.Second * time.Duration(conf.ReadTimeout),
		fteidGenerator:    NewFTEIDGenerator(),
		n4addr:            conf.N4Addr,

		enableUsageReporting: conf.EnableUsageReporting,
		urrPollInterval:      urrPollIntervalDefault,
	}

	setupPeers(u, conf)

	if err := initTimersAndIPPool(u, conf); err != nil {
		return nil, err
	}

	return u, nil
}

// start does the UPF's runtime initialization, the part that reaches outside the
// process: it resolves the node ID, reads the access and core interfaces'
// addresses and sets the datapath up, in that order. If ctx is cancelled, start
// stops the DNS lookups and doesn't set the datapath up, returning ctx's error.
// Once start has begun setting the datapath up, release releases it, even if
// the setup failed partway.
func (u *upf) start(ctx context.Context, conf *Conf) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	nodeID := conf.CPIface.NodeID

	var err error
	if conf.CPIface.UseFQDN && nodeID == "" {
		nodeID, err = fqdnHostname(ctx)
		if err != nil {
			return fmt.Errorf("getting hostname: %w", err)
		}
	}

	// TODO: Delete this once CI config is fixed
	if nodeID != "" {
		nodeID, err = resolveNodeID(ctx, nodeID)
		if err != nil {
			return err
		}
	}

	u.nodeID = nodeID

	u.accessIP, err = GetUnicastAddressFromInterface(conf.AccessIface.IfName)
	if err != nil {
		return fmt.Errorf("getting unicast address for access interface %q: %w", conf.AccessIface.IfName, err)
	}

	u.coreIP, err = GetUnicastAddressFromInterface(conf.CoreIface.IfName)
	if err != nil {
		return fmt.Errorf("getting unicast address for core interface %q: %w", conf.CoreIface.IfName, err)
	}

	// Setting the datapath up clears its state, so don't once the agent is
	// stopping.
	if err := ctx.Err(); err != nil {
		return err
	}

	// A setup that fails can still have started something, such as a listener.
	u.datapathSetUp = true

	if err := u.SetUpfInfo(u, conf); err != nil {
		return fmt.Errorf("setting up the datapath: %w", err)
	}

	return nil
}

// release releases the datapath, if start began setting it up.
func (u *upf) release() {
	if u.datapathSetUp {
		u.Exit()
	}
}

func setupPeers(u *upf, conf *Conf) {
	if len(conf.CPIface.Peers) > 0 {
		u.peers = make([]string, len(conf.CPIface.Peers))
		nc := copy(u.peers, conf.CPIface.Peers)

		if nc == 0 {
			logger.PfcpLog.Warnln("failed to parse cpiface peers, PFCP Agent will not initiate connection to N4 peers.")
		}
	}
}

func initTimersAndIPPool(u *upf, conf *Conf) error {
	var err error

	u.respTimeout, err = time.ParseDuration(conf.RespTimeout)
	if err != nil {
		return fmt.Errorf("parsing resp_timeout %q: %w", conf.RespTimeout, err)
	}

	if u.enableHBTimer {
		if conf.HeartBeatInterval != "" {
			u.hbInterval, err = time.ParseDuration(conf.HeartBeatInterval)
			if err != nil {
				return fmt.Errorf("parsing heart_beat_interval %q: %w", conf.HeartBeatInterval, err)
			}
		}
	}

	if conf.EnableUsageReporting && conf.URRPollInterval != "" {
		u.urrPollInterval, err = time.ParseDuration(conf.URRPollInterval)
		if err != nil {
			return fmt.Errorf("parsing urr_poll_interval %q: %w", conf.URRPollInterval, err)
		}
	}

	if u.enableUeIPAlloc {
		u.ippool, err = newIPPoolsFromConf(conf.CPIface)
		if err != nil {
			return fmt.Errorf("initializing the IP pool for DNN pools %v: %w", conf.CPIface.UEIPPools, err)
		}
	}

	return nil
}
