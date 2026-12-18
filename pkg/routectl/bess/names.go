// SPDX-FileCopyrightText: 2026 The Linux Foundation
// SPDX-License-Identifier: Apache-2.0

package bess

import (
	"encoding/binary"
	"fmt"
	"net"
	"strconv"
	"strings"
)

// Module names, built in one place. They are the names conf/ports.py and
// conf/route_control.py create, so the adapter adopts what either left
// behind. (route_control.py deletes next hops under another name,
// <iface>RoutesDstMAC<MAC>, which it never creates.)

func routesModule(iface string) string   { return iface + "Routes" }
func mergeModule(iface string) string    { return iface + "Merge" }
func badRouteModule(iface string) string { return iface + "bad_route" }

// dstMACPrefix starts the name of every next-hop module on iface.
func dstMACPrefix(iface string) string { return iface + "DstMAC" }

// dstMACModule names the Update module that sets the destination MAC to mac
// on iface: <iface>DstMAC and the MAC as 12 uppercase hex digits.
func dstMACModule(iface string, mac net.HardwareAddr) string {
	return fmt.Sprintf("%s%012X", dstMACPrefix(iface), macValue(mac))
}

// parseDstMACModule returns the MAC a next-hop module on iface sets, or false
// if name is not one.
func parseDstMACModule(iface, name string) (net.HardwareAddr, bool) {
	hex, ok := strings.CutPrefix(name, dstMACPrefix(iface))
	if !ok || len(hex) != 12 {
		return nil, false
	}

	v, err := strconv.ParseUint(hex, 16, 48)
	if err != nil {
		return nil, false
	}

	var b [8]byte

	binary.BigEndian.PutUint64(b[:], v)

	return net.HardwareAddr(b[2:]), true
}

// macValue is mac as the integer an Update field writes: its six bytes, most
// significant first.
func macValue(mac net.HardwareAddr) uint64 {
	var b [8]byte

	copy(b[2:], mac)

	return binary.BigEndian.Uint64(b[:])
}
