package client

import "syscall"

// setDeadPeerTimeout drops a connection whose sent data goes unacknowledged for 15 s
// (TCP_USER_TIMEOUT), instead of retransmitting for many minutes.
func setDeadPeerTimeout(_, _ string, c syscall.RawConn) error {
	return c.Control(func(fd uintptr) {
		_ = syscall.SetsockoptInt(int(fd), syscall.IPPROTO_TCP, 0x12 /* TCP_USER_TIMEOUT, ms */, 15000)
	})
}
