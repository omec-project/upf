# SPDX-FileCopyrightText: 2026 Forsway Scandinavia AB
# SPDX-License-Identifier: Apache-2.0

import contextlib
import io
import unittest

from conf.li_egress import egress_port_args, egress_queue_packets, egress_sndbuf


def quietly(fn, env):
    err = io.StringIO()
    with contextlib.redirect_stderr(err):
        return fn(env), err.getvalue()


class TestEgressQueuePackets(unittest.TestCase):
    def test_unset_is_the_maximum(self):
        self.assertEqual(egress_queue_packets({}), 16384)

    def test_a_power_of_two_in_range_is_taken(self):
        for size in (4, 1024, 16384):
            self.assertEqual(
                quietly(egress_queue_packets, {"LI_EGRESS_QUEUE_PACKETS": str(size)}),
                (size, ""),
            )

    def test_a_value_bess_refuses_falls_back_silently(self):
        # Each of these fails Queue::SetSize, which would leave the UPF with no pipeline.
        for raw in ("32768", "2", "1000", "0", "-16", "lots", "16384.0"):
            size, err = quietly(egress_queue_packets, {"LI_EGRESS_QUEUE_PACKETS": raw})
            self.assertEqual(size, 16384, raw)
            # bessd's output is a general log: a line here would name the LI egress.
            self.assertEqual(err, "", raw)


class TestEgressSndbuf(unittest.TestCase):
    def test_unset_keeps_the_kernel_default_and_passes_nothing(self):
        self.assertEqual(egress_sndbuf({}), 0)
        self.assertEqual(egress_port_args({}), {})

    def test_a_size_is_passed_to_the_port(self):
        self.assertEqual(
            egress_port_args({"LI_X3_SNDBUF": "4194304"}), {"sndbuf": 4194304}
        )

    def test_a_value_setsockopt_refuses_falls_back_silently(self):
        for raw in ("-1", "1073741824", "4MiB"):
            args, err = quietly(egress_port_args, {"LI_X3_SNDBUF": raw})
            self.assertEqual(args, {}, raw)
            self.assertEqual(err, "", raw)


if __name__ == "__main__":
    unittest.main()
