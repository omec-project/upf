// SPDX-FileCopyrightText: 2026 The Linux Foundation
// SPDX-License-Identifier: Apache-2.0

package routectl

import "slices"

// Diff returns what to apply to a datapath that holds applied, with broken
// routes, to make it hold desired: the routes to set, because they are
// missing, point elsewhere or are broken, and the routes to remove, because
// nothing calls for them. Both are sorted by RouteKey.
func Diff(desired, applied []Route, broken []RouteKey) (set []Route, remove []RouteKey) {
	have := make(map[RouteKey]Route, len(applied))
	for _, r := range applied {
		have[r.RouteKey] = r
	}

	isBroken := make(map[RouteKey]bool, len(broken))
	for _, k := range broken {
		isBroken[k] = true
	}

	want := make(map[RouteKey]bool, len(desired))

	for _, r := range desired {
		want[r.RouteKey] = true

		cur, ok := have[r.RouteKey]
		if !ok || isBroken[r.RouteKey] || !sameMAC(cur.MAC, r.MAC) {
			set = append(set, r)
		}
	}

	for k := range have {
		if !want[k] {
			remove = append(remove, k)
		}
	}

	for k := range isBroken {
		if _, ok := have[k]; !ok && !want[k] {
			remove = append(remove, k)
		}
	}

	slices.SortFunc(set, func(a, b Route) int { return compareKeys(a.RouteKey, b.RouteKey) })
	slices.SortFunc(remove, compareKeys)

	return set, remove
}
