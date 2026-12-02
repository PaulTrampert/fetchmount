package conn

import (
	"context"
	"errors"
	"time"

	"golang.org/x/sys/unix"
)

// WatchNetwork calls onChange whenever the kernel reports a link, address
// or route change (rtnetlink), until ctx ends. It is how the monitor learns
// quickly that a cable was plugged back in or Wi-Fi came up; it needs no
// NetworkManager and no privileges. The events say nothing reliable about
// whether the remote can be reached, so they only trigger a probe.
func WatchNetwork(ctx context.Context, onChange func()) error {
	fd, err := unix.Socket(unix.AF_NETLINK, unix.SOCK_RAW|unix.SOCK_CLOEXEC, unix.NETLINK_ROUTE)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	groups := uint32(unix.RTMGRP_LINK | unix.RTMGRP_IPV4_IFADDR | unix.RTMGRP_IPV6_IFADDR |
		unix.RTMGRP_IPV4_ROUTE | unix.RTMGRP_IPV6_ROUTE)
	if err := unix.Bind(fd, &unix.SockaddrNetlink{Family: unix.AF_NETLINK, Groups: groups}); err != nil {
		return err
	}
	// A receive timeout lets the loop notice ctx ending; closing the socket
	// from another goroutine would not wake a blocked recvfrom.
	tv := unix.NsecToTimeval(time.Second.Nanoseconds())
	if err := unix.SetsockoptTimeval(fd, unix.SOL_SOCKET, unix.SO_RCVTIMEO, &tv); err != nil {
		return err
	}
	buf := make([]byte, 1<<16)
	for ctx.Err() == nil {
		n, _, err := unix.Recvfrom(fd, buf, 0)
		switch {
		case errors.Is(err, unix.EAGAIN), errors.Is(err, unix.EINTR):
			continue
		case errors.Is(err, unix.ENOBUFS):
			// Events were dropped; something certainly changed.
			onChange()
			continue
		case err != nil:
			return err
		}
		if n > 0 {
			onChange()
		}
	}
	return nil
}
