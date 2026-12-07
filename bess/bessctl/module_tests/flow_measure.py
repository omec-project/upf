# SPDX-FileCopyrightText: 2026 Forsway Scandinavia AB
# SPDX-License-Identifier: Apache-2.0

# FlowMeasure: the leader decides which buffer packets are counted in, and
# followers learn it from the packets that pass through them. A controller
# flips the leader, then reads the retired buffer from every module.

import struct

from test_utils import *

FSEID = 7
PDR = 20
FLAG_A = 1


def packet():
    return bytes(
        scapy.Ether(src="02:00:00:00:00:01", dst="02:00:00:00:00:02")
        / scapy.IP(src="10.250.0.1", dst="10.0.0.1")
        / scapy.UDP(sport=1000, dport=2000)
        / ("x" * 100)
    )


class BessFlowMeasureTest(BessModuleTestCase):
    # Timestamp and SetMetadata supply the attributes FlowMeasure reads, then
    # the packets pass the leader and one follower, as in conf/up4.bess.
    # FlowMeasure reads fseid and pdr_id in host order, and SetMetadata stores
    # value_int in network order, so the values are given as host-order bytes.
    def pipeline(self):
        ts = Timestamp()
        meta = SetMetadata(
            attrs=[
                {"name": "fseid", "size": 8, "value_bin": struct.pack("=Q", FSEID)},
                {"name": "pdr_id", "size": 4, "value_bin": struct.pack("=I", PDR)},
            ]
        )
        leader = FlowMeasure(leader=True, flag_attr_name="buffer_flag", entries=1024)
        follower = FlowMeasure(leader=False, flag_attr_name="buffer_flag", entries=1024)
        ts -> meta -> leader -> follower
        return ts, leader, follower

    # A follower that has seen no packet since the flip still takes the retired
    # buffer for its active one. It is not: the flip waits for packets stamped
    # with the old flag to drain, and any later packet writes the other buffer.
    # Refusing the read leaves the counts in the table, and a later read of the
    # same buffer reports them in the wrong interval.
    def test_a_follower_idle_since_the_flip_reads_the_retired_buffer(self):
        ts, leader, follower = self.pipeline()
        out = self.run_pipeline(ts, follower, 0, [packet()], [0])
        self.assertEqual(len(out[0]), 1)

        self.assertEqual(leader.flip().old_flag, FLAG_A)
        stats = follower.read(flag_to_read=FLAG_A, clear=True).statistics
        self.assertEqual(
            [(s.fseid, s.pdr, s.total_packets) for s in stats], [(FSEID, PDR, 1)]
        )
        # Cleared: the next read of the same buffer has nothing left to report.
        self.assertEqual(len(follower.read(flag_to_read=FLAG_A, clear=True).statistics), 0)

    # A read reports each histogram's sample count, its resolution and how many
    # samples fell beyond its range, not only the percentiles asked for:
    # a percentile can't tell a sample at the top of the range from one far
    # beyond it.
    def test_a_read_reports_the_histogram_counts(self):
        ts, leader, follower = self.pipeline()
        self.run_pipeline(ts, follower, 0, [packet()], [0])

        self.assertEqual(leader.flip().old_flag, FLAG_A)
        (stat,) = follower.read(
            flag_to_read=FLAG_A, clear=True, latency_percentiles=[50]
        ).statistics
        for hist in (stat.latency, stat.jitter):
            self.assertEqual(hist.count, 1)
            self.assertEqual(hist.resolution_ns, 1000)
            self.assertLessEqual(hist.above_range, hist.count)
        self.assertEqual(len(stat.latency.percentile_values_ns), 1)
        self.assertEqual(stat.latency.max_ns, stat.latency.total_ns)

    # A sample beyond the histogram's 100 us range is counted in above_range,
    # the only trace a read keeps of how slow it was. A packet whose timestamp
    # is 1 ns, set by SetMetadata instead of Timestamp, arrives seconds late,
    # and its jitter against the fresh packet before it is just as large.
    def test_a_read_counts_samples_beyond_the_range(self):
        ts, leader, follower = self.pipeline()
        stale = SetMetadata(
            attrs=[
                {"name": "timestamp", "size": 8, "value_bin": struct.pack("=Q", 1)},
                {"name": "fseid", "size": 8, "value_bin": struct.pack("=Q", FSEID)},
                {"name": "pdr_id", "size": 4, "value_bin": struct.pack("=I", PDR)},
            ]
        )
        stale -> leader
        self.run_pipeline(ts, follower, 0, [packet()], [0])
        self.run_pipeline(stale, follower, 0, [packet()], [0])

        self.assertEqual(leader.flip().old_flag, FLAG_A)
        (stat,) = follower.read(
            flag_to_read=FLAG_A, clear=True, latency_percentiles=[50]
        ).statistics
        for hist in (stat.latency, stat.jitter):
            self.assertEqual(hist.count, 2)
            self.assertEqual(hist.above_range, 1)

    # The leader's own flag is authoritative, so asking it for the buffer
    # packets are still being counted in is a controller error.
    def test_the_leader_refuses_its_active_buffer(self):
        ts, leader, follower = self.pipeline()
        self.run_pipeline(ts, follower, 0, [packet()], [0])

        with self.assertRaises(bess.Error) as ctx:
            leader.read(flag_to_read=FLAG_A, clear=False)
        self.assertEqual(ctx.exception.errmsg, "refusing to read active buffer")


suite = unittest.TestLoader().loadTestsFromTestCase(BessFlowMeasureTest)
results = unittest.TextTestRunner(verbosity=2).run(suite)

if results.failures or results.errors:
    sys.exit(1)
