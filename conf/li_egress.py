# SPDX-FileCopyrightText: 2026 Forsway Scandinavia AB
# SPDX-License-Identifier: Apache-2.0

"""Settings of the Lawful Interception content egress, read from the environment.

Both pipelines (up4.bess, closed_loop.bess) build the egress on every UPF, with a
`li` block or without one, so a value BESS refuses would leave the UPF with no
pipeline at all. A value out of range is therefore replaced by the default rather
than handed to BESS, and silently: bessd's output is a general log, and a line naming
either variable would tell anyone reading it that the UPF is provisioned for Lawful
Interception.
"""

import os

# BESS's Queue takes a power of two in [4, 16384] (Queue::SetSize), so its default
# here is also its maximum.
QUEUE_MIN = 4
QUEUE_MAX = 16384

# setsockopt takes an int, and the kernel doubles the value it is given.
SNDBUF_MAX = (2**31 - 1) // 2


def egress_queue_packets(env=os.environ):
    """Depth, in packets, of the Queue in front of the egress socket."""
    raw = env.get("LI_EGRESS_QUEUE_PACKETS")
    if raw is None or raw == "":
        return QUEUE_MAX
    try:
        size = int(raw)
    except ValueError:
        return QUEUE_MAX
    if size < QUEUE_MIN or size > QUEUE_MAX or size & (size - 1):
        return QUEUE_MAX
    return size


def egress_sndbuf(env=os.environ):
    """Send buffer, in bytes, of the egress socket's connected end; 0 keeps the kernel's."""
    raw = env.get("LI_X3_SNDBUF")
    if raw is None or raw == "":
        return 0
    try:
        size = int(raw)
    except ValueError:
        return 0
    if size < 0 or size > SNDBUF_MAX:
        return 0
    return size


def egress_port_args(env=os.environ):
    """Keyword arguments for the egress UnixSocketPort beyond its name and path.

    sndbuf is passed only when set, so a pipeline script that sets nothing runs
    against a bessd built before the argument existed.
    """
    sndbuf = egress_sndbuf(env)
    return {"sndbuf": sndbuf} if sndbuf else {}
