//go:build !linux && !darwin

package client

import "syscall"

func setDeadPeerTimeout(_, _ string, _ syscall.RawConn) error { return nil }
