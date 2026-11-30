// Copyright (C) 2026 Intel Corporation
// SPDX-License-Identifier: Apache-2.0

package pfcpiface

import (
	"errors"
	"fmt"
	"net"
	"regexp"
	"slices"
	"strings"
)

// IPPools holds the UE IP pools of the UPF, one per DNN.
type IPPools struct {
	byDNN map[string]*IPPool
	// all lists every pool once, so that a release does not depend on the DNN.
	all []*IPPool
	// anyNetworkInstance makes the single pool of a legacy ue_ip_pool configuration
	// serve every Network Instance, as it did before pools were per DNN.
	anyNetworkInstance bool
}

// errNoPoolForNetworkInstance refuses a UE IP allocation whose Network Instance names no
// configured pool.
var errNoPoolForNetworkInstance = errors.New("no UE IP pool for the network instance")

// errPoolMismatch refuses a second UE IPv4 address for a session from the pool of another
// Network Instance: TS 29.244 clause 5.21.1 allows more than one UE address per session
// only for IPv6.
var errPoolMismatch = errors.New("the session already has a UE IPv4 address from the pool of another network instance")

// validateIPPools checks the pool configuration without building the pools, which holds
// one entry per address. There must be at least one pool, every DNN must be set and
// appear once, every pool must be an IPv4 CIDR of at least a /30 (the smallest NewIPPool
// supports; the datapath carries IPv4 UE addresses only) and pools must not overlap, or
// two sessions could be given the same UE address.
func validateIPPools(dnnPools []UEIPPoolInfo) error {
	const name = "conf.UEIPPools"

	if len(dnnPools) == 0 {
		return ErrInvalidArgumentWithReason(name, "[]", "enable_ue_ip_alloc needs at least one ue_ip_pools entry")
	}

	seen := make(map[string]bool, len(dnnPools))
	nets := make([]*net.IPNet, 0, len(dnnPools))

	for _, dp := range dnnPools {
		key := normalizeDNN(dp.Dnn)
		if key == "" {
			return ErrInvalidArgumentWithReason(name, dp.Pool, "dnn is empty")
		}

		if seen[key] {
			return ErrInvalidArgumentWithReason(name, dp.Dnn, "dnn has more than one pool")
		}

		seen[key] = true

		_, ipnet, err := net.ParseCIDR(dp.Pool)
		if err != nil {
			return ErrInvalidArgumentWithReason(name, dp.Pool, err.Error())
		}

		ones, bits := ipnet.Mask.Size()
		if bits != 8*net.IPv4len {
			return ErrInvalidArgumentWithReason(name, dp.Pool, "only IPv4 pools are supported")
		}

		if bits-ones < 2 {
			return ErrInvalidArgumentWithReason(name, dp.Pool, "pool is smaller than a /30")
		}

		for _, other := range nets {
			if ipnet.Contains(other.IP) || other.Contains(ipnet.IP) {
				return ErrInvalidArgumentWithReason(name, dp.Pool, fmt.Sprintf("overlaps pool %s", other))
			}
		}

		nets = append(nets, ipnet)
	}

	return nil
}

// NewIPPools validates the pools (see validateIPPools) and builds them.
func NewIPPools(dnnPools []UEIPPoolInfo) (*IPPools, error) {
	if err := validateIPPools(dnnPools); err != nil {
		return nil, err
	}

	s := &IPPools{byDNN: make(map[string]*IPPool, len(dnnPools))}

	for _, dp := range dnnPools {
		pool, err := NewIPPool(dp.Pool)
		if err != nil {
			return nil, ErrInvalidArgumentWithReason("conf.UEIPPools", dp.Pool, err.Error())
		}

		s.byDNN[normalizeDNN(dp.Dnn)] = pool
		s.all = append(s.all, pool)
	}

	return s, nil
}

