# Copyright (c) 2017  Tamas Levai <levait@tmit.bme.hu>
# All rights reserved.
#
# SPDX-License-Identifier: BSD-3-Clause
#
# Redistribution and use in source and binary forms, with or without
# modification, are permitted provided that the following conditions are met:
#
# * Redistributions of source code must retain the above copyright notice, this
# list of conditions and the following disclaimer.
#
# * Redistributions in binary form must reproduce the above copyright notice,
# this list of conditions and the following disclaimer in the documentation
# and/or other materials provided with the distribution.
#
# * Neither the names of the copyright holders nor the names of their
# contributors may be used to endorse or promote products derived from this
# software without specific prior written permission.
#
# THIS SOFTWARE IS PROVIDED BY THE COPYRIGHT HOLDERS AND CONTRIBUTORS "AS IS"
# AND ANY EXPRESS OR IMPLIED WARRANTIES, INCLUDING, BUT NOT LIMITED TO, THE
# IMPLIED WARRANTIES OF MERCHANTABILITY AND FITNESS FOR A PARTICULAR PURPOSE
# ARE DISCLAIMED. IN NO EVENT SHALL THE COPYRIGHT HOLDER OR CONTRIBUTORS BE
# LIABLE FOR ANY DIRECT, INDIRECT, INCIDENTAL, SPECIAL, EXEMPLARY, OR
# CONSEQUENTIAL DAMAGES (INCLUDING, BUT NOT LIMITED TO, PROCUREMENT OF
# SUBSTITUTE GOODS OR SERVICES; LOSS OF USE, DATA, OR PROFITS; OR BUSINESS
# INTERRUPTION) HOWEVER CAUSED AND ON ANY THEORY OF LIABILITY, WHETHER IN
# CONTRACT, STRICT LIABILITY, OR TORT (INCLUDING NEGLIGENCE OR OTHERWISE)
# ARISING IN ANY WAY OUT OF THE USE OF THIS SOFTWARE, EVEN IF ADVISED OF THE
# POSSIBILITY OF SUCH DAMAGE.

import errno

from test_utils import *

DROP_GATE = 8192


