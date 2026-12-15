<!--
Copyright (C) 2026 Intel Corporation
Copyright 2022-present Open Networking Foundation
SPDX-License-Identifier: Apache-2.0
-->

# Configuration Guide

## PFCP Agent

This document focuses on frequently used configurations.

Please refer to [upf.jsonc](../conf/upf.jsonc) file for the full list of configurable parameters.

### Common configurations

These are configurations commonly shared between P4-UPF and BESS-UPF.

| Config | Default value | Mandatory | Comments |
| ------ | ------------- | --------- | -------- |
| `log_level` | info | No | |
| `hostname` | - | No | Used to get local IP address and local NodeID in PFCP messages |
| `http_port` | 8080 | No | |
| `cpiface.enable_slice_config_api` | false | No | Serve `POST`/`PUT /v1/config/network-slices` on `http_port`, which changes the slice meter (`slice_rate_limit_config`) at runtime. The API has no authentication and shares its port with `/metrics`, so anyone who can scrape the metrics can then change the rate limit. When off, the path answers 404. When on, it answers 201 only when the datapath confirmed the meter, 500 when the datapath refused it (as it does when `slice_rate_limit_config` is not set, since the pipeline then has no slice meter), and 504 when the datapath did not answer every command, even if it refused another, so the meter may or may not be installed. After a 500 or 504 the limit of one direction may have changed |
| `max_req_retries` | 5 | No | Max retries for sending PFCP message towards SMF/SPGW-C |
| `resp_timeout` | 2s | No | Period to wait for a response from SMF/SPGW-C |
| `enable_end_marker` | false | No | |
| `enable_gtpu_path_monitoring` | false | No | |
| `cpiface.enable_ue_ip_alloc` | false | No | Whether to enable UPF-based UE IP allocation |
| `cpiface.ue_ip_pools` | - | Yes when `enable_ue_ip_alloc` is set | List of `{"dnn": ..., "pool": ...}` entries, one IP pool per DNN (e.g. `internet`, `ims`) from which we allocate UE IP addresses. The pool is chosen by the Network Instance IE of the PDI (case-insensitive; a trailing dot and an APN/DNN Operator Identifier suffix such as `.mnc001.mcc001.gprs` or, for an SNPN, `.nid<NID>.mnc001.mcc001.gprs` are ignored). A PDI without a Network Instance uses the pool when only one is configured. Pools must be IPv4 CIDRs of at least a /30, must not overlap, and a DNN may appear once. A session whose Network Instance matches no entry is rejected, as is one whose PDRs would take IPv4 addresses from two pools; an exhausted pool is answered with cause 79 "All dynamic addresses are occupied". The former single `cpiface.ue_ip_pool` string is deprecated: when set alone it is used as the pool of `cpiface.dnn` (or `internet` if unset) and, as before, of every other Network Instance too, and a warning is logged; combining it with `ue_ip_pools` is an error |
| `cpiface.dnn` | - | No | Data Network Name to use during PFCP Association |

### BESS-UPF specific configurations

| Config | Default value | Mandatory | Comments |
| ------ | ------------- | --------- | -------- |
| `measure_upf` | false | No | Enable per port metrics |
| `measure_flow` | false | No | Enable per flow metrics |
| `enable_usage_reporting` | false | No | Measure and report the usage of the URRs the control plane provisions. Needs `measure_flow`. When off, URRs are ignored. When on, a session message with a URR that asks for what the UPF does not do (a reporting trigger other than periodic, volume threshold, time threshold and volume quota, a time quota, event measurement, or any other URR setting than the measurement method, reporting triggers, measurement period, the volume and time thresholds and the volume quota) is refused with "Rule creation/modification Failure", naming the URR; one that queries usage reports is refused with "Service not supported". A URR whose volume quota is exhausted has its traffic dropped at the application QER each of its PDRs is looked up by, the first in the QER list of the PDR, until a new quota is granted or the URR is removed. A PDR whose first QER is the session QER is stopped at the session QER, and the other traffic of the session with it; one whose first QER the session does not hold is left alone, since both pipelines already drop its traffic at the application QER lookup. The QoS modules drop it at their own gate, 7, which `conf/up4.bess` and `conf/closed_loop.bess` sink; the closed-loop pipeline does not pass it on, as it does what the status-drop gate of an application QER drops |
| `urr_poll_interval` | 5s | No | How often URR usage is read from the datapath, at least 1s |
| `access.ifname` | - | Yes | Access-facing network interface name |
| `core.ifname` | - | Yes | Core-facing network interface name |
| `enable_notify_bess` | false | No | Whether to enable Notify feature for DDNs |
