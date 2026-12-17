// SPDX-FileCopyrightText: 2026 The Linux Foundation
// SPDX-License-Identifier: Apache-2.0

package routectl

import "testing"

func TestDiff(t *testing.T) {
	cases := []struct {
		name             string
		desired, applied []Route
		broken           []RouteKey
		set              []Route
		remove           []RouteKey
	}{
		{
			name:    "the same routes: nothing to do",
			desired: []Route{rt(acc, "0.0.0.0/0", ""), rt(core, "10.0.0.0/8", macA)},
			applied: []Route{rt(core, "10.0.0.0/8", macA), rt(acc, "0.0.0.0/0", "")},
		},
		{
			name:    "a missing route is set",
			desired: []Route{rt(core, "10.0.0.0/8", macA)},
			set:     []Route{rt(core, "10.0.0.0/8", macA)},
		},
		{
			name:    "a route to another MAC, or to the drop gate, is moved",
			desired: []Route{rt(core, "10.0.0.0/8", macA), rt(core, "10.1.0.0/16", ""), rt(acc, "0.0.0.0/0", macB)},
			applied: []Route{rt(core, "10.0.0.0/8", macB), rt(core, "10.1.0.0/16", macA), rt(acc, "0.0.0.0/0", "")},
			set:     []Route{rt(acc, "0.0.0.0/0", macB), rt(core, "10.0.0.0/8", macA), rt(core, "10.1.0.0/16", "")},
		},
		{
			name:    "a broken route is set again, even with the right MAC",
			desired: []Route{rt(core, "10.0.0.0/8", macA)},
			applied: []Route{rt(core, "10.0.0.0/8", macA)},
			broken:  []RouteKey{key(core, "10.0.0.0/8")},
			set:     []Route{rt(core, "10.0.0.0/8", macA)},
		},
		{
			name:    "a route nothing calls for is removed, broken or not",
			applied: []Route{rt(core, "10.0.0.0/8", macA), rt(acc, "10.1.0.0/16", macB)},
			broken:  []RouteKey{key(acc, "10.1.0.0/16"), key(acc, "10.2.0.0/16")},
			remove:  []RouteKey{key(acc, "10.1.0.0/16"), key(acc, "10.2.0.0/16"), key(core, "10.0.0.0/8")},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			set, remove := Diff(tc.desired, tc.applied, tc.broken)
			checkRoutes(t, "set", set, tc.set)
			checkKeys(t, "remove", remove, tc.remove)
		})
	}
}
