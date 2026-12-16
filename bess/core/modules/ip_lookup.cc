// Copyright (c) 2014-2016, The Regents of the University of California.
// Copyright (c) 2016-2017, Nefeli Networks, Inc.
// All rights reserved.
//
// SPDX-License-Identifier: BSD-3-Clause
//
// Redistribution and use in source and binary forms, with or without
// modification, are permitted provided that the following conditions are met:
//
// * Redistributions of source code must retain the above copyright notice, this
// list of conditions and the following disclaimer.
//
// * Redistributions in binary form must reproduce the above copyright notice,
// this list of conditions and the following disclaimer in the documentation
// and/or other materials provided with the distribution.
//
// * Neither the names of the copyright holders nor the names of their
// contributors may be used to endorse or promote products derived from this
// software without specific prior written permission.
//
// THIS SOFTWARE IS PROVIDED BY THE COPYRIGHT HOLDERS AND CONTRIBUTORS "AS IS"
// AND ANY EXPRESS OR IMPLIED WARRANTIES, INCLUDING, BUT NOT LIMITED TO, THE
// IMPLIED WARRANTIES OF MERCHANTABILITY AND FITNESS FOR A PARTICULAR PURPOSE
// ARE DISCLAIMED. IN NO EVENT SHALL THE COPYRIGHT HOLDER OR CONTRIBUTORS BE
// LIABLE FOR ANY DIRECT, INDIRECT, INCIDENTAL, SPECIAL, EXEMPLARY, OR
// CONSEQUENTIAL DAMAGES (INCLUDING, BUT NOT LIMITED TO, PROCUREMENT OF
// SUBSTITUTE GOODS OR SERVICES; LOSS OF USE, DATA, OR PROFITS; OR BUSINESS
// INTERRUPTION) HOWEVER CAUSED AND ON ANY THEORY OF LIABILITY, WHETHER IN
// CONTRACT, STRICT LIABILITY, OR TORT (INCLUDING NEGLIGENCE OR OTHERWISE)
// ARISING IN ANY WAY OUT OF THE USE OF THIS SOFTWARE, EVEN IF ADVISED OF THE
// POSSIBILITY OF SUCH DAMAGE.

#include "ip_lookup.h"

#include <rte_config.h>
#include <rte_errno.h>

#include "../utils/bits.h"
#include "../utils/ether.h"
#include "../utils/format.h"
#include "../utils/ip.h"
#include "../worker.h"

#define VECTOR_OPTIMIZATION 1

// Takes the gate as the client sent it: narrowed to gate_idx_t first, an
// out-of-range one could wrap around to a valid gate.
static inline bool is_valid_gate(uint64_t gate) {
  return (gate < MAX_GATES || gate == DROP_GATE);
}

const Commands IPLookup::cmds = {
    {"add", "IPLookupCommandAddArg", MODULE_CMD_FUNC(&IPLookup::CommandAdd),
     Command::THREAD_UNSAFE},
    {"delete", "IPLookupCommandDeleteArg",
     MODULE_CMD_FUNC(&IPLookup::CommandDelete), Command::THREAD_UNSAFE},
    {"clear", "EmptyArg", MODULE_CMD_FUNC(&IPLookup::CommandClear),
     Command::THREAD_UNSAFE},
    // dump reads only the RIB, which workers never touch: they look packets
    // up in the table DPDK builds from it.
    {"dump", "EmptyArg", MODULE_CMD_FUNC(&IPLookup::CommandDump),
     Command::THREAD_SAFE},
    // apply pauses the running workers itself, for the whole batch.
    {"apply", "IPLookupCommandApplyArg",
     MODULE_CMD_FUNC(&IPLookup::CommandApply), Command::THREAD_SAFE}};