// newIPPoolsFromConf builds the pools of cpiface. A pool migrated from the legacy
// ue_ip_pool serves every Network Instance, so that upgraded deployments whose control
// plane names a Network Instance other than cpiface.dnn keep allocating.
func newIPPoolsFromConf(cp CPIfaceInfo) (*IPPools, error) {
	pools, err := NewIPPools(cp.UEIPPools)
	if err != nil {
		return nil, err
	}

	pools.anyNetworkInstance = cp.ueIPPoolLegacy

	return pools, nil
}

// apnOperatorID matches the APN Operator Identifier of a full APN (TS 23.003 clause 9.1.2),
// which TS 29.244 clause 8.2.4 allows after the APN Network Identifier, and the DNN
// Operator Identifier of an SNPN, "nid<NID>.mnc<MNC>.mcc<MCC>.gprs" with an NID of 11
// hexadecimal digits (TS 23.003 clauses 9A and 12.7.1). It runs on a lower-cased name.
var apnOperatorID = regexp.MustCompile(`(\.nid[0-9a-f]{11})?\.mnc[0-9]{3}\.mcc[0-9]{3}\.gprs$`)

// normalizeDNN reduces a DNN or a Network Instance to the DNN alone: case-folded, without
// a trailing dot and without the APN Operator Identifier.
func normalizeDNN(dnn string) string {
	dnn = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(dnn), "."))

	return apnOperatorID.ReplaceAllString(dnn, "")
}

// For returns the pool of the DNN networkInstance names, or nil if it has none. The
// Network Instance is optional in a PDI, so when it is absent and a single pool is
// configured, that pool is used; the single pool of a legacy ue_ip_pool configuration is
// used for any Network Instance. A nil IPPools has no pools.
func (s *IPPools) For(networkInstance string) *IPPool {
	if s == nil {
		return nil
	}

	dnn := normalizeDNN(networkInstance)

	if len(s.all) == 1 && (dnn == "" || s.anyNetworkInstance) {
		return s.all[0]
	}

	return s.byDNN[dnn]
}

// Allocate returns the UE IPv4 address of seid from the pool of networkInstance,
// allocating one if the session has none yet. It refuses a Network Instance without a
// pool, and a session that already holds an address from another pool, which would give
// it a second IPv4 address. A nil IPPools has no pools.
func (s *IPPools) Allocate(networkInstance string, seid uint64) (net.IP, error) {
	if s == nil {
		return nil, ErrOperationFailedWithReason("IP allocation", "UE IP allocation is not enabled")
	}

	pool := s.For(networkInstance)
	if pool == nil {
		return nil, fmt.Errorf("IP allocation: %w %q", errNoPoolForNetworkInstance, networkInstance)
	}

	for _, other := range s.all {
		if other != pool && other.Holds(seid) {
			return nil, fmt.Errorf("IP allocation for network instance %q: %w", networkInstance, errPoolMismatch)
		}
	}

	return pool.LookupOrAllocIP(seid)
}

// Holds reports whether any pool holds an address for seid. A nil IPPools holds none.
func (s *IPPools) Holds(seid uint64) bool {
	if s == nil {
		return false
	}

	return slices.ContainsFunc(s.all, func(pool *IPPool) bool { return pool.Holds(seid) })
}

// Release returns the addresses held for seid, in every pool they were allocated from,
// and reports whether there was one. Allocate keeps a session to one pool, but searching
// them all does not depend on that. It is safe on a nil IPPools: a deployment without
// UPF-side allocation has none.
func (s *IPPools) Release(seid uint64) bool {
	if s == nil {
		return false
	}

	released := false

	for _, pool := range s.all {
		if pool.Release(seid) {
			released = true
		}
	}

	return released
}

// String lists the pools by DNN, in a stable order.
func (s *IPPools) String() string {
	if s == nil {
		return "no ip pools"
	}

	dnns := make([]string, 0, len(s.byDNN))
	for dnn := range s.byDNN {
		dnns = append(dnns, dnn)
	}

	slices.Sort(dnns)

	sb := strings.Builder{}

	for _, dnn := range dnns {
		fmt.Fprintf(&sb, " [%s] %s", dnn, s.byDNN[dnn])
	}

	return sb.String()
}