class BessIPLookupTest(BessModuleTestCase):
    def test_iplookup(self):
        ipl = IPLookup()

        pkts = [
            get_tcp_packet(sip="12.22.22.22", dip="22.22.22.22"),
            get_tcp_packet(sip="12.22.22.22", dip="32.22.22.22"),
            get_tcp_packet(sip="12.22.22.22", dip="42.22.22.22"),
        ]

        ipl.add(prefix="22.22.22.0", prefix_len=24, gate=0)
        ipl.add(prefix="32.22.22.0", prefix_len=24, gate=1)
        ipl.add(prefix="42.22.22.0", prefix_len=24, gate=1)

        ipl.delete(prefix="42.22.22.0", prefix_len=24)
        with self.assertRaises(bess.Error):
            ipl.delete(prefix="52.22.22.0", prefix_len=24)

        pkt_outs = self.run_module(ipl, 0, pkts, [0, 1])
        self.assertEqual(len(pkt_outs[0]), 1)
        self.assertEqual(len(pkt_outs[1]), 1)
        self.assertSamePackets(pkt_outs[0][0], pkts[0])
        self.assertSamePackets(pkt_outs[1][0], pkts[1])

    def test_prefix(self):
        ipl = IPLookup()
        with self.assertRaises(bess.Error):
            ipl.add(prefix="22.22.22.0", prefix_len=16, gate=0)

    @staticmethod
    def routes(ipl):
        return [(r.prefix, r.prefix_len, r.gate) for r in ipl.dump().routes]

    # dump reports the table as DPDK holds it, so it must follow every add,
    # move, delete and clear, and list the default route first, on the drop
    # gate when none is set.
    def test_dump(self):
        ipl = IPLookup()
        self.assertEqual(self.routes(ipl), [("0.0.0.0", 0, DROP_GATE)])

        ipl.add(prefix="10.0.0.0", prefix_len=8, gate=1)
        ipl.add(prefix="10.1.0.0", prefix_len=16, gate=2)
        ipl.add(prefix="10.1.2.3", prefix_len=32, gate=3)
        ipl.add(prefix="192.168.0.0", prefix_len=24, gate=8191)
        ipl.add(prefix="0.0.0.0", prefix_len=0, gate=4)
        self.assertEqual(
            sorted(self.routes(ipl)),
            [
                ("0.0.0.0", 0, 4),
                ("10.0.0.0", 8, 1),
                ("10.1.0.0", 16, 2),
                ("10.1.2.3", 32, 3),
                ("192.168.0.0", 24, 8191),
            ],
        )
        self.assertEqual(self.routes(ipl)[0], ("0.0.0.0", 0, 4))

        # An add for a prefix already in the table moves it.
        ipl.add(prefix="10.1.0.0", prefix_len=16, gate=5)
        ipl.delete(prefix="10.0.0.0", prefix_len=8)
        ipl.delete(prefix="0.0.0.0", prefix_len=0)
        self.assertEqual(
            sorted(self.routes(ipl)),
            [
                ("0.0.0.0", 0, DROP_GATE),
                ("10.1.0.0", 16, 5),
                ("10.1.2.3", 32, 3),
                ("192.168.0.0", 24, 8191),
            ],
        )

        # clear removes the default route along with the rest.
        ipl.add(prefix="0.0.0.0", prefix_len=0, gate=4)
        ipl.clear()
        self.assertEqual(self.routes(ipl), [("0.0.0.0", 0, DROP_GATE)])

    # apply makes every delete, then every add, and reports each one; an entry
    # that fails does not stop the rest.
    def test_apply(self):
        ipl = IPLookup()
        ipl.add(prefix="10.0.0.0", prefix_len=8, gate=1)
        ipl.add(prefix="10.1.0.0", prefix_len=16, gate=2)

        empty = ipl.apply()
        self.assertEqual((len(empty.deletes), len(empty.adds)), (0, 0))

        res = ipl.apply(
            deletes=[
                {"prefix": "10.0.0.0", "prefix_len": 8},
                {"prefix": "20.0.0.0", "prefix_len": 8},  # not in the table
                {"prefix": "10.0.0.1", "prefix_len": 8},  # host bits set
            ],
            adds=[
                {"prefix": "10.1.0.0", "prefix_len": 16, "gate": 3},  # a move
                {"prefix": "30.0.0.0", "prefix_len": 8, "gate": 4},
                {"prefix": "40.0.0.0", "prefix_len": 33, "gate": 4},
                {"prefix": "50.0.0.0", "prefix_len": 8, "gate": 9000},
                # 0 if narrowed to 16 bits before it is checked
                {"prefix": "60.0.0.0", "prefix_len": 8, "gate": 65536},
                {"prefix": "0.0.0.0", "prefix_len": 0, "gate": 8191},
            ],
        )
        self.assertEqual([e.code for e in res.deletes], [0, errno.ENOENT, errno.EINVAL])
        self.assertIn("20.0.0.0/8", res.deletes[1].errmsg)
        self.assertEqual(
            [e.code for e in res.adds],
            [0, 0, errno.EINVAL, errno.EINVAL, errno.EINVAL, 0],
        )
        self.assertEqual(
            sorted(self.routes(ipl)),
            [("0.0.0.0", 0, 8191), ("10.1.0.0", 16, 3), ("30.0.0.0", 8, 4)],
        )

    # pfcpiface's route controller calls apply while workers forward. add is
    # refused then, apply is not; apply resumes the workers it paused, and
    # leaves paused the ones a client had paused itself.
    def test_apply_while_a_worker_runs(self):
        ipl = IPLookup()
        pkt = get_tcp_packet(sip="10.0.0.1", dip="20.0.0.1")
        Source() -> Rewrite(templates=[bytes(pkt)]) -> ipl
        ipl:1 -> Sink()
        ipl:2 -> Sink()
        ipl.add(prefix="20.0.0.0", prefix_len=8, gate=1)

        def pkts():
            return {g.ogate: g.pkts for g in bess.get_module_info(ipl.name).ogates}

        def running():
            return [w.running for w in bess.list_workers().workers_status]

        bess.resume_all()
        deadline = time.time() + 5
        while pkts()[1] == 0 and time.time() < deadline:
            time.sleep(0.05)
        self.assertGreater(pkts()[1], 0, "no traffic before the move")

        with self.assertRaises(bess.Error):
            ipl.add(prefix="20.0.0.0", prefix_len=8, gate=2)

        res = ipl.apply(adds=[{"prefix": "20.0.0.0", "prefix_len": 8, "gate": 2}])
        self.assertEqual([e.code for e in res.adds], [0])
        self.assertTrue(all(running()), "apply did not resume the workers")
        before = pkts()
        time.sleep(0.2)
        after = pkts()
        self.assertGreater(after[2], before[2], "traffic did not move")
        self.assertEqual(after[1], before[1], "traffic still takes the old gate")

        # A failing entry must not leave the workers paused either.
        res = ipl.apply(deletes=[{"prefix": "30.0.0.0", "prefix_len": 8}])
        self.assertEqual([e.code for e in res.deletes], [errno.ENOENT])
        self.assertTrue(all(running()), "a failed entry left the workers paused")

        bess.pause_all()
        res = ipl.apply(adds=[{"prefix": "20.0.0.0", "prefix_len": 8, "gate": 1}])
        self.assertEqual([e.code for e in res.adds], [0])
        self.assertFalse(any(running()), "apply resumed workers paused before it")

        self.assertBessAlive()


suite = unittest.TestLoader().loadTestsFromTestCase(BessIPLookupTest)
results = unittest.TextTestRunner(verbosity=2).run(suite)

if results.failures or results.errors:
    sys.exit(1)