CommandResponse IPLookup::Init(const bess::pb::IPLookupArg &arg) {
#if RTE_VERSION < RTE_VERSION_NUM(19, 11, 0, 0)
  struct rte_lpm_config conf = {
      .max_rules = arg.max_rules() ? arg.max_rules() : 1024,
      .number_tbl8s = arg.max_tbl8s() ? arg.max_tbl8s() : 128,
      .flags = 0,
  };
#else
  conf.type = RTE_FIB_DIR24_8;
  conf.default_nh = DROP_GATE;
  conf.max_routes = arg.max_rules() ? (int)arg.max_rules() : 1024;
  conf.dir24_8.nh_sz = RTE_FIB_DIR24_8_4B;
  conf.dir24_8.num_tbl8 = arg.max_tbl8s() ? arg.max_tbl8s() : 128;
#endif

  default_gate_ = DROP_GATE;
#if RTE_VERSION < RTE_VERSION_NUM(19, 11, 0, 0)
  lpm_ =
      rte_lpm_create(name().c_str(), /* socket_id = */ rte_socket_id(), &conf);
#else
  lpm_ =
      rte_fib_create(name().c_str(), /* socket_id = */ rte_socket_id(), &conf);
#endif

  if (!lpm_) {
    return CommandFailure(rte_errno, "DPDK error: %s", rte_strerror(rte_errno));
  }

  return CommandSuccess();
}

void IPLookup::DeInit() {
  if (lpm_) {
#if RTE_VERSION < RTE_VERSION_NUM(19, 11, 0, 0)
    rte_lpm_free(lpm_);
#else
    rte_fib_free(lpm_);
#endif
  }
}

void IPLookup::ProcessBatch(Context *ctx, bess::PacketBatch *batch) {
  using bess::utils::Ethernet;
  using bess::utils::Ipv4;

  gate_idx_t default_gate = default_gate_;

  int cnt = batch->cnt();
  int i = 0;

#if RTE_VERSION < RTE_VERSION_NUM(19, 11, 0, 0)
#if VECTOR_OPTIMIZATION
  // Convert endianness for four addresses at the same time
  const __m128i bswap_mask =
      _mm_set_epi8(12, 13, 14, 15, 8, 9, 10, 11, 4, 5, 6, 7, 0, 1, 2, 3);

  /* 4 at a time */
  for (i = 0; i + 3 < cnt; i += 4) {
    Ethernet *eth;
    Ipv4 *ip;

    uint32_t a0, a1, a2, a3;
    uint32_t next_hops[4];

    __m128i ip_addr;

    eth = batch->pkts()[i]->head_data<Ethernet *>();
    ip = (Ipv4 *)(eth + 1);
    a0 = ip->dst.raw_value();

    eth = batch->pkts()[i + 1]->head_data<Ethernet *>();
    ip = (Ipv4 *)(eth + 1);
    a1 = ip->dst.raw_value();

    eth = batch->pkts()[i + 2]->head_data<Ethernet *>();
    ip = (Ipv4 *)(eth + 1);
    a2 = ip->dst.raw_value();

    eth = batch->pkts()[i + 3]->head_data<Ethernet *>();
    ip = (Ipv4 *)(eth + 1);
    a3 = ip->dst.raw_value();

    ip_addr = _mm_set_epi32(a3, a2, a1, a0);
    ip_addr = _mm_shuffle_epi8(ip_addr, bswap_mask);

    rte_lpm_lookupx4(lpm_, ip_addr, next_hops, default_gate);

    EmitPacket(ctx, batch->pkts()[i], next_hops[0]);
    EmitPacket(ctx, batch->pkts()[i + 1], next_hops[1]);
    EmitPacket(ctx, batch->pkts()[i + 2], next_hops[2]);
    EmitPacket(ctx, batch->pkts()[i + 3], next_hops[3]);
  }
#endif

  /* process the rest one by one */
  for (; i < cnt; i++) {
    Ethernet *eth;
    Ipv4 *ip;

    uint32_t next_hop;
    int ret;

    eth = batch->pkts()[i]->head_data<Ethernet *>();
    ip = (Ipv4 *)(eth + 1);

    ret = rte_lpm_lookup(lpm_, ip->dst.value(), &next_hop);

    if (ret == 0) {
      EmitPacket(ctx, batch->pkts()[i], next_hop);
    } else {
      EmitPacket(ctx, batch->pkts()[i], default_gate);
    }
  }
#else /* RTE_VERSION >= 19.11 */
  Ethernet *eth;
  Ipv4 *ip;
  int ret;
  uint32_t ip_list[cnt];
  uint64_t next_hops[cnt];

  for (i = 0; i < cnt; i++) {
    eth = batch->pkts()[i]->head_data<Ethernet *>();
    ip = (Ipv4 *)(eth + 1);
    ip_list[i] = ip->dst.value();
  }

  ret = rte_fib_lookup_bulk(lpm_, ip_list, next_hops, cnt);

  if (ret != 0)
    RunNextModule(ctx, batch);
  else
    for (i = 0; i < cnt; i++) {
      EmitPacket(ctx, batch->pkts()[i],
                 (next_hops[i] == DROP_GATE) ? default_gate_ : next_hops[i]);
    }
  USED(default_gate);
#endif
}

