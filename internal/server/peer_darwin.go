package server

import (
	"net"
	"syscall"
)

// peerUID returns the user id of the process at the other end of a loopback
// connection.
func peerUID(remote, local *net.TCPAddr) (int, error) {
	var err error
	// The list can grow between the two calls inside Sysctl, and a new
	// connection may be missing from a list that was being taken: try again.
	for i := 0; i < 5; i++ {
		var list string
		if list, err = syscall.Sysctl("net.inet.tcp.pcblist_n"); err != nil {
			continue
		}
		// Sysctl drops one trailing zero byte, which is in the closing header.
		var uid int
		if uid, err = findPeerUID([]byte(list), remote, local); err == nil {
			return uid, nil
		}
	}
	return 0, err
}
