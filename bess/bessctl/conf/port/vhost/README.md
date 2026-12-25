<!--
SPDX-FileCopyrightText: 2016-2017, Nefeli Networks, Inc.
SPDX-FileCopyrightText: 2017, The Regents of the University of California.
SPDX-License-Identifier: BSD-3-Clause
-->

This example is to demonstrate how to connect BESS to containers.

### Requirements

* Install these packages:
  * numactl
  * Docker
* Reserve at least 3GB of hugepages. 4GB if running on a NUMA machine
  * BESS takes 1GB per socket. Each container uses 256MB.
  * On NUMA, check each socket has enough free hugepages.
  * It is recommended to use 1GB hugepages rather than 2MB ones.
  * You MUST use 1GB pages


### vhost.bess

This BESS script creates the vhost-user ports for `BESS_VMS` containers, each of
which has `BESS_PORTS` Virtio ports. Each port has `BESS_QUEUES` RX/TX queue
pairs. The datapath is simple:
* BESS polls each RX queue, and echoes received packets back to its
  corresponding TX queue.
* The containers are configured to transmit some amount of packets, then
  forward packets across ports. As a result, the initially transmitted packets
  recirculate between BESS and the containers.
* With `monitor port` you can see the throughput of this datapath.
  * Normally vhost side is the performance bottleneck.


### launch\_container.py

You can launch one or multiple containers. Each container runs `testpmd`, which
swaps source/destination MAC addresses of packets and forwards them from one port
to another. You must launch `vhost.bess` first, so that the containers can connect
to BESS VPort sockets. Make sure that your account belongs to the "docker" group.


### Environment variables

The following environment variables are supported. Names starting with `VM_` and
`BESS_VMS` refer to containers.
* `VM_START_CPU`: Default: 1
  * If set to X, containers will be placed on core X, X+1, X+2, so on.
  * Run vSwitch on cores 0 through X-1 to avoid interference.
* `VM_VCPUS`: # of forwarding cores per container. Default: 1
  * `testpmd` also uses core 0 for its command line.
* `VM_MEM_SOCKET`: Default: 0
* `HUGEPAGES_PATH`: Default: /dev/hugepages
* `FWD_MODE`: testpmd forwarding mode. Default: "macswap retry"
  * With "io retry", packet payload won't be touched by guests.
  * If you skip "retry", guests will discard received packets if TXQ is full.
  * See [DPDK User guide](http://doc.dpdk.org/guides/testpmd_app_ug/index.html)
* `BESS_PORTS`: # of virtio ports per container. Default: 2
* `BESS_QUEUES`: # of RX/TX queue pairs per port. Default: 1
* `BESS_QSIZE`: the size of each RX/TX queue. Default: 1024
* `BESS_PKT_SIZE`: The size of dummy packets in bytes. Default: 60
* `VERBOSE`: Default: 0
