/*
 * SPDX-License-Identifier: BSD-3-Clause
 * Copyright 2026 Forsway Scandinavia AB
 */
#include "unix_socket.h"

#include <gtest/gtest.h>

#include <sys/socket.h>
#include <unistd.h>

#include <cerrno>
#include <cstring>
#include <vector>

namespace {

constexpr size_t kDatagram = 1400;

// Datagrams of kDatagram bytes the writing end of a connected SEQPACKET pair
// takes, with nothing reading the other end, before it would block.
int QueuedBeforeFull(int writer) {
  std::vector<char> buf(kDatagram, 'x');
  int n = 0;
  while (send(writer, buf.data(), buf.size(), MSG_DONTWAIT) ==
         static_cast<ssize_t>(buf.size())) {
    n++;
  }
  EXPECT_TRUE(errno == EAGAIN || errno == EWOULDBLOCK) << strerror(errno);
  return n;
}

struct Pair {
  Pair() { EXPECT_EQ(0, socketpair(AF_UNIX, SOCK_SEQPACKET, 0, fds)); }
  ~Pair() {
    close(fds[0]);
    close(fds[1]);
  }
  int writer() const { return fds[0]; }
  int reader() const { return fds[1]; }
  int fds[2];
};

int EffectiveSendBuffer(int fd) {
  int bytes = 0;
  socklen_t len = sizeof(bytes);
  EXPECT_EQ(0, getsockopt(fd, SOL_SOCKET, SO_SNDBUF, &bytes, &len))
      << strerror(errno);
  return bytes;
}

// Sets fd's send buffer with plain SO_SNDBUF, which net.core.wmem_max caps.
void SetPlainSendBuffer(int fd, int bytes) {
  ASSERT_EQ(0, setsockopt(fd, SOL_SOCKET, SO_SNDBUF, &bytes, sizeof(bytes)))
      << strerror(errno);
}

// The port's sndbuf argument: a larger send buffer on the end the port writes
// lets the socket hold more packets while the client is not reading.
//
// Neither writer is left at the host's default, which may already be as large
// as the request: both start at 64 KiB, under the 212992 bytes stock Linux
// allows without CAP_NET_ADMIN, and the helper raises one. Whether this host
// lets any socket grow past that is asked of a third socket, independently of
// the helper; where none can, the test is skipped rather than failed, and a
// helper that does nothing still fails wherever one can.
TEST(UnixSocketSendBuffer, ALargerSendBufferHoldsMoreDatagrams) {
  constexpr int kSmall = 64 << 10;
  constexpr int kRequest = 4 << 20;
  Pair base, raised, probe;
  SetPlainSendBuffer(base.writer(), kSmall);
  SetPlainSendBuffer(raised.writer(), kSmall);
  SetPlainSendBuffer(probe.writer(), kSmall);
  ASSERT_FALSE(HasFatalFailure());
  int base_bytes = EffectiveSendBuffer(base.writer());

  int request = kRequest;
  if (setsockopt(probe.writer(), SOL_SOCKET, SO_SNDBUFFORCE, &request,
                 sizeof(request)) != 0) {
    SetPlainSendBuffer(probe.writer(), kRequest);
  }
  if (EffectiveSendBuffer(probe.writer()) <= base_bytes) {
    GTEST_SKIP() << "this host lets no socket's send buffer grow past "
                 << base_bytes << " bytes";
  }

  ASSERT_EQ(0, SetSocketSendBuffer(raised.writer(), kRequest));
  EXPECT_GT(EffectiveSendBuffer(raised.writer()), base_bytes);

  int with_base = QueuedBeforeFull(base.writer());
  int with_raised = QueuedBeforeFull(raised.writer());

  EXPECT_GT(with_base, 0);
  EXPECT_GT(with_raised, with_base);
}

// Why the argument is on the writer: the reader's receive buffer does not
// change how many datagrams a connected SEQPACKET socket holds, so a client
// asking for a larger one gains nothing.
TEST(UnixSocketSendBuffer, TheReadersReceiveBufferDoesNotRaiseIt) {
  Pair base, reader_raised;
  int rcvbuf = 4 << 20;
  int rc = setsockopt(reader_raised.reader(), SOL_SOCKET, SO_RCVBUFFORCE,
                      &rcvbuf, sizeof(rcvbuf));
  if (rc != 0) {
    rc = setsockopt(reader_raised.reader(), SOL_SOCKET, SO_RCVBUF, &rcvbuf,
                    sizeof(rcvbuf));
  }
  ASSERT_EQ(0, rc);

  EXPECT_EQ(QueuedBeforeFull(base.writer()),
            QueuedBeforeFull(reader_raised.writer()));
}

TEST(UnixSocketSendBuffer, AFailureIsReturnedAsErrno) {
  EXPECT_EQ(EBADF, SetSocketSendBuffer(-1, 4 << 20));
}

}  // namespace
