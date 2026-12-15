package client

import "syscall"

// setDeadPeerTimeout drops a connection whose retransmissions fail for 15 s
// (TCP_RXT_CONNDROPTIME), instead of retransmitting for many minutes.
func setDeadPeerTimeout(_, _ string, c syscall.RawConn) error {
	return c.Control(func(fd uintptr) {
		_ = syscall.SetsockoptInt(int(fd), syscall.IPPROTO_TCP, 0x80 /* TCP_RXT_CONNDROPTIME, s */, 15)
	})
}