ParsedPrefix IPLookup::ParseIpv4Prefix(const std::string &prefix,
                                       uint64_t prefix_len) {
  using bess::utils::Format;
  be32_t net_addr;
  be32_t net_mask;

  if (!prefix.length()) {
    return std::make_tuple(EINVAL, "prefix' is missing", be32_t(0));
  }
  if (!bess::utils::ParseIpv4Address(prefix, &net_addr)) {
    return std::make_tuple(
        EINVAL, Format("Invalid IP prefix: %s", prefix.c_str()), be32_t(0));
  }

  if (prefix_len > 32) {
    return std::make_tuple(
        EINVAL, Format("Invalid prefix length: %" PRIu64, prefix_len),
        be32_t(0));
  }

  net_mask = be32_t(bess::utils::SetBitsLow<uint32_t>(prefix_len));
  if ((net_addr & ~net_mask).value()) {
    return std::make_tuple(
        EINVAL,
        Format("Invalid IP prefix %s/%" PRIu64 " %x %x", prefix.c_str(),
               prefix_len, net_addr.value(), net_mask.value()),
        be32_t(0));
  }
  return std::make_tuple(0, "", net_addr);
}

CommandResponse IPLookup::CommandAdd(
    const bess::pb::IPLookupCommandAddArg &arg) {
  uint64_t prefix_len = arg.prefix_len();
  ParsedPrefix prefix = ParseIpv4Prefix(arg.prefix(), prefix_len);
  if (std::get<0>(prefix)) {
    return CommandFailure(std::get<0>(prefix), "%s",
                          std::get<1>(prefix).c_str());
  }

  if (!is_valid_gate(arg.gate())) {
    return CommandFailure(EINVAL, "Invalid gate: %" PRIu64, arg.gate());
  }
  gate_idx_t gate = arg.gate();

  if (prefix_len == 0) {
    default_gate_ = gate;
  } else {
    be32_t net_addr = std::get<2>(prefix);
#if RTE_VERSION < RTE_VERSION_NUM(19, 11, 0, 0)
    int ret = rte_lpm_add(lpm_, net_addr.value(), prefix_len, gate);
#else
    uint64_t next_hop = (uint64_t)gate;
    int ret = rte_fib_add(lpm_, net_addr.value(), prefix_len, next_hop);
#endif
    if (ret) {
      return CommandFailure(-ret, "Failed to add %s/%" PRIu64 ": %s",
                            arg.prefix().c_str(), prefix_len,
                            rte_strerror(-ret));
    }
  }

  return CommandSuccess();
}

