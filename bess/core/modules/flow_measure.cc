/*
 * SPDX-License-Identifier: Apache-2.0
 * Copyright 2021 Open Networking Foundation
 */

#include "flow_measure.h"

#include <rte_errno.h>
#include <rte_jhash.h>

#include <cstring>

#include "../core/utils/common.h"

/*----------------------------------------------------------------------------------*/
const Commands FlowMeasure::cmds = {
    {"read", "FlowMeasureCommandReadArg",
     MODULE_CMD_FUNC(&FlowMeasure::CommandReadStats), Command::THREAD_SAFE},
    {"flip", "FlowMeasureCommandFlipArg",
     MODULE_CMD_FUNC(&FlowMeasure::CommandFlipFlag), Command::THREAD_SAFE},
};
/*----------------------------------------------------------------------------------*/
CommandResponse FlowMeasure::Init(const bess::pb::FlowMeasureArg &arg) {
  using AccessMode = bess::metadata::Attribute::AccessMode;
  // Leader module decides which buffer side to use.
  if (arg.leader()) {
    const std::lock_guard<std::mutex> lock(flag_mutex_);
    leader_ = true;
    buffer_flag_attr_id_ = AddMetadataAttr(
        arg.flag_attr_name(), sizeof(uint64_t), AccessMode::kWrite);
    current_flag_value_ = Flag::FLAG_VALUE_A;
  } else {
    leader_ = false;
    buffer_flag_attr_id_ = AddMetadataAttr(arg.flag_attr_name(),
                                           sizeof(uint64_t), AccessMode::kRead);
  }
  if (buffer_flag_attr_id_ < 0)
    return CommandFailure(EINVAL, "invalid flag attribute name");
  ts_attr_id_ =
      AddMetadataAttr("timestamp", sizeof(uint64_t), AccessMode::kRead);
  if (ts_attr_id_ < 0)
    return CommandFailure(EINVAL, "invalid metadata declaration");
  fseid_attr_id_ =
      AddMetadataAttr("fseid", sizeof(uint64_t), AccessMode::kRead);
  if (fseid_attr_id_ < 0)
    return CommandFailure(EINVAL, "invalid metadata declaration");
  pdr_attr_id_ = AddMetadataAttr("pdr_id", sizeof(uint32_t), AccessMode::kRead);
  if (pdr_attr_id_ < 0)
    return CommandFailure(EINVAL, "invalid metadata declaration");

  rte_hash_parameters hash_params = {};
  hash_params.entries = kDefaultNumEntries;
  hash_params.key_len = sizeof(TableKey);
  hash_params.hash_func = rte_jhash;
  hash_params.socket_id = static_cast<int>(rte_socket_id());
  hash_params.extra_flag = RTE_HASH_EXTRA_FLAGS_RW_CONCURRENCY;
  if (arg.entries()) {
    hash_params.entries = arg.entries();
  }
  // Create both hash tables.
  std::string name_a = name() + "Ta" + std::to_string(hash_params.socket_id);
  if (name_a.length() > 26 /*RTE_HASH_NAMESIZE - 1*/) {
    return CommandFailure(EINVAL, "invalid hash name A");
  }
  hash_params.name = name_a.c_str();
  table_a_ = rte_hash_create(&hash_params);
  if (!table_a_) {
    return CommandFailure(rte_errno, "could not create hashmap A");
  }
  std::string name_b = name() + "Tb" + std::to_string(hash_params.socket_id);
  if (name_b.length() > 26 /*RTE_HASH_NAMESIZE - 1*/) {
    return CommandFailure(EINVAL, "invalid hash name B");
  }
  hash_params.name = name_b.c_str();
  table_b_ = rte_hash_create(&hash_params);
  if (!table_b_) {
    return CommandFailure(rte_errno, "could not create hashmap B");
  }

  // resize() would require a copyable object.
  std::vector<SessionStats> tmp_a(hash_params.entries);
  std::vector<SessionStats> tmp_b(hash_params.entries);
  table_data_a_.swap(tmp_a);
  table_data_b_.swap(tmp_b);
  VLOG(1) << name() << ": Tables created successfully.";

  return CommandSuccess();
}
/*----------------------------------------------------------------------------------*/
void FlowMeasure::ProcessBatch(Context *ctx, bess::PacketBatch *batch) {
  uint64_t now_ns = tsc_to_ns(rdtsc());
  for (int i = 0; i < batch->cnt(); ++i) {
    Flag cached_current_flag;
    {
      const std::lock_guard<std::mutex> lock(flag_mutex_);
      if (leader_) {
        set_attr<uint64_t>(this, buffer_flag_attr_id_, batch->pkts()[i],
                           static_cast<uint64_t>(current_flag_value_));
        cached_current_flag = current_flag_value_;
      } else {
        uint64_t flag =
            get_attr<uint64_t>(this, buffer_flag_attr_id_, batch->pkts()[i]);
        if (!Flag_IsValid(flag)) {
          LOG_EVERY_N(WARNING, 100'001) << "Encountered invalid flag: " << flag;
          continue;
        } else {
          current_flag_value_ = static_cast<Flag>(flag);
          cached_current_flag = current_flag_value_;
        }
      }
    }

    uint64_t ts_ns = get_attr<uint64_t>(this, ts_attr_id_, batch->pkts()[i]);
    uint64_t fseid = get_attr<uint64_t>(this, fseid_attr_id_, batch->pkts()[i]);
    uint32_t pdr = get_attr<uint32_t>(this, pdr_attr_id_, batch->pkts()[i]);
    // Discard invalid timestamps.
    if (!ts_ns || now_ns < ts_ns) {
      continue;
    }
    // Pick current side.
    rte_hash *current_hash = nullptr;
    std::vector<SessionStats> *current_data = nullptr;
    std::mutex *table_mutex = nullptr;
    switch (cached_current_flag) {
      case Flag::FLAG_VALUE_A:
        current_hash = table_a_;
        current_data = &table_data_a_;
        table_mutex = &table_a_mutex_;
        break;
      case Flag::FLAG_VALUE_B:
        current_hash = table_b_;
        current_data = &table_data_b_;
        table_mutex = &table_b_mutex_;
        break;
      default:
        LOG_EVERY_N(ERROR, 100'001)
            << "Unknown flag value: " << Flag_Name(cached_current_flag) << ".";
        continue;
    }
    // Held for the rest of the iteration: rte_hash forbids calling
    // rte_hash_lookup()/rte_hash_add_key() (below) concurrently with
    // rte_hash_iterate()/rte_hash_reset(), which CommandReadStats() performs
    // on this same table while holding this same per-table lock.
    const std::lock_guard<std::mutex> table_lock(*table_mutex);
    // Find or create session.
    TableKey key(fseid, pdr);
    int32_t ret = rte_hash_lookup(current_hash, &key);
    if (ret == -ENOENT) {
      ret = rte_hash_add_key(current_hash, &key);
    }
    if (ret < 0) {
      LOG(ERROR) << "Failed to lookup or insert session stats for key "
                 << key.ToString() << ": " << ret << ", " << rte_strerror(-ret);
      continue;
    }
    // Update stats.
    SessionStats &stat = current_data->at(ret);
    const std::lock_guard<std::mutex> stat_lock(stat.mutex);
    uint64_t diff_ns = now_ns - ts_ns;
    if (stat.last_latency == 0) {
      stat.last_latency = diff_ns;
    }
    uint64_t jitter_ns = absdiff(stat.last_latency, diff_ns);
    stat.last_latency = diff_ns;
    stat.latency_histogram.Insert(diff_ns);
    stat.jitter_histogram.Insert(jitter_ns);
    stat.pkt_count += 1;
    stat.byte_count += batch->pkts()[i]->total_len();
  }

  RunNextModule(ctx, batch);
}
/*----------------------------------------------------------------------------------*/
// Fills a read response's histogram from a Summary, as Measure does
// (measure.cc). The percentiles alone hide how many samples there were, how
// many fell beyond the histogram's range, and the min, mean and max.
template <typename T>
static void SetHistogram(
    bess::pb::FlowMeasureReadResponse::Statistic::Histogram *r,
    const T &summary, uint64_t bucket_width) {
  r->set_count(summary.count);
  r->set_above_range(summary.above_range);
  r->set_resolution_ns(bucket_width);
  r->set_min_ns(summary.min);
  r->set_max_ns(summary.max);
  r->set_avg_ns(summary.avg);
  r->set_total_ns(summary.total);
  for (const auto &val : summary.percentile_values) {
    r->add_percentile_values_ns(val);
  }
}

CommandResponse FlowMeasure::CommandReadStats(
    const bess::pb::FlowMeasureCommandReadArg &arg) {
  // Note: FLAG_VALUE_INVALID is a valid request here (see switch below); it
  // means "no traffic seen yet" and returns empty stats. Out-of-range values
  // are rejected by the switch's default case.
  Flag flag_to_read = static_cast<Flag>(arg.flag_to_read());
  Flag cached_current_flag;
  {
    // Cache current flag so we do not block the dataplane while reading the
    // stats: current_flag_value_ itself is only ever touched briefly.
    const std::lock_guard<std::mutex> lock(flag_mutex_);
    cached_current_flag = current_flag_value_;
  }
  VLOG(1) << name() << ": " << (leader_ ? "leader" : "follower")
          << " last saw buffer flag " << Flag_Name(cached_current_flag)
          << ", now reading from " << Flag_Name(flag_to_read);
  VLOG_IF(1, leader_ && cached_current_flag == flag_to_read)
      << name()
      << ": requested to read active buffer flag. Either there is no "
         "traffic or the controller is performing invalid requests.";

  bess::pb::FlowMeasureReadResponse resp;
  auto t_start = std::chrono::high_resolution_clock::now();
  rte_hash *current_hash = nullptr;
  std::vector<SessionStats> *current_data = nullptr;
  std::mutex *table_mutex = nullptr;
  switch (flag_to_read) {
    case Flag::FLAG_VALUE_INVALID:
      return CommandSuccess(resp);  // return empty stats when no traffic
    case Flag::FLAG_VALUE_A:
      current_hash = table_a_;
      current_data = &table_data_a_;
      table_mutex = &table_a_mutex_;
      break;
    case Flag::FLAG_VALUE_B:
      current_hash = table_b_;
      current_data = &table_data_b_;
      table_mutex = &table_b_mutex_;
      break;
    default:
      return CommandFailure(EINVAL, "invalid flag value");
  }
  // Held until this function returns: rte_hash_iterate() below (and
  // rte_hash_reset(), if arg.clear()) must not run concurrently with
  // ProcessBatch()'s rte_hash_lookup()/rte_hash_add_key() on this same
  // table, and ProcessBatch() takes this same per-table lock for the whole
  // time it touches this table. Using a lock per table (rather than one
  // shared with the other side) avoids blocking the dataplane while it is
  // processing the other, still-active buffer.
  //
  // Only the leader's flag says which buffer is active. A follower learns
  // the flag from the packets that pass through it, so one that has seen no
  // packet since the leader's flip still holds the retired flag. The
  // controller only asks for the buffer the leader has just retired, after
  // CommandFlipFlag() has waited for packets carrying the old flag to drain,
  // and any later packet carries the new flag and writes the other table.
  // A follower's flag equal to flag_to_read therefore means "no packet since
  // the flip", not "this table is in use": refusing it would leave the counts
  // in the table until traffic moves the follower's flag, and a later read
  // would report them in the wrong interval. So a follower is not guarded by
  // flag: that controller contract keeps it off its active table, and the
  // try_lock below only catches a packet that holds the lock at that instant.
  if (leader_ && cached_current_flag == flag_to_read) {
    // Reading the still-active buffer would hold the table lock across
    // rte_hash_iterate() (and rte_hash_reset(), if arg.clear()) while
    // ProcessBatch() is still writing to this same table: fail fast instead
    // of stalling the dataplane for an invalid controller request.
    return CommandFailure(EINVAL, "refusing to read active buffer");
  }
  // current_flag_value_ can still change (concurrent CommandFlipFlag(), or a
  // follower catching up to new packets) after it was cached above,
  // so try_lock instead of blocking: contention on a table that is supposed
  // to be inactive means it may have just become active, and we would rather
  // fail fast than stall the dataplane waiting for/holding that lock.
  std::unique_lock<std::mutex> table_lock(*table_mutex, std::try_to_lock);
  if (!table_lock.owns_lock()) {
    return CommandFailure(EBUSY, "table busy (possible concurrent flip/read)");
  }
  if (leader_) {
    // Re-check under flag_mutex_: now that we hold table_lock, confirm the
    // table we are about to iterate/reset still is not the active one.
    const std::lock_guard<std::mutex> lock(flag_mutex_);
    if (current_flag_value_ == flag_to_read) {
      return CommandFailure(EINVAL, "refusing to read active buffer");
    }
  }
  const void *key = nullptr;
  void *data = nullptr;
  uint32_t next = 0;
  int32_t ret = 0;
  while (ret = rte_hash_iterate(current_hash, &key, &data, &next), ret >= 0) {
    if (unlikely(key == nullptr)) {
      LOG_EVERY_N(WARNING, 10000)
          << name() << ": rte_hash_iterate returned null key (ret=" << ret
          << ", next=" << next << ")";
      continue;
    }
    // key points into DPDK's own key storage, which is not guaranteed to be
    // aligned for TableKey; reinterpret_cast'ing and dereferencing it
    // directly lets the compiler assume that alignment and emit aligned SIMD
    // loads, which fault on unaligned storage. memcpy() into a local
    // (compiler-aligned) TableKey avoids that undefined behavior.
    TableKey table_key;
    std::memcpy(&table_key, key, sizeof(table_key));
    const SessionStats &session_stat = current_data->at(ret);
    const std::lock_guard<std::mutex> stat_lock(session_stat.mutex);
    const std::vector<double> lat_percs(arg.latency_percentiles().begin(),
                                        arg.latency_percentiles().end());
    const std::vector<double> jitter_percs(arg.jitter_percentiles().begin(),
                                           arg.jitter_percentiles().end());
    const auto lat_summary =
        session_stat.latency_histogram.Summarize(lat_percs);
    const auto jitter_summary =
        session_stat.jitter_histogram.Summarize(jitter_percs);
    bess::pb::FlowMeasureReadResponse::Statistic stat;
    stat.set_fseid(table_key.fseid);
    stat.set_pdr(table_key.pdr);
    SetHistogram(stat.mutable_latency(), lat_summary,
                 SessionStats::kBucketWidthNs);
    SetHistogram(stat.mutable_jitter(), jitter_summary,
                 SessionStats::kBucketWidthNs);
    stat.set_total_packets(session_stat.pkt_count);
    stat.set_total_bytes(session_stat.byte_count);
    *resp.add_statistics() = stat;
  }

  if (arg.clear()) {
    VLOG(1) << name() << ": starting hash table clear...";
    rte_hash_reset(current_hash);
    // TODO: this is quite slow
    VLOG(1) << name() << ": hash table clear done, clearing table data...";
    for (auto &stat : *current_data) {
      const std::lock_guard<std::mutex> stat_lock(stat.mutex);
      stat.reset();
    }
    VLOG(1) << name() << ": table data clear done.";
  }

  auto t_done = std::chrono::high_resolution_clock::now();
  if (VLOG_IS_ON(1)) {
    std::chrono::duration<double> diff = t_done - t_start;
    VLOG(1) << name() << ": CommandReadStats took " << diff.count() << "s.";
  }

  return CommandSuccess(resp);
}

CommandResponse FlowMeasure::CommandFlipFlag(
    const bess::pb::FlowMeasureCommandFlipArg &) {
  // Can only flip the flag if leader module.
  if (!leader_) {
    return CommandFailure(EINVAL, "only leaders can flip the flag");
  }
  // Cache flags so we block the dataplane as short as possible.
  Flag cached_old_flag, cached_current_flag;
  {
    const std::lock_guard<std::mutex> lock(flag_mutex_);
    cached_old_flag = current_flag_value_;
    current_flag_value_ = current_flag_value_ == Flag::FLAG_VALUE_A
                              ? Flag::FLAG_VALUE_B
                              : Flag::FLAG_VALUE_A;
    cached_current_flag = current_flag_value_;
  }
  VLOG(1) << name() << ": leader flipped the buffer flag to "
          << Flag_Name(cached_current_flag);
  bess::pb::FlowMeasureFlipResponse resp;
  resp.set_old_flag(static_cast<uint64_t>(cached_old_flag));
  // Wait for pipeline to flush packets with old flag value.
  std::this_thread::sleep_for(std::chrono::milliseconds(10));

  return CommandSuccess(resp);
}

void FlowMeasure::DeInit() {
  rte_hash_free(table_a_);
  rte_hash_free(table_b_);
}

/*----------------------------------------------------------------------------------*/
ADD_MODULE(FlowMeasure, "qos_measure", "Measures QoS metrics")
