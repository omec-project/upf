// SPDX-FileCopyrightText: 2026 The Linux Foundation
// SPDX-License-Identifier: Apache-2.0

//go:build !linux

package main

import (
	"fmt"
	"os"
)

// routectl reads the kernel's tables over netlink, so it runs only on Linux.
func main() {
	fmt.Fprintln(os.Stderr, "routectl runs only on Linux")
	os.Exit(1)
}
