// SPDX-FileCopyrightText: 2026 The Linux Foundation
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"

	"github.com/omec-project/upf-epc/logger"
	"github.com/tailscale/hujson"
	"go.uber.org/zap/zapcore"
)

var errNoIfaces = errors.New("the config names no access or core interface")

// config is the part of the agent's upf.jsonc routectl reads. routectl
// doesn't import the agent's package, so it shares none of its state.
type config struct {
	Access struct {
		IfName string `json:"ifname"`
	} `json:"access"`
	Core struct {
		IfName string `json:"ifname"`
	} `json:"core"`
	LogLevel zapcore.Level `json:"log_level"`
}

// loadConfig reads the agent's config, the one place the interface names
// are set, sets the log level it gives, and returns the interfaces to watch.
func loadConfig(path string) ([]string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", path, err)
	}

	data, err = hujson.Standardize(data)
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", path, err)
	}

	conf := config{LogLevel: zapcore.InfoLevel}
	if err := json.Unmarshal(data, &conf); err != nil {
		return nil, fmt.Errorf("reading %s: %w", path, err)
	}

	var ifaces []string

	for _, name := range []string{conf.Access.IfName, conf.Core.IfName} {
		if name != "" {
			ifaces = append(ifaces, name)
		}
	}

	if len(ifaces) == 0 {
		return nil, fmt.Errorf("%s: %w", path, errNoIfaces)
	}

	logger.SetLogLevel(conf.LogLevel)

	return ifaces, nil
}