CommandResponse IPLookup::CommandDelete(
    const bess::pb::IPLookupCommandDeleteArg &arg) {
  uint64_t prefix_len = arg.prefix_len();
  ParsedPrefix prefix = ParseIpv4Prefix(arg.prefix(), prefix_len);
  if (std::get<0>(prefix)) {
    return CommandFailure(std::get<0>(prefix), "%s",
                          std::get<1>(prefix).c_str());
  }

  if (prefix_len == 0) {
    default_gate_ = DROP_GATE;
  } else {
    be32_t net_addr = std::get<2>(prefix);
#if RTE_VERSION < RTE_VERSION_NUM(19, 11, 0, 0)
    int ret = rte_lpm_delete(lpm_, net_addr.value(), prefix_len);
#else
    int ret = rte_fib_delete(lpm_, net_addr.value(), prefix_len);
#endif
    if (ret) {
      return CommandFailure(-ret, "Failed to delete %s/%" PRIu64 ": %s",
                            arg.prefix().c_str(), prefix_len,
                            rte_strerror(-ret));
    }
  }

  return CommandSuccess();
}

CommandResponse IPLookup::CommandClear(const bess::pb::EmptyArg &) {
  // The default route is kept outside the FIB.
  default_gate_ = DROP_GATE;

#if RTE_VERSION < RTE_VERSION_NUM(19, 11, 0, 0)
  rte_lpm_delete_all(lpm_);
#else
  /* rte_fib_delete_all(lpm_) does not exist! */
  rte_fib_free(lpm_);

  lpm_ = rte_fib_create(name().c_str(), /* socket_id = */ 0, &conf);
  if (!lpm_) {
    return CommandFailure(rte_errno, "DPDK error: %s", rte_strerror(rte_errno));
  }
#endif
  return CommandSuccess();
}

CommandResponse IPLookup::CommandDump(const bess::pb::EmptyArg &) {
#if RTE_VERSION < RTE_VERSION_NUM(19, 11, 0, 0)
  return CommandFailure(ENOTSUP, "dump needs DPDK 19.11 or later");
#else
  bess::pb::IPLookupCommandDumpResponse resp;

  // The default route is kept outside the FIB.
  bess::pb::IPLookupCommandAddArg *route = resp.add_routes();
  route->set_prefix("0.0.0.0");
  route->set_prefix_len(0);
  route->set_gate(default_gate_);

  struct rte_rib *rib = rte_fib_get_rib(lpm_);
  if (!rib) {
    return CommandFailure(EINVAL, "the FIB has no RIB");
  }

  // Every route in the RIB is more specific than 0.0.0.0/0, so walking the
  // routes under it lists them all.
  struct rte_rib_node *node = nullptr;
  while ((node = rte_rib_get_nxt(rib, 0, 0, node, RTE_RIB_GET_NXT_ALL))) {
    uint32_t ip;
    uint8_t depth;
    uint64_t next_hop;
    if (rte_rib_get_ip(node, &ip) || rte_rib_get_depth(node, &depth) ||
        rte_rib_get_nh(node, &next_hop)) {
      return CommandFailure(rte_errno, "DPDK error: %s",
                            rte_strerror(rte_errno));
    }
    route = resp.add_routes();
    route->set_prefix(bess::utils::ToIpv4Address(be32_t(ip)));
    route->set_prefix_len(depth);
    route->set_gate(next_hop);
  }

  return CommandSuccess(resp);
#endif
}

CommandResponse IPLookup::CommandApply(
    const bess::pb::IPLookupCommandApplyArg &arg) {
  bess::pb::IPLookupCommandApplyResponse resp;
  if (arg.deletes_size() == 0 && arg.adds_size() == 0) {
    return CommandSuccess(resp);
  }

  // Changing the FIB is not safe while a worker looks packets up in it.
  // WorkerPauser pauses only the workers that are running and resumes exactly
  // those when it goes out of scope, so workers a client had paused itself
  // stay paused.
  WorkerPauser wp;

  for (const auto &del : arg.deletes()) {
    *resp.add_deletes() = CommandDelete(del).error();
  }
  for (const auto &add : arg.adds()) {
    *resp.add_adds() = CommandAdd(add).error();
  }

  return CommandSuccess(resp);
}

ADD_MODULE(IPLookup, "ip_lookup",
           "performs Longest Prefix Match on IPv4 packets")
